package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
	"github.com/kabsdk/upkeep/internal/version"
)

// mine makes the test's own user the owner of the server's files, and dir the highest directory that is checked.
func mine(t *testing.T, dir string) agentconfig.Files {
	oldOwner, oldTop := owner, top
	owner, top = uint32(os.Getuid()), dir
	t.Cleanup(func() { owner, top = oldOwner, oldTop })
	return agentconfig.Files{FS: agentconfig.OS, Owner: owner, Top: top}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	mine(t, dir)
	good := filepath.Join(dir, "good.yaml")
	bad := filepath.Join(dir, "bad.yaml")
	open := filepath.Join(dir, "open.yaml")
	os.WriteFile(good, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	os.WriteFile(bad, []byte("version: 2\nname: upkeep\n"), 0o600)
	os.WriteFile(open, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	os.Chmod(open, 0o666)
	// The installed config is checked as the server reads it. Another is a draft: only the file itself is checked, and
	// a warning, as a deployment tool checks one in a temporary directory of its own, which root need not own.
	oldInstalled := installed
	installed = open
	t.Cleanup(func() { installed = oldInstalled })
	loose := filepath.Join(dir, "loose.yaml")
	os.WriteFile(loose, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	os.Chmod(loose, 0o666)
	tmp := filepath.Join(dir, "tmp")
	os.Mkdir(tmp, 0o700)
	os.Chmod(tmp, 0o777)
	draft := filepath.Join(tmp, ".source.yaml")
	os.WriteFile(draft, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	os.Mkdir(filepath.Join(dir, "a-directory.yaml"), 0o700)
	for _, c := range []struct {
		args           []string
		stdin          string
		code           int
		stdout, stderr string
	}{
		{nil, "", 2, "", "Usage:"},
		{[]string{"version"}, "", 0, "upkeep-server " + version.Version + "\n", ""},
		{[]string{"check-config", good}, "", 0, "good.yaml: ok\n  server  upkeep.example.com, on :8443\n  people  none: no web interface and no API, and upkeepctl only for root on the Upkeep server's machine\n", ""},
		{[]string{"check-config", bad}, "", 1, "", "bad.yaml: 2 problems; the Upkeep server cannot use it\n  version: 2 is not known; this Upkeep server reads version 1\n  name: "},
		{[]string{"check-config", open}, "", 1, "", "open.yaml: 1 problem; the Upkeep server cannot use it\n  " + open + " is writable by its group and others (mode 0666)"},
		{[]string{"check-config", filepath.Join(dir, "none.yaml")}, "", 2, "", "none.yaml does not exist; the Upkeep server cannot start without its config\n"},
		{[]string{"check-config", loose}, "", 0, "loose.yaml: ok\n", "warning: " + loose + " is writable by its group and others (mode 0666); it must be writable by its owner only; the Upkeep server refuses to start with a config that root does not own or that others can write\n"},
		{[]string{"check-config", draft}, "", 0, ".source.yaml: ok\n", ""},
		{[]string{"check-config", filepath.Join(dir, "a-directory.yaml")}, "", 2, "", "a-directory.yaml is not a regular file\n"},
		{[]string{"check-config", "-"}, "version: 1\nname: upkeep.example.com\n", 0, "stdin: ok\n", ""},
		{[]string{"check-config", "-"}, "version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n  cert: /etc/upkeep/tls/server.pem\n", 1, "",
			"stdin: 2 problems; the Upkeep server cannot use it\n  line 3: agents: the agents are in /etc/upkeep/machines now, each with its key: take it out. On an agent's machine, sudo upkeep-agent key prints its line\n" +
				"  line 4: tls: there are no certificates any more: take it out. sudo upkeep-server key makes this Upkeep server's key, and says what comes next\n"},
		{[]string{"check-config", "--file"}, "", 2, "", "Usage:"},
		{[]string{"check-config", good, bad}, "", 2, "", "Usage:"},
		{[]string{"daemon", "now"}, "", 2, "", "Usage:"},
		{[]string{"certificates"}, "", 2, "", `unknown command "certificates"`},
		{[]string{"serve"}, "", 2, "", `unknown command "serve"`},
		{[]string{"register", "--server", "a", "b"}, "", 2, "", "an agent registers. On the agent's machine: sudo upkeep-agent register --server NAME HASH. "},
	} {
		var stdout, stderr bytes.Buffer
		code := run(c.args, strings.NewReader(c.stdin), &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.stdout) || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: %d\n%s\n%s", c.args, code, stdout.String(), stderr.String())
		}
	}
}

// check-config reads the files the config names, as the daemon would, and says how many agents the server's list has.
func TestCheckConfigFiles(t *testing.T) {
	dir, m := newServer(t, "people: {tls: {cert: DIR/page.pem, key: DIR/page.key}}\n")
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"upkeep.example.com"}, NotAfter: time.Now().Add(365 * 24 * time.Hour)}
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "page.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(filepath.Join(dir, "page.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), 0o600)
	var stdout, stderr bytes.Buffer
	check := func(path string) int {
		stdout.Reset()
		stderr.Reset()
		return checkConfig(path, m.Files, nil, &stdout, &stderr)
	}
	if code := check(m.Config); code != 0 || !strings.Contains(stdout.String(), "  server  upkeep.example.com, on 127.0.0.1:18443\n  agents  1, in "+m.List+"\n") || stderr.Len() != 0 {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
	draft := filepath.Join(dir, "draft.yaml") // says nothing of what is installed
	os.WriteFile(draft, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	if code := check(draft); code != 0 || !strings.Contains(stdout.String(), "  server  upkeep.example.com, on :8443\n") || stderr.Len() != 0 {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
	os.Chmod(filepath.Join(dir, "page.key"), 0o644)
	if code := check(m.Config); code != 1 ||
		!strings.Contains(stderr.String(), "server.yaml: 1 problem; the Upkeep server cannot use it\n  people.tls.key: "+dir+"/page.key can be read or written by its group and others") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
}

// The files of people.tls may be the server's user's, and root reads what check-config says in a terminal: so it says which file has nothing
// that the server can use, and repeats nothing of it.
func TestCheckConfigRepeatsNoKeyFile(t *testing.T) {
	dir, m := newServer(t, "people: {tls: {cert: DIR/page.pem, key: DIR/page.key}}\n")
	k, err := keys.New(keys.Server, "upkeep.example.com")
	if err != nil {
		t.Fatal(err)
	}
	shown, err := k.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	good := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: shown.Certificate[0]}))
	block := func(kind string) string { return "-----BEGIN " + kind + "-----\nAAAA\n-----END " + kind + "-----\n" }
	odd := block("\x1b[2J\x1b[1;1Hserver.yaml: ok")
	cert, key := filepath.Join(dir, "page.pem"), filepath.Join(dir, "page.key")
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(other)
	if err != nil {
		t.Fatal(err)
	}
	noCert, noKey := "people.tls.cert: "+cert+" has no certificate ", "people.tls.key: "+key+" has no private key "
	for _, c := range []struct{ name, cert, key, want string }{
		{"another block than a key", good, odd, noKey},
		{"another block than a certificate", odd, block("PRIVATE KEY"), noCert},
		{"a key of a type that is none", good, block("\x1b[2J PRIVATE KEY"), noKey},
		{"a certificate for a key", good, good, noKey},
		{"no PEM at all", good, "s3cret\n", noKey},
		{"a certificate that is none", block("CERTIFICATE"), odd, noCert},
		{"another one's key", good, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "people.tls.cert: " + cert + " is not the certificate of the key in " + key + "\n"},
	} {
		os.WriteFile(cert, []byte(c.cert), 0o600)
		os.WriteFile(key, []byte(c.key), 0o600)
		var stdout, stderr bytes.Buffer
		code := checkConfig(m.Config, m.Files, nil, &stdout, &stderr)
		said := stdout.String() + stderr.String()
		if code != 1 || !strings.Contains(said, "\n  "+c.want) || strings.ContainsAny(said, "\x1b") || strings.Contains(said, "server.yaml: ok") || strings.Contains(said, "s3cret") {
			t.Errorf("%s: %d\n%q\nwant %s", c.name, code, said, c.want)
		}
	}
}

