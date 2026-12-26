package setup

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
)

const (
	app01  = "app01.infra.example.com"
	app02  = "app02.infra.example.com"
	app03  = "app03.infra.example.com"
	server = "upkeep01.infra.example.com"
	one    = "sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0="
	two    = "sha256//ycXLu20u81LGFsaAnmUwkXeOBHLOEEEn+vBqfVvlRdU="
	four   = "sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAE="
	five   = "sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAU="
	three  = "sha256//J7V6h0kI3mQ8x2dYqC0wT9bN5rLzXfA1sGuEoPiKv4M="

	single  = "version: 1\nagent_name: " + app01 + "\nupkeep_server:\n  name: " + server + "\n"
	grouped = single + "group:\n  name: apps\n  members: [" + app01 + ", " + app02 + ", " + app03 + "]\n"
)

// machine has its files in a directory of its own.
type machine struct {
	Machine
	t      *testing.T
	runs   bool
	unsure error // whether it runs
	use    error
	told   int   // how often the service was told to read the list
	deaf   error // why it cannot be told
	out    []PutOut
	goesBy []string
	anew   bool // it started without a list, and goesBy are those in the last one
}

func hashOf(s string) keys.Hash {
	h, err := keys.ParseHash(s)
	if err != nil {
		panic(err)
	}
	return h
}

func newMachine(t *testing.T, kind keys.Kind, config string) *machine {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	m := &machine{t: t}
	m.Machine = Machine{Program: "upkeep-agent", Kind: kind, Config: filepath.Join(dir, "config.yaml"), Other: filepath.Join(dir, "other.yaml"),
		Files:    agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Geteuid()), Top: dir},
		AgentKey: filepath.Join(dir, "agent.key"), ServerKey: filepath.Join(dir, "server.key"), List: filepath.Join(dir, "machines"),
		ServerUser: uint32(os.Geteuid()), InUse: func() error { return m.use }, Runs: func() (bool, error) { return m.runs, m.unsure },
		Lock: filepath.Join(dir, "lock")}
	if kind == keys.Server {
		m.Program, m.Reread = "upkeep-server", func() error { m.told++; return m.deaf }
		m.Knows = func() (Known, error) {
			if m.deaf != nil {
				return Known{}, m.deaf
			}
			return Known{Agents: slices.Clone(m.goesBy), Now: m.runs && !m.anew, Out: m.out}, nil
		}
	}
	if config != "" {
		m.write(m.Config, config, 0o644)
	}
	return m
}

func (m *machine) write(path, data string, mode os.FileMode) {
	m.t.Helper()
	if err := errors.Join(os.WriteFile(path, []byte(data), mode), os.Chmod(path, mode)); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) dir() string { return filepath.Dir(m.List) }

func (m *machine) read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		m.t.Fatal(err)
	}
	return string(b)
}

// do runs a command. What it says has no directory in it, and OWN for this machine's line.
func (m *machine) do(stdin string, args ...string) (code int, stdout, stderr string) {
	m.t.Helper()
	var out, errs bytes.Buffer
	code, ok := m.Command(args, strings.NewReader(stdin), &out, &errs)
	if !ok {
		return -1, out.String(), errs.String()
	}
	clean := func(s string) string {
		if strings.Contains(s, "PRIVATE") {
			m.t.Errorf("%q says a key: %s", args, s)
		}
		s = strings.ReplaceAll(s, filepath.Dir(m.List), "")
		return strings.ReplaceAll(s, m.line(), "OWN")
	}
	return code, clean(out.String()), clean(errs.String())
}

// line is this machine's, by its key's file, or something that nothing has.
func (m *machine) line() string {
	data := []byte(m.read(m.keyFile()))
	if k, err := keys.Read(data, m.Kind, keys.Made(data, m.Kind)); err == nil {
		return k.Line()
	}
	return "\x00"
}

func (m *machine) want(code int, stdout, stderr, stdin string, args ...string) {
	m.t.Helper()
	if c, out, errs := m.do(stdin, args...); c != code || out != stdout || errs != stderr {
		m.t.Errorf("%q: %d, want %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s\nwant:\n%s", args, c, code, out, stdout, errs, stderr)
	}
}

// What comes next, as both commands say it. OWN is this machine's line.
const (
	forServer = "The others need this machine's line. On " + server + ":\n  sudo upkeep-server add OWN\n"
	forGroup  = "On " + app02 + " and " + app03 + ":\n  sudo upkeep-agent add OWN\n" +
		"Or collect the lines of all of them first: both commands take any number at once, from standard input, and the same ones can go to every machine.\n"
	needsServer = "warning: /machines has no line that counts for the Upkeep server, " + server + ". On that machine, sudo upkeep-server key prints it\n"
	needsGroup  = "warning: /machines has no line that counts for " + app02 + " and " + app03 + ", from this machine's group. On each machine, sudo upkeep-agent key prints its line. " +
		"Until then nobody in the group gets the lease\n"
	start = "Then here:\n  sudo upkeep-agent check-config && sudo systemctl enable --now upkeep-agent\n"
	// Who may have this machine's line already, as its own is new here and this machine is not.
	maybe   = "If this machine's line is not there yet, on "
	restart = "Then here, as it goes on with what it had until then:\n  sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent\n"
	made    = "/agent.key is made, for " + app01 + ".\n"
	rest    = "Nothing is missing here. The others need the line that sudo upkeep-agent key prints.\n"
)

