package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// machine makes a directory with the scripts a config names, and the agent's certificates, owned by the test's user.
func machine(t *testing.T) (string, agentconfig.Files) {
	t.Helper()
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{
		"jobs/dnf-check": 0o755, "jobs/dnf-patch": 0o755, "checks/tcp": 0o755,
		"tls/ca.pem": 0o644, "tls/agent.pem": 0o644, "tls/agent.key": 0o600, "tls/lease.pem": 0o644, "tls/lease.key": 0o600, "tls/crl.pem": 0o644,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data := []byte("x\n")
		if tls := tlsFiles[name]; tls != nil {
			data = tls
		}
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir, agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir, Now: func() time.Time { return identitytest.Now }}
}

// tlsFiles are what the CA and the machine of these tests have.
var (
	testCA     = identitytest.New("Upkeep CA")
	agentKey   = identitytest.Key()
	leaseKey   = identitytest.Key()
	testMember = "web01.infra.example.com"
	tlsFiles   = map[string][]byte{
		"tls/ca.pem":    identitytest.PEM(testCA.Cert),
		"tls/crl.pem":   testCA.Revoke(),
		"tls/agent.key": identitytest.KeyPEM(agentKey),
		"tls/lease.key": identitytest.KeyPEM(leaseKey),
		"tls/agent.pem": identitytest.PEM(testCA.Issue(testMember, &agentKey.PublicKey, identitytest.ForClient)),
		"tls/lease.pem": identitytest.PEM(testCA.Issue(testMember, &leaseKey.PublicKey, identitytest.ForLeases)),
	}
)

func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	body = strings.ReplaceAll(body, "@", dir)
	p := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const config = `version: 1
agent_name: web01.infra.example.com
upkeep_server: {name: patch01.infra.example.com}
tls: {ca: @/tls/ca.pem, cert: @/tls/agent.pem, key: @/tls/agent.key, lease_cert: @/tls/lease.pem, lease_key: @/tls/lease.key, crl: @/tls/crl.pem}
jobs:
  find-updates:
    steps:
      - name: list
        run: [@/jobs/dnf-check]
  patch:
    remote_limit: {window: "22:00-06:00", min_interval: 16h}
    steps:
      - name: pre-check
        run: [@/checks/tcp, "127.0.0.1:443"]
      - name: patch
        lease: true
        run: [@/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: post-check
        lease: true
        run: [@/checks/tcp, "127.0.0.1:443"]
        timeout: 2m
        retry: {every: 30s, for: 15m}
      - name: report
        lease: false
        run: [@/jobs/dnf-check]
  local-only:
    remote: false
    steps:
      - name: list
        run: [@/jobs/dnf-check]
group:
  name: web
  members: [web01.infra.example.com, web02.infra.example.com]
  peer_check: [[@/checks/tcp, "{peer}:443"]]
`

func TestCheckConfigOK(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, noLeases, &out, &errs); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
	for _, want := range []string{
		path + ": ok\n",
		"  agent   web01.infra.example.com\n",
		"  server  patch01.infra.example.com at patch01.infra.example.com:8443\n",
		"  group   web: web01.infra.example.com, web02.infra.example.com; hash ",
		"  jobs    find-updates  list; never with the lease; the Upkeep server may start it at any time, at most 10 times an hour\n",
		"          local-only    list; never with the lease; only root can start it\n",
		"          patch         pre-check; with the lease: patch, reboot (if requested), post-check (until well for 1m); then: report; point of no return: patch; " +
			"the Upkeep server may start it 22:00-06:00 at most every 16h\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if errs.Len() != 0 {
		t.Errorf("stderr: %s", errs.String())
	}
}