// Getting started shows what check-config says of the server's config, before there is an agent. A token's lines go where the guide has them.
func TestGuideCheckConfig(t *testing.T) {
	dir, m := newServer(t, "")
	written, printed, _ := guidetest.Console(t, "first-server-config")
	const etc = "/etc/upkeep/"
	config := written[etc+"server.yaml"]
	if config.Mode != "0644" {
		t.Errorf("its mode is %s", config.Mode)
	}
	k, err := keys.New(keys.Server, "upkeep01.infra.example.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{m.Config: []byte(config.Text), m.ServerKey: key} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(m.List)
	check := func() string {
		t.Helper()
		var both bytes.Buffer
		if code := checkConfig(m.Config, m.Files, nil, &both, &both); code != 0 {
			t.Fatalf("exit %d\n%s", code, &both)
		}
		return strings.ReplaceAll(both.String(), dir+"/", etc)
	}
	shown, _, _ := strings.Cut(printed["sudo upkeep-server check-config && sudo systemctl enable --now upkeep-server"], "Created symlink")
	want := regexp.MustCompile(`(?m)^  metrics off; .*\n`).ReplaceAllString(shown, "")
	if says := check(); says != want || want == shown {
		t.Errorf("it says\n%s\nand the guide has\n%s", says, shown)
	}

	_, token, _ := guidetest.Console(t, "token")
	_, lines, _ := strings.Cut(token["upkeepctl token first-steps --role operator --expires 2027-06-30 --out ~/.config/upkeep/token"], "\n\n")
	lines = "people:\n  tokens:\n" + strings.Replace(lines, "0f3b9c… (64 characters)", strings.Repeat("0f3b9c12", 8), 1)
	if err := os.WriteFile(m.Config, []byte(config.Text+lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if says, want := check(), "  people  on :9443, 1 token\n"; !strings.Contains(says, want) || !strings.Contains(guidetest.Section(t, "token"), "Port 9443 listens on every address") {
		t.Errorf("with a token it says\n%s", says)
	}
}

// newServer is a server's machine in a directory of its own, with its key, one agent in its list, and more in its config, where DIR is that
// directory. It is this machine until the test ends.
func newServer(t *testing.T, more string) (string, setup.Machine) {
	t.Helper()
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Dir(dir), 0o755) // the way to it is looked at too
	m := setup.Machine{Program: "upkeep-server", Kind: keys.Server, Config: filepath.Join(dir, "server.yaml"), Other: filepath.Join(dir, "agent.yaml"), Files: mine(t, dir),
		ServerUser: uint32(os.Geteuid()), AgentKey: filepath.Join(dir, "agent.key"), ServerKey: filepath.Join(dir, "server.key"), List: filepath.Join(dir, "machines"),
		Lock: filepath.Join(dir, "lock"), InUse: func() error { return nil }, Runs: func() (bool, error) { return false, nil }}
	account0, machine0, installed0 := serverAccount, thisMachine, installed
	t.Cleanup(func() { serverAccount, thisMachine, installed = account0, machine0, installed0 })
	serverAccount = func() (account, bool) { return account{uid: m.ServerUser}, true }
	thisMachine, installed = func() (setup.Machine, error) { return m, nil }, m.Config
	k, err := keys.New(keys.Server, "upkeep.example.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{m.ServerKey: string(key), m.List: "agent a.example.com " + k.Hash().String() + "\n",
		m.Config: "version: 1\nname: upkeep.example.com\nlisten: 127.0.0.1:18443\n" + strings.ReplaceAll(more, "DIR", dir)} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, m
}

// With people.sign_in, check-config says how people sign in, and that the server's user cannot read the client's secret
// when it cannot.
func TestCheckConfigSignIn(t *testing.T) {
	dir, m := newServer(t, "people:\n  tokens: [{name: old, role: viewer, expires: 2001-01-01, sha256: "+strings.Repeat("a", 64)+"}]\n"+
		"  sign_in:\n    issuer: https://auth.example.com\n    client_id: upkeep\n    client_secret_file: DIR/private/sign-in.secret\n"+
		"    url: https://upkeep.example.com\n    roles: {viewer: [staff]}\n")
	private := filepath.Join(dir, "private")
	os.Mkdir(private, 0o700)
	os.WriteFile(filepath.Join(private, "sign-in.secret"), []byte("s3cret\n"), 0o600)
	cfg, files := m.Config, m.Files
	var stdout, stderr bytes.Buffer
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "  people  on :9443, 1 token\n"+
		"  sign-in with https://auth.example.com, at https://upkeep.example.com; whoever signs in can only look, as there is no people.sign_in.second_factor\n") ||
		!strings.Contains(stderr.String(), "people.tokens: old expired on 2001-01-01") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
	os.Chmod(private, 0o055) // as if root owned it, and others could search it but not the server's user
	t.Cleanup(func() { os.Chmod(private, 0o700) })
	stdout.Reset()
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), private+"/sign-in.secret: user upkeep-server cannot search "+private+", which has mode 0055") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
}

