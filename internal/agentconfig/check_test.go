package agentconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// machineFS has every program the reference config and base name, and the agent's certificates.
func machineFS() fakeFS {
	m := map[string]fs.FileMode{
		"/etc/upkeep/tls/ca.pem":                           0o644,
		"/etc/upkeep/tls/agent.pem":                        0o644,
		"/etc/upkeep/tls/agent.key":                        0o600,
		"/etc/upkeep/tls/crl.pem":                          0o644,
		"/var/lib/node_exporter/textfile_collector/README": 0o644,
	}
	for _, p := range []string{
		"checks/unit-active", "checks/tcp", "checks/ldap-search", "checks/ldap-replication",
		"jobs/dnf-check", "jobs/dnf-patch", "jobs/k8s-drain", "jobs/k8s-uncordon",
	} {
		m["/usr/libexec/upkeep/"+p] = 0o755
	}
	out := newFS(m)
	out.add("/tmp", fakeEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777})
	out.add("/run/upkeep/agent.sock", fakeEntry{mode: fs.ModeSocket | 0o600})
	out.link("/run/upkeep/link.sock", "agent.sock")
	out.script("/opt/venv/bin/python", "\x7fELF")
	out.add("/opt/venv", fakeEntry{mode: fs.ModeDir | 0o777})
	out.script("/usr/libexec/upkeep/jobs/venv-job", "#!/opt/venv/bin/python\n")
	return out
}

// TestReference checks docs/agent.yaml, the config the documentation shows, on a machine that has its programs.
func TestReference(t *testing.T) {
	data, err := os.ReadFile("../../docs/agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	r := Check(c, machineFS().files())
	if !r.OK() || len(r.Warnings) > 0 {
		t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
	if c.AgentName != "ldap01.infra.aslot-int.dk" || c.Group.Keeper() != "ldap01.infra.aslot-int.dk" {
		t.Errorf("agent %q, keeper %q", c.AgentName, c.Group.Keeper())
	}
	if c.UpkeepServer.Address != "patch01.infra.aslot-int.dk:8443" {
		t.Errorf("address %q", c.UpkeepServer.Address)
	}
	patch := c.Jobs["patch"]
	if len(patch.PreCheck) != 3 || patch.PreCheck[1][1] != "127.0.0.1:636" || patch.Reboot != RebootIfRequested {
		t.Errorf("patch: %+v", patch)
	}
	if patch.Timeout.Duration != time.Hour || c.Jobs["check"].Timeout.Duration != 5*time.Minute {
		t.Errorf("timeouts %v, %v", patch.Timeout, c.Jobs["check"].Timeout)
	}
	if c.Runs.Keep.Duration != 30*24*time.Hour || c.Runs.MaxOutput.Bytes != 5<<20 {
		t.Errorf("runs %+v", c.Runs)
	}
	if !c.Jobs["check"].RemoteAllowed() {
		t.Error("check isn't remote")
	}
}

// base is a small config that passes on machineFS.
const base = `version: 1
agent_name: web01.infra.example.com
upkeep_server: {name: patch01.infra.example.com}
jobs:
  check:
    run: [/usr/libexec/upkeep/jobs/dnf-check]
  patch:
    disruptive: true
    pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]
    run: [/usr/libexec/upkeep/jobs/dnf-patch]
    reboot: if_requested
    post_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]
`

const group = `group:
  name: web
  members: [web01.infra.example.com, web02.infra.example.com]
  peer_check: [[/usr/libexec/upkeep/checks/tcp, "{peer}:443"]]
  shared_check: [[/usr/libexec/upkeep/checks/tcp, "web.infra.example.com:443"]]
`

func checkYAML(t *testing.T, y string) *Report {
	t.Helper()
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, y)
	}
	return Check(c, machineFS().files())
}

func TestBase(t *testing.T) {
	for _, y := range []string{base, base + group} {
		if r := checkYAML(t, y); !r.OK() || len(r.Warnings) > 0 {
			t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
		}
	}
}