func TestCheckConfigProblems(t *testing.T) {
	dir, files := machine(t)
	if err := os.Chmod(filepath.Join(dir, "jobs/dnf-patch"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "tls/crl.pem")); err != nil {
		t.Fatal(err)
	}
	path := writeConfig(t, dir, strings.Replace(config, "reboot: if_requested", "reboot: sometimes", 1))
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, noLeases, &out, &errs); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{
		path + ": 2 problems; the agent can't use it\n",
		"  jobs.patch.steps[reboot].reboot: \"sometimes\" isn't known; use if_requested or always\n",
		"  jobs.patch.steps[patch].run: " + dir + "/jobs/dnf-patch is writable by its group (mode 0775)",
		"warning: tls.crl: " + dir + "/tls/crl.pem doesn't exist; until it does, the agent takes no lease messages, and its group gets no lease\n",
	} {
		if !strings.Contains(errs.String(), want) {
			t.Errorf("no %q in\n%s", want, errs.String())
		}
	}
	if out.Len() != 0 {
		t.Errorf("stdout: %s", out.String())
	}
}

func TestCheckConfigMissing(t *testing.T) {
	var out, errs bytes.Buffer
	if code := checkConfig("/nonexistent/agent.yaml", agentconfig.Machine, noLeases, &out, &errs); code != 2 {
		t.Fatalf("exit %d", code)
	}
	want := "/nonexistent/agent.yaml doesn't exist; the agent can't start without its config\n"
	if errs.String() != want {
		t.Errorf("got %q", errs.String())
	}
}

func TestCheckConfigNotRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, noLeases, &out, &errs); code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, errs.String())
	}
	if !strings.Contains(errs.String(), "can't be read as user") || !strings.Contains(errs.String(), "run this as root") {
		t.Errorf("got %s", errs.String())
	}
}

func TestCheckConfigParseProblems(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, strings.Replace(strings.Replace(config, "lease: true", "leas: true", 1),
		"version: 1", `version: "1"`, 1))
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, noLeases, &out, &errs); code != 1 {
		t.Fatalf("exit %d", code)
	}
	want := path + ": 2 problems; the agent can't use it\n" +
		"  version: expected a number, got \"1\"; write it without quotes (line 1)\n" +
		"  jobs.patch.steps[patch]: unknown key leas; did you mean lease? (line 16)\n"
	if errs.String() != want {
		t.Errorf("got\n%s\nwant\n%s", errs.String(), want)
	}
}

func TestCheckConfigStdin(t *testing.T) {
	dir, files := machine(t)
	var out, errs bytes.Buffer
	if code := checkConfigData(strings.NewReader(strings.ReplaceAll(config, "@", dir)), files, noLeases, &out, &errs); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
	if !strings.HasPrefix(out.String(), "stdin: ok\n") {
		t.Errorf("got %q", out.String())
	}
	out.Reset()
	errs.Reset()
	if code := run([]string{"check-config", "-"}, strings.NewReader("version: 1\nbogus: 1\n"), &out, &errs); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.HasPrefix(errs.String(), "stdin: ") || !strings.Contains(errs.String(), "unknown key bogus") {
		t.Errorf("got %q", errs.String())
	}
}