// A port that the service has no right to is a problem, of a draft too: with it in place, the server would not start again. Where none ran
// yet, it is a warning.
func TestPortsWithoutARight(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	cfg := filepath.Join(dir, "server.yaml")
	defer func(was string, a func() (account, bool), f func() int, m func() (bool, error)) {
		installed, serverAccount, firstFree, mayBind = was, a, f, m
	}(installed, serverAccount, firstFree, mayBind)
	serverAccount = func() (account, bool) { return account{uid: uint32(os.Getuid())}, true }
	firstFree = func() int { return 1024 }
	there := filepath.Join(dir, "there")
	os.WriteFile(there, nil, 0o600)
	const how = "Use a port from 1024 up, or give upkeep-server.service the right to it, and run sudo systemctl daemon-reload: https://kabsdk.github.io/upkeep/#port-443\n"
	agents, people := "listen: upkeep-server.service has no right to open :1023. "+how, "people.listen: upkeep-server.service has no right to open 192.0.2.10:443. "+how
	const low = "listen: \":1023\"\npeople: {listen: \"192.0.2.10:443\"}\n"
	for _, c := range []struct {
		name, ports string
		may         bool
		err         error
		code, asked int
		want        string
	}{
		{"neither named", "people: {}\n", false, nil, 0, 0, ""},
		{"no port for people", "", false, nil, 0, 0, ""},
		{"the first that anybody may open", "people: {listen: \":1024\"}\n", false, nil, 0, 0, ""},
		{"both without the right", low, false, nil, 1, 1, ": 2 problems; the Upkeep server cannot use it\n  " + agents + "  " + people},
		{"both with the right", low, true, nil, 0, 1, ""},
		{"nobody knows", low, false, errors.New("cannot ask systemd"), 0, 1, "warning: listen: cannot tell whether upkeep-server.service has the right to open :1023: cannot ask systemd\n" +
			"warning: people.listen: cannot tell whether upkeep-server.service has the right to open 192.0.2.10:443: cannot ask systemd\n"},
	} {
		os.WriteFile(cfg, []byte("version: 1\nname: upkeep.example.com\n"+c.ports), 0o600)
		for _, installed = range []string{cfg, there, filepath.Join(dir, "none")} {
			if installed != cfg && installed != there && c.code == 1 {
				c.code, c.want = 0, "warning: "+agents+"warning: "+people
			}
			asked := 0
			mayBind = func() (bool, error) { asked++; return c.may, c.err }
			var stdout, stderr bytes.Buffer
			code := checkConfig(cfg, files, nil, &stdout, &stderr)
			if code != c.code || asked != c.asked || !strings.Contains(stderr.String(), c.want) || c.want == "" && strings.Contains(stderr.String(), "right to open") {
				t.Errorf("%s, with %s installed: %d, systemd was asked %d times\n%s%s", c.name, installed, code, asked, stdout.String(), stderr.String())
			}
		}
	}
	if !strings.Contains(guidetest.All(t), ` id="port-443"`) {
		t.Error("the guide has no #port-443, which the message leads to")
	}
}