func TestProblems(t *testing.T) {
	tests := []struct {
		name     string
		old, new string // base with old replaced by new
		field    string
		want     string
	}{
		{"no version", "version: 1\n", "", "version", "missing"},
		{"env as the program", "run: [/usr/libexec/upkeep/jobs/dnf-check]", "run: [/usr/bin/env, python3, /usr/libexec/upkeep/jobs/x.py]",
			"jobs.check.run", "/usr/bin/env only looks the program up on PATH; give the program's own absolute path"},
		{"a later version", "version: 1", "version: 2", "version", "2 isn't known"},
		{"no name", "agent_name: web01.infra.example.com\n", "", "agent_name", "missing"},
		{"a short name", "agent_name: web01.infra.example.com", "agent_name: web01", "agent_name", "isn't a full name"},
		{"capitals", "agent_name: web01.infra.example.com", "agent_name: Web01.infra.example.com", "agent_name",
			"capital letters"},
		{"an IP address", "agent_name: web01.infra.example.com", "agent_name: 10.0.0.1", "agent_name", "IP address"},
		{"a bad label", "agent_name: web01.infra.example.com", "agent_name: web_01.infra.example.com", "agent_name",
			"isn't a valid DNS name"},
		{"no server", "upkeep_server: {name: patch01.infra.example.com}\n", "", "upkeep_server.name", "missing"},
		{"an address without a port", "{name: patch01.infra.example.com}",
			"{name: patch01.infra.example.com, address: patch01}", "upkeep_server.address", "isn't a host and a port"},
		{"port 0", "{name: patch01.infra.example.com}", "{name: patch01.infra.example.com, address: \"patch01:0\"}",
			"upkeep_server.address", "no valid port"},
		{"a capital in a job name", "  check:", "  Check:", "jobs.Check", "isn't a valid job name"},
		{"a job with nothing to do", "    run: [/usr/libexec/upkeep/jobs/dnf-check]\n", "    timeout: 5m\n",
			"jobs.check", "does nothing"},
		{"drain without undrain", "    reboot: if_requested\n",
			"    reboot: if_requested\n    drain: [/usr/libexec/upkeep/jobs/k8s-drain]\n", "jobs.patch.undrain", "missing"},
		{"undrain without drain", "    reboot: if_requested\n",
			"    reboot: if_requested\n    undrain: [/usr/libexec/upkeep/jobs/k8s-uncordon]\n", "jobs.patch.drain",
			"missing"},
		{"drain without disruptive", "    run: [/usr/libexec/upkeep/jobs/dnf-check]\n",
			"    run: [/usr/libexec/upkeep/jobs/dnf-check]\n    drain: [/usr/libexec/upkeep/jobs/k8s-drain]\n" +
				"    undrain: [/usr/libexec/upkeep/jobs/k8s-uncordon]\n", "jobs.check.drain", "needs disruptive: true"},
		{"a reboot without disruptive", "    run: [/usr/libexec/upkeep/jobs/dnf-check]\n",
			"    run: [/usr/libexec/upkeep/jobs/dnf-check]\n    reboot: always\n", "jobs.check.reboot",
			"needs disruptive: true"},
		{"if_requested without run", "    run: [/usr/libexec/upkeep/jobs/dnf-patch]\n", "", "jobs.patch.reboot",
			"needs a run command"},
		{"an unknown reboot", "reboot: if_requested", "reboot: sometimes", "jobs.patch.reboot", "isn't known"},
		{"a zero timeout", "    run: [/usr/libexec/upkeep/jobs/dnf-check]\n",
			"    run: [/usr/libexec/upkeep/jobs/dnf-check]\n    timeout: 0s\n", "jobs.check.timeout", "longer than 0"},
		{"a relative program", "run: [/usr/libexec/upkeep/jobs/dnf-check]", "run: [dnf-check]", "jobs.check.run",
			"isn't a clean absolute path"},
		{"a path with ..", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/../upkeep/jobs/dnf-check]", "jobs.check.run", "isn't a clean absolute path"},
		{"a program that isn't there", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/apt-check]", "jobs.check.run", "apt-check doesn't exist"},
		{"an empty command", "run: [/usr/libexec/upkeep/jobs/dnf-check]", "run: []", "jobs.check.run",
			"an empty command"},
		{"{peer} in a job", `"127.0.0.1:443"]]` + "\n    run:", `"{peer}:443"]]` + "\n    run:",
			"jobs.patch.pre_check[0]", "only replaced in group.peer_check"},
		{"a NUL", `"127.0.0.1:443"]]` + "\n    run:", `"127.0.0.1\0:443"]]` + "\n    run:",
			"jobs.patch.pre_check[0]", "NUL"},
		{"a zero retry", "jobs:", "post_check: {retry_every: 0s}\njobs:", "post_check.retry_every", "too short"},
		{"giving up before retrying", "jobs:", "post_check: {retry_every: 1m, give_up_after: 30s}\njobs:",
			"post_check.give_up_after", "shorter than retry_every"},
		{"a job's own retry", "    reboot: if_requested\n",
			"    reboot: if_requested\n    post_check_retry: {retry_every: 10m, give_up_after: 5m}\n",
			"jobs.patch.post_check_retry.give_up_after", "shorter than retry_every"},
		{"reconnecting backwards", "jobs:", "connection: {reconnect_min: 2m, reconnect_max: 1m}\njobs:",
			"connection.reconnect_max", "less than reconnect_min"},
		{"a window without minutes", "jobs:", "reboot_limit: {window: 2-5}\njobs:", "reboot_limit.window",
			"isn't a window"},
		{"an empty window", "jobs:", "reboot_limit: {window: \"02:00-02:00\"}\njobs:", "reboot_limit.window",
			"starts and ends at the same time"},
		{"a tiny output limit", "jobs:", "runs: {max_output: 1KB}\njobs:", "runs.max_output", "too small"},
		{"a relative spool", "jobs:", "runs: {spool: runs}\njobs:", "runs.spool", "isn't a clean absolute path"},
		{"a relative socket", "jobs:", "local_socket: agent.sock\njobs:", "local_socket", "isn't a clean absolute path"},
		{"a state directory others can write", "jobs:", "paths: {state: /tmp/upkeep}\njobs:", "paths.state",
			"directory /tmp is writable by its group and others (mode 1777)"},
		{"a socket in a directory others can write", "jobs:", "local_socket: /tmp/agent.sock\njobs:", "local_socket",
			"directory /tmp is writable"},
		{"a socket that is a link", "jobs:", "local_socket: /run/upkeep/link.sock\njobs:", "local_socket",
			"is a symbolic link"},

		{"a NUL in a path", "jobs:", "paths: {state: \"/var/lib/upkeep\\0x\"}\njobs:", "paths.state", "NUL"},
		{"a certificate path with ..", "jobs:", "tls: {ca: /etc/upkeep/../upkeep/tls/ca.pem}\njobs:", "tls.ca",
			"isn't a clean absolute path"},
		{"a script whose interpreter others can write", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/venv-job]", "jobs.check.run",
			"its interpreter /opt/venv/bin/python: directory /opt/venv is writable"},
		{"metrics not in a .prom file", "jobs:", "metrics: {textfile: /var/lib/node_exporter/upkeep}\njobs:",
			"metrics.textfile", "a .prom file"},
		{"a key others can read", "jobs:", "tls: {key: /etc/upkeep/tls/ca.pem}\njobs:", "tls.key",
			"can be read or written by its group and others"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(base, tc.old) {
				t.Fatalf("base has no %q", tc.old)
			}
			r := checkYAML(t, strings.Replace(base, tc.old, tc.new, 1))
			for _, p := range r.Problems {
				if p.Field == tc.field && strings.Contains(p.Msg, tc.want) {
					return
				}
			}
			t.Fatalf("want %s: ...%s..., got %v", tc.field, tc.want, r.Problems)
		})
	}
}