func TestKey(t *testing.T) {
	m := newMachine(t, keys.Agent, single)
	m.want(0, "OWN\n", made+forServer+needsServer, "", "key")
	if fi, err := os.Stat(m.AgentKey); err != nil || fi.Mode() != 0o600 {
		t.Errorf("the key's file: %v, %v", fi.Mode(), err)
	}
	first := m.line()
	m.want(0, "OWN\n", forServer+needsServer, "", "key")
	if m.line() != first {
		t.Error("the second call made another key")
	}
	if m.read(m.List) != "" {
		t.Error("key wrote the list")
	}
	m.want(0, "OWN\n", made+strings.Replace(forServer, "add", "add --new", 1)+needsServer, "", "key", "--new")
	if m.line() == first {
		t.Error("--new made no other key")
	}
	// With all in place and the agent running, there is nothing more to do here.
	m.write(m.List, "server "+server+" "+one+"\n", 0o644)
	m.runs = true
	m.want(0, "OWN\n", forServer, "", "key")

	m = newMachine(t, keys.Agent, grouped)
	m.want(0, "OWN\n", made+forServer+forGroup+needsServer+needsGroup, "", "key", "--new")

	m = newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	m.want(1, "", "upkeep-server: there is no key yet: sudo upkeep-server key\n", "", "key", "--pem")
	const (
		keep  = "Keep a copy of the key's file where your passwords are: without it, every agent needs a new line.\n"
		each  = "Each agent needs this line. On its machine:\n  sudo upkeep-agent register --OWN\n" // its line begins with server
		none  = "warning: /machines has no agent whose line counts, so none can connect. An agent's machine prints the command that adds it here when it registers, and later with sudo upkeep-agent key\n"
		start = "Then here:\n  sudo upkeep-server check-config && sudo systemctl enable --now upkeep-server\n"
	)
	m.want(0, "OWN\n", "/server.key is made, for "+server+".\n"+keep+each+none+start, "", "key")
	m.want(0, "OWN\n", each+"If somebody else may have another key of this Upkeep server, write register --new: without that, an agent that has the other key's line goes on believing it.\n"+none+start, "", "key")
	_, out, _ := m.do("", "key", "--pem")
	var names []string
	for rest := []byte(out); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil || c.VerifyHostname(server) != nil {
			t.Fatalf("%v, %v", err, c.VerifyHostname(server))
		}
		names = append(names, c.PublicKeyAlgorithm.String())
	}
	if strings.Join(names, " ") != "ML-DSA ECDSA" && strings.Join(names, " ") != "ML-DSA-87 ECDSA" {
		t.Errorf("key --pem has %q", names)
	}
	m.runs = true
	m.want(0, "OWN\n", "/server.key is made, for "+server+".\n"+keep+strings.Replace(each, "register", "register --new", 1)+none+
		"Then here, as it goes on with what it had until then:\n  sudo upkeep-server check-config && sudo systemctl restart upkeep-server\n", "", "key", "--new")
}

// Another key while the old one is in use would leave the group with a lease that nobody can end.
func TestKeyInUse(t *testing.T) {
	stop := ". Stop it first: sudo systemctl stop upkeep-agent\n"
	for _, c := range []struct {
		runs   bool
		unsure error
		use    error
		want   string
	}{
		{true, nil, errors.New("patch number 3 is running. Wait for its end"), "patch number 3 is running. Wait for its end\n"},
		{false, nil, errors.New("patch number 3 is running. Wait for its end"), "patch number 3 is running. Wait for its end\n"},
		{true, nil, nil, "the agent runs, and could get its group's lease with the old key" + stop},
		{false, errors.New("no systemd"), nil, "whether the agent runs cannot be told: no systemd" + stop},
	} {
		m := newMachine(t, keys.Agent, single)
		m.do("", "key")
		first := m.line()
		m.runs, m.unsure, m.use = c.runs, c.unsure, c.use
		m.want(1, "", "upkeep-agent: the key stays as it is: "+c.want, "", "key", "--new")
		if m.line() != first {
			t.Errorf("a refused --new made another key: %s", c.want)
		}
	}
	// The first key takes no other's place, whatever runs.
	m := newMachine(t, keys.Agent, single)
	m.runs, m.unsure, m.use = true, errors.New("no systemd"), errors.New("in use")
	if code, _, errs := m.do("", "key"); code != 0 {
		t.Errorf("%d, %s", code, errs)
	}
}

// The key of a machine that was copied is the other one's, whose line has to stay.
func TestKeyOfAnother(t *testing.T) {
	m := newMachine(t, keys.Agent, single)
	m.do("", "key")
	m.write(m.Config, strings.Replace(single, app01, app02, 1), 0o644)
	m.want(0, "OWN\n", "/agent.key is made, for "+app02+".\n"+forServer+"The key that was here before was made for "+app01+". If there is still such a machine, its "+
		"line stays as it is on the others. If this is that machine under another name, take that line out there.\n"+needsServer, "", "key", "--new")
}

func TestKeyRefused(t *testing.T) {
	for _, c := range []struct {
		name  string
		does  func(m *machine)
		args  string
		code  int
		wants string
	}{
		{"no config", func(m *machine) { os.Remove(m.Config) }, "key", 2, "there is no /config.yaml yet, and this machine's name comes from there: write it first"},
		{"no name", func(m *machine) { m.write(m.Config, "version: 1\n", 0o644) }, "key", 2, "this machine's name comes from agent_name in /config.yaml, and there is none"},
		{"a short name", func(m *machine) { m.write(m.Config, "agent_name: app01\n", 0o644) }, "key", 2, `agent_name in /config.yaml: "app01" is not a full name`},
		{"no YAML", func(m *machine) { m.write(m.Config, "a: [\n", 0o644) }, "key", 2, "and it cannot be read. See upkeep-agent check-config\n"},
		{"a config of others", func(m *machine) { os.Chmod(m.Config, 0o666) }, "key", 2, "(mode 0666); it must be writable by its owner only. See upkeep-agent check-config\n"},
		{"a renamed machine", func(m *machine) {
			m.do("", "key")
			m.write(m.Config, strings.Replace(single, app01, app02, 1), 0o644)
		}, "key", 1, "the key in it was made for " + app01 + ", and this is " + app02 + ". Somebody copied the machine or its files, or renamed it. If its name is " +
			app02 + " now, it needs a key of its own: sudo upkeep-agent key --new"},
		{"a key that others can read", func(m *machine) { m.do("", "key"); os.Chmod(m.AgentKey, 0o644) }, "key", 1, "can be read or written by its group and others (mode 0644); a key must be readable by its owner only (0600). Put that right. If somebody else may have read it, make another one: sudo upkeep-agent key --new\n"},
		{"no key in the file", func(m *machine) { m.write(m.AgentKey, "agent "+app01+"\n", 0o600) }, "key", 1, "/agent.key cannot be used: "},
		{"no key in the file, during a run", func(m *machine) {
			m.write(m.AgentKey, "", 0o600)
			m.use = errors.New("patch number 3 is running")
		}, "key --new", 1, "the key stays as it is: patch number 3 is running"},
		{"a directory of others", func(m *machine) { os.Chmod(filepath.Dir(m.List), 0o777) }, "key", 2, "is writable by its group and others"},
		{"nobody", func(m *machine) { m.Files.Owner++ }, "key --new", 2, "upkeep-agent: only root may do this: sudo upkeep-agent key\n"},
		{"PEM for an agent", func(m *machine) {}, "key --pem", -1, ""},
		{"a word too many", func(m *machine) {}, "key now", -1, ""},
		{"twice", func(m *machine) {}, "key --new --new", -1, ""},
	} {
		m := newMachine(t, keys.Agent, single)
		c.does(m)
		before := m.read(m.AgentKey)
		if code, out, errs := m.do("", strings.Fields(c.args)...); code != c.code || out != "" || !strings.Contains(errs, c.wants) {
			t.Errorf("%s: %d, %s\n%swant %s", c.name, code, out, errs, c.wants)
		}
		if m.read(m.AgentKey) != before {
			t.Errorf("%s: the key's file has changed", c.name)
		}
	}
	// --new is the way out of a file that has no key, and of one of another machine.
	for _, data := range []string{"", "agent " + app02 + "\n"} {
		m := newMachine(t, keys.Agent, single)
		m.write(m.AgentKey, data, 0o600)
		if code, out, _ := m.do("", "key", "--new"); code != 0 || out != "OWN\n" {
			t.Errorf("--new over %q: %d, %s", data, code, out)
		}
	}
}