// The package gives a server the right by this answer, so nothing that the server's user can write has a say in it.
func TestPortsForThePackage(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	cfg, cert, key := filepath.Join(dir, "server.yaml"), filepath.Join(dir, "people.pem"), filepath.Join(dir, "people.key")
	defer func(f func() int, m func() (bool, error), i string) { firstFree, mayBind, installed = f, m, i }(firstFree, mayBind, installed)
	firstFree = func() int { return 1024 }
	os.WriteFile(cert, []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), 0o600)
	os.WriteFile(key, []byte("-----BEGIN has no right to open-----\n-----END has no right to open-----\n"), 0o600)
	const low = "people: {listen: \":443\"}\n"
	for _, c := range []struct {
		name, more string
		may        bool
		err        error
		want       int
	}{
		{"no such port, and what the server's user wrote", "people:\n  tls: {cert: " + cert + ", key: " + key + "}\n", false, nil, 0},
		{"one without the right", low, false, nil, 1},
		{"one with the right", low, true, nil, 3},
		{"nobody knows", low, false, errors.New("cannot ask systemd"), 2},
		{"a config that cannot be used", low + "colour: red\n", false, nil, 2},
	} {
		os.WriteFile(cfg, []byte("version: 1\nname: upkeep.example.com\n"+c.more), 0o600)
		mayBind = func() (bool, error) { return c.may, c.err }
		if said := (&bytes.Buffer{}); strings.Contains(c.more, key) {
			if installed = cfg; checkConfig(cfg, files, nil, said, said) != 1 || strings.Contains(said.String(), "has no right to open") {
				t.Errorf("check-config: %s", said)
			}
		}
		if got := ports(cfg, files); got != c.want {
			t.Errorf("%s: %d, not %d", c.name, got, c.want)
		}
	}
	if got := ports(filepath.Join(dir, "none"), files); got != 2 {
		t.Errorf("without a config: %d", got)
	}
}