func TestGroupProblems(t *testing.T) {
	tests := []struct {
		name     string
		old, new string // group with old replaced by new
		field    string
		want     string
	}{
		{"one member", "[web01.infra.example.com, web02.infra.example.com]", "[web01.infra.example.com]",
			"group.members", "at least two members"},
		{"not a member", "[web01.infra.example.com, web02.infra.example.com]",
			"[web02.infra.example.com, web03.infra.example.com]", "group.members", "isn't a member"},
		{"twice", "[web01.infra.example.com, web02.infra.example.com]",
			"[web01.infra.example.com, web02.infra.example.com, web01.infra.example.com]", "group.members",
			"listed 2 times"},
		{"a short member", "web02.infra.example.com]", "web02]", "group.members[1]", "isn't a full name"},
		{"a bad name", "name: web", "name: Web", "group.name", "isn't a valid group name"},
		{"{peer} as the program", `[[/usr/libexec/upkeep/checks/tcp, "{peer}:443"]]`, `[["{peer}", x]]`,
			"group.peer_check[0]", "can't be in the program's path"},
		{"{peer} in a shared check", `"web.infra.example.com:443"`, `"{peer}:443"`, "group.shared_check[0]",
			"only replaced in group.peer_check"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(group, tc.old) {
				t.Fatalf("group has no %q", tc.old)
			}
			r := checkYAML(t, base+strings.Replace(group, tc.old, tc.new, 1))
			for _, p := range r.Problems {
				if p.Field == tc.field && strings.Contains(p.Msg, tc.want) {
					return
				}
			}
			t.Fatalf("want %s: ...%s..., got %v", tc.field, tc.want, r.Problems)
		})
	}
}