// A server may have two keys in the list, as with a spare one. The one that is given with --new is then the only one, also if it was there: nobody
// is believed any more who has the other. So with an agent that has two lines by a mistake.
func TestAddLeavesOneKey(t *testing.T) {
	const old, spare = "server " + server + " " + one + "\n", "server " + server + " " + two + "\n"
	m := newMachine(t, keys.Agent, single)
	m.runs = true
	m.do("", "key")
	m.write(m.List, "# ours\n"+old+spare, 0o644)
	m.want(0, "server "+server+" is there already.\nWhoever has sha256//cPB4j3+j… is believed as "+server+" too, as with a spare key. If that may be somebody else, this leaves only the line above:\n"+
		"  sudo upkeep-agent register --new --server "+server+" "+two+"\n"+rest, "", "", "register", "--server", server, two)
	m.want(1, "", "upkeep-agent: "+server+" has the keys sha256//cPB4j3+j… and sha256//ycXLu20u… here, and the new line has "+hashOf(three).Short()+
		". On that machine, sudo upkeep-server key prints the right one\nNothing is added.\nIf that is meant: sudo upkeep-agent register --new --server "+server+" "+three+"\n",
		"", "register", "--server", server, three)
	if got := m.read(m.List); got != "# ours\n"+old+spare {
		t.Errorf("the list has changed: %s", got)
	}
	m.want(0, "server "+server+" has only this line now. Taken out: sha256//cPB4j3+j….\n"+restart, "", "", "register", "--new", "--server", server, two)
	m.want(0, "server "+server+" is there already.\n"+rest, "", "", "register", "--new", "--server", server, two)
	if got := m.read(m.List); got != "# ours\n"+spare {
		t.Errorf("the list is %s", got)
	}
	m.write(m.List, old+spare, 0o644)
	m.want(0, "server "+server+" has its new key, in place of sha256//cPB4j3+j… and sha256//ycXLu20u….\n"+maybe+server+":\n  sudo upkeep-server add OWN\n"+restart, "", "", "register", "--new", "--server", server, three)
	if got := m.read(m.List); got != "server "+server+" "+three+"\n" {
		t.Errorf("the list is %s", got)
	}

	m = newMachine(t, keys.Agent, grouped)
	m.do("", "key")
	m.write(m.List, old+"agent "+app02+" "+two+"\nagent "+app02+" "+three+"\nagent "+app03+" "+four+"\n", 0o644)
	m.want(0, "agent "+app02+" has only this line now, so it counts again. Taken out: sha256//ycXLu20u….\n"+start, "", "", "add", "--new", "agent "+app02+" "+three)
	if got := m.read(m.List); got != old+"agent "+app02+" "+three+"\nagent "+app03+" "+four+"\n" {
		t.Errorf("the list is %s", got)
	}
}

// A new agent's way: the server's line, then its own on the server, and nothing by hand but the config.
func TestAdd(t *testing.T) {
	const its = "server " + server + " " + one
	m := newMachine(t, keys.Agent, single)
	m.want(0, "server "+server+" is added.\n"+forServer+start, "", "", append([]string{"register"}, strings.Fields("--"+its)...)...)
	list := m.read(m.List)
	if !strings.HasSuffix(list, "\n"+its+"\n") {
		t.Errorf("the list is\n%s", list)
	}
	if fi, err := os.Stat(m.List); err != nil || fi.Mode() != 0o644 {
		t.Errorf("the list's file: %v, %v", fi.Mode(), err)
	}
	m.want(0, "server "+server+" is there already.\n"+rest+start, "", "\r\n"+its+"\r\n", "add")
	m.want(0, "server "+server+" is there already.\n"+rest+start, "", "", "register", "--server", server, one)
	refused := "upkeep-agent: " + server + " has the key sha256//cPB4j3+j… here, and the new line has sha256//ycXLu20u…. On that machine, sudo upkeep-server key prints the right one\n" +
		"Nothing is added.\n"
	m.want(1, "", refused+"If that is meant: sudo upkeep-agent register --new --server "+server+" "+two+"\n", "", "register", "--server", server, two)
	m.want(1, "", refused+"If that is meant, give the same lines to sudo upkeep-agent add --new\n", "server "+server+" "+two, "add")
	if m.read(m.List) != list {
		t.Error("the list has changed")
	}
	m.runs = true
	m.want(0, "server "+server+" is there already.\n"+rest, "", its, "add")
	m.want(0, "server "+server+" has its new key, in place of sha256//cPB4j3+j….\n"+maybe+server+":\n  sudo upkeep-server add OWN\n"+restart, "", "", "register", "--server", server, two, "--new")

	// A second server needs this machine's line too, and the config has the name of one alone.
	const spare = "upkeep02.infra.example.com"
	m.want(0, "server "+spare+" is added.\n"+maybe+spare+":\n  sudo upkeep-server add OWN\n"+"warning: /machines has "+spare+
		" as an Upkeep server, and upkeep_server.name in /config.yaml is "+server+". If it is not one of yours, take its line out\n", "", "", "add", "--new", "server", spare, one)

	// Members come later, or all at once: the same lines on every machine, with its own among them.
	m = newMachine(t, keys.Agent, grouped)
	m.want(0, "agent "+app02+" is added.\n"+forServer+forGroup+needsServer+"warning: /machines has no line that counts for "+app03+", from this machine's group. On each machine, sudo upkeep-agent key "+
		"prints its line. Until then nobody in the group gets the lease\n", "", "", "add", "agent "+app02+" "+two)
	m.want(0, "agent "+app03+" is added.\n"+maybe+app03+":\n  sudo upkeep-agent add OWN\n"+needsServer, "", "", "add", "agent "+app03+" "+one)
	m.want(0, "agent "+app02+" has its new key, in place of sha256//ycXLu20u….\n"+maybe+app02+":\n  sudo upkeep-agent add OWN\n"+needsServer, "", "", "add", "--new", "agent "+app02+" "+three)
	m.want(0, "agent web01.example.com is added. It is not in this machine's group, so here its line changes nothing.\n"+needsServer, "", "", "add", "agent web01.example.com "+two)

	m = newMachine(t, keys.Agent, grouped)
	m.do("", "add", "agent "+app02+" "+two)
	all := its + "\n" + m.line() + "\nagent " + app02 + " " + two + "\nagent " + app03 + " none\nagent web01.example.com " + three
	m.want(0, "server "+server+" is added.\n"+"agent "+app01+" is added. That is this machine: the others need this line, and here it changes nothing.\n"+"agent "+app02+" is there already.\n"+
		"agent "+app03+" is here without a key: nobody with its name is believed.\n"+"agent web01.example.com is added. It is not in this machine's group, so here its line changes nothing.\n"+
		"warning: /machines has no key (none) for "+app03+", from this machine's group. Until then nobody in the group gets the lease\n"+start, "", all, "add")
}

