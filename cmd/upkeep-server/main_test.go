package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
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
	os.WriteFile(good, []byte("version: 1\nname: upkeep.example.com\nagents: [a.example.com, b.example.com]\n"), 0o600)
	os.WriteFile(bad, []byte("version: 2\nname: upkeep\n"), 0o600)
	os.WriteFile(open, []byte("version: 1\nname: upkeep.example.com\n"), 0o600)
	os.Chmod(open, 0o666)
	// The installed config is checked as the server reads it. Another is a draft: only the file itself is checked, and
	// a warning, as a deployment tool checks one in a temporary directory of its own, which root needn't own.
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
	missing := "warning: tls.cert: /etc/upkeep/tls/server.pem: /etc/upkeep doesn't exist; the server doesn't start until it is there\n"
	if _, err := os.Stat("/etc/upkeep/tls/server.pem"); err == nil {
		missing = ""
	}
	for _, c := range []struct {
		args           []string
		stdin          string
		code           int
		stdout, stderr string
	}{
		{nil, "", 2, "", "Usage:"},
		{[]string{"version"}, "", 0, "upkeep-server " + version.Version + "\n", ""},
		{[]string{"check-config", good}, "", 0, "good.yaml: ok\n  server  upkeep.example.com, on :8443\n  agents  2\n", missing},
		{[]string{"check-config", bad}, "", 1, "", "bad.yaml: 2 problems; the server can't use it\n  version: 2 isn't known; this server reads version 1\n  name: "},
		{[]string{"check-config", open}, "", 1, "", "open.yaml: 1 problem; the server can't use it\n  " + open + " is writable by its group and others (mode 0666)"},
		{[]string{"check-config", filepath.Join(dir, "none.yaml")}, "", 2, "", "none.yaml doesn't exist; the server can't start without its config\n"},
		{[]string{"check-config", loose}, "", 0, "loose.yaml: ok\n", "warning: " + loose + " is writable by its group and others (mode 0666); it must be writable by its owner only; the server refuses to start with a config that root doesn't own or that others can write\n"},
		{[]string{"check-config", draft}, "", 0, ".source.yaml: ok\n", ""},
		{[]string{"check-config", filepath.Join(dir, "a-directory.yaml")}, "", 2, "", "a-directory.yaml isn't a regular file\n"},
		{[]string{"check-config", "-"}, "version: 1\nname: upkeep.example.com\n", 0, "stdin: ok\n", "warning: agents: none; the server takes no agent\n"},
		{[]string{"check-config", "--file"}, "", 2, "", "Usage:"},
		{[]string{"check-config", good, bad}, "", 2, "", "Usage:"},
		{[]string{"daemon", "now"}, "", 2, "", "Usage:"},
		{[]string{"certificates", "--request"}, "", 2, "", "Usage:"},
		{[]string{"certificates", "--requests", "--dryrun"}, "", 2, "", "Usage:"},
		{[]string{"certificates", "--requests", "--dry-run", "now"}, "", 2, "", "Usage:"},
		{[]string{"certificates", "--dry-run"}, "", 2, "", "Usage:"},
		{[]string{"serve"}, "", 2, "", `unknown command "serve"`},
	} {
		var stdout, stderr bytes.Buffer
		code := run(c.args, strings.NewReader(c.stdin), &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.stdout) || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: %d\n%s\n%s", c.args, code, stdout.String(), stderr.String())
		}
	}
}

// check-config reads the files the config names, as the daemon would, and says until when the certificate is good.
func TestCheckConfigFiles(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	ca := identitytest.New("Upkeep CA")
	key := identitytest.Key()
	cert := ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForServer)
	for name, data := range map[string][]byte{
		"server.pem": identitytest.PEM(cert), "server.key": identitytest.KeyPEM(key), "ca.pem": identitytest.PEM(ca.Cert),
		"crl.pem": ca.Revoke(),
	} {
		os.WriteFile(filepath.Join(dir, name), data, 0o600)
	}
	cfg := filepath.Join(dir, "server.yaml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n"+
		"  cert: %[1]s/server.pem\n  key: %[1]s/server.key\n  ca: %[1]s/ca.pem\n  crl: %[1]s/crl.pem\n", dir)), 0o600)
	files.Now = func() time.Time { return identitytest.Now }
	var stdout, stderr bytes.Buffer
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "  cert    good until "+cert.NotAfter.Local().Format(time.DateTime)+"\n") || stderr.Len() != 0 {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
	os.Chmod(filepath.Join(dir, "server.key"), 0o644)
	stdout.Reset()
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "server.yaml: 1 problem; the server can't use it\n  tls.key: "+dir+"/server.key can be read or written by its group and others") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
}