func TestNoJobs(t *testing.T) {
	r := checkYAML(t, "version: 1\nagent_name: web01.infra.example.com\nupkeep_server: {name: patch01.infra.example.com}\n")
	if r.OK() || r.Problems[0].Field != "jobs" {
		t.Fatalf("got %v", r.Problems)
	}
}

func TestProgramReportedOnce(t *testing.T) {
	r := checkYAML(t, strings.ReplaceAll(base, "/usr/libexec/upkeep/checks/tcp", "/usr/libexec/upkeep/checks/gone"))
	if len(r.Problems) != 1 {
		t.Fatalf("got %v", r.Problems)
	}
	p := r.Problems[0]
	if p.Field != "jobs.patch.pre_check[0]" || !strings.Contains(p.Msg, "(and 1 more use of it)") {
		t.Fatalf("got %v", p)
	}
}

func TestMissingCertificatesWarn(t *testing.T) {
	m := machineFS()
	delete(m, "/etc/upkeep/tls/agent.pem")
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	r := Check(c, m.files())
	if !r.OK() || len(r.Warnings) != 1 || r.Warnings[0].Field != "tls.cert" {
		t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"empty", "", "empty"},
		{"an unknown key", base + "post_chek: {}\n", "unknown key post_chek"},
		{"an unknown key in a job", strings.Replace(base, "reboot: if_requested", "reboots: if_requested", 1),
			"unknown key reboots"},
		{"a command as a string", strings.Replace(base, "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: /usr/libexec/upkeep/jobs/dnf-check --all", 1), "a string is never split into words"},
		{"a check list that is one command", strings.Replace(base,
			`pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`,
			`pre_check: [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]`, 1),
			"jobs.patch.pre_check: this is one command, and a list of commands is needed: write it as " +
				"- [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"] (line 9)"},
		{"checks written as strings, one per line", strings.Replace(base,
			`pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`,
			"pre_check:\n      - /usr/libexec/upkeep/checks/tcp 127.0.0.1:636\n      - /usr/libexec/upkeep/checks/unit-active slapd.service", 1),
			`jobs.patch.pre_check: each command is a list, the program and then its arguments, never a string: ` +
				`write the first as - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:636"] (line 10)`},
		{"one check written as a string in a list", strings.Replace(base,
			`pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`, `pre_check: ["/usr/libexec/upkeep/checks/tcp 127.0.0.1:443"]`, 1),
			`write the first as - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]`},
		{"a typo with a list for its value", strings.Replace(base, "    run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"    rnu: [/usr/libexec/upkeep/jobs/dnf-check]", 1), "jobs.check: unknown key rnu; did you mean run? (line 6)"},
		{"a typo with a list of lists for its value", strings.Replace(base, "pre_check: [[", "pre_chek: [[", 1),
			"jobs.patch: unknown key pre_chek; did you mean pre_check? (line 9)"},
		{"a list for the first key of a block", strings.Replace(base, "upkeep_server: {name: patch01.infra.example.com}",
			"upkeep_server:\n  name: [patch01.infra.example.com]", 1), "upkeep_server.name: expected a single value, got a list (line 4)"},
		{"an alias to one command where a list of them goes", "checks:\n  - &tcp [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n" +
			strings.Replace(base, `pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`, "pre_check: *tcp", 1),
			"jobs.patch.pre_check: this is one command, and a list of commands is needed: write it as - " +
				`[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"] (line 11, through the alias *tcp)`},
		{"an alias that names no anchor", strings.Replace(base, `pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`,
			"pre_check: *chekcs", 1), "line 9: the alias *chekcs names no anchor"},
		{"a merge key with a list", strings.Replace(base, "  check:\n    run:", "  check:\n    <<: [x]\n    run:", 1),
			"jobs.check: a merge key (<<) takes keys and their values, an alias of them, or a list of those (line 6)"},
		{"a key given twice beside a merge key", strings.Replace(base, "  check:\n    run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"  check: &check\n    run: [/usr/libexec/upkeep/jobs/dnf-check]\n  again:\n    <<: *check\n    reboot: never\n    reboot: never", 1),
			"jobs.again.reboot: the key reboot is given twice, here and on line 9 (line 10)"},
		{"two merge keys", strings.Replace(mergeConfig, "    <<: *check\n", "    <<: *check\n    <<: *check\n", 1),
			"jobs.again: a second merge key (<<), after the one on line 14; give one, with a list of what it merges: <<: [*a, *b] (line 15)"},
		{"a list in a merge list", strings.Replace(mergeConfig, "    <<: *check\n", "    <<: [[*check]]\n", 1),
			"jobs.again: a merge key (<<) takes keys and their values, an alias of them, or a list of those"},
		{"a list as a job's name", base + "  ? [x, y]\n  : {run: [/usr/bin/true]}\n", "jobs: a key is a single value, not a list or keys"},
		{"a job with no name", strings.Replace(base, "  check:\n", "  ~:\n", 1), "jobs: a key with no name; if you mean the text, quote it (line 5)"},
		{"a list as a key at the top", base + "? [x, y]\n: 1\n", "a key is a single value, not a list or keys"},
		{"a merge bringing in many keys many times", "upkeep_server: {name: x, <<: [&a {" + manyKeys(2000) + "}" +
			strings.Repeat(", *a", 100) + "]}\n", "more than 100000 values"},
		{"a job log, which is the journal", base + "paths: {log: /var/lib/upkeep/jobs.log}\n",
			"paths: unknown key log; the keys here are state"},
		{"a required key with no value", strings.Replace(base, "version: 1", "version:", 1),
			"version: has no value; give one, such as 1 (line 1)"},
		{"a group with no members", base + "group:\n  name: web\n  members:\n", "group.members: has no value; give one, such as ["},
		{"a mapping in a command", strings.Replace(base, "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/dnf-check, {a: b}]", 1), "a single value"},
		{"a duplicate key", base + "version: 1\n", "version: the key version is given twice, here and on line 1"},
		{"two documents", base + "---\nversion: 1\n", "more than one YAML document"},
		{"a bad duration", base + "check_timeout: 60x\n", `"60x" isn't a length of time`},
		{"a negative duration", base + "check_timeout: -5m\n", "isn't a length of time"},
		{"a bad size", base + "runs: {max_output: 5 MB}\n", `"5 MB" isn't a size`},
		{"a list where a mapping goes", strings.Replace(base, "upkeep_server: {name: patch01.infra.example.com}",
			"upkeep_server: [patch01.infra.example.com]", 1), "upkeep_server: expected keys and their values, got a list"},
		{"a mapping where a value goes", strings.Replace(base, "version: 1", "version: {a: 1}", 1),
			"version: expected a number, got keys and their values"},
		{"a quoted number", strings.Replace(base, "version: 1", `version: "1"`, 1),
			`version: expected a number, got "1"; write it without quotes`},
		{"not a boolean", strings.Replace(base, "disruptive: true", "disruptive: maybe", 1),
			`jobs.patch.disruptive: expected true or false, got "maybe"`},
		{"a job indented too little", strings.Replace(base, "  check:\n    run:", "  check:\n  - run:", 1),
			"jobs.check: expected a job: its keys, such as run and disruptive, got a list; is it indented one level too little?"},
		{"a typo in a job", strings.Replace(base, "disruptive: true", "disruptiv: true", 1),
			"jobs.patch: unknown key disruptiv; did you mean disruptive? (line 8)"},
		{"a typo at the top", base + "post_chek: {}\n", "unknown key post_chek; did you mean post_check?"},
		{"a key that is nothing like another", base + "colour: blue\n", "unknown key colour; the keys here are version, "},
		{"a tab", strings.Replace(base, "    run: [/usr/libexec/upkeep/jobs/dnf-check]", "\trun: [x]", 1),
			"line 6 has a tab; indent with spaces, never tabs"},
		{"an emptied group", base + "group:\n", "group: has no value; leave the key out for a single agent"},
		{"pre_check with no value", strings.Replace(base, `pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`,
			"pre_check:", 1), "jobs.patch.pre_check: has no value; give one, or leave the key out"},
		{"an empty job", strings.Replace(base, "  check:\n    run: [/usr/libexec/upkeep/jobs/dnf-check]\n", "  check:\n", 1),
			"jobs.check: has no value"},
		{"a part of a command that is nothing", strings.Replace(base, `"127.0.0.1:443"]]`+"\n    run:", `~]]`+"\n    run:", 1),
			"jobs.patch.pre_check[0][1]: has no value; if you mean the text, quote it"},
		{"every problem at once", strings.Replace(strings.Replace(base, "disruptive: true", "disruptiv: true", 1),
			"version: 1", "version: one", 1), "version: expected a number, got \"one\""},
		{"aliases inside aliases", "version: 1\nagent_name: web01.infra.example.com\nupkeep_server: {name: patch01.infra.example.com}\n" +
			"jobs:\n  a: &a {run: [/usr/bin/true]}\n" +
			"  b: &b {<<: [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]}\n" +
			"  c: &c {<<: [*b, *b, *b, *b, *b, *b, *b, *b, *b, *b]}\n" +
			"  d: &d {<<: [*c, *c, *c, *c, *c, *c, *c, *c, *c, *c]}\n" +
			"  e: &e {<<: [*d, *d, *d, *d, *d, *d, *d, *d, *d, *d]}\n" +
			"  f: &f {<<: [*e, *e, *e, *e, *e, *e, *e, *e, *e, *e]}\n" +
			"  g: &g {<<: [*f, *f, *f, *f, *f, *f, *f, *f, *f, *f]}\n", "more than 100000 values, with its aliases followed"},
		{"aliases inside a command", "checks:\n  - &c [" + strings.Repeat("a, ", 999) + "a]\n" +
			strings.Replace(base, `pre_check: [[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]]`,
				"pre_check: ["+strings.Repeat("*c, ", 999)+"*c]", 1), "more than 100000 values"},
		{"a great many problems", base + "checks: [" + strings.Repeat("~, ", 100000) + "~]\n", "and more; these are the first 50"},
		{"too large", base + "# " + strings.Repeat("x", MaxSize) + "\n", "at most"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("%T isn't a *ParseError", err)
			}
		})
	}
}

