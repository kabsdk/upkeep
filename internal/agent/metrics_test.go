package agent

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

var at = time.Date(2026, 12, 18, 10, 0, 0, 500_000_000, time.UTC)

// sampleMetrics are the metrics of an agent in a group that has everything to say at once. UPKEEP_METRICS_SAMPLE names a
// file to write them to: the alerts' test checks them with promtool.
func sampleMetrics() *metrics {
	g := jobs.Gauges{
		Blocked: []jobs.Block{{Run: runner.RunID{Job: "patch", Number: 7}, Since: at.Add(-time.Hour)}},
		Jobs: map[string]jobs.Dates{
			"patch": {Known: at.Add(-30 * 24 * time.Hour), Succeeded: at.Add(-2 * 24 * time.Hour)},
			"k3s":   {Known: at.Add(-24 * time.Hour)},
		},
		Reboot: &jobs.PendingReboot{Run: runner.RunID{Job: "patch", Number: 6}, Step: "patch", Since: at.Add(-4 * 24 * time.Hour)},
		Step:   &jobs.StepGauge{Job: "k3s", Step: "drain", Since: at.Add(-time.Minute), Limit: 7*time.Minute + 30*time.Second},
		Group:  "web",
		Lease:  &lease.Lease{Run: runner.RunID{Job: "k3s", Number: 2}, Since: at.Add(-2 * time.Minute)},
		Noted:  []jobs.Other{{Member: "web02.example.com", Lease: lease.Lease{Run: runner.RunID{Job: "patch", Number: 3}, Since: at.Add(-3 * time.Hour)}}},
	}
	return &metrics{now: func() time.Time { return at }, gauges: func() jobs.Gauges { return g },
		connection: func() Connection { return Connection{Up: true, Since: at.Add(-5 * time.Minute)} },
		lost:       func() int { return 3 },
		fixed: fixed{agent: "web01.example.com", version: "0.8.0", group: "web", block: "0123456789ab", server: "upkeep.example.com",
			expiry: map[string]time.Time{"connection": at.AddDate(1, 0, 0), "lease": at.AddDate(1, 0, 0), "ca": at.AddDate(10, 0, 0)}}}
}

