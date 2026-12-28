package setup

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
)

// madeFor is a key as upkeepctl key makes it, in a file of a directory that is not the machine's, and the key's hash.
func madeFor(t *testing.T, kind keys.Kind, name string) (path, hash string) {
	t.Helper()
	k, err := keys.New(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	data, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "made.key")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, k.Hash().String()
}

// check-key says yes to this machine's key with its hash and to nothing else, says why not, and never says anything that is in the file but
// a machine's name and the key's hash.
func TestCheckKey(t *testing.T) {
	agent, upkeep01 := newMachine(t, keys.Agent, single), newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	mine, hash := madeFor(t, keys.Agent, app01)
	others, othersHash := madeFor(t, keys.Agent, app02)
	servers, serversHash := madeFor(t, keys.Server, server)
	secret, _ := os.ReadFile(mine)
	file := func(data string, mode os.FileMode) string {
		path := filepath.Join(t.TempDir(), "a.key")
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(path, mode)
		return path
	}
	link := filepath.Join(t.TempDir(), "link.key")
	if err := os.Symlink(mine, link); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(t.TempDir(), "pipe.key")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	line, key, _ := strings.Cut(string(secret), "\n")
	for name, c := range map[string]struct {
		on         *machine
		path, hash string
		code       int
		says       string
	}{
		"its own":                  {agent, mine, hash, 0, mine + ": ok, the key of the agent " + app01 + " with that hash\n"},
		"the server's own":         {upkeep01, servers, serversHash, 0, servers + ": ok, the key of the Upkeep server " + server + " with that hash\n"},
		"one that others can read": {agent, file(string(secret), 0o644), hash, 0, "ok, the key of the agent " + app01 + " with that hash\n"},
		"another hash":             {agent, mine, othersHash, 1, "upkeep-agent: " + mine + " is the key of the agent " + app01 + ", and its hash is " + hash + ", not " + othersHash + "\n"},
		"another machine's":        {agent, others, othersHash, 1, "upkeep-agent: " + others + " is the key of the agent " + app02 + ", and this machine is " + app01 + ", as agent_name in /config.yaml says\n"},
		"a server's for an agent": {agent, servers, serversHash, 1,
			"upkeep-agent: " + servers + " is the key of the Upkeep server " + server + ", which upkeep-server check-key checks: this is upkeep-agent\n"},
		"an agent's for a server": {upkeep01, mine, hash, 1, "upkeep-server: " + mine + " is the key of the agent " + app01 + ", which upkeep-agent check-key checks: this is upkeep-server\n"},
		"another server's":        {upkeep01, file(strings.Replace(read(t, servers), server, "upkeep02.infra.example.com", 1), 0o600), serversHash, 1, "is the key of the Upkeep server upkeep02.infra.example.com, and this machine is " + server + ", as name in /config.yaml says\n"},
		"no key's file":           {agent, file("hunter2\n", 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"a server's name, no key": {agent, file("server "+server+"\nhunter2\n", 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"an agent's name, no key": {upkeep01, file("agent "+app01+"\nhunter2\n", 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"a server's name, a key":  {agent, file("server "+server+"\n"+key, 0o600), hash, 1, "a.key: its first line is not \"agent " + app01 + "\"\n"},
		"an empty one":            {agent, file("", 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"the key without a name":  {agent, file(key, 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"a key that is cut off":   {agent, file(string(secret[:len(secret)-40]), 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"more than a key":         {agent, file(string(secret)+strings.Repeat("\n", keys.MaxFile), 0o600), hash, 1, "a.key: it is not a key's file, which has the machine's name and then the key\n"},
		"a secret as the name":    {agent, file("agent hunter2\n"+key, 0o600), hash, 1, "a.key: its first line is not \"agent " + app01 + "\"\n"},
		"no hash":                 {agent, mine, "hunter2", 1, "upkeep-agent: HASH: a key's hash begins with sha256//\n"},
		"half a hash":             {agent, mine, hash[:30], 1, "upkeep-agent: HASH: the key's hash has 30 characters, and not 52: its end is missing\n"},
		"the line for the hash":   {agent, mine, line, 1, "upkeep-agent: HASH: a key's hash begins with sha256//\n"},
		"no file":                 {agent, filepath.Join(t.TempDir(), "none.key"), hash, 2, "none.key cannot be read: no such file or directory\n"},
		"a directory":             {agent, t.TempDir(), hash, 2, " cannot be read: is not a regular file\n"},
		"a link":                  {agent, link, hash, 2, "upkeep-agent: " + link + " cannot be read: it is a symbolic link\n"},
		"a named pipe":            {agent, pipe, hash, 2, "upkeep-agent: " + pipe + " cannot be read: is not a regular file\n"},
	} {
		before := c.on.files()
		var out, errs bytes.Buffer
		code, done := 0, make(chan struct{})
		go func() { code = c.on.CheckKey([]string{c.path, c.hash}, &out, &errs); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: it waits", name)
		}
		said := strings.ReplaceAll(out.String()+errs.String(), c.on.dir(), "")
		if code != c.code || !strings.HasSuffix(said, c.says) || strings.Count(said, "\n") != 1 || (code == 0) != (errs.Len() == 0) || (code == 0) != (out.Len() > 0) {
			t.Errorf("%s: %d, want %d\n%swant\n%s", name, code, c.code, said, c.says)
		}
		for _, l := range strings.Split(key, "\n") {
			if l != "" && strings.Contains(said, l) || strings.Contains(strings.ToLower(said), "hunter2") {
				t.Errorf("%s: it says what is in the file: %s", name, said)
			}
		}
		if after := c.on.files(); after != before {
			t.Errorf("%s: it changed the machine's files from\n%sto\n%s", name, before, after)
		}
	}
	if now, _ := os.ReadFile(mine); !bytes.Equal(now, secret) {
		t.Error("it changed the file that it checked")
	}

	// The name comes from the config, as for key: without one there is nothing to check the file against.
	bare := newMachine(t, keys.Agent, "")
	var out, errs bytes.Buffer
	if code := bare.CheckKey([]string{mine, hash}, &out, &errs); code != 2 || out.Len() > 0 ||
		errs.String() != "upkeep-agent: there is no "+bare.Config+" yet, and this machine's name comes from there: write it first\n" {
		t.Errorf("without a config: %d, %s%s", code, &out, &errs)
	}
	// Other words than a file and a hash, such as the whole line: what it takes, and not the usage.
	for _, words := range [][]string{nil, {mine}, {mine, "agent", app01, hash}, {"--new", hash}} {
		out.Reset()
		errs.Reset()
		if code := agent.CheckKey(words, &out, &errs); code != 2 || out.Len() > 0 ||
			errs.String() != "upkeep-agent: check-key takes FILE and HASH, and HASH is the last word of the machine's line\n" {
			t.Errorf("with %q: %d, %s%s", words, code, &out, &errs)
		}
	}
	// Whoever cannot read the config is told to be root, as by check-config.
	if os.Geteuid() != 0 {
		closed := newMachine(t, keys.Agent, single)
		os.Chmod(closed.Config, 0)
		out.Reset()
		errs.Reset()
		if code := closed.CheckKey([]string{mine, hash}, &out, &errs); code != 2 || out.Len() > 0 ||
			errs.String() != fmt.Sprintf("upkeep-agent: %s cannot be read as user %d; run this as root: sudo upkeep-agent check-key FILE HASH\n", closed.Config, os.Geteuid()) {
			t.Errorf("with a config that this user cannot read: %d, %s%s", code, &out, &errs)
		}
	}
	// It is the key that is put in place: the program then prints the line that came with it.
	if err := os.WriteFile(agent.AgentKey, secret, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, said, _ := agent.do("", "key"); code != 0 || said != "OWN\n" || !strings.HasSuffix(agent.line(), " "+hash) {
		t.Errorf("key, with the file that was checked in place: %d, %s, and its line is %s", code, said, agent.line())
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// files are the names, modes, times and contents of what is in the machine's directory.
func (m *machine) files() string {
	m.t.Helper()
	all, err := os.ReadDir(m.dir())
	if err != nil {
		m.t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range all {
		fi, err := e.Info()
		if err != nil {
			m.t.Fatal(err)
		}
		b.WriteString(fi.Name() + " " + fi.Mode().String() + " " + fi.ModTime().String() + "\n")
		if !fi.IsDir() {
			b.WriteString(m.read(filepath.Join(m.dir(), fi.Name())))
		}
	}
	return b.String()
}