func TestUnits(t *testing.T) {
	durations := map[string]time.Duration{
		"30s": 30 * time.Second, "15m": 15 * time.Minute, "2h": 2 * time.Hour, "1h30m": 90 * time.Minute,
		"30d": 30 * 24 * time.Hour, "0": 0, "0s": 0,
	}
	for s, want := range durations {
		got, err := parseDuration(s)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"", "5", "x", "-1m", "1.5d", "d", "-1d", "1w"} {
		if _, err := parseDuration(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
	sizes := map[string]int64{"5MB": 5 << 20, "512KB": 512 << 10, "1GB": 1 << 30, "100B": 100}
	for s, want := range sizes {
		got, err := parseSize(s)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", s, got, err, want)
		}
		if (Size{Bytes: got}).String() != s {
			t.Errorf("%q: written as %s", s, Size{Bytes: got})
		}
	}
	for _, s := range []string{"", "5", "5 MB", "5mb", "-1MB", "1TB", "99999999GB"} {
		if _, err := parseSize(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
	for s, d := range map[string]time.Duration{"30d": 30 * 24 * time.Hour, "2h": 2 * time.Hour, "1h30m": 90 * time.Minute, "45s": 45 * time.Second} {
		if got := (Duration{Duration: d}).String(); got != s {
			t.Errorf("%v written as %s, want %s", d, got, s)
		}
	}
}

// TestGroupHash: the same block written two ways hashes the same; a different block doesn't.
func TestGroupHash(t *testing.T) {
	c1, err := Parse([]byte(base + group))
	if err != nil {
		t.Fatal(err)
	}
	other := base + `group:
  name: "web"
  members:
    - web01.infra.example.com
    - 'web02.infra.example.com'
  peer_check:
    - [/usr/libexec/upkeep/checks/tcp, '{peer}:443']
  shared_check: [[/usr/libexec/upkeep/checks/tcp, web.infra.example.com:443]]
`
	c2, err := Parse([]byte(other))
	if err != nil {
		t.Fatal(err)
	}
	if c1.Group.Hash() != c2.Group.Hash() {
		t.Fatal("the same group written another way hashes differently")
	}
	// A list left out and an empty one are the same block.
	noShared := strings.Replace(base+group, "  shared_check: [[/usr/libexec/upkeep/checks/tcp, \"web.infra.example.com:443\"]]\n", "", 1)
	emptyShared := strings.Replace(base+group, "[[/usr/libexec/upkeep/checks/tcp, \"web.infra.example.com:443\"]]", "[]", 1)
	c4, err := Parse([]byte(noShared))
	if err != nil {
		t.Fatal(err)
	}
	c5, err := Parse([]byte(emptyShared))
	if err != nil {
		t.Fatal(err)
	}
	if c4.Group.Hash() != c5.Group.Hash() {
		t.Fatal("shared_check: [] and no shared_check hash differently")
	}
	swapped := strings.Replace(base+group, "[web01.infra.example.com, web02.infra.example.com]",
		"[web02.infra.example.com, web01.infra.example.com]", 1)
	c3, err := Parse([]byte(swapped))
	if err != nil {
		t.Fatal(err)
	}
	if c1.Group.Hash() == c3.Group.Hash() {
		t.Fatal("another keeper hashes the same")
	}
}

// mergeConfig gives a job its keys through a merge key, and overrides one.
var mergeConfig = strings.Replace(base, "  check:\n", "  check: &check\n", 1) + `  again:
    <<: *check
    reboot: never
`

func manyKeys(n int) string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%d: 1", i)
	}
	return strings.Join(keys, ", ")
}

func TestUnitPath(t *testing.T) {
	m := machineFS()
	m.add("/usr/local/bin", fakeEntry{mode: fs.ModeDir | fs.ModeSetgid | 0o775})
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	r := Check(c, m.files())
	want := "directory /usr/local/bin is writable by its group (mode 2775); it must be writable by its owner only; " +
		"/usr/local/bin is on the PATH every command gets"
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].String(), want) {
		t.Fatalf("got %v, want one problem with %q", r.Problems, want)
	}
}

func TestInstalledConfigDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte(base), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	defer func(p string) { installedPath = p }(installedPath)
	f := Files{FS: OS, Owner: uint32(os.Getuid()), Top: dir}
	want := "is writable by its group and others (mode 0777); it must be writable by its owner only; whoever can write " +
		"there can replace the config"
	for _, installed := range []bool{true, false} {
		installedPath = "/etc/upkeep/agent.yaml"
		if installed {
			installedPath = path
		}
		r := CheckFile(path, f)
		found := slices.ContainsFunc(r.Warnings, func(p Problem) bool { return strings.Contains(p.Msg, want) })
		if found != installed {
			t.Errorf("installed %v: got warnings %v", installed, r.Warnings)
		}
	}
}

func TestMerge(t *testing.T) {
	c, err := Parse([]byte(mergeConfig))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Jobs["again"]; got == nil || len(got.Run) != 1 || got.Run[0] != "/usr/libexec/upkeep/jobs/dnf-check" || got.Reboot != "never" {
		t.Fatalf("got %+v", got)
	}
}

func FuzzParse(f *testing.F) {
	ref, _ := os.ReadFile("../../docs/agent.yaml")
	f.Add(ref)
	f.Add([]byte(base))
	f.Add([]byte(base + group))
	f.Add([]byte(mergeConfig))
	for _, seed := range []string{ // what the walk once let through to the decode
		strings.Replace(mergeConfig, "    <<: *check\n", "    <<: *check\n    <<: *check\n", 1),
		strings.Replace(mergeConfig, "    <<: *check\n", "    <<: [[*check]]\n", 1),
		base + "  ? [x, y]\n  : {run: [/usr/bin/true]}\n",
		strings.Replace(base, "  check:\n", "  ~:\n", 1),
	} {
		f.Add([]byte(seed))
	}
	f.Add([]byte("checks:\n  - &tcp [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n" + base + "  x:\n    pre_check: [*tcp, *tcp]\n"))
	files := machineFS().files()
	f.Fuzz(func(t *testing.T, data []byte) {
		c, err := Parse(data)
		if err != nil {
			if strings.Contains(err.Error(), notWalked) {
				t.Fatalf("the walk missed what the decode found: %v", err)
			}
			return
		}
		Check(c, files)
	})
}
