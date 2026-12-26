package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/setup"
)

// machine makes a directory with the scripts a config names, owned by the test's user.
func machine(t *testing.T) (string, agentconfig.Files) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"jobs/dnf-check", "jobs/dnf-patch", "checks/tcp"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o755); err != nil {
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

// The hash covers the members' keys too, by the list that this machine has now, also for a draft.
func TestCheckConfigHash(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	was := thisMachine
	defer func() { thisMachine = was }()
	m := was()
	m.Files, m.AgentKey, m.List = files, filepath.Join(dir, "agent.key"), filepath.Join(dir, "machines")
	thisMachine = func() setup.Machine { return m }
	hash := func(list string, check func(out, errs *bytes.Buffer) int) string {
		t.Helper()
		if err := os.WriteFile(m.List, []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errs bytes.Buffer
		if code := check(&out, &errs); code != 0 {
			t.Fatalf("%d, %s", code, errs.String())
		}
		_, h, _ := strings.Cut(out.String(), "; hash ")
		return h[:12]
	}
	installed := func(out, errs *bytes.Buffer) int { return checkConfig(path, files, noLeases, out, errs) }
	draft := func(out, errs *bytes.Buffer) int {
		return checkConfigData(strings.NewReader(strings.ReplaceAll(config, "@", dir)), files, noLeases, out, errs)
	}
	line := func(name string, of byte) string { return fmt.Sprintf("agent %s %s\n", name, keys.Hash{of}) }
	const one, two = "web01.infra.example.com", "web02.infra.example.com"
	both := hash(line(one, 1)+line(two, 2), installed)
	if got := hash("# in another order\n"+line(two, 2)+line(one, 1)+line("app01.example.com", 3), draft); got != both {
		t.Errorf("the same members with the same keys: %s and %s", got, both)
	}
	for what, list := range map[string]string{"another key": line(one, 1) + line(two, 3), "none": line(one, 1) + "agent " + two + " none\n", "no line": line(one, 1), "swapped": line(one, 2) + line(two, 1)} {
		if got := hash(list, installed); got == both {
			t.Errorf("%s: the same hash", what)
		}
	}

	// It takes either key of a server that has two lines: a spare one, or one that somebody put there.
	server := func(of byte) string { return fmt.Sprintf("server patch01.infra.example.com %s\n", keys.Hash{of}) }
	for list, want := range map[string]string{server(1): ":8443\n", server(1) + server(2): ":8443, known by 2 keys\n"} {
		hash(list+line(two, 2), func(out, errs *bytes.Buffer) int {
			code := installed(out, errs)
			if !strings.Contains(out.String(), "  server  patch01.infra.example.com at patch01.infra.example.com"+want) {
				t.Errorf("no %q in %s", want, out)
			}
			return code
		})
	}
}

// The guide shows what check-config says of the configs that it has the reader write, in Getting started and in the example.
func TestGuideCheckConfig(t *testing.T) {
	guideCheckConfig(t, "sudo upkeep-agent check-config && sudo systemctl enable --now upkeep-agent", "first-agent-config", "first-agent")
	guideCheckConfig(t, "sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent", "example-check", "example-patch", "example-job")
}

func guideCheckConfig(t *testing.T, command string, sections ...string) {
	t.Helper()
	dir, files := machine(t)
	written, printed, _ := guidetest.Console(t, sections...)
	const etc, echo = "/etc/upkeep/agent.yaml", "/usr/bin/echo"
	// The programs belong to the test's user here, and have no text, whose bash wouldn't.
	here := strings.NewReplacer("/usr/libexec/upkeep", dir, echo, dir+"/jobs/echo")
	for _, path := range append(slices.Collect(maps.Keys(written)), echo) {
		if file := here.Replace(path); file != path {
			if err := os.WriteFile(file, []byte("x\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if written[etc].Mode != "0640" {
		t.Errorf("%s has mode %s", etc, written[etc].Mode)
	}
	path := writeConfig(t, dir, here.Replace(written[etc].Text))
	var out, errs bytes.Buffer
	if code := checkConfig(path, files, noLeases, &out, &errs); code != 0 || errs.Len() > 0 {
		t.Fatalf("exit %d\n%s%s", code, &out, &errs)
	}
	shown := printed[command]
	if want, _, ok := strings.Cut(shown, "  metrics off; "); !ok || strings.ReplaceAll(out.String(), path, etc) != want {
		t.Errorf("it says\n%s\nand the guide has\n%s", &out, shown)
	}
}

func TestCheckConfigProblems(t *testing.T) {
	dir, files := machine(t)
	if err := os.Chmod(filepath.Join(dir, "jobs/dnf-patch"), 0o775); err != nil {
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
		"  jobs.patch.steps[patch]: unknown key leas; did you mean lease? (line 15)\n"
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
	out.Reset()
	if code := run([]string{"version"}, nil, &out, &errs); code != 0 || !strings.HasPrefix(out.String(), "upkeep-agent ") {
		t.Errorf("version: exit %d, %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"check-config", "--help"}, nil, &out, &errs); code != 0 || !strings.HasPrefix(out.String(), "Usage") {
		t.Errorf("check-config --help: exit %d, %q", code, out.String())
	}
}

// commands are those in the usage.
func commands() (names []string) {
	for _, c := range regexp.MustCompile(`(?m)^  upkeep-agent ([a-z-]+)`).FindAllStringSubmatch(usage, -1) {
		names = append(names, c[1])
	}
	return slices.Compact(names)
}

// The usage has every command, and each that it has is one.
func TestCommands(t *testing.T) {
	names := commands()
	if want := []string{"status", "run", "watch", "abort", "unblock", "lease", "register", "add", "key", "check-config", "daemon", "version"}; !slices.Equal(names, want) {
		t.Errorf("the usage has %q, want %q", names, want)
	}
	for _, args := range []string{"status", "run patch", "watch", "abort", "unblock", "lease", "lease take", "register --server upkeep01 none", "add", "key",
		"check-config /none.yaml", "check-config -", "daemon now", "help", "frobnicate"} {
		var out, errs bytes.Buffer
		run(strings.Fields(args), strings.NewReader("version: 2\n"), &out, &errs)
		said := out.String() + errs.String()
		if known := args != "daemon now" && args != "help" && args != "frobnicate"; known == strings.Contains(said, "Usage") {
			t.Errorf("upkeep-agent %s: %s", args, said)
		}
	}
}

// No text has the command upkeep, which there was until 0.1.0, also where the name and what it does are on two lines.
func TestNoTextSaysUpkeep(t *testing.T) {
	between := regexp.MustCompile("\"\\s*\\+\\s*\"|</?[a-z][^>]*>|`|\\s+")
	old, looked := regexp.MustCompile(`(^|[^-/\w.])upkeep (`+strings.Join(commands(), "|")+`)\b|/usr/bin/upkeep([^-\w*]|$)`), 0
	// The steps for the upgrade say what 0.1.0 had.
	was := map[string]int{"website/index.html": 2}
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		name := filepath.ToSlash(strings.TrimPrefix(path, "../../"))
		switch {
		case err != nil:
			return err
		case d.IsDir():
			if slices.Contains([]string{".git", ".cache", "bin", "node_modules", "ansible", "reports", "research_notes", ".VSCodeCounter"}, name) {
				return fs.SkipDir
			}
			return nil
		case name == "cmd/upkeep-agent/main_test.go", name == "CHANGELOG.md", name == "docs/decisions.md", name == "docs/roadmap.md", // what was
			!slices.Contains([]string{".go", ".md", ".html", ".js", ".yaml", ".yml", ".sh", ".conf", ".postinstall", ".preremove", ".service"}, filepath.Ext(name)):
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		looked++
		words := strings.Join(strings.Fields(between.ReplaceAllStringFunc(string(b), func(s string) string {
			if s[0] == '"' {
				return ""
			}
			return " "
		})), " ")
		found := old.FindAllStringIndex(words, -1)
		if len(found) == was[name] {
			return nil
		}
		for _, at := range found {
			t.Errorf("%s: …%s…", name, words[max(0, at[0]-60):min(len(words), at[1]+20)])
		}
		return nil
	})
	if err != nil || looked < 100 {
		t.Errorf("%v, looked at %d files", err, looked)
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
		"come back, first, on this machine: sudo upkeep-agent lease forget web02.infra.example.com"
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

// Each upkeep-agent in the guide is one that the program has, with flags that it takes.
func TestGuideCommands(t *testing.T) {
	bad, n := guidetest.Unknown(t, program, usage+"  upkeep-agent unit run\n")
	for _, c := range bad {
		t.Errorf("the guide has %s", c)
	}
	if n < 60 {
		t.Errorf("only %d commands were found", n)
	}
}