func TestUsage(t *testing.T) {
	var out, errs bytes.Buffer
	for _, args := range [][]string{nil, {"bogus"}, {"check-config", "a", "b"}, {"check-config", "--json"}} {
		if code := run(args, nil, &out, &errs); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code := run([]string{"version"}, nil, &out, &errs); code != 0 || !strings.HasPrefix(out.String(), "upkeep-agent ") {
		t.Errorf("version: exit %d, %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"check-config", "--help"}, nil, &out, &errs); code != 0 || !strings.HasPrefix(out.String(), "Usage:") {
		t.Errorf("check-config --help: exit %d, %q", code, out.String())
	}
}

// systemd runs this; a person who tries it changes nothing, also when sudo lets them run it as root.
func TestUnit(t *testing.T) {
	var out, errs bytes.Buffer
	if code := run([]string{"unit"}, nil, &out, &errs); code != 2 || !strings.Contains(errs.String(), "systemd runs this") {
		t.Errorf("exit %d, %s", code, errs.String())
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERVICE_RESULT", "success")
	errs.Reset()
	if code := run([]string{"unit", "ended", filepath.Join(dir, "04")}, nil, &out, &errs); code != 1 ||
		!strings.Contains(errs.String(), "it must") {
		t.Errorf("exit %d, %s", code, errs.String())
	}
	if left, err := os.ReadDir(dir); len(left) != 0 || err != nil {
		t.Errorf("it wrote there: %v, %v", left, err)
	}
}

// noLeases is a lease.json that isn't there: the agent hasn't run yet.
const noLeases = "/nonexistent/lease.json"

// A config that takes a machine out of the group whose lease this one said yes to is refused, and says what to do
// (decision 43).
func TestCheckConfigDropsNotedMember(t *testing.T) {
	dir, files := machine(t)
	since := time.Date(2026, 12, 18, 16, 13, 11, 0, time.UTC)
	noted := lease.State{Format: lease.Format, Notes: map[string]lease.Lease{
		"web02.infra.example.com": {ID: "abc", Run: runner.RunID{Job: "patch", Number: 3}, By: "root", Since: since}}}
	data, err := json.Marshal(noted)
	if err != nil {
		t.Fatal(err)
	}
	leases := filepath.Join(dir, "state", "lease.json")
	if err := os.MkdirAll(filepath.Dir(leases), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leases, data, 0o600); err != nil {
		t.Fatal(err)
	}
	said := "This machine said yes to its lease since " + since.Local().Format(time.DateTime+" MST") + ", for patch #3, asked for by root, and " +
		"hasn't heard that it is over, so it may be down in the middle of its run. Keep it in the group until that is over, or if it will never " +
		"come back, first, on this machine: sudo upkeep lease forget web02.infra.example.com"
	third := strings.Replace(config, "web02.infra.example.com]", "web03.infra.example.com]", 1)
	single := config[:strings.Index(config, "group:")]
	for _, c := range []struct {
		name, config string
		stdin        bool
		code         int
		want         string
	}{
		{"still a member", config, false, 0, ""},
		{"taken out", third, false, 1, "group.members: web02.infra.example.com isn't in it. " + said},
		{"taken out, from stdin", third, true, 1, "group.members: web02.infra.example.com isn't in it. " + said},
		{"no group any more", single, false, 1, "group: missing, and web02.infra.example.com was a member. " + said},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errs bytes.Buffer
			var code int
			if c.stdin {
				code = checkConfigData(strings.NewReader(strings.ReplaceAll(c.config, "@", dir)), files, leases, &out, &errs)
			} else {
				code = checkConfig(writeConfig(t, dir, c.config), files, leases, &out, &errs)
			}
			if code != c.code || !strings.Contains(errs.String(), c.want) {
				t.Errorf("exit %d, want %d, and %q in\n%s%s", code, c.code, c.want, out.String(), errs.String())
			}
		})
	}

	// Nothing in it is secret. One that others may write isn't trusted, nor one that is damaged, and a config isn't passed
	// without it.
	cant := "check-config reads the agent's lease state, to see whether the config takes a machine out of the group whose lease this " +
		"machine said yes to, and can't: "
	for _, c := range []struct {
		name string
		mode os.FileMode
		data string
		code int
		want string
	}{
		{"others may read it", 0o644, string(data), 0, ""},
		{"others may write it", 0o666, string(data), 1, cant + leases + " is writable by its group and others (mode 0666)"},
		{"damaged", 0o600, "{", 1, cant + leases + ": it is empty or cut off. This file says whether this machine has its group's lease, and whose it said yes to."},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := os.WriteFile(leases, []byte(c.data), c.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(leases, c.mode); err != nil {
				t.Fatal(err)
			}
			var out, errs bytes.Buffer
			if code := checkConfig(writeConfig(t, dir, config), files, leases, &out, &errs); code != c.code || !strings.Contains(errs.String(), c.want) {
				t.Errorf("exit %d, want %d, and %q in\n%s%s", code, c.code, c.want, out.String(), errs.String())
			}
		})
	}
}