// The log has the ports in its text, and a warning when the page is not where people are sent.
func TestSayUp(t *testing.T) {
	const both = "level=INFO msg=\"the Upkeep server is up, for agents on :8443 and for people on :9443\" name=a\n"
	for _, c := range []struct {
		people *server.People
		want   string
	}{
		{nil, "level=INFO msg=\"the Upkeep server is up, for agents on :8443\" name=a\n"},
		{&server.People{Listen: ":9443"}, both},
		{&server.People{Listen: ":9443", SignIn: &server.SignIn{URL: "https://upkeep.example.com:9443"}}, both},
		{&server.People{Listen: ":9443", SignIn: &server.SignIn{URL: "https://upkeep.example.com"}}, "level=WARN msg=\"people.sign_in.url's port is 443, " +
			"and the Upkeep server has the web interface on 9443: browsers find nothing there, unless a proxy in front leads to it\"\n" + both},
	} {
		var out bytes.Buffer
		log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}}))
		if sayUp(log, &server.Config{Name: "a", Listen: ":8443", People: c.people}); out.String() != c.want {
			t.Errorf("%s\nand not\n%s", out.String(), c.want)
		}
	}
}

// The kernel's error is always said. What a port below 1024 takes is only said of one: SELinux, for example, can refuse any.
func TestCantOpen(t *testing.T) {
	defer func(f func() int) { firstFree = f }(firstFree)
	firstFree = func() int { return 1024 }
	for _, c := range []struct {
		at   string
		err  error
		hint bool
	}{
		{":443", syscall.EACCES, true}, {"192.0.2.10:1023", syscall.EACCES, true}, {":9443", syscall.EACCES, false}, {"[2001:db8::1]:1024", syscall.EACCES, false},
		{":443", syscall.EADDRINUSE, false},
	} {
		err := &net.OpError{Op: "listen", Err: os.NewSyscallError("bind", c.err)}
		got := cantOpen("people.listen", c.at, err)
		if !errors.Is(got, c.err) || !strings.HasPrefix(got.Error(), "people.listen: "+err.Error()) || strings.Contains(got.Error(), "takes CAP_NET_BIND_SERVICE. Use a port from 1024 up") != c.hint {
			t.Errorf("%s, %v: %v", c.at, c.err, got)
		}
	}
}

