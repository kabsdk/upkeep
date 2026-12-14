package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// machine makes a directory with the scripts a config names, and the agent's certificates, owned by the test's user.
func machine(t *testing.T) (string, agentconfig.Files) {
	t.Helper()
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{
		"jobs/dnf-check": 0o755, "jobs/dnf-patch": 0o755, "checks/tcp": 0o755,
		"tls/ca.pem": 0o644, "tls/agent.pem": 0o644, "tls/agent.key": 0o600, "tls/crl.pem": 0o644,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir, agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir}
}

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
tls: {ca: @/tls/ca.pem, cert: @/tls/agent.pem, key: @/tls/agent.key, crl: @/tls/crl.pem}
jobs:
  check:
    run: [@/jobs/dnf-check]
  patch:
    disruptive: true
    pre_check: [[@/checks/tcp, "127.0.0.1:443"]]
    run: [@/jobs/dnf-patch]
    reboot: if_requested
    post_check: [[@/checks/tcp, "127.0.0.1:443"]]
  local-only:
    remote: false
    run: [@/jobs/dnf-check]
group:
  name: web
  members: [web01.infra.example.com, web02.infra.example.com]
`

func TestCheckConfigOK(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, &out, &errs); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
	for _, want := range []string{
		path + ": ok\n",
		"  agent   web01.infra.example.com\n",
		"  server  patch01.infra.example.com at patch01.infra.example.com:8443\n",
		"  group   web: 2 members, keeper web01.infra.example.com, hash ",
		"  jobs    check       run\n",
		"          local-only  run; remote: false\n",
		"          patch       disruptive; pre_check, run, reboot: if_requested, post_check\n",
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
	if code := checkConfig(path, files, &out, &errs); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{
		path + ": 2 problems; the agent can't use it\n",
		"  jobs.patch.reboot: \"sometimes\" isn't known; use never, if_requested or always\n",
		"  jobs.patch.run: " + dir + "/jobs/dnf-patch is writable by its group (mode 0775)",
		"warning: tls.crl: " + dir + "/tls/crl.pem doesn't exist; the agent won't connect",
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
	if code := checkConfig("/nonexistent/agent.yaml", agentconfig.Machine, &out, &errs); code != 2 {
		t.Fatalf("exit %d", code)
	}
	want := "/nonexistent/agent.yaml doesn't exist; Ansible's role kabsdk.upkeep.agent writes it\n"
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
	if code := checkConfig(path, files, &out, &errs); code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, errs.String())
	}
	if !strings.Contains(errs.String(), "can't be read as user") || !strings.Contains(errs.String(), "run check-config as root") {
		t.Errorf("got %s", errs.String())
	}
}

func TestCheckConfigParseProblems(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, strings.Replace(strings.Replace(config, "disruptive: true", "disruptiv: true", 1),
		"version: 1", `version: "1"`, 1))
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, &out, &errs); code != 1 {
		t.Fatalf("exit %d", code)
	}
	want := path + ": 2 problems; the agent can't use it\n" +
		"  version: expected a number, got \"1\"; write it without quotes (line 1)\n" +
		"  jobs.patch: unknown key disruptiv; did you mean disruptive? (line 9)\n"
	if errs.String() != want {
		t.Errorf("got\n%s\nwant\n%s", errs.String(), want)
	}
}

func TestCheckConfigStdin(t *testing.T) {
	dir, files := machine(t)
	var out, errs bytes.Buffer
	if code := checkConfigData(strings.NewReader(strings.ReplaceAll(config, "@", dir)), files, &out, &errs); code != 0 {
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
