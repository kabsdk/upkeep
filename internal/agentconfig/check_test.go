package agentconfig

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

// machineFS has every program the reference config and base name, and the agent's certificates.
func machineFS() fakeFS {
	m := map[string]fs.FileMode{
		"/etc/upkeep/tls/ca.pem":                   0o644,
		"/etc/upkeep/tls/agent.pem":                0o644,
		"/etc/upkeep/tls/agent.key":                0o600,
		"/etc/upkeep/tls/lease.pem":                0o644,
		"/etc/upkeep/tls/lease.key":                0o600,
		"/etc/upkeep/tls/crl.pem":                  0o644,
		"/var/lib/prometheus/node-exporter/README": 0o644,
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
	out.script("/opt/venv/bin/python", "\x7fELF")
	out.add("/opt/venv", fakeEntry{mode: fs.ModeDir | 0o777})
	out.script("/usr/libexec/upkeep/jobs/venv-job", "#!/opt/venv/bin/python\n")
	return out
}

// testCA is the CA of every machine in these tests, and testKeys are their two keys.
var (
	testCA   = identitytest.New("Upkeep CA")
	testKeys = []*ecdsa.PrivateKey{identitytest.Key(), identitytest.Key()}
)

// checkOn checks a config on a machine that has the certificates of the agent it is for, as far as it has files for them.
func checkOn(c *Config, m fakeFS) *Report {
	m.certify(c.AgentName)
	return Check(c, m.files())
}

// certify writes what is in the certificate files that are there and empty.
func (m fakeFS) certify(name string) {
	connection, leases := testCA.Issue(name, &testKeys[0].PublicKey, identitytest.ForClient), testCA.Issue(name, &testKeys[1].PublicKey, identitytest.ForLeases)
	for file, data := range map[string][]byte{"ca.pem": identitytest.PEM(testCA.Cert), "crl.pem": testCA.Revoke(), "agent.pem": identitytest.PEM(connection),
		"agent.key": identitytest.KeyPEM(testKeys[0]), "lease.pem": identitytest.PEM(leases), "lease.key": identitytest.KeyPEM(testKeys[1])} {
		if e, ok := m["/etc/upkeep/tls/"+file]; ok && e.head == "" {
			e.head = string(data)
			m["/etc/upkeep/tls/"+file] = e
		}
	}
}

// The directory for the metrics, and those above it, may be anybody's that only its owner can write. A link on the way must
// be in a directory of root's alone.
func TestMetricsDir(t *testing.T) {
	const dir = "/var/lib/prometheus/node-exporter"
	for _, c := range []struct {
		name string
		fs   func(fakeFS)
		want string
	}{
		{"root's", func(fakeFS) {}, ""},
		{"node_exporter's", func(m fakeFS) { m[dir] = fakeEntry{mode: fs.ModeDir | 0o755, uid: 65534} }, ""},
		// As Debian's package makes it.
		{"under node_exporter's", func(m fakeFS) { m["/var/lib/prometheus"] = fakeEntry{mode: fs.ModeDir | 0o755, uid: 65534} }, ""},
		{"missing", func(m fakeFS) { delete(m, dir) }, "/var/lib/prometheus/node-exporter doesn't exist; the agent's metrics won't reach node_exporter until it does"},
		{"its group may write to it", func(m fakeFS) { m[dir] = fakeEntry{mode: fs.ModeDir | 0o775, uid: 65534} },
			"directory /var/lib/prometheus/node-exporter is writable by its group (mode 0775); it must be writable by its owner only; " +
				"the agent writes no metrics until that is repaired"},
		{"under one that others may write to", func(m fakeFS) { m["/var/lib/prometheus"] = fakeEntry{mode: fs.ModeDir | 0o777} },
			"the agent writes no metrics until that is repaired"},
		{"a link that root made", func(m fakeFS) {
			delete(m, dir)
			m.add("/srv/node-exporter", fakeEntry{mode: fs.ModeDir | 0o755})
			m.link(dir, "/srv/node-exporter")
		}, ""},
		{"a link that another user may have made", func(m fakeFS) {
			delete(m, dir)
			m.add("/srv/node-exporter", fakeEntry{mode: fs.ModeDir | 0o755})
			m.link(dir, "/srv/node-exporter")
			m["/var/lib/prometheus"] = fakeEntry{mode: fs.ModeDir | 0o755, uid: 65534}
		}, "/var/lib/prometheus/node-exporter is a symbolic link in a directory that isn't root's alone"},
		{"a directory in the file's place", func(m fakeFS) { m.add(dir+"/upkeep.prom", fakeEntry{mode: fs.ModeDir | 0o755}) },
			"/var/lib/prometheus/node-exporter/upkeep.prom is a directory; the agent writes no metrics until it is gone"},
		{"a link in the file's place", func(m fakeFS) { m.link(dir+"/upkeep.prom", "/etc/shadow") }, ""},
	} {
		m := machineFS()
		m.add(dir, fakeEntry{mode: fs.ModeDir | 0o755})
		c.fs(m)
		cfg, err := Parse([]byte(strings.Replace(base, "jobs:", "metrics: {textfile: "+dir+"/upkeep.prom}\njobs:", 1)))
		if err != nil {
			t.Fatal(err)
		}
		r := checkOn(cfg, m)
		var got []string
		for _, w := range r.Warnings {
			if w.Field == "metrics.textfile" {
				got = append(got, w.String())
			}
		}
		switch {
		case !r.OK():
			t.Errorf("%s: problems %v", c.name, r.Problems)
		case c.want == "" && len(got) > 0:
			t.Errorf("%s: %v", c.name, got)
		case c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)):
			t.Errorf("%s: %v, want %q", c.name, got, c.want)
		}
	}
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
	r := checkOn(c, machineFS())
	if !r.OK() || len(r.Warnings) > 0 {
		t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
	if c.AgentName != "ldap01.infra.aslot-int.dk" || !slices.Contains(c.Group.Members, c.AgentName) {
		t.Errorf("agent %q, group %v", c.AgentName, c.Group.Members)
	}
	if c.UpkeepServer.Address != "patch01.infra.aslot-int.dk:8443" {
		t.Errorf("address %q", c.UpkeepServer.Address)
	}
	steps := c.Jobs["patch"].Steps
	if len(steps) != 4 || len(steps[0].Run) != 3 || steps[0].Run[1][1] != "127.0.0.1:636" || len(steps[1].Run) != 1 ||
		steps[2].Reboot != RebootIfRequested {
		t.Fatalf("patch: %+v", steps)
	}
	if from, to := c.Jobs["patch"].LeaseSteps(); from != 1 || to != 4 {
		t.Errorf("the lease is held for steps %d to %d", from, to)
	}
	if from, to := c.Jobs["find-updates"].LeaseSteps(); from != 0 || to != 0 {
		t.Errorf("find-updates holds the lease for steps %d to %d", from, to)
	}
	if steps[1].Timeout.Duration != time.Hour || c.Jobs["find-updates"].Steps[0].Timeout.Duration != 5*time.Minute {
		t.Errorf("timeouts %v, %v", steps[1].Timeout, c.Jobs["find-updates"].Steps[0].Timeout)
	}
	if rt := steps[3].Retry; rt == nil || rt.Every.Duration != 30*time.Second || rt.For.Duration != time.Hour || steps[0].Retry != nil {
		t.Errorf("retry %+v", rt)
	}
	if c.Runs.Keep.Duration != 30*24*time.Hour || c.Runs.MaxOutput.Bytes != 5<<20 {
		t.Errorf("runs %+v", c.Runs)
	}
	if !c.Jobs["find-updates"].RemoteAllowed() {
		t.Error("find-updates isn't remote")
	}
}