// The daemon does not start without a config, or without its key: with agents in the list, that is a lost one. Without a list it does.
func TestDaemonRefuses(t *testing.T) {
	_, m := newServer(t, "")
	log := slog.New(slog.DiscardHandler)
	os.Remove(m.ServerKey)
	if err := daemon(context.Background(), m, log); err == nil || !strings.HasPrefix(err.Error(), "there is no "+m.ServerKey+", and agents may know this Upkeep server by the key that it had. Put the copy of that key back: ") {
		t.Fatal(err)
	}
	os.Remove(m.List)
	if err := daemon(context.Background(), m, log); err == nil || err.Error() != "there is no "+m.ServerKey+": sudo upkeep-server key makes it, and prints this machine's line for the others" {
		t.Fatal(err)
	}
	os.Remove(m.Config)
	if err := daemon(context.Background(), m, log); err == nil || err.Error() != m.Config+" does not exist" {
		t.Fatal(err)
	}
}

// The server has root's socket also without people in its config, takes it away when it stops, and runs without one that cannot be made.
// On it, add has the server read its list at once.
func TestDaemonRootsSocket(t *testing.T) {
	dir, m := newServer(t, "")
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := free.Addr().String()
	free.Close()
	os.WriteFile(m.Config, fmt.Appendf(nil, "version: 1\nname: upkeep.example.com\nlisten: %s\n", at), 0o600)
	oldData, oldSocket := dataDir, socket
	t.Cleanup(func() { dataDir, socket = oldData, oldSocket })
	dataDir = filepath.Join(dir, "data")
	os.Mkdir(dataDir, 0o700)
	for path, there := range map[string]bool{filepath.Join(dir, "server.sock"): true, filepath.Join(dir, "none", "server.sock"): false} {
		socket = path
		var says safe
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- daemon(ctx, m, slog.New(slog.NewTextHandler(&says, nil))) }()
		up := func(network, addr string) bool {
			for range 200 {
				if c, err := net.Dial(network, addr); err == nil {
					c.Close()
					return true
				}
				time.Sleep(10 * time.Millisecond)
			}
			return false
		}
		if !up("tcp", at) {
			t.Errorf("no server: %s", says.String())
		}
		if there && !up("unix", path) {
			t.Errorf("no socket: %s", says.String())
		}
		if there {
			// Only root is heard there, and the test's user usually is not: then the server ends the connection.
			err := askServer(m.ServerUser, "POST", server.ListPath, &struct{}{})
			if os.Getuid() == 0 && err != nil || os.Getuid() != 0 && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.EPIPE) &&
				!strings.Contains(err.Error(), "server closed idle connection") {
				t.Errorf("the server was told to read its list: %v", err)
			}
		} else if err := askServer(m.ServerUser, "POST", server.ListPath, &struct{}{}); err != errSilent {
			t.Errorf("without a socket: %v", err)
		}
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if _, err := os.Lstat(path); err == nil {
			t.Error("the socket is still there after the server has stopped")
		}
		if without := strings.Contains(says.String(), "sudo upkeepctl cannot ask the Upkeep server on this machine without an address"); without == there {
			t.Errorf("%s: %s", path, says.String())
		}
	}
}

// The socket has to be gone while the lock is still this server's: it could be the next server's afterwards.
func TestRootsSocketGoesFirst(t *testing.T) {
	old := socket
	t.Cleanup(func() { socket = old })
	socket = filepath.Join(t.TempDir(), "server.sock")
	for range 50 {
		ctx, stop := context.WithCancel(context.Background())
		end := forRoot(ctx, stop, &server.Server{}, slog.New(slog.DiscardHandler))
		if _, err := os.Lstat(socket); err != nil {
			t.Fatal(err)
		}
		end()
		if _, err := os.Lstat(socket); err == nil {
			t.Fatal("the socket is still there")
		}
	}
}