func TestAddOnServer(t *testing.T) {
	m := newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	const lost = "there is no /server.key, and agents may know this Upkeep server by the key that it had. Put the copy of that key back: " +
		"sudo install -m 0600 -o upkeep-server -g upkeep-server COPY /server.key. If there is no copy, or this Upkeep server never had a key: sudo upkeep-server key --new, " +
		"and each agent needs the line that it prints\n"
	m.want(0, "agent "+app01+" is added.\n"+"agent "+app02+" is here without a key: nobody with its name is believed.\nwarning: "+lost+"warning: /machines has no key (none) for "+app02+": who has none cannot connect\n", "", "agent "+app01+" "+one+"\nagent "+app02+" none\n", "add")
	if m.read(m.ServerKey) != "" {
		t.Error("add made the server's key")
	}
	m.want(1, "", "upkeep-server: "+lost, "", "key")
	if code, out, errs := m.do("", "key", "--new"); code != 0 || out != "OWN\n" || !strings.Contains(errs, "On its machine:\n  sudo upkeep-agent register --new --OWN\n") {
		t.Errorf("key --new: %d, %s%s", code, out, errs)
	}
	m.want(0, "server "+server+" is added. That is this machine: the others need this line, and here it changes nothing.\n"+
		"warning: /machines has no key (none) for "+app02+": who has none cannot connect\nThen here:\n  sudo upkeep-server check-config && sudo systemctl enable --now upkeep-server\n",
		"", m.line(), "add")
	if m.told != 0 {
		t.Error("a server that does not run was told")
	}
	m.runs = true
	m.want(0, "server upkeep02.example.com is added. That is an Upkeep server: the agents need this line, and here it changes nothing.\nThe Upkeep server goes by the list now.\n"+
		"warning: /machines has no key (none) for "+app02+": who has none cannot connect\n", "", "server upkeep02.example.com "+two, "add", "--new")
	m.want(0, "agent "+app02+" has its new key, in place of a line without a key (none).\nThe Upkeep server goes by the list now.\n", "", "agent "+app02+" "+three, "add", "--new")
	m.unsure = errors.New("no systemd") // then it is told too
	m.want(0, "agent "+app02+" is there already.\nThe Upkeep server goes by the list now.\n", "", "agent "+app02+" "+three, "add")
	if m.told != 3 {
		t.Errorf("told %d times", m.told)
	}
	// register is a command of the agent only.
	m.want(1, "", "upkeep-server: upkeep02.example.com has the key "+two[:16]+"… here, and the new line has "+four[:16]+"…. On that machine, sudo upkeep-server key prints the right one\nNothing is added.\n"+
		"If that is meant: sudo upkeep-server add --new server upkeep02.example.com "+four+"\n", "", "add", "server", "upkeep02.example.com", four)
	if code, _, _ := m.do("", "register", "--server", "upkeep02.example.com", four); code != -1 {
		t.Errorf("a server registers: %d", code)
	}
	// Whom the server refuses all the same is said of those that are added. The others are only counted, and one with another key now is not.
	at := time.Date(2026, 12, 24, 13, 5, 0, 0, time.Local).UnixMilli()
	m.out = []PutOut{{Agent: app01, Key: hashOf(one), At: at}, {Agent: app02, Key: hashOf(two), At: at}, {Agent: app02, Key: hashOf(three), At: at}, {Agent: "gone.example.com", Key: hashOf(three), At: at}}
	m.want(0, "agent "+app02+" is there already.\nThe Upkeep server goes by the list now.\nwarning: the Upkeep server refuses "+app02+": a quarantine put its key, "+hashOf(three).Short()+
		", out on 2026-12-24 13:05. If the machine is gone for good, take its line out. Else it needs another key: sudo upkeep-agent key --new on that machine, once its agent is stopped\n"+
		"warning: the Upkeep server refuses 1 more of the list's agents, whose keys a quarantine put out. sudo upkeep-server check-config names them\n", "", "agent "+app02+" "+three, "add")
	m.out = []PutOut{{Agent: app03, Key: hashOf(two), At: 1}, {Agent: "before.example.com", Key: hashOf(three), At: at - 1}, {Agent: "gone.example.com", Key: hashOf(three), At: at, Goes: true}, {Agent: "older.example.com", Key: hashOf(three), At: at - 2}, {Agent: app02, Key: hashOf(three), Goes: true}}
	m.want(0, "agent "+app02+" is there already.\nThe Upkeep server goes by the list now.\nwarning: the Upkeep server refuses "+app02+": the list of machines has a key for it, "+hashOf(three).Short()+
		", that a quarantine of gone.example.com put out on 2026-12-24 13:05. Put in the line that sudo upkeep-agent key prints on that machine. If that has the same key, it needs another one: sudo upkeep-agent key --new there, once its agent is stopped\n",
		"", "agent "+app02+" "+three, "add")
	m.out = []PutOut{{Agent: app02, Key: hashOf(three), Goes: true}} // its own quarantine, which refuses it anyway
	m.want(0, "agent "+app02+" is there already.\nThe Upkeep server goes by the list now.\n", "", "agent "+app02+" "+three, "add")
	m.out = nil
	m.deaf = errors.New("connection refused")
	m.want(0, "agent "+app02+" is there already.\nThe Upkeep server has not taken the list yet, and looks at it every 30 seconds: connection refused\n"+
		"warning: this cannot tell whom the Upkeep server refuses because of a quarantine: connection refused\n", "", "agent "+app02+" "+three, "add")
	// Whatever is wrong with this machine, whoever is put out is out at once.
	m.deaf = nil
	m.write(m.Config, "a: [\n", 0o644)
	m.want(0, "agent "+app02+" is here without a key: nobody with its name is believed. Taken out: "+hashOf(three).Short()+".\nThe Upkeep server goes by the list now.\n", "", "", "add", "--new", "agent", app02, "none")
}