// With people.sign_in, check-config says how people sign in, and that the server's user can't read the client's secret
// when it can't.
func TestCheckConfigSignIn(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	ca := identitytest.New("Upkeep CA")
	key := identitytest.Key()
	cert := ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForServer)
	private := filepath.Join(dir, "private")
	os.Mkdir(private, 0o700)
	for name, data := range map[string][]byte{
		"server.pem": identitytest.PEM(cert), "server.key": identitytest.KeyPEM(key), "ca.pem": identitytest.PEM(ca.Cert),
		"crl.pem": ca.Revoke(), "private/sign-in.secret": []byte("s3cret\n"),
	} {
		os.WriteFile(filepath.Join(dir, name), data, 0o600)
	}
	cfg := filepath.Join(dir, "server.yaml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n"+
		"  cert: %[1]s/server.pem\n  key: %[1]s/server.key\n  ca: %[1]s/ca.pem\n  crl: %[1]s/crl.pem\n"+
		"people:\n  sign_in:\n    issuer: https://auth.example.com\n    client_id: upkeep\n    client_secret_file: %[1]s/private/sign-in.secret\n"+
		"    url: https://upkeep.example.com\n    roles: {viewer: [staff]}\n", dir)), 0o600)
	files.Now = func() time.Time { return identitytest.Now }
	defer func(was string, a func() (account, bool)) { installed, serverAccount = was, a }(installed, serverAccount)
	installed = cfg
	serverAccount = func() (account, bool) { return account{uid: uint32(os.Getuid())}, true }
	var stdout, stderr bytes.Buffer
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "  people  on :443, 0 tokens\n"+
		"  page    sign-in with https://auth.example.com, at https://upkeep.example.com; it can only look, as there is no people.sign_in.second_factor\n") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
	os.Chmod(private, 0o055) // as if root owned it, and others could search it but not the server's user
	t.Cleanup(func() { os.Chmod(private, 0o700) })
	stdout.Reset()
	if code := checkConfig(cfg, files, nil, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), private+"/sign-in.secret: user upkeep-server can't search "+private+", which has mode 0055") {
		t.Fatalf("%d\n%s%s", code, stdout.String(), stderr.String())
	}
}

// The daemon doesn't start without a config, or without the files that it names.
func TestDaemonRefuses(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	cfg := filepath.Join(dir, "server.yaml")
	log := slog.New(slog.DiscardHandler)
	if err := daemon(context.Background(), cfg, files, log); err == nil || err.Error() != cfg+" doesn't exist" {
		t.Fatal(err)
	}
	os.WriteFile(cfg, []byte("version: 1\nname: upkeep.example.com\ntls:\n  ca: "+filepath.Join(dir, "ca.pem")+"\n"), 0o600)
	if err := daemon(context.Background(), cfg, files, log); err == nil || !strings.Contains(err.Error(), "tls.ca: "+dir+"/ca.pem doesn't exist") {
		t.Fatal(err)
	}
}

// The database's directory is there, a directory, and only the server's own user can use it.
func TestCheckDataDir(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "upkeep-server")
	if err := checkDataDir(data); err == nil || !strings.Contains(err.Error(), "doesn't exist") {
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

// check-config finds what root can read and the server's own user can't, by the modes on the way.
func TestCannotRead(t *testing.T) {
	dir := t.TempDir()
	tls := filepath.Join(dir, "tls")
	os.Mkdir(tls, 0o755)
	ca := filepath.Join(tls, "ca.pem")
	os.WriteFile(ca, []byte("x"), 0o644)
	me := account{uid: uint32(os.Getuid())}
	if got := me.cannotRead(ca, filepath.Join(dir, "missing")); len(got) != 0 {
		t.Errorf("got %v", got)
	}
	os.Chmod(tls, 0o055) // as if the server's user owned it, and only others could search it
	t.Cleanup(func() { os.Chmod(tls, 0o755) })
	if got := me.cannotRead(ca); len(got) != 1 || !strings.Contains(got[0], "user upkeep-server can't search "+tls+", which has mode 0055") {
		t.Errorf("got %v", got)
	}
	os.Chmod(tls, 0o755)
	os.Chmod(ca, 0o044)
	if got := me.cannotRead(ca); len(got) != 1 || !strings.Contains(got[0], "can't read "+ca+", which has mode 0044") {
		t.Errorf("got %v", got)
	}
}