// safe is a buffer that a log is written to while the test reads it.
type safe struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safe) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safe) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The database's directory is there, a directory, and only the server's own user can use it.
func TestCheckDataDir(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "upkeep-server")
	if err := checkDataDir(data); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing: %v", err)
	}
	if err := os.Mkdir(data, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := checkDataDir(data); err == nil || !strings.Contains(err.Error(), "has mode 0750") {
		t.Errorf("0750: %v", err)
	}
	if err := os.Chmod(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkDataDir(data); err != nil {
		t.Errorf("0700: %v", err)
	}
}

// check-config finds what root can read and the server's own user cannot, by the modes on the way.
func TestCannotRead(t *testing.T) {
	dir := t.TempDir()
	etc := filepath.Join(dir, "etc")
	os.Mkdir(etc, 0o755)
	list := filepath.Join(etc, "machines")
	os.WriteFile(list, []byte("x"), 0o644)
	me := account{uid: uint32(os.Getuid())}
	if got := me.cannotRead(list, filepath.Join(dir, "missing")); len(got) != 0 {
		t.Errorf("got %v", got)
	}
	os.Chmod(etc, 0o055) // as if the server's user owned it, and only others could search it
	t.Cleanup(func() { os.Chmod(etc, 0o755) })
	if got := me.cannotRead(list); len(got) != 1 || !strings.Contains(got[0], "user upkeep-server cannot search "+etc+", which has mode 0055") {
		t.Errorf("got %v", got)
	}
	os.Chmod(etc, 0o755)
	os.Chmod(list, 0o044)
	if got := me.cannotRead(list); len(got) != 1 || !strings.Contains(got[0], "cannot read "+list+", which has mode 0044") {
		t.Errorf("got %v", got)
	}
}

// A backup is written as a whole or not at all, and only its owner can read it. The commands do as root what they do here as
// the user who owns the data directory: test/packages/run.sh has them as root.
func TestBackupCommand(t *testing.T) {
	old := dataDir
	dataDir = filepath.Join(t.TempDir(), "data")
	t.Cleanup(func() { dataDir = old })
	os.Mkdir(dataDir, 0o700)
	st, err := server.OpenStore(filepath.Join(dataDir, server.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	do := func(want int, stdin string, args ...string) (string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(args, strings.NewReader(stdin), &stdout, &stderr); code != want {
			t.Errorf("%v: exit code %d, want %d: %s%s", args, code, want, &stdout, &stderr)
		}
		return stdout.String(), stderr.String()
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "upkeep.db")
	os.WriteFile(file, []byte("yesterday's"), 0o644)
	if out, _ := do(0, "", "backup", file); !strings.Contains(out, "0 runs of 0 agents, and revision 0 of the schedules. /etc/upkeep/server.key and /etc/upkeep/machines are not in it, and without them no agent can connect: keep copies of them too.\nThe copy is "+file+".\n") {
		t.Errorf("backup says %q", out)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the copy: %v, %v", fi, err)
	}
	good, _ := os.ReadFile(file)
	if out, says := do(0, "", "backup", "-"); len(out) != len(good) || !strings.HasPrefix(out, "SQLite format 3\x00") || !strings.Contains(says, "are not in it") {
		t.Errorf("backup to stdout: %d bytes, want %d, and it says %q", len(out), len(good), says)
	}
	if _, says := do(1, "", "restore", file); !strings.Contains(says, "nothing was restored: the Upkeep server runs") {
		t.Errorf("while it runs: %q", says)
	}
	st.Close()
	out, _ := do(0, "", "restore", file)
	said := regexp.MustCompile(`What was there before is (` + regexp.QuoteMeta(filepath.Join(dataDir, "upkeep.db.old-")) + `\d{8}-\d{6}), 1 MB\. To put that back: sudo upkeep-server restore (\S+)\n` +
		`Nothing else deletes it\. Once you do not need it any more: sudo rm (\S+)\n`).FindStringSubmatch(out)
	if said == nil || said[2] != said[1] || said[3] != said[1] || strings.Contains(out, "Earlier restores") || !strings.Contains(out, "systemctl enable --now upkeep-server") {
		t.Fatalf("restore says %q", out)
	}
	if out, _ := do(0, "", "restore", said[1]); !strings.Contains(out, "\nEarlier restores kept these, 1 MB in all: "+said[1]+"\n") {
		t.Errorf("the next restore says %q", out)
	}
	if out, _ := do(0, string(good), "restore", "-"); !strings.HasSuffix(out, "\nThen start the Upkeep server: sudo systemctl enable --now upkeep-server\n") ||
		!strings.Contains(out, "\nThe copy has no schedules.\nAgents that are quarantined now: none. Paused: none.\n") {
		t.Errorf("restore says %q", out)
	}
	mine, err := server.Lock(dataDir) // as the server does while it runs
	if err != nil {
		t.Fatal(err)
	}
	if _, says := do(1, string(good), "restore", "-"); !strings.Contains(says, "nothing was restored: the Upkeep server runs") {
		t.Errorf("while the server starts: %q", says)
	}
	mine.Close()
	os.Remove(filepath.Join(dataDir, server.DBFile))
	if _, says := do(1, "", "backup", file); !strings.Contains(says, "there is no backup: ") {
		t.Errorf("without a database: %q", says)
	}
	if b, _ := os.ReadFile(file); !bytes.Equal(b, good) {
		t.Error("a backup that failed changed the last one")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("left behind: %v", left)
	}
	// What a killed backup left goes, and nothing else.
	for name, gone := range map[string]bool{".upkeep.db.123456": true, ".upkeep.db.2026-12-01.keep": false, ".upkeep.db.1x": false, "upkeep.db.12": false, ".other.123": false} {
		f := filepath.Join(dir, name)
		os.WriteFile(f, nil, 0o600)
		os.Chtimes(f, time.Unix(1, 0), time.Unix(1, 0))
		replace(file, func(*os.File) (string, error) { return "", errors.New("no") })
		if _, err := os.Stat(f); errors.Is(err, fs.ErrNotExist) != gone {
			t.Errorf("%s: %v, want it gone: %v", name, err, gone)
		}
	}
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	for _, f := range []string{"/dev/null", dir, link} {
		if _, says := do(1, "", "backup", f); !strings.Contains(says, f+" is there and is not a file") {
			t.Errorf("a copy in the place of %s: %q", f, says)
		}
	}
	for _, args := range [][]string{{"backup"}, {"restore"}, {"backup", "a", "b"}, {"restore", "--force"}, {"backup", ""}} {
		do(2, "", args...)
	}
	dataDir = filepath.Join(dir, "none")
	do(1, "", "backup", file)
}

// What the server's user says to root's terminal is text, each line as it comes.
func TestLines(t *testing.T) {
	var b bytes.Buffer
	l := &lines{w: &b}
	for _, p := range []string{"Restored: 3 ru", "ns\nits format is \x1b[1mbold\u009b2J\u202e, caf\u00e9\r\n", "the ", "end\a"} {
		if n, err := l.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
	}
	if b.String() != "Restored: 3 runs\nits format is ?[1mbold?2J?, caf\u00e9?\n" {
		t.Errorf("%q", b.String())
	}
	l.end()
	l.end()
	if !strings.HasSuffix(b.String(), "caf\u00e9?\nthe end?\n") {
		t.Errorf("%q", b.String())
	}
	b.Reset()
	l.Write(bytes.Repeat([]byte("x"), 70<<10)) // nobody waits for the end of such a line
	if b.Len() < 64<<10 {
		t.Errorf("%d bytes", b.Len())
	}
}

// Each upkeep-server in the guide is one that the program has, with flags that it takes.
func TestGuideCommands(t *testing.T) {
	bad, n := guidetest.Unknown(t, "upkeep-server", usage)
	for _, c := range bad {
		t.Errorf("the guide has %s", c)
	}
	if n < 20 {
		t.Errorf("only %d commands were found", n)
	}
}