// On a machine that is both, the list is the server's too: no line there is without effect, and its own agent is not put out by the way.
func TestAddOnBoth(t *testing.T) {
	m := newMachine(t, keys.Agent, grouped)
	k, err := keys.New(keys.Server, server)
	if err != nil {
		t.Fatal(err)
	}
	data, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	m.write(m.ServerKey, string(data), 0o600)
	m.do("", "key")
	if code, out, errs := m.do("server "+server+" "+k.Hash().String()+"\n"+m.line()+"\nagent web01.example.com "+one, "add"); code != 0 || strings.Contains(out, "changes nothing") {
		t.Errorf("%d, %s%s", code, out, errs)
	}
	list := m.read(m.List)
	m.want(1, "", "upkeep-agent: "+app01+" has the key "+strings.Fields(m.line())[2][:16]+"… here, and with none it would be out\nNothing is added.\nIf that is meant: sudo upkeep-agent add --new agent "+
		app01+" none\n", "", "add", "agent", app01, "none")
	if m.read(m.List) != list {
		t.Error("the list has changed")
	}
	// Its own agent was put out, so its key needs a word here too. The same before the server has a key.
	for range 2 {
		m.do("", "add", "--new", "agent", app01, "none")
		if code, _, errs := m.do(m.line(), "add"); code != 1 || !strings.Contains(errs, app01+" is here without a key (none)") {
			t.Errorf("%d, %s", code, errs)
		}
		if _, out, _ := m.do("", "add", "agent", "web02.example.com", two); strings.Contains(out, "changes nothing") {
			t.Errorf("%s", out)
		}
		os.Remove(m.ServerKey)
		m.write(m.Other, "", 0o644)
		m.write(m.List, "", 0o644)
	}
}

// The file has lost its lines, and the server goes on with those that it had. One new line alone would put everybody else out.
func TestAddToLostList(t *testing.T) {
	m := newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	m.do("", "key")
	const goesOn = "upkeep-server: /machines has no line that counts, and the Upkeep server goes on with the list that it had. With only the new lines it would put out " + app01 + " and " + app02 + ". " +
		"Put the file back first, or add the lines of all agents at once: sudo upkeep-agent key prints each on its machine\nNothing is added.\n"
	for _, list := range []string{"", "# nobody\nfoo\n"} {
		m.write(m.List, list, 0o644)
		m.runs, m.goesBy, m.told = true, []string{app01, app02}, 0
		m.want(1, "", goesOn, "", "add", "agent", app03, three)
		if m.read(m.List) != list || m.told != 0 {
			t.Errorf("the list is %q, and the server was told %d times", m.read(m.List), m.told)
		}
		if code, out, errs := m.do("agent "+app01+" "+one+"\nagent "+app02+" "+two+"\nagent "+app03+" "+three, "add"); code != 0 || !strings.Contains(out, "goes by the list now.\n") {
			t.Errorf("with all of them: %d, %s%s", code, out, errs)
		}
		m.write(m.List, list, 0o644)
		if code, out, errs := m.do("", "add", "--new", "agent", app03, three); code != 0 || !strings.Contains(out, "The Upkeep server goes by the list now. It had more, and has put out "+
			app01+" and "+app02+": the file has no key for them.\n") {
			t.Errorf("with --new: %d, %s%s", code, out, errs)
		}
		// Nor does it begin anew once the server has restarted or stopped.
		for _, m.runs = range []bool{true, false} {
			m.anew = true
			m.write(m.List, list, 0o644)
			m.want(1, "", "upkeep-server: /machines has no line that counts, and the last list that the Upkeep server could use had a key for "+app01+" and "+app02+". With only the new lines they could not connect. "+
				"Put the file back first, or add the lines of all agents at once: sudo upkeep-agent key prints each on its machine\nNothing is added.\n", "", "add", "agent", app03, three)
			code, out, errs := m.do("", "add", "--new", "agent", app03, three)
			if code != 0 || !strings.Contains(out, "The last list that the Upkeep server could use had a key for "+app01+" and "+app02+" too. The file has none, so they cannot connect.\n") ||
				strings.Contains(out, "goes by the list now.\n") != m.runs || strings.Contains(out, "has put out") {
				t.Errorf("with --new, and a server that knows them from before: %d, %s%s", code, out, errs)
			}
		}
		m.anew = false
	}
	m.write(m.List, "", 0o644)
	m.goesBy = nil // a new server
	if code, out, errs := m.do("", "add", "agent", app03, three); code != 0 || strings.Contains(out, "The last list") || errs != "" {
		t.Errorf("at a new server: %d, %s%s", code, out, errs)
	}
	m.write(m.List, "", 0o644)
	m.deaf = errors.New("it is broken")
	m.want(1, "", "upkeep-server: /machines has no line that counts, and this cannot tell whether the Upkeep server had agents before: it is broken. If it had, put the file back first. "+
		"If it had none, give the same lines to sudo upkeep-server add --new\nNothing is added.\n", "", "add", "agent", app03, three)
	if code, _, errs := m.do("", "add", "--new", "agent", app03, three); code != 0 || errs != "" {
		t.Errorf("with --new when nobody can tell: %d, %s", code, errs)
	}
	m.deaf = nil
	// Somebody took app02 out a moment ago, and the server has not looked since: that goes on, and is said.
	m.runs, m.goesBy = true, []string{app01, app02, app03}
	m.write(m.List, "agent "+app01+" "+one+"\nagent "+app03+" "+three+"\n", 0o644)
	m.want(0, "agent "+app03+" is here without a key: nobody with its name is believed. Taken out: "+hashOf(three).Short()+".\nThe Upkeep server goes by the list now. It had more, and has put out "+app02+": the file has no key for them.\n"+
		"warning: /machines has no key (none) for "+app03+": who has none cannot connect\n", "", "", "add", "--new", "agent", app03, "none")
	if code, out, errs := m.do("", "add", "agent", "web01.example.com", four); code != 0 || !strings.Contains(out, "has put out "+app02+" and "+app03+":") {
		t.Errorf("without --new: %d, %s%s", code, out, errs)
	}
}

// The same lines go to every machine. Those that are not for this one are told in one line, and need no restart.
func TestAddForOthers(t *testing.T) {
	m := newMachine(t, keys.Agent, grouped)
	m.runs = true
	m.write(m.List, "server "+server+" "+one+"\nagent "+app02+" "+two+"\nagent "+app03+" "+three+"\n", 0o644)
	m.do("", "key")
	m.want(0, "agent web01.example.com is added. It is not in this machine's group, so here its line changes nothing.\n", "", "", "add", "agent", "web01.example.com", four)
	m.want(0, "agent "+app02+" is there already.\nThe list has the lines of web01.example.com and web02.example.com too. They are not in this machine's group, so here those change nothing.\n", "",
		"agent web01.example.com "+four+"\nagent "+app02+" "+two+"\nagent web02.example.com none", "add")
	if out := m.read(m.List); !strings.Contains(out, "web02") {
		t.Errorf("the list is\n%s", out)
	}
	if _, out, _ := m.do("", "add", "--new", "agent", app02, five); !strings.HasSuffix(out, restart) {
		t.Errorf("a member's other key: %s", out)
	}
}