// base is a small config that passes on machineFS.
const base = `version: 1
agent_name: web01.infra.example.com
upkeep_server: {name: patch01.infra.example.com}
jobs:
  check:
    steps:
      - name: list
        run: [/usr/libexec/upkeep/jobs/dnf-check]
  patch:
    steps:
      - name: pre-check
        run: [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]
      - name: patch
        lease: true
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: post-check
        lease: true
        run:
          - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]
          - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:80"]
        timeout: 2m
        retry: {every: 30s, for: 15m}
`

// The lines with the commands of base's steps list and patch.
const (
	dnfCheck = "        run: [/usr/libexec/upkeep/jobs/dnf-check]\n"
	dnfPatch = "        run: [/usr/libexec/upkeep/jobs/dnf-patch]\n"
	preCheck = `run: [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]`
)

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
	return checkOn(c, machineFS())
}

func TestBase(t *testing.T) {
	for _, y := range []string{base, base + group} {
		if r := checkYAML(t, y); !r.OK() || len(r.Warnings) > 0 {
			t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
		}
	}
}

// TestNoPeerCheck: without a look at the others, the lease alone doesn't keep the service up.
func TestNoPeerCheck(t *testing.T) {
	const check = `  peer_check: [[/usr/libexec/upkeep/checks/tcp, "{peer}:443"]]
`
	for with, want := range map[string]string{
		"":                   "group.peer_check: missing, so the agent takes this machine down without a look at whether the other members serve",
		"  peer_check: []\n": "", // none, on purpose
		"  peer_check: [[/usr/libexec/upkeep/checks/tcp, \"web02.infra.example.com:443\"]]\n": "group.peer_check[0]: doesn't say which member it checks",
	} {
		r := checkYAML(t, base+strings.Replace(group, check, with, 1))
		if want == "" && r.OK() && len(r.Warnings) == 0 {
			continue
		}
		if !r.OK() || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0].String(), want) {
			t.Errorf("with %q: problems %v, warnings %v; want %q", with, r.Problems, r.Warnings, want)
		}
	}
}