func TestMetricsText(t *testing.T) {
	got := string(sampleMetrics().render())
	want := `# HELP upkeep_agent_info The agent, its version, its server, and its group with the first 12 characters of the group block's hash.
# TYPE upkeep_agent_info gauge
upkeep_agent_info{agent="web01.example.com",version="0.8.0",server="upkeep.example.com",group="web",block="0123456789ab"} 1
# HELP upkeep_agent_written_timestamp_seconds When the agent wrote this file. It writes it every 30 seconds.
# TYPE upkeep_agent_written_timestamp_seconds gauge
upkeep_agent_written_timestamp_seconds 1797588000.5
# HELP upkeep_blocked_since_timestamp_seconds Since when a run of the job has blocked the agent, while it does.
# TYPE upkeep_blocked_since_timestamp_seconds gauge
upkeep_blocked_since_timestamp_seconds{upkeep_job="patch"} 1797584400.5
# HELP upkeep_job_last_success_timestamp_seconds When the job's last run that succeeded, or had nothing to do, ended.
# TYPE upkeep_job_last_success_timestamp_seconds gauge
upkeep_job_last_success_timestamp_seconds{upkeep_job="patch"} 1797415200.5
# HELP upkeep_job_known_since_timestamp_seconds When the agent first had the job in its config.
# TYPE upkeep_job_known_since_timestamp_seconds gauge
upkeep_job_known_since_timestamp_seconds{upkeep_job="k3s"} 1797501600.5
upkeep_job_known_since_timestamp_seconds{upkeep_job="patch"} 1794996000.5
# HELP upkeep_reboot_pending_since_timestamp_seconds Since when the machine needs a reboot that the step of the job asked for.
# TYPE upkeep_reboot_pending_since_timestamp_seconds gauge
upkeep_reboot_pending_since_timestamp_seconds{upkeep_job="patch",step="patch"} 1797242400.5
# HELP upkeep_step_started_timestamp_seconds When the step that runs now began.
# TYPE upkeep_step_started_timestamp_seconds gauge
upkeep_step_started_timestamp_seconds{upkeep_job="k3s",step="drain"} 1797587940.5
# HELP upkeep_step_limit_seconds The longest that the step that runs now can take, by its timeout and retry.
# TYPE upkeep_step_limit_seconds gauge
upkeep_step_limit_seconds{upkeep_job="k3s",step="drain"} 450
# HELP upkeep_lease_since_timestamp_seconds When this machine asked for the lease that it has.
# TYPE upkeep_lease_since_timestamp_seconds gauge
upkeep_lease_since_timestamp_seconds{group="web",upkeep_job="k3s"} 1797587880.5
# HELP upkeep_lease_noted_since_timestamp_seconds Since when the member has the lease that this machine said yes to, and hasn't heard is over.
# TYPE upkeep_lease_noted_since_timestamp_seconds gauge
upkeep_lease_noted_since_timestamp_seconds{group="web",member="web02.example.com"} 1797577200.5
# HELP upkeep_connected 1 while the agent is connected to the Upkeep server, 0 when it isn't.
# TYPE upkeep_connected gauge
upkeep_connected{server="upkeep.example.com"} 1
# HELP upkeep_connected_changed_timestamp_seconds When the agent was last connected or cut off.
# TYPE upkeep_connected_changed_timestamp_seconds gauge
upkeep_connected_changed_timestamp_seconds{server="upkeep.example.com"} 1797587700.5
# HELP upkeep_connection_lost_total How many times the agent was cut off from the Upkeep server since it started.
# TYPE upkeep_connection_lost_total counter
upkeep_connection_lost_total{server="upkeep.example.com"} 3
# HELP upkeep_certificate_expiry_timestamp_seconds When the certificate of this use, which the program read when it started, expires.
# TYPE upkeep_certificate_expiry_timestamp_seconds gauge
upkeep_certificate_expiry_timestamp_seconds{use="ca"} 2113207200.5
upkeep_certificate_expiry_timestamp_seconds{use="connection"} 1829124000.5
upkeep_certificate_expiry_timestamp_seconds{use="lease"} 1829124000.5
`
	if got != want {
		t.Errorf("got\n%s", got)
	}
	if path := os.Getenv("UPKEEP_METRICS_SAMPLE"); path != "" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A single that is idle, not connected and has no certificates yet says only what is so.
func TestMetricsOfAnIdleSingle(t *testing.T) {
	m := &metrics{now: func() time.Time { return at }, gauges: func() jobs.Gauges { return jobs.Gauges{} },
		connection: func() Connection { return Connection{Why: "no", Since: at} }, lost: func() int { return 0 },
		fixed: fixed{agent: "app01.example.com", version: "0.8.0", server: `up"ke\ep`}}
	got := string(m.render())
	for _, want := range []string{
		`upkeep_agent_info{agent="app01.example.com",version="0.8.0",server="up\"ke\\ep",group="",block=""} 1` + "\n",
		`upkeep_connected{server="up\"ke\\ep"} 0` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	for _, not := range []string{"blocked", "job_", "step", "lease", "certificate", "reboot"} {
		if strings.Contains(got, not) {
			t.Errorf("%q in\n%s", not, got)
		}
	}
}

// testFiles checks files as the agent does, below dir, with this test's user in root's place.
func testFiles(dir string) agentconfig.Files {
	return agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir}
}

func TestWriteTextfile(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077)) // as the agent's
	top := t.TempDir()
	dir := filepath.Join(top, "textfile")
	path := filepath.Join(dir, "upkeep.prom")
	f := testFiles(top)
	mode := func(p string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode()
	}
	content := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if err := writeTextfile(f, path, []byte("a 1\n")); err == nil || !strings.Contains(err.Error(), "textfile") {
		t.Errorf("without its directory: %v", err)
	}

	// Nobody but its owner may write to node_exporter's directory: others could put their own file in the agent's place.
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := writeTextfile(f, path, []byte("a 1\n")); err == nil || !strings.Contains(err.Error(), "writable by") {
		t.Errorf("in a directory that others may write to: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTextfile(f, path, []byte("a 1\n")); err != nil || content() != "a 1\n" || mode(path) != 0o644 {
		t.Errorf("first: %v, %q, %s", err, content(), mode(path))
	}

	// A link where the file or the agent's new file goes is replaced, and what it points to is left alone.
	target := filepath.Join(top, "shadow")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{path, filepath.Join(dir, ".upkeep.prom.new")} {
		os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := writeTextfile(f, path, []byte("b 2\n")); err != nil || content() != "b 2\n" || mode(path) != 0o644 {
			t.Errorf("with a link at %s: %v, %q, %s", link, err, content(), mode(path))
		}
		if b, err := os.ReadFile(target); err != nil || string(b) != "secret" || mode(target) != 0o600 {
			t.Errorf("with a link at %s, its target: %q, %v", link, b, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("left in the directory: %v, %v", entries, err)
	}

	// A directory above it that others may write to could lead anywhere: the agent doesn't write then.
	if err := os.Chmod(top, 0o777); err != nil {
		t.Fatal(err)
	}
	err := writeTextfile(f, path, []byte("c 3\n"))
	if err == nil || !strings.Contains(err.Error(), "writable by") || content() != "b 2\n" {
		t.Errorf("under a directory that others may write to: %v, %q", err, content())
	}
	os.Chmod(top, 0o700)

	// The directory may be a link that root made.
	other := filepath.Join(top, "elsewhere")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(top, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := writeTextfile(f, filepath.Join(top, "linked", "upkeep.prom"), []byte("d 4\n")); err != nil {
		t.Errorf("through a link: %v", err)
	} else if b, err := os.ReadFile(filepath.Join(other, "upkeep.prom")); err != nil || string(b) != "d 4\n" {
		t.Errorf("through a link: %q, %v", b, err)
	}

	// The file's place is a directory.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTextfile(f, path, []byte("e 5\n")); err == nil {
		t.Error("over a directory: no error")
	}
	if _, err := os.Lstat(filepath.Join(dir, ".upkeep.prom.new")); err == nil {
		t.Error("the new file is left behind")
	}
}

// The walk to the directory never follows a link, though MetricsDir allowed one: it may have been put there since.
func TestOpenNoLinks(t *testing.T) {
	top := t.TempDir()
	if err := os.Mkdir(filepath.Join(top, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(top, "real"), filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	d, err := openNoLinks(filepath.Join(top, "real"))
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(d)
	for _, p := range []string{filepath.Join(top, "link"), filepath.Join(top, "link", ".")} {
		if _, err := openNoLinks(p); err == nil || !strings.Contains(err.Error(), "isn't a directory any more") {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// When the config names another file, or none, the agent removes the one it wrote before: only a regular file.
func TestTidyTextfile(t *testing.T) {
	top := t.TempDir()
	state, dir := filepath.Join(top, "upkeep"), filepath.Join(top, "textfile")
	for _, d := range []string{state, dir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := testFiles(top)
	var log bytes.Buffer
	l := slog.New(slog.NewTextHandler(&log, nil))
	one, two := filepath.Join(dir, "one.prom"), filepath.Join(dir, "two.prom")
	there := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	written := func() string {
		b, _ := os.ReadFile(filepath.Join(state, "metrics.json"))
		return string(b)
	}

	tidyTextfile(f, state, one, l)
	if !strings.Contains(written(), one) {
		t.Fatalf("not noted: %q", written())
	}
	for _, p := range []string{one, two} {
		if err := writeTextfile(f, p, []byte("a 1\n")); err != nil {
			t.Fatal(err)
		}
	}
	tidyTextfile(f, state, one, l) // the same: nothing changes
	if !there(one) || !there(two) {
		t.Error("removed with the same config")
	}
	tidyTextfile(f, state, two, l)
	if there(one) || !there(two) || !strings.Contains(written(), two) {
		t.Errorf("moved: %t %t %q", there(one), there(two), written())
	}

	// A link in the old one's place stays, and so does what it points to.
	if err := os.Symlink(filepath.Join(state, "metrics.json"), one); err != nil {
		t.Fatal(err)
	}
	tidyTextfile(f, state, one, l)
	tidyTextfile(f, state, two, l)
	if !there(one) || !strings.Contains(log.String(), "isn't a regular file, so the agent leaves it") {
		t.Errorf("the link: %t\n%s", there(one), log.String())
	}

	// Metrics turned off.
	tidyTextfile(f, state, "", l)
	if there(two) || there(filepath.Join(state, "metrics.json")) {
		t.Errorf("turned off: %t %q", there(two), written())
	}
	tidyTextfile(f, state, "", l) // and again: nothing to do

	// The old one's directory is gone.
	tidyTextfile(f, state, filepath.Join(top, "gone", "x.prom"), l)
	tidyTextfile(f, state, two, l)
	if n := strings.Count(log.String(), "the agent removed"); strings.Contains(log.String(), "gone") || n != 2 {
		t.Errorf("a directory that is gone, %d removed:\n%s", n, log.String())
	}
}

// The log says once that the metrics can't be written, and once that they can again.
func TestMetricsLogOnce(t *testing.T) {
	top := t.TempDir()
	var log bytes.Buffer
	m := sampleMetrics()
	m.files, m.path, m.log = testFiles(top), filepath.Join(top, "textfile", "upkeep.prom"), slog.New(slog.NewTextHandler(&log, nil))
	m.write()
	m.write()
	if err := os.Mkdir(filepath.Join(top, "textfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.write()
	m.write()
	if n := strings.Count(log.String(), "can't write its metrics"); n != 1 {
		t.Errorf("%d times that it can't:\n%s", n, log.String())
	}
	if n := strings.Count(log.String(), "writes its metrics again"); n != 1 {
		t.Errorf("%d times that it can again:\n%s", n, log.String())
	}
	if _, err := os.Stat(m.path); err != nil {
		t.Error(err)
	}
}