// What a refusal has to copy is made anew from what was read.
func TestAddAgain(t *testing.T) {
	m := newMachine(t, keys.Agent, single)
	m.do("", "add", "agent", app02, one)
	m.want(1, "", "upkeep-agent: "+app02+" has the key "+one[:16]+"… here, and the new line has "+two[:16]+"…. On that machine, sudo upkeep-agent key prints the right one\nNothing is added.\n"+
		"If that is meant: sudo upkeep-agent add --new agent "+app02+" "+two+" agent "+app03+" none\n", "", "add", "agent  "+app02+"\n"+two, "agent", app03+"\t", "none")
	// register has the server's one line. With others it is add.
	m.do("", "add", "server", server, three)
	refused := "upkeep-agent: " + server + " has the key " + three[:16] + "… here, and the new line has " + four[:16] + "…. On that machine, sudo upkeep-server key prints the right one\nNothing is added.\nIf that is meant: sudo upkeep-agent "
	m.want(1, "", refused+"register --new --server "+server+" "+four+"\n", "", "add", "server", server, four)
	m.want(1, "", refused+"add --new server "+server+" "+four+" agent "+app03+" none\n", "", "add", "server", server, four, "agent", app03, "none")
}

// Once all is there, the same lines again, as from a tool that runs add each time, need nothing more.
func TestAddDone(t *testing.T) {
	m := newMachine(t, keys.Agent, grouped)
	m.runs = true
	block := "server " + server + " " + one + "\nagent " + app02 + " " + two + "\nagent " + app03 + " " + three + "\n"
	m.do("server "+server+" "+one, "add")
	if _, out, _ := m.do("server "+server+" "+one, "add"); !strings.HasPrefix(out, "server "+server+" is there already.\nwarning: ") || !strings.Contains(out, "no line that counts for "+app02+" and "+app03) {
		t.Errorf("while two are missing: %s", out)
	}
	m.write(m.List, "", 0o644)
	m.want(0, "server "+server+" is added.\n"+"agent "+app02+" is added.\n"+"agent "+app03+" is added.\n"+maybe+server+":\n  sudo upkeep-server add OWN\nOn "+app02+" and "+app03+":\n  sudo upkeep-agent add OWN\n"+restart, "", block, "add")
	m.want(0, "server "+server+" is there already.\n"+"agent "+app02+" is there already.\n"+"agent "+app03+" is there already.\n"+rest, "", block, "add")
	// After another key, whoever made it knows that the old line has to go, also here.
	m.runs = false
	m.write(m.List, block+m.line(), 0o644)
	if _, _, errs := m.do("", "key", "--new"); strings.Contains(errs, "another key for this machine") {
		t.Errorf("%s", errs)
	}
	if w, _ := m.Check(); len(w) != 1 || !strings.Contains(w[0], "another key for this machine") {
		t.Errorf("check-config: %q", w)
	}
}

// To put a machine out, nothing else has to be right on this one.
func TestAddOut(t *testing.T) {
	for name, breaks := range map[string]func(m *machine){
		"config": func(m *machine) { m.write(m.Config, "a: [\n", 0o644) },
		"key":    func(m *machine) { m.write(m.AgentKey, "agent "+app03+"\n", 0o600) },
	} {
		m := newMachine(t, keys.Agent, grouped)
		m.write(m.List, "agent "+app02+" "+two+"\n", 0o644)
		breaks(m)
		m.want(0, "agent "+app02+" is here without a key: nobody with its name is believed. Taken out: "+hashOf(two).Short()+".\n", "", "", "add", "--new", "agent", app02, "none")
		if got := m.read(m.List); got != "agent "+app02+" none\n" {
			t.Errorf("%s: %s", name, got)
		}
		if code, _, _ := m.do("", "add", "--new", "agent", app02, one); code == 0 {
			t.Errorf("%s: a key was added", name)
		}
	}
}

func TestAddRefused(t *testing.T) {
	const its = "server " + server + " " + one
	for _, c := range []struct {
		name, args, stdin string
		does              func(m *machine)
		code              int
		wants             string
	}{
		{"half a line", "add agent " + app02, "", nil, 1, "and this one has 2"},
		{"no line", "add", "\n", nil, 1, "upkeep-agent: there is no line\nNothing is added.\n"},
		{"a bad line among good ones", "add", its + "\nagent app02 none\n", nil, 1, "app02"},
		{"a flag", "add --force " + its, "", nil, -1, ""},
		{"too much", "add", strings.Repeat("#", 1<<20+1), nil, 1, "that is more than 1 MB"},
		{"nobody", "add " + its, "", func(m *machine) { m.Files.Owner++ }, 2, "only root may do this: sudo upkeep-agent add\n"},
		{"nobody, who registers", "register --server " + server + " " + one, "", func(m *machine) { m.Files.Owner++ }, 2, "only root may do this: sudo upkeep-agent register --server NAME HASH\n"},
		{"a flag in place of the name", "register --server --force " + one, "", nil, 2, "register takes --server NAME HASH. "},
		{"no directory", "add " + its, "", func(m *machine) {
			m.Config, m.List = filepath.Join(filepath.Dir(m.List), "none/config.yaml"), filepath.Join(filepath.Dir(m.List), "none/machines")
		}, 1, " does not exist: make it, root's, mode 0755"},
		{"what is not a line at all", "add # reboot " + its, "", nil, 1, "upkeep-agent: a line begins with agent or server\nNothing is added.\n"},
		{"a list of others", "add " + its, "", func(m *machine) { m.write(m.List, "", 0o666) }, 1, "is writable by its group and others"},
		{"a list that is too long", "add " + its, "", func(m *machine) { m.write(m.List, strings.Repeat("#\n", 1<<19+1), 0o644) }, 1, "/machines is longer than 1 MB"},
		{"a config that cannot be read", "add " + its, "", func(m *machine) { m.write(m.Config, "a: [\n", 0o644) }, 2, "See upkeep-agent check-config"},
		{"a key of another machine", "add " + its, "", func(m *machine) { m.write(m.AgentKey, "agent "+app02+"\n", 0o600) }, 1, "/agent.key cannot be used"},
		{"its own name with another key", "add agent " + app01 + " " + one, "", func(m *machine) { m.do("", "key") }, 1, app01 + " is this machine, and the line does not have"},
		{"its own name with another key, and none here yet", "add --new agent " + app01 + " " + one, "", nil, 1, app01 + " is this machine, and it has no key yet, so the line is of an earlier one. " +
			"Leave the line out here, and give the others what sudo upkeep-agent key prints"},
		{"two servers", "add", its + "\nserver upkeep02.example.com " + two, nil, 1, "upkeep02.example.com would be a second Upkeep server"},
		{"a lock that is a link", "add " + its, "", func(m *machine) { os.Symlink(m.Config, m.Lock) }, 1, "too many levels of symbolic links"},
	} {
		m := newMachine(t, keys.Agent, single)
		if c.does != nil {
			c.does(m)
		}
		list, key := m.read(m.List), m.read(m.AgentKey)
		if code, out, errs := m.do(c.stdin, strings.Fields(c.args)...); code != c.code || out != "" || !strings.Contains(errs, c.wants) {
			t.Errorf("%s: %d, %s\n%swant %s", c.name, code, out, errs, c.wants)
		}
		if m.read(m.List) != list || m.read(m.AgentKey) != key {
			t.Errorf("%s: a file has changed", c.name)
		}
	}
}