// TestStable: how long a step has to go on passing, and that only the closing check in a group does without being told.
func TestStable(t *testing.T) {
	for _, tc := range []struct {
		retry string
		group bool
		want  int
	}{
		{"", false, 1},
		{"", true, 3}, // 1m, every 30s
		{", stable: 0s", true, 1},
		{", stable: 2m", false, 5},
		{", stable: 31s", false, 3},
		{", stable: 10s", true, 2},
	} {
		y := strings.Replace(base, "retry: {every: 30s, for: 15m", "retry: {every: 30s, for: 15m"+tc.retry, 1)
		y = strings.Replace(y, preCheck, preCheck+"\n        timeout: 1m\n        retry: {every: 30s}", 1)
		if tc.group {
			y += group
		}
		r := checkYAML(t, y)
		if !r.OK() || len(r.Warnings) > 0 {
			t.Fatalf("%+v: problems %v, warnings %v", tc, r.Problems, r.Warnings)
		}
		steps := r.Config.Jobs["patch"].Steps
		if got := steps[len(steps)-1].Retry.Passes(); got != tc.want {
			t.Errorf("%+v: the closing check has to pass %d times", tc, got)
		}
		if got := steps[0].Retry.Passes(); got != 1 {
			t.Errorf("%+v: step %s has to pass %d times", tc, steps[0].Name, got)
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
		{"a job with nothing to do", dnfCheck, "", "jobs.check.steps[list]", "does nothing"},
		{"a job with no steps", "    steps:\n      - name: list\n" + dnfCheck, "    steps: []\n", "jobs.check", "no steps"},
		{"a job without steps", "    steps:\n      - name: list\n" + dnfCheck, "    remote: false\n", "jobs.check", "no steps"},
		{"a step with no name", "- name: list\n        run:", "- run:", "jobs.check.steps[0].name", "missing"},
		{"a capital in a step's name", "name: list", "name: List", "jobs.check.steps[0].name", "isn't a valid step name"},
		{"a space in a step's name", "name: list", "name: find updates", "jobs.check.steps[0].name", "isn't a valid step name"},
		{"a long step name", "name: list", "name: " + strings.Repeat("a", 33), "jobs.check.steps[0].name", "up to 31"},
		{"a step called none", "name: list", "name: none", "jobs.check.steps[0].name", "not none"},
		{"a name given twice", "name: post-check", "name: pre-check", "jobs.patch.steps[3].name",
			"pre-check is the name of an earlier step too"},
		{"run and reboot in one step", "        reboot: if_requested\n",
			"        reboot: if_requested\n        run: [/usr/libexec/upkeep/jobs/dnf-patch]\n", "jobs.patch.steps[reboot].reboot",
			"not both"},
		{"a reboot without the lease", "      - name: reboot\n        lease: true\n", "      - name: reboot\n",
			"jobs.patch.steps[reboot].lease", "a reboot takes the machine down"},
		{"a step without the lease between two with it", "      - name: reboot\n", "      - name: look\n" + dnfPatch + "      - name: reboot\n",
			"jobs.patch.steps[look].lease", "as the steps before and after it have"},
		{"if_requested with nothing to request it", "        run: [/usr/libexec/upkeep/jobs/dnf-check]\n",
			"        lease: true\n        reboot: if_requested\n", "jobs.check.steps[list].reboot", "needs an earlier step with run"},
		{"an unknown reboot", "reboot: if_requested", "reboot: sometimes", "jobs.patch.steps[reboot].reboot", "isn't known"},
		{"reboot: never", "reboot: if_requested", "reboot: never", "jobs.patch.steps[reboot].reboot", "use if_requested or always"},
		{"two reboots", "      - name: post-check\n", "      - name: again\n        lease: true\n        reboot: always\n" +
			"      - name: post-check\n", "jobs.patch.steps[again].reboot", "at most once, and step reboot does already"},
		{"a reboot's timeout", "reboot: if_requested", "reboot: if_requested\n        timeout: 10m",
			"jobs.patch.steps[reboot].timeout", "reboot_limit.boot_timeout"},
		{"a reboot's retry", "reboot: if_requested", "reboot: if_requested\n        retry: {every: 30s}",
			"jobs.patch.steps[reboot].retry", "isn't tried again"},
		{"a reboot's undo", "reboot: if_requested", "reboot: if_requested\n        undo: post-check",
			"jobs.patch.steps[reboot].undo", "can't be undone"},
		{"an undo that has the lease when its step doesn't", preCheck, preCheck + "\n        undo: post-check",
			"jobs.patch.steps[pre-check].undo", "post-check has lease: true and this step doesn't"},
		{"an undo that isn't a step", dnfPatch, dnfPatch + "        undo: post-chek\n", "jobs.patch.steps[patch].undo",
			"no step called post-chek; did you mean post-check?"},
		{"an undo that is nothing like a step", dnfPatch, dnfPatch + "        undo: unpause\n", "jobs.patch.steps[patch].undo",
			"no step called unpause; its steps are patch, post-check, pre-check, reboot"},
		{"an undo that comes first", dnfPatch, dnfPatch + "        undo: pre-check\n", "jobs.patch.steps[patch].undo",
			"has to be a later step"},
		{"its own undo", dnfPatch, dnfPatch + "        undo: patch\n", "jobs.patch.steps[patch].undo", "has to be a later step"},
		{"an undo that reboots", dnfPatch, dnfPatch + "        undo: reboot\n", "jobs.patch.steps[patch].undo", "is a reboot"},
		{"an undo outside the lease", "      - name: patch\n        lease: true\n" + dnfPatch + "      - name: reboot\n        lease: true\n" +
			"        reboot: if_requested\n      - name: post-check\n        lease: true\n",
			"      - name: patch\n        lease: true\n" + dnfPatch + "        undo: post-check\n      - name: post-check\n",
			"jobs.patch.steps[patch].undo", "post-check needs lease: true"},
		{"an undo after the point of no return", "      - name: reboot\n", "      - name: late\n        lease: true\n" + dnfPatch +
			"        undo: post-check\n      - name: reboot\n", "jobs.patch.steps[late].undo", "step patch is the point of no return"},
		{"a zero timeout", dnfCheck, dnfCheck + "        timeout: 0s\n", "jobs.check.steps[list].timeout", "longer than 0"},
		{"a relative program", "run: [/usr/libexec/upkeep/jobs/dnf-check]", "run: [dnf-check]", "jobs.check.steps[list].run",
			"isn't a clean absolute path"},
		{"a path with ..", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/../upkeep/jobs/dnf-check]", "jobs.check.steps[list].run", "isn't a clean absolute path"},
		{"a program that isn't there", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/apt-check]", "jobs.check.steps[list].run", "apt-check doesn't exist"},
		{"an empty command", "run: [/usr/libexec/upkeep/jobs/dnf-check]", "run: []", "jobs.check.steps[list].run",
			"an empty command"},
		{"an empty command in a list", `- [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:80"]`, "- []", "jobs.patch.steps[post-check].run[1]",
			"an empty command"},
		{"{peer} in a job", `"127.0.0.1:443"]`, `"{peer}:443"]`, "jobs.patch.steps[pre-check].run", "only replaced in group.peer_check"},
		{"{peer} in the second command", `"127.0.0.1:80"]`, `"{peer}:80"]`, "jobs.patch.steps[post-check].run[1]",
			"only replaced in group.peer_check"},
		{"a second command written as a string", preCheck, "run:\n          - /usr/libexec/upkeep/checks/ldap-search\n" +
			"          - /usr/libexec/upkeep/checks/tcp 127.0.0.1:443", "jobs.patch.steps[pre-check].run",
			"is a command written as a string, and here it is only an argument of /usr/libexec/upkeep/checks/ldap-search; to " +
				`run both, write a list of commands, each a list of its own: - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]`},
		{"a NUL", `"127.0.0.1:443"]`, `"127.0.0.1\0:443"]`, "jobs.patch.steps[pre-check].run", "NUL"},
		{"a zero retry", dnfPatch, dnfPatch + "        retry: {every: 0s}\n", "jobs.patch.steps[patch].retry.every", "too short"},
		{"giving up before retrying", dnfPatch, dnfPatch + "        retry: {every: 1m, for: 30s}\n",
			"jobs.patch.steps[patch].retry.for", "shorter than every"},
		{"well for weeks", dnfPatch, dnfPatch + "        retry: {every: 30s, for: 1h, stable: 1000h}\n",
			"jobs.patch.steps[patch].retry.stable", "1000h is too long; at most 1d"},
		{"well for longer than there are numbers", dnfPatch, dnfPatch + "        retry: {every: 1s, for: 1h, stable: 2562047h47m}\n",
			"jobs.patch.steps[patch].retry.stable", "is too long"},
		{"reconnecting backwards", "jobs:", "connection: {reconnect_min: 2m, reconnect_max: 1m}\njobs:",
			"connection.reconnect_max", "less than reconnect_min"},
		{"pinging too often", "jobs:", "connection: {keepalive: 5s}\njobs:", "connection.keepalive", "5s; it is from 10s to 1h"},
		{"reconnecting at once", "jobs:", "connection: {reconnect_min: 100ms}\njobs:", "connection.reconnect_min", "100ms; it is from 1s to 1h"},
		{"waiting for days", "jobs:", "connection: {reconnect_max: 25h}\njobs:", "connection.reconnect_max", "25h; it is from 1s to 1h"},
		{"a window without minutes", "jobs:", "reboot_limit: {window: 2-5}\njobs:", "reboot_limit.window",
			"isn't a window"},
		{"a server that may start it never and at times", "jobs:\n", "jobs:\n  x:\n    remote: false\n    remote_limit: {min_interval: 1h}\n    steps: [{name: a, " +
			preCheck + "}]\n", "jobs.x.remote_limit", "has no effect beside remote: false"},
		{"a server's window without minutes", "jobs:\n", "jobs:\n  x:\n    remote_limit: {window: 2-5}\n    steps: [{name: a, " + preCheck + "}]\n",
			"jobs.x.remote_limit.window", "isn't a window"},
		{"such a window beside the one for reboots", "jobs:\n", "reboot_limit: {window: \"02:00-05:00\"}\njobs:\n  x:\n    remote_limit: {window: 2-5}\n" +
			"    steps: [{name: a, " + preCheck + "}, {name: b, reboot: always, undo: none}]\n", "jobs.x.remote_limit.window", "isn't a window"},
		{"an interval longer than runs are kept", "jobs:\n", "jobs:\n  x:\n    remote_limit: {min_interval: 31d}\n    steps: [{name: a, " + preCheck + "}]\n",
			"jobs.x.remote_limit.min_interval", "31d is longer than runs.keep, 30d"},
		{"an empty window", "jobs:", "reboot_limit: {window: \"02:00-02:00\"}\njobs:", "reboot_limit.window",
			"starts and ends at the same time"},
		{"runs for minutes", "jobs:", "runs: {keep: 30m}\njobs:", "runs.keep", "30m is too short; at least 1d"},
		{"a tiny output limit", "jobs:", "runs: {max_output: 1KB}\njobs:", "runs.max_output", "too small"},
		{"a relative path", "jobs:", "metrics: {textfile: upkeep.prom}\njobs:", "metrics.textfile", "isn't a clean absolute path"},
		{"a NUL in a path", "jobs:", "metrics: {textfile: \"/run/upkeep\\0x.prom\"}\njobs:", "metrics.textfile", "NUL"},
		{"a certificate path with ..", "jobs:", "tls: {ca: /etc/upkeep/../upkeep/tls/ca.pem}\njobs:", "tls.ca",
			"isn't a clean absolute path"},
		{"a script whose interpreter others can write", "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/venv-job]", "jobs.check.steps[list].run",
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

func TestRebootLimit(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		limit string
		at    string
		up    time.Duration
		why   string
	}{
		{"", "14:00", 2 * time.Hour, ""},
		{"", "14:00", 2*time.Hour - time.Millisecond, "the machine has been up for 1h59m59s, and reboot_limit.min_uptime is 2h"},
		{"min_uptime: 0", "14:00", 0, ""},
		{"min_uptime: 1d", "14:00", 23 * time.Hour, "the machine has been up for 23h, and reboot_limit.min_uptime is 1d"},
		{`window: "02:00-05:00"`, "01:59", day, "it is 01:59 by this machine's clock, and reboot_limit.window is 02:00-05:00"},
		{`window: "02:00-05:00"`, "02:00", day, ""},
		{`window: "02:00-05:00"`, "04:59", day, ""},
		{`window: "02:00-05:00"`, "05:00", day, "it is 05:00 by this machine's clock, and reboot_limit.window is 02:00-05:00"},
		{`window: "02:00-05:00"`, "03:00", time.Hour, "the machine has been up for 1h, and reboot_limit.min_uptime is 2h"},
		{`window: "23:30-01:00"`, "23:29", day, "it is 23:29 by this machine's clock, and reboot_limit.window is 23:30-01:00"},
		{`window: "23:30-01:00"`, "23:30", day, ""},
		{`window: "23:30-01:00"`, "00:00", day, ""},
		{`window: "23:30-01:00"`, "01:00", day, "it is 01:00 by this machine's clock, and reboot_limit.window is 23:30-01:00"},
		{`window: "23:30-00:00"`, "23:59", day, ""},
		{`window: "23:30-00:00"`, "00:00", day, "it is 00:00 by this machine's clock, and reboot_limit.window is 23:30-00:00"},
	} {
		cfg, err := Parse([]byte("version: 1\nreboot_limit: {" + c.limit + "}\n"))
		if err != nil {
			t.Fatal(err)
		}
		now, err := time.ParseInLocation("15:04", c.at, time.FixedZone("", 9*60*60))
		if err != nil {
			t.Fatal(err)
		}
		if why := cfg.RebootLimit.WhyNot(now, c.up); why != c.why {
			t.Errorf("{%s} at %s, up for %s: %q, want %q", c.limit, c.at, c.up, why, c.why)
		}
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

// TestRunsAnother: a program that runs whatever it is given is refused, also through a link; the script's own path isn't.
func TestRunsAnother(t *testing.T) {
	m := machineFS()
	for _, p := range []string{"/usr/bin/python3.12", "/usr/bin/bash", "/usr/bin/env", "/usr/bin/busybox", "/usr/bin/systemd-run",
		"/usr/bin/perl", "/usr/bin/nice", "/usr/bin/shred", "/usr/bin/systemd-cat", "/opt/node/bin/node",
		"/usr/lib64/ld-linux-x86-64.so.2", "/usr/local/bin/python-backup", "/usr/local/bin/backup.sh"} {
		m.script(p, "\x7fELF")
	}
	m.script("/usr/bin/run-parts", "#!/usr/bin/bash\n").script("/usr/local/bin/time", "#!/usr/bin/bash\n")
	m.link("/usr/bin/python3", "python3.12").link("/usr/bin/sh", "bash").link("/usr/local/bin/run", "/usr/bin/env")
	m.link("/usr/bin/ash", "busybox").link("/usr/bin/df", "busybox")
	for prog, want := range map[string]string{
		"/usr/bin/python3": "runs whatever script it is given", "/usr/bin/python3.12": "runs whatever script it is given",
		"/usr/bin/sh": "runs whatever script it is given", "/usr/bin/bash": "runs whatever script it is given",
		"/usr/bin/ash": "runs whatever script it is given", "/usr/bin/perl": "runs whatever script it is given",
		"/usr/bin/env": "runs the program it is given", "/usr/local/bin/run": "runs the program it is given",
		"/usr/bin/busybox": "runs the program it is given", "/usr/bin/systemd-run": "runs the program it is given",
		"/usr/bin/nice": "runs the program it is given", "/usr/bin/run-parts": "runs the program it is given",
		"/usr/bin/systemd-cat": "runs the program it is given", "/opt/node/bin/node": "runs whatever script it is given",
		"/usr/lib64/ld-linux-x86-64.so.2": "runs the program it is given", "/usr/local/bin/time": "",
		"/usr/bin/df": "", "/usr/bin/shred": "", "/usr/local/bin/python-backup": "", "/usr/local/bin/backup.sh": "",
	} {
		c, err := Parse([]byte(strings.Replace(base, "[/usr/libexec/upkeep/jobs/dnf-check]", "["+prog+", /srv/x.py]", 1)))
		if err != nil {
			t.Fatal(err)
		}
		r := checkOn(c, m)
		switch {
		case want == "" && !r.OK():
			t.Errorf("%s: %v", prog, r.Problems)
		case want != "" && (len(r.Problems) != 1 || r.Problems[0].Field != "jobs.check.steps[list].run" || !strings.Contains(r.Problems[0].Msg, prog+" "+want)):
			t.Errorf("%s: got %v, want one problem with %q", prog, r.Problems, want)
		}
	}
}

// steps makes a config with one job of these steps, each written as flow YAML.
func steps(list ...string) string {
	return base[:strings.Index(base, "jobs:")] + "jobs:\n  job:\n    steps:\n      - " + strings.Join(list, "\n      - ") + "\n"
}

const (
	tcp    = `run: [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"]`
	patch  = "run: [/usr/libexec/upkeep/jobs/dnf-patch]"
	drain  = "run: [/usr/libexec/upkeep/jobs/k8s-drain]"
	back   = "run: [/usr/libexec/upkeep/jobs/k8s-uncordon]"
	again  = "timeout: 2m, retry: {every: 30s}"
	leased = "lease: true"
)

// TestSteps: jobs that pass, each with the warnings it gets.
func TestSteps(t *testing.T) {
	const noCheck, forgotten = "nothing checks this machine before the lease is given back", "runs after the lease is given back"
	type warnings map[string]string // by step
	for _, tc := range []struct {
		name, yaml string
		group      bool
		from, to   int // the steps with the lease
		noReturn   int
		closing    int
		warn       warnings
	}{
		{"drained, then patched", steps("{name: drain, lease: true, undo: uncordon, "+drain+"}", "{name: look, lease: true, undo: none, "+tcp+"}",
			"{name: patch, lease: true, "+patch+"}", "{name: reboot, lease: true, reboot: always}", "{name: uncordon, lease: true, "+back+", "+again+"}",
			"{name: post-check, lease: true, "+tcp+", "+again+"}", "{name: report, lease: false, "+tcp+"}"), true, 0, 6, 2, 5, nil},
		{"never with the lease", steps("{name: dump, " + patch + "}"), true, 0, 0, -1, -1, nil},
		{"a snapshot, on a single", steps("{name: snapshot, undo: remove, "+drain+"}", "{name: dump, "+patch+"}", "{name: remove, "+back+"}"), false, 0, 0, -1, -1, nil},
		{"a snapshot, in a group", steps("{name: snapshot, undo: remove, "+drain+"}", "{name: dump, "+patch+"}", "{name: remove, "+back+"}"), true, 0, 0, -1, -1,
			warnings{"snapshot": "give it and remove lease: true, or two members can be out at once; if it doesn't, lease: false"}},
		{"a snapshot, in a group, meant", steps("{name: snapshot, lease: false, undo: remove, "+drain+"}", "{name: remove, "+back+"}"), true, 0, 0, -1, -1, nil},
		{"a drain without the lease", steps("{name: drain, undo: uncordon, "+drain+"}", "{name: patch, lease: true, "+patch+"}",
			"{name: post-check, lease: true, "+tcp+", "+again+"}", "{name: uncordon, "+back+"}"), true, 1, 3, 1, 2,
			warnings{"drain": "has something to put back and runs without the lease"}},
		{"a drain without the lease, on a single", steps("{name: drain, undo: uncordon, "+drain+"}", "{name: patch, lease: true, "+patch+"}",
			"{name: post-check, lease: true, "+tcp+", "+again+"}", "{name: uncordon, "+back+"}"), false, 1, 3, 1, 2, warnings{"uncordon": forgotten}},
		{"everything can be put back", steps("{name: failover, lease: true, undo: failback, "+drain+"}", "{name: look, lease: true, undo: none, "+tcp+"}",
			"{name: failback, lease: true, undo: none, "+back+"}", "{name: post-check, lease: true, undo: none, "+tcp+", "+again+"}"), true, 0, 4, -1, 3, nil},
		{"it ends with putting things back", steps("{name: failover, lease: true, undo: failback, "+drain+"}", "{name: patch, lease: true, "+patch+"}",
			"{name: failback, lease: true, "+back+", "+again+"}"), true, 0, 3, 1, -1, warnings{"failback": noCheck}},
		{"nothing checks the reboot", steps("{name: patch, lease: true, "+patch+"}", "{name: reboot, lease: true, reboot: if_requested}"), true, 0, 2, 0, -1,
			warnings{"reboot": noCheck}},
		{"nothing checks the patch", steps("{name: patch, lease: true, " + patch + ", " + again + "}"), true, 0, 1, 0, -1, warnings{"patch": noCheck}},
		{"nothing checks the patch on a single", steps("{name: patch, lease: true, " + patch + ", " + again + "}"), false, 0, 1, 0, -1, warnings{"patch": noCheck}},
		{"the check comes after the lease", steps("{name: patch, lease: true, "+patch+"}", "{name: restart, lease: true, "+back+"}", "{name: post-check, "+tcp+"}"),
			true, 0, 2, 0, -1, warnings{"post-check": forgotten, "restart": "put a check after it"}},
		{"the last step with the lease has one try", steps("{name: patch, lease: true, "+patch+"}", "{name: restart, lease: true, "+back+"}"), true, 0, 2, 0, -1,
			warnings{"restart": "If it is a check, give it retry, such as {every: 30s, for: 1h}, and a timeout, such as 2m; otherwise put a check after it"}},
		{"a try that hangs uses up the time for tries", steps("{name: a, lease: false, "+tcp+", retry: {every: 30s}}", "{name: b, "+tcp+", timeout: 14m, retry: {every: 61s, for: 15m}}",
			"{name: c, "+tcp+", timeout: 14m, retry: {every: 1m, for: 15m}}"), true, 0, 0, -1, -1,
			warnings{"a": "isn't tried again if it hangs: one try may take 1h, its timeout, and retry starts none later than 1h after the step began", "b": "one try may take 14m"}},
		{"one try after a reboot", steps("{name: reboot, lease: true, reboot: always}", "{name: uncordon, lease: true, "+back+"}",
			"{name: post-check, lease: true, "+tcp+", "+again+"}"), true, 0, 3, 0, 2,
			warnings{"uncordon": "runs right after a reboot, when services may still be starting, and has one try"}},
		{"a patch without the lease", steps("{name: patch, "+patch+"}", "{name: reboot, lease: true, reboot: if_requested}", "{name: post-check, lease: true, "+tcp+", "+again+"}"),
			true, 1, 3, 1, 2, warnings{"reboot": "only steps without the lease can ask for this reboot"}},
		{"only a look at whether it needs a reboot", steps("{name: look, lease: false, "+tcp+"}", "{name: reboot, lease: true, reboot: if_requested}",
			"{name: post-check, lease: true, "+tcp+", "+again+"}"), true, 1, 3, 1, 2, nil},
		{"a second program on a line of its own", steps("{name: look, run: [/usr/libexec/upkeep/checks/tcp, /usr/libexec/upkeep/jobs/dnf-check]}"), true, 0, 0, -1, -1,
			warnings{"look": "/usr/libexec/upkeep/jobs/dnf-check is a program too, and here it is only an argument of /usr/libexec/upkeep/checks/tcp"}},
		{"a program as an option's value", steps("{name: look, run: [/usr/libexec/upkeep/checks/tcp, --use, \"/usr/libexec/upkeep/jobs/dnf-check -9\", -p, /usr/libexec/upkeep/jobs/dnf-check]}"),
			true, 0, 0, -1, -1, nil},
		{"an argument that others can write", steps("{name: look, run: [/usr/libexec/upkeep/checks/tcp, /opt/venv/bin/python]}"), true, 0, 0, -1, -1,
			warnings{"look": "If /usr/libexec/upkeep/checks/tcp runs it, it runs as root, and /opt/venv/bin/python: directory /opt/venv is writable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.group {
				tc.yaml += group
			}
			c, err := Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			j := c.Jobs["job"]
			if from, to := j.LeaseSteps(); from != tc.from || to != tc.to || j.NoReturn() != tc.noReturn || j.ClosingCheck() != tc.closing {
				t.Errorf("with the lease %d to %d, no return from %d, closing check %d; want %d to %d, %d, %d", from, to, j.NoReturn(), j.ClosingCheck(),
					tc.from, tc.to, tc.noReturn, tc.closing)
			}
			for i, s := range j.Steps {
				if why := j.WhyNotClosing(s.Name); (why == "") != (i == tc.closing) {
					t.Errorf("step %s isn't the closing check: %q", s.Name, why)
				}
			}
			r := checkOn(c, machineFS())
			wrong := 0
			if tc.group && tc.to > 0 && tc.closing < 0 { // a group's job without a closing check, and only that, is refused
				wrong = 1
			}
			if len(r.Problems) != wrong || len(r.Problems)+len(r.Warnings) != len(tc.warn) || wrong > 0 && !strings.HasSuffix(r.Problems[0].Msg, ". A job of a group needs such a check") {
				t.Fatalf("problems %v, warnings %v; want %d of both, and %d problems", r.Problems, r.Warnings, len(tc.warn), wrong)
			}
			for _, w := range append(r.Warnings, r.Problems...) {
				step := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(w.Field, ".run"), "jobs.job.steps["), "]")
				if want, ok := tc.warn[step]; !ok || !strings.Contains(w.Msg, want) {
					t.Errorf("%v; want %q", w, tc.warn)
				}
			}
		})
	}
}

func TestWhyNotClosing(t *testing.T) {
	const run, lease, retry = "run: [/x]", "lease: true, run: [/x]", "retry: {every: 30s}"
	for _, tc := range []struct{ steps, why string }{
		{"{name: check, " + lease + ", undo: none, " + retry + "}", ""},
		{"{name: patch, " + lease + "}, {name: check, " + lease + ", " + retry + "}", ""},
		{"{name: patch, " + lease + "}", "the job has no step check"},
		{"{name: patch, " + lease + "}, {name: check, " + run + ", " + retry + "}", "step check has no lease: true"},
		{"{name: check, " + lease + ", " + retry + "}, {name: patch, " + lease + "}", "step patch has the lease after step check"},
		{"{name: patch, " + lease + "}, {name: check, lease: true, reboot: always}", "step check is a reboot"},
		{"{name: drain, " + lease + ", undo: check}, {name: check, " + lease + ", " + retry + "}", "step check is the undo of step drain"},
		{"{name: patch, " + lease + "}, {name: check, " + lease + "}", "step check has no retry"},
		{"{name: check, " + lease + ", " + retry + "}", "step check is the point of no return, as no step before it has lease: true without an undo"},
	} {
		c, err := Parse([]byte("version: 1\nagent_name: a.example.com\nupkeep_server: {name: b.example.com}\njobs: {job: {steps: [" + tc.steps + "]}}\n"))
		if err != nil {
			t.Fatal(err)
		}
		if why := c.Jobs["job"].WhyNotClosing("check"); why != tc.why {
			t.Errorf("%s: %q", tc.steps, why)
		}
	}
}

// TestExamples checks the jobs that docs/agent.yaml shows in comments, for other machines.
func TestExamples(t *testing.T) {
	data, err := os.ReadFile("../../docs/agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(data), "\njobs:\n") // with the list of checks that some of them use
	examples := regexp.MustCompile(`(?m)^#   patch:\n(#    .*\n)+`).FindAllString(string(data), -1)
	if len(examples) != 3 {
		t.Errorf("found %d examples", len(examples))
	}
	for _, e := range examples {
		e = strings.ReplaceAll("\n"+e, "\n#", "\n")
		machine := machineFS()
		for _, p := range regexp.MustCompile(`/usr/local/[a-z/-]+|/usr/libexec/upkeep/[a-z0-9/-]+`).FindAllString(e, -1) {
			machine.script(p, "\x7fELF")
		}
		c, err := Parse([]byte(head + "\njobs:" + e + group))
		if err != nil {
			t.Fatalf("%v in%s", err, e)
		}
		if r := checkOn(c, machine); len(r.Problems) != 1 || len(r.Warnings) > 0 { // the one is that this machine isn't in that group
			t.Errorf("problems %v, warnings %v, in%s", r.Problems, r.Warnings, e)
		}
	}
}

// TestOneProblemPerMistake: a forgotten mark is told once.
func TestOneProblemPerMistake(t *testing.T) {
	for name, y := range map[string]string{
		"a reboot": strings.Replace(base, "      - name: reboot\n        lease: true\n", "      - name: reboot\n", 1),
		"an undo step": steps("{name: drain, lease: true, undo: uncordon, "+drain+"}", "{name: patch, lease: true, "+patch+"}", "{name: uncordon, "+back+"}",
			"{name: post-check, lease: true, "+tcp+"}"),
		"run and reboot": steps("{name: both, lease: true, reboot: always, "+patch+", timeout: 0s}", "{name: post-check, lease: true, "+tcp+", "+again+"}"),
	} {
		if r := checkYAML(t, y); len(r.Problems) != 1 {
			t.Errorf("%s: got %v, want one problem", name, r.Problems)
		}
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
	if p.Field != "jobs.patch.steps[pre-check].run" || !strings.Contains(p.Msg, "(and 2 more uses of it)") {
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
	r := checkOn(c, m)
	if !r.OK() || len(r.Warnings) != 1 || r.Warnings[0].Field != "tls.cert" {
		t.Fatalf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"empty", "", "empty"},
		{"an unknown key", base + "chek_timeout: 2m\n", "unknown key chek_timeout"},
		{"an unknown key in a step", strings.Replace(base, "reboot: if_requested", "reboots: if_requested", 1),
			"jobs.patch.steps[reboot]: unknown key reboots; did you mean reboot?"},
		{"a command as a string", strings.Replace(base, "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: /usr/libexec/upkeep/jobs/dnf-check --all", 1), "a string is never split into words"},
		{"a command as a string in a list", strings.Replace(base, preCheck, `run: ["/usr/libexec/upkeep/checks/tcp 127.0.0.1:443"]`, 1),
			`jobs.patch.steps[pre-check].run: a command is a list, the program and then its arguments, never a string: write it as ` +
				`[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:443"], and several commands as a list of such lists (line 12)`},
		{"commands written as strings, one per line", strings.Replace(base, preCheck,
			"run:\n          - /usr/libexec/upkeep/checks/tcp 127.0.0.1:636\n          - /usr/libexec/upkeep/checks/unit-active slapd.service", 1),
			`jobs.patch.steps[pre-check].run: a command is a list, the program and then its arguments, never a string: write it as ` +
				`[/usr/libexec/upkeep/checks/tcp, "127.0.0.1:636"]`},
		{"a command and a string", strings.Replace(base, preCheck,
			"run:\n          - [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:636\"]\n          - /usr/libexec/upkeep/checks/unit-active slapd.service", 1),
			"jobs.patch.steps[pre-check].run[1]: a command is a list"},
		{"a peer check that is one command", base + strings.Replace(group, `[[/usr/libexec/upkeep/checks/tcp, "{peer}:443"]]`,
			`[/usr/libexec/upkeep/checks/tcp, "{peer}:443"]`, 1),
			"group.peer_check: this is one command, and a list of commands is needed: write it as " +
				"- [/usr/libexec/upkeep/checks/tcp, \"{peer}:443\"]"},
		{"a typo with a list for its value", strings.Replace(base, dnfCheck,
			"        rnu: [/usr/libexec/upkeep/jobs/dnf-check]\n", 1), "jobs.check.steps[list]: unknown key rnu; did you mean run? (line 8)"},
		{"a command straight under the job", strings.Replace(base, "    steps:\n      - name: list\n"+dnfCheck,
			"    run: [/usr/libexec/upkeep/jobs/dnf-check]\n", 1), "jobs.check: unknown key run; it belongs to a step, in the list under steps (line 6)"},
		{"steps that aren't a list", strings.Replace(base, "    steps:\n      - name: list\n"+dnfCheck,
			"    steps:\n      list:\n"+dnfCheck, 1), "jobs.check.steps: expected a list of steps, each with a name and run or reboot, got keys and their values"},
		{"a retry that is a number", strings.Replace(base, "retry: {every: 30s, for: 15m}", "retry: 3", 1),
			"jobs.patch.steps[post-check].retry: expected how often to try again and for how long, such as {every: 30s, for: 1h}, got the number 3"},
		{"an empty undo", strings.Replace(base, dnfPatch, dnfPatch+"        undo: \"\"\n", 1),
			"jobs.patch.steps[patch].undo: is empty; give a value, or leave the key out"},
		{"an empty reboot", strings.Replace(base, "reboot: if_requested", `reboot: ""`, 1),
			"jobs.patch.steps[reboot].reboot: is empty; give a value, or leave the key out"},
		{"a typo in the second step of that name", strings.Replace(strings.Replace(base, "- name: patch", "- name: pre-check", 1), "lease: true", "leas: true", 1),
			"jobs.patch.steps[1]: unknown key leas"},
		{"an empty step", strings.Replace(base, "      - name: list\n"+dnfCheck, "      -\n", 1), "jobs.check.steps[0]: has no value"},
		{"a step that is a name", strings.Replace(base, "      - name: list\n"+dnfCheck, "      - list\n", 1),
			`jobs.check.steps[0]: expected a step: its keys, such as name and run, got "list"`},
		{"a list for the first key of a block", strings.Replace(base, "upkeep_server: {name: patch01.infra.example.com}",
			"upkeep_server:\n  name: [patch01.infra.example.com]", 1), "upkeep_server.name: expected a single value, got a list (line 4)"},
		{"an alias to a string where a command goes", "checks:\n  - &tcp [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n" +
			strings.Replace(base, "name: pre-check\n        "+preCheck, "name: pre-check\n        run: [*tcp, x]", 1),
			"jobs.patch.steps[pre-check].run[1]: a command is a list"},
		{"an alias that names no anchor", strings.Replace(base, preCheck, "run: *chekcs", 1), "line 12: the alias *chekcs names no anchor"},
		{"a merge key with a list", strings.Replace(base, "  check:\n    steps:", "  check:\n    <<: [x]\n    steps:", 1),
			"jobs.check: a merge key (<<) takes keys and their values, an alias of them, or a list of those (line 6)"},
		{"a key given twice beside a merge key", strings.Replace(mergeConfig, "    remote: false\n", "    remote: false\n    remote: false\n", 1),
			"jobs.again.remote: the key remote is given twice, here and on line 28 (line 29)"},
		{"two merge keys", strings.Replace(mergeConfig, "    <<: *check\n", "    <<: *check\n    <<: *check\n", 1),
			"jobs.again: a second merge key (<<), after the one on line 27; give one, with a list of what it merges: <<: [*a, *b] (line 28)"},
		{"a list in a merge list", strings.Replace(mergeConfig, "    <<: *check\n", "    <<: [[*check]]\n", 1),
			"jobs.again: a merge key (<<) takes keys and their values, an alias of them, or a list of those"},
		{"a list as a job's name", base + "  ? [x, y]\n  : {steps: []}\n", "jobs: a key is a single value, not a list or keys"},
		{"a job with no name", strings.Replace(base, "  check:\n", "  ~:\n", 1), "jobs: a key with no name; if you mean the text, quote it (line 5)"},
		{"a list as a key at the top", base + "? [x, y]\n: 1\n", "a key is a single value, not a list or keys"},
		{"a merge bringing in many keys many times", "upkeep_server: {name: x, <<: [&a {" + manyKeys(2000) + "}" +
			strings.Repeat(", *a", 100) + "]}\n", "more than 100000 values"},
		{"a job log, which is the journal", base + "paths: {log: /var/lib/upkeep/jobs.log}\n",
			"unknown key paths"},
		{"a required key with no value", strings.Replace(base, "version: 1", "version:", 1),
			"version: has no value; give one, such as 1 (line 1)"},
		{"a group with no members", base + "group:\n  name: web\n  members:\n", "group.members: has no value; give one, such as ["},
		{"a mapping in a command", strings.Replace(base, "run: [/usr/libexec/upkeep/jobs/dnf-check]",
			"run: [/usr/libexec/upkeep/jobs/dnf-check, {a: b}]", 1), "jobs.check.steps[list].run[1]: each part of a command is a single value"},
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
		{"not a boolean", strings.Replace(base, "lease: true", "lease: maybe", 1),
			`jobs.patch.steps[patch].lease: expected true or false, got "maybe"`},
		{"a job indented too little", strings.Replace(base, "  check:\n    steps:\n      - name: list\n"+dnfCheck, "  check:\n  - name: list\n", 1),
			"jobs.check: expected a job: its steps, under the key steps, got a list; is it indented one level too little?"},
		{"a typo in a step", strings.Replace(base, "lease: true", "leas: true", 1),
			"jobs.patch.steps[patch]: unknown key leas; did you mean lease? (line 14)"},
		{"a typo at the top", base + "check_timeot: 2m\n", "unknown key check_timeot; did you mean check_timeout?"},
		{"a key that is nothing like another", base + "colour: blue\n", "unknown key colour; the keys here are version, "},
		{"a tab", strings.Replace(base, dnfCheck, "\trun: [x]\n", 1),
			"line 8 has a tab; indent with spaces, never tabs"},
		{"an emptied group", base + "group:\n", "group: has no value; leave the key out for a single agent"},
		{"a run with no value", strings.Replace(base, preCheck, "run:", 1),
			"jobs.patch.steps[pre-check].run: has no value; give one, or leave the key out"},
		{"an empty job", strings.Replace(base, "  check:\n    steps:\n      - name: list\n"+dnfCheck, "  check:\n", 1),
			"jobs.check: has no value"},
		{"a part of a command that is nothing", strings.Replace(base, `"127.0.0.1:443"]`, `~]`, 1),
			"jobs.patch.steps[pre-check].run[1]: has no value; if you mean the text, quote it"},
		{"every problem at once", strings.Replace(strings.Replace(base, "lease: true", "leas: true", 1),
			"version: 1", "version: one", 1), "version: expected a number, got \"one\""},
		{"aliases inside aliases", "version: 1\nagent_name: web01.infra.example.com\nupkeep_server: {name: patch01.infra.example.com}\n" +
			"jobs:\n  a: &a {remote: false}\n" +
			"  b: &b {<<: [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]}\n" +
			"  c: &c {<<: [*b, *b, *b, *b, *b, *b, *b, *b, *b, *b]}\n" +
			"  d: &d {<<: [*c, *c, *c, *c, *c, *c, *c, *c, *c, *c]}\n" +
			"  e: &e {<<: [*d, *d, *d, *d, *d, *d, *d, *d, *d, *d]}\n" +
			"  f: &f {<<: [*e, *e, *e, *e, *e, *e, *e, *e, *e, *e]}\n" +
			"  g: &g {<<: [*f, *f, *f, *f, *f, *f, *f, *f, *f, *f]}\n", "more than 100000 values, with its aliases followed"},
		{"aliases inside a command", "checks:\n  - &c [" + strings.Repeat("a, ", 999) + "a]\n" +
			strings.Replace(base, preCheck, "run: ["+strings.Repeat("*c, ", 999)+"*c]", 1), "more than 100000 values"},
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
	for n, want := range map[int64]string{0: "0B", 1023: "1023B", 1024: "1KB", 1290: "1.3KB", 5 << 20: "5MB", 5<<20 - 1: "5MB", 1288490189: "1.2GB", 3 << 40: "3072GB"} {
		if got := (Size{Bytes: n}).About(); got != want {
			t.Errorf("about %d: %s, want %s", n, got, want)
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
		t.Fatal("another order hashes the same, and it decides which of two goes first")
	}
}

// mergeConfig gives a job its steps through a merge key, and a key of its own.
var mergeConfig = strings.Replace(base, "  check:\n", "  check: &check\n", 1) + `  again:
    <<: *check
    remote: false
`

func manyKeys(n int) string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%d: 1", i)
	}
	return strings.Join(keys, ", ")
}

func TestUnitDirs(t *testing.T) {
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{
		"/usr/local/bin": "/usr/local/bin is on the PATH every command gets",
		"/root":          "/root is every command's HOME",
	} {
		m := machineFS()
		m.add(dir, fakeEntry{mode: fs.ModeDir | fs.ModeSetgid | 0o775})
		r := checkOn(c, m)
		want = "directory " + dir + " is writable by its group (mode 2775); it must be writable by its owner only; " + want
		if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].String(), want) {
			t.Errorf("got %v, want one problem with %q", r.Problems, want)
		}
	}
}

// TestSocket checks where the agent listens for root, which is no setting either.
func TestSocket(t *testing.T) {
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	for why, change := range map[string]func(fakeFS){
		"directory /run/upkeep is writable by its group": func(m fakeFS) {
			m.add("/run/upkeep", fakeEntry{mode: fs.ModeDir | 0o775})
		},
		"is a symbolic link": func(m fakeFS) { m.link(Socket, "/run/other.sock") },
		"is a regular file":  func(m fakeFS) { m.add(Socket, fakeEntry{mode: 0o600}) },
	} {
		m := machineFS()
		change(m)
		r := checkOn(c, m)
		if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].String(), why) ||
			!strings.HasSuffix(r.Problems[0].String(), "; the agent makes its socket here, as root") {
			t.Errorf("%s: got %v", why, r.Problems)
		}
	}
	if _, err := Parse([]byte(base + "local_socket: /run/other.sock\n")); err == nil || !strings.Contains(err.Error(), "local_socket") {
		t.Errorf("a config that still sets it: %v", err)
	}
}

