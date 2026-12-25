package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

// key and add work on the server's files, and the key is the user's that the server runs as.
func TestKeyAndAdd(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Dir(dir), 0o755) // the way to it is looked at too
	files := mine(t, dir)
	account0, machine0, installed0 := serverAccount, thisMachine, installed
	defer func() { serverAccount, thisMachine, installed = account0, machine0, installed0 }()
	do := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := run(args, strings.NewReader(""), &out, &errs)
		return code, out.String(), errs.String()
	}
	serverAccount = func() (account, bool) { return account{}, false }
	if code, _, errs := do("key"); code != 1 || !strings.Contains(errs, "there is no user upkeep-server, which the service runs as and whose the key is") {
		t.Errorf("without the user: %d, %s", code, errs)
	}
	serverAccount = func() (account, bool) { return account{uid: 4711}, true }
	m, err := thisMachine()
	if err != nil || m.ServerUser != 4711 || m.Files.KeyOwner == nil || m.Reread == nil || m.Program != "upkeep-server" || m.Kind != "server" || m.Config != "/etc/upkeep/server.yaml" ||
		m.AgentKey != "/etc/upkeep/agent.key" || m.ServerKey != "/etc/upkeep/server.key" || m.List != "/etc/upkeep/machines" || m.Other != "/etc/upkeep/agent.yaml" || setup.ServerConfig != "/etc/upkeep/server.yaml" || m.Lock != "/run/upkeep-machines.lock" || m.InUse() != nil {
		t.Errorf("this machine is %+v, %v", m, err)
	}
	installed = filepath.Join(dir, "server.yaml")
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	m.Files, m.Config, m.ServerUser = files, installed, uint32(os.Geteuid())
	m.AgentKey, m.ServerKey, m.List = filepath.Join(dir, "agent.key"), filepath.Join(dir, "server.key"), filepath.Join(dir, "machines")
	m.Lock, m.Runs = filepath.Join(dir, "lock"), func() (bool, error) { return false, nil }
	thisMachine = func() (setup.Machine, error) { return m, nil }
	if code, out, errs := do("key"); code != 0 || !strings.HasPrefix(out, "server upkeep.example.com sha256//") {
		t.Errorf("key: %d, %s%s", code, out, errs)
	}
	if code, out, errs := do("key", "--pem"); code != 0 || strings.Count(out, "BEGIN CERTIFICATE") != 2 {
		t.Errorf("key --pem: %d, %s%s", code, out, errs)
	}
	if code, out, errs := do("add", "agent", "a.example.com", "none"); code != 0 || !strings.HasPrefix(out, "agent a.example.com is here without a key") {
		t.Errorf("add: %d, %s%s", code, out, errs)
	}
	if code, out, _ := do("key", "-h"); code != 0 || out != usage {
		t.Errorf("key -h: %d, %s", code, out)
	}
	for _, args := range [][]string{{"key", "--new", "--pem"}, {"add", "--pem"}, {"key", "a"}} {
		if code, out, errs := do(args...); code != 2 || errs != usage || out != "" {
			t.Errorf("%q: %d, %s%s", args, code, out, errs)
		}
	}

	// check-config says what is wrong with them. A server whose user can't read them wouldn't start, or would let nobody in.
	uid := uint32(os.Geteuid())
	serverAccount = func() (account, bool) { return account{uid: uid + 1}, true }
	os.Chmod(m.List, 0o640)
	code, _, errs := do("check-config", installed)
	if code != 1 {
		t.Errorf("check-config: %d", code)
	}
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\ncolour: red\n"), 0o644) // also with a config that is wrong
	if code, _, all := do("check-config", installed); code != 1 || strings.Count(all, m.List) != strings.Count(errs, m.List) {
		t.Errorf("check-config of a config that can't be used: %d, %s", code, all)
	}
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	for _, want := range []string{"warning: " + m.List + " has no key (none) for a.example.com: who has none can't connect\n", "the server couldn't start again, or would let nobody in:\n  user upkeep-server can't read " + m.List + ", which has mode 0640",
		"\n  user upkeep-server can't read " + m.ServerKey} {
		if !strings.Contains(errs, want) {
			t.Errorf("check-config says\n%swant %s", errs, want)
		}
	}
	serverAccount = func() (account, bool) { return account{uid: uid}, true }
	if code, out, errs := do("check-config", installed); code != 0 || strings.Contains(errs, "can't read") {
		t.Errorf("check-config: %d, %s%s", code, out, errs)
	}
	os.Remove(m.ServerKey)
	if code, out, errs := do("check-config", installed); code != 1 || !strings.HasPrefix(out, installed+": ok\n") ||
		!strings.HasPrefix(errs, "the server couldn't start again, or would let nobody in:\n  there is no "+m.ServerKey+", and the agents in ") {
		t.Errorf("check-config without the key: %d, %s%s", code, out, errs)
	}
	// The key has one line, whatever is wrong with it: here it is another user's, who alone can read it.
	os.WriteFile(m.ServerKey, []byte("x"), 0o600)
	os.Chmod(m.ServerKey, 0o600)
	os.Chmod(m.List, 0o644)
	m.ServerUser = uid + 1
	serverAccount = func() (account, bool) { return account{uid: uid + 1}, true }
	if code, _, errs := do("check-config", installed); code != 1 || strings.Count(errs, "\n  ") != 1 || !strings.Contains(errs, "\n  "+m.ServerKey+" can't be used: ") {
		t.Errorf("check-config with a key of another user: %d, %s", code, errs)
	}
}

func TestReread(t *testing.T) {
	old := socket
	t.Cleanup(func() { socket = old })
	socket = filepath.Join(t.TempDir(), "server.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	asked, wants := 0, "POST "+server.ListPath
	code, body := 200, `{"agents":2}`
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if _, named := r.Header[server.LoginHeader]; r.Method+" "+r.URL.Path != wants || !named {
			t.Errorf("%s %s, %v", r.Method, r.URL, r.Header)
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	})}
	go s.Serve(l)
	defer s.Close()
	me := uint32(os.Geteuid())
	if err := reread(me); err != nil {
		t.Error(err)
	}
	for _, c := range []struct {
		code       int
		body, says string
	}{
		{409, `{"error":"/etc/upkeep/machines is gone\u001b[2J"}`, "/etc/upkeep/machines is gone?[2J"},
		{503, "busy", "503 Service Unavailable"},
	} {
		code, body = c.code, c.body
		if err := reread(me); err == nil || err.Error() != c.says {
			t.Errorf("%d: %v", c.code, err)
		}
	}
	asked = 0
	if err := reread(me + 1); err == nil || err.Error() != "at "+socket+" another program answers" || asked != 0 {
		t.Errorf("another user's: %v, asked %d times", err, asked)
	}

	wants, code, body = "GET "+server.GoesByPath, 200, `{"agents":["a.example.com","b\u001b[2J"]}`
	if names, err := goesBy(me); err != nil || !slices.Equal(names, []string{"a.example.com", "b?[2J"}) {
		t.Errorf("whose keys it goes by: %q, %v", names, err)
	}
	code, body = 404, "404 page not found"
	if names, err := goesBy(me); err == nil || names != nil {
		t.Errorf("an older server: %q, %v", names, err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	s.Close()
	if err := reread(me); err != errSilent {
		t.Errorf("a server that has stopped: %v", err)
	}
	os.Remove(socket)
	if err := reread(me); err != errSilent {
		t.Errorf("no socket: %v", err)
	}
}