// Without a config the machine's name is not known, so there is no key for it. The line stays, and key says the rest.
func TestAddWithoutConfig(t *testing.T) {
	m := newMachine(t, keys.Agent, "")
	m.want(0, "server "+server+" is added.\nThere is no /config.yaml yet. Write it, and then run this command again: it makes this machine's key, and says what comes next.\n", "",
		"", "register", "--server", server, one)
	if m.read(m.AgentKey) != "" || m.read(m.Config) != "" {
		t.Error("add wrote more than the list")
	}
}

// Two commands at once lose no line, as one waits for the other, and says so. Nobody but root can make them wait: whoever can open a file can
// lock it.
func TestLock(t *testing.T) {
	m := newMachine(t, keys.Agent, single)
	for _, args := range [][]string{{"key"}, {"add", "server", server, one}} {
		unlock, err := m.lock(io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(m.Lock); err != nil || fi.Mode() != 0o600 {
			t.Fatalf("%v, %v", fi.Mode(), err)
		}
		type done struct {
			code int
			errs string
		}
		waits := make(chan done)
		go func() {
			var out, errs bytes.Buffer
			code, _ := m.Command(args, nil, &out, &errs)
			waits <- done{code, errs.String()}
		}()
		select {
		case d := <-waits:
			t.Errorf("%q did not wait: %+v", args, d)
			continue
		case <-time.After(200 * time.Millisecond):
		}
		unlock()
		if d := <-waits; d.code != 0 || !strings.HasPrefix(d.errs, "upkeep-agent: waiting for another key, register or add on this machine to end\n") {
			t.Errorf("%q: %+v", args, d)
		}
	}
}

func TestAddTogether(t *testing.T) {
	m := newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	var all sync.WaitGroup
	const n = 20
	for i := range n {
		all.Go(func() {
			var out, errs bytes.Buffer
			k, err := keys.New(keys.Agent, "a"+string(rune('a'+i))+".example.com")
			if err != nil {
				t.Error(err)
				return
			}
			if code, _ := m.Command([]string{"add", k.Line()}, nil, &out, &errs); code != 0 {
				t.Errorf("%d: %s", code, errs.String())
			}
		})
	}
	all.Wait()
	if got := strings.Count(m.read(m.List), "\nagent "); got != n {
		t.Errorf("the list has %d of %d machines", got, n)
	}
}

func TestCheck(t *testing.T) {
	const its, second = "server " + server + " " + one + "\n", "agent " + app02 + " " + two + "\n"
	for _, c := range []struct {
		name   string
		kind   keys.Kind
		config string
		key    bool
		list   string // - for none, and OWN for this machine's line
		does   func(m *machine)
		want   []string
	}{
		{"nothing yet", keys.Agent, single, false, "-", nil, []string{"there is no /agent.key: sudo upkeep-agent key makes it", "no line that counts for the Upkeep server, " + server}},
		{"a key and no list", keys.Agent, single, true, "-", nil, []string{"/machines has no line that counts for the Upkeep server, " + server + ". On that machine, sudo upkeep-server key prints it"}},
		{"a new server", keys.Server, "name: " + server + "\n", true, "-", nil, []string{"/machines has no agent whose line counts, so none can connect. An agent's machine prints the command that adds it here when it registers, and later with sudo upkeep-agent key"}},
		{"all there", keys.Agent, single, true, its + "OWN\n", nil, nil},
		{"its own line is not needed", keys.Agent, single, true, its, nil, nil},
		{"no server", keys.Agent, single, true, "OWN\n", nil, []string{"no line that counts for the Upkeep server, " + server}},
		{"another server", keys.Agent, single, true, its + "server old.example.com " + two + "\n", nil, []string{"has old.example.com as an Upkeep server, and upkeep_server.name in /config.yaml is " + server}},
		{"an old line of its own", keys.Agent, single, true, its + "agent " + app01 + " " + two + "\n", nil, []string{"has another key for this machine, " + app01}},
		{"its own line says none, as everywhere", keys.Agent, single, true, its + "agent " + app01 + " none\n", nil, []string{"no key (none) for this machine, " + app01 + ". Whoever has the same line believes nothing"}},
		{"no key", keys.Agent, single, false, its, nil, []string{"there is no /agent.key: sudo upkeep-agent key makes it, and prints this machine's line for the others"}},
		{"nothing yet on a server", keys.Server, "name: " + server + "\n", false, "-", nil, []string{"there is no /server.key: sudo upkeep-server key makes it", "/machines has no agent whose line counts"}},
		{"a server that lost its key", keys.Server, "name: " + server + "\n", false, second, nil, []string{"!there is no /server.key, and agents may know this Upkeep server by"}},
		{"a server that lost its key, by its own line", keys.Server, "name: " + server + "\n", false, its, nil, []string{"!there is no /server.key, and agents may know", "no agent whose line counts"}},
		{"a server with only another one's line", keys.Server, "name: other.example.com\n", false, its, nil, []string{"there is no /server.key: sudo upkeep-server key makes it", "no agent whose line counts"}},
		{"a server's key that others can read", keys.Server, "name: " + server + "\n", true, second, func(m *machine) { os.Chmod(m.ServerKey, 0o644) }, []string{"!/server.key cannot be used"}},
		{"a server's key of another machine", keys.Server, "name: " + server + "\n", true, second, func(m *machine) { m.write(m.Config, "name: other.example.com\n", 0o644) }, []string{"!the key in it was made for " + server}},
		{"a server's key, not as root", keys.Server, "name: " + server + "\n", true, second, func(m *machine) { os.Chmod(m.ServerKey, 0) }, []string{"only root can read /server.key"}},
		{"a server's list that others can write", keys.Server, "name: " + server + "\n", true, second, func(m *machine) { os.Chmod(m.List, 0o666) }, []string{"!/machines is writable by its group and others"}},
		{"a list that is gone, and a server that goes on", keys.Server, "name: " + server + "\n", true, "-", func(m *machine) { m.runs, m.goesBy = true, []string{app01, app02} },
			[]string{"!/machines has no line that counts, and the Upkeep server goes on with the list that it had, which has a key for " + app01 + " and " + app02 + ". Put the file back before"}},
		{"a list that is gone, and a server that does not run", keys.Server, "name: " + server + "\n", true, "-", func(m *machine) { m.goesBy = []string{app01} },
			[]string{"!/machines has no line that counts, and the last one that the Upkeep server could use had a key for " + app01 + ". Put the file back, or nobody can connect"}},
		{"a new server", keys.Server, "name: " + server + "\n", true, "-", nil, []string{"/machines has no agent whose line counts"}},
		{"a list and a key that are gone", keys.Server, "name: " + server + "\n", false, "-", func(m *machine) { m.goesBy = []string{app01} },
			[]string{"!there is no /server.key, and agents may know this Upkeep server by", "!/machines has no line that counts, and the last one"}},
		{"a list that is gone, and a server that does not say", keys.Server, "name: " + server + "\n", true, "-", func(m *machine) { m.runs, m.goesBy, m.deaf = true, []string{app01}, errors.New("no") },
			[]string{"/machines has no line that counts, and this cannot tell whether the Upkeep server had agents before: no", "/machines has no agent whose line counts"}},
		{"a list and a key that are gone, and nobody can say who knew it", keys.Server, "name: " + server + "\n", false, "-", func(m *machine) { m.deaf = errors.New("no") },
			[]string{"!there is no /server.key, and this cannot tell whether agents know this Upkeep server by a key that it had: no. Put the copy of that key back",
				"/machines has no line that counts, and this cannot tell", "/machines has no agent whose line counts"}},
		{"a list with old keys", keys.Server, "name: " + server + "\n", true, "OWN\n" + second + "agent " + app01 + " " + one + "\nagent " + app03 + " none\n", func(m *machine) {
			m.out = []PutOut{{Agent: app01, Key: hashOf(one), Newer: &Newer{Key: hashOf(three)}}, {Agent: app02, Key: hashOf(two), Newer: &Newer{Key: hashOf(three), Until: time.Date(2026, 12, 24, 13, 5, 0, 0, time.Local).UnixMilli()}},
				{Agent: app02, Key: hashOf(one)}, {Agent: app03}}
		}, []string{"has no key (none) for " + app03, "the Upkeep server refuses " + app01 + ": the list of machines has an old key for it again, " + hashOf(one).Short(),
			"Its key is " + hashOf(three).Short() + ", which the list had until 2026-12-24 13:05: put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one"}},
		{"another file", keys.Agent, single, true, strings.Repeat("foo\n", 5000) + its, nil, append(slices.Repeat([]string{"a line begins with agent or server"}, 10),
			"/machines has 4990 more lines that are not right. Is it the list of machines?")},
		{"a server on the same machine", keys.Agent, strings.ReplaceAll(single, server, app01), true, "server " + app01 + " " + one + "\n", nil, nil},
		{"a group", keys.Agent, grouped, true, its + second + "agent " + app03 + " none\n", nil, []string{"no key (none) for " + app03 + ", from this machine's group. Until then"}},
		{"half a group", keys.Agent, grouped, true, its + second, nil, []string{"no line that counts for " + app03 + ", from this machine's group. On each machine, sudo upkeep-agent key prints its line. Until then"}},
		{"two members with one key", keys.Agent, grouped, true, its + second + "agent " + app03 + " " + two + "\n", nil, []string{app03 + " has the same key as " + app02}},
		{"lines that cannot be read", keys.Agent, single, true, its + "agent app02 none\nfoo\n", nil, []string{"line 2", "line 3"}},
		{"a key that others can read", keys.Agent, single, true, its, func(m *machine) { os.Chmod(m.AgentKey, 0o644) }, []string{"/agent.key cannot be used"}},
		{"not as root", keys.Agent, single, true, its, func(m *machine) { os.Chmod(m.AgentKey, 0) }, []string{"only root can read /agent.key"}},
		{"a list that others can write", keys.Agent, single, true, its, func(m *machine) { os.Chmod(m.List, 0o666) }, []string{"/machines is writable by its group and others"}},
		{"a list that is too long", keys.Agent, single, true, strings.Repeat("#\n", 1<<19+1), nil, []string{"/machines is longer than 1 MB"}},
		{"a config that says no name", keys.Agent, "version: 1\n", false, "foo\n", nil, nil},
		{"a server", keys.Server, "name: " + server + "\n", true, "OWN\nagent " + app01 + " " + two + "\n", nil, nil},
		{"a server with none", keys.Server, "name: " + server + "\n", true, "agent " + app02 + " none\nagent " + app01 + " none\n", nil,
			[]string{"no key (none) for " + app01 + " and " + app02 + ": who has none cannot connect"}},
		{"a server with two keys for its only agent", keys.Server, "name: " + server + "\n", true, "agent " + app01 + " " + two + "\nagent " + app01 + " " + three + "\n", nil,
			[]string{app01 + " has 2 lines, so none of them counts", "/machines has no agent whose line counts"}},
		{"a server with an old line of its own", keys.Server, "name: " + server + "\n", true, its + second, nil, []string{"has another key for this machine, " + server}},
		{"a server with two of its own", keys.Server, "name: " + server + "\n", true, its + second + "OWN\n", nil, nil},
	} {
		m := newMachine(t, c.kind, c.config)
		if c.key {
			m.do("", "key")
		}
		if c.list != "-" {
			m.write(m.List, strings.ReplaceAll(c.list, "OWN", m.line()), 0o644)
		}
		if c.does != nil {
			c.does(m)
		}
		got, problems := m.Check()
		for i, p := range problems { // with which a server does not start, or lets nobody in
			got = slices.Insert(got, i, "!"+p)
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
			continue
		}
		for i, w := range c.want {
			if s := strings.ReplaceAll(got[i], filepath.Dir(m.List), ""); !strings.Contains(s, strings.TrimPrefix(w, "!")) || (s[0] == '!') != (w[0] == '!') {
				t.Errorf("%s: %s, want %s", c.name, s, w)
			}
		}
	}
}

// What they print is what gets typed: from two new machines to two lists with each other's keys.
func TestTogether(t *testing.T) {
	up, app := newMachine(t, keys.Server, "version: 1\nname: "+server+"\n"), newMachine(t, keys.Agent, single)
	copied := func(m *machine, args ...string) []string {
		var out, errs bytes.Buffer
		if code, ok := m.Command(args, nil, &out, &errs); code != 0 || !ok {
			t.Fatalf("%q: %d, %s", args, code, errs.String())
		}
		return strings.Split(strings.TrimSpace(out.String()), "\n")
	}
	line := copied(up, "key")[0]
	next := copied(app, append([]string{"add"}, strings.Fields(line)...)...)
	words := strings.Fields(next[2])
	if len(words) != 6 || strings.Join(words[:3], " ") != "sudo upkeep-server add" {
		t.Fatalf("it prints %q", next)
	}
	copied(up, words[2:]...)
	for _, m := range []*machine{up, app} {
		if w, stops := m.Check(); len(w)+len(stops) != 0 {
			t.Errorf("%s check-config warns: %q", m.Program, w)
		}
	}
	if !strings.HasSuffix(app.read(app.List), up.line()+"\n") || !strings.HasSuffix(up.read(up.List), app.line()+"\n") {
		t.Errorf("the lists are\n%s\n%s", app.read(app.List), up.read(up.List))
	}
}