// TestStateDirectory checks where the agent keeps its files, which is no setting: it must be root's alone.
func TestStateDirectory(t *testing.T) {
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]fs.FileMode{StateDir: 0o775, RunsDir: 0o757} {
		m := machineFS()
		m.add(dir, fakeEntry{mode: fs.ModeDir | mode})
		r := checkOn(c, m)
		if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].String(), "directory "+dir+" is writable by ") ||
			!strings.HasSuffix(r.Problems[0].String(), "; the agent keeps its files here, as root") {
			t.Errorf("%s with mode %o: got %v", dir, mode, r.Problems)
		}
	}
	m := machineFS()
	m.add(StateDir, fakeEntry{mode: 0o600})
	if r := checkOn(c, m); len(r.Problems) != 1 {
		t.Errorf("a file at %s: got %v", StateDir, r.Problems)
	}
}

// TestInstalledConfig: the agent can't use a config that others can write or replace. A copy elsewhere, such as the one
// a deployment tool checks, may be where others can write, and whose it is only gives a warning.
func TestInstalledConfig(t *testing.T) {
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
	says := func(all []Problem, what string) bool {
		return slices.ContainsFunc(all, func(p Problem) bool { return strings.Contains(p.Msg, what) })
	}
	const directory, file = "it must be writable by its owner only; whoever can write there can replace the config",
		"the agent refuses to start with a config that root doesn't own or that others can write"
	for _, installed := range []bool{true, false} {
		installedPath = "/etc/upkeep/agent.yaml"
		if installed {
			installedPath = path
		}
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		if r := CheckFile(path, f); says(r.Problems, directory) != installed || says(r.Warnings, directory) {
			t.Errorf("the directory, installed %v: %v, warnings %v", installed, r.Problems, r.Warnings)
		}
		if err := os.Chmod(path, 0o666); err != nil {
			t.Fatal(err)
		}
		if r := CheckFile(path, f); says(r.Problems, file) != installed || says(r.Warnings, file) == installed {
			t.Errorf("the file, installed %v: %v, warnings %v", installed, r.Problems, r.Warnings)
		}
	}
}

// TestRunShapes: run is one command, or a list of commands; both may come through an alias.
func TestRunShapes(t *testing.T) {
	const anchors = "checks:\n  - &tcp [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n"
	for run, want := range map[string]int{
		"[/usr/libexec/upkeep/checks/tcp, x]": 1, "[[/usr/libexec/upkeep/checks/tcp, x]]": 1, "*tcp": 1, "[*tcp]": 1, "[*tcp, *tcp]": 2,
		"[[/usr/libexec/upkeep/checks/tcp, x], *tcp, [/usr/libexec/upkeep/jobs/dnf-check]]": 3, "[*tcp, []]": 2,
	} {
		c, err := Parse([]byte(anchors + strings.Replace(base, preCheck, "run: "+run, 1)))
		if err != nil {
			t.Errorf("%s: %v", run, err)
		} else if got := c.Jobs["patch"].Steps[0].Run; len(got) != want || got[0][0] != "/usr/libexec/upkeep/checks/tcp" {
			t.Errorf("%s: got %v, want %d commands", run, got, want)
		}
	}
}

func TestMerge(t *testing.T) {
	c, err := Parse([]byte(mergeConfig))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Jobs["again"]; got == nil || len(got.Steps) != 1 || got.Steps[0].Run[0][0] != "/usr/libexec/upkeep/jobs/dnf-check" ||
		got.RemoteAllowed() {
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
		base + "  ? [x, y]\n  : {steps: []}\n",
		strings.Replace(base, "  check:\n", "  ~:\n", 1),
	} {
		f.Add([]byte(seed))
	}
	f.Add([]byte("checks:\n  - &tcp [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n" + base + "  x:\n    steps:\n      - {name: x, run: [*tcp, *tcp]}\n"))
	f.Add([]byte("checks: &all\n  - [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:443\"]\n" + base + "  x:\n    steps:\n      - {name: x, run: *all}\n"))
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
