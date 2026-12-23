package agent

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
# HELP upkeep_blocked_since_timestamp_seconds Since when a run of the job has blocked the agent, or 0 while none does.
# TYPE upkeep_blocked_since_timestamp_seconds gauge
upkeep_blocked_since_timestamp_seconds{upkeep_job="k3s"} 0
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
# HELP upkeep_certificate_expiry_timestamp_seconds When the certificate of this use, as the program has it now, expires.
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

// A job that blocked the agent and is in its config no more is said to be unblocked, once it is.
func TestMetricsOfAGoneBlock(t *testing.T) {
	m := sampleMetrics()
	g := m.gauges()
	g.Jobs = nil
	m.gauges = func() jobs.Gauges { return g }
	for _, since := range []string{"1797584400.5", "0"} {
		if want := `upkeep_blocked_since_timestamp_seconds{upkeep_job="patch"} ` + since + "\n"; !strings.Contains(string(m.render()), want) {
			t.Errorf("no %q in\n%s", want, m.render())
		}
		g.Blocked = nil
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

// The log says once that the metrics can't be written, and once that they can again.
func TestMetricsLogOnce(t *testing.T) {
	var log bytes.Buffer
	m := sampleMetrics()
	m.log = slog.New(slog.NewTextHandler(&log, nil))
	for _, err := range []error{errors.New("no room"), errors.New("no room"), nil, nil} {
		m.write = func([]byte) error { return err }
		m.update()
		want := ""
		if err != nil {
			want = "no room"
		}
		if got := m.why(); got != want {
			t.Errorf("status gets %q", got)
		}
	}
	if n := strings.Count(log.String(), "can't write its metrics"); n != 1 {
		t.Errorf("%d times that it can't:\n%s", n, log.String())
	}
	if n := strings.Count(log.String(), "writes its metrics again"); n != 1 {
		t.Errorf("%d times that it can again:\n%s", n, log.String())
	}
}

// The file for upkeep-metrics: only its group may read it, its directory is made once and stays the same one, and
// without the group there is none that anybody else could read.
func TestWriteMetrics(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077)) // as the agent's
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Skip(err)
	}
	dir := filepath.Join(t.TempDir(), "upkeep-metrics")
	path := filepath.Join(dir, "metrics")
	if err := writeMetrics(path, "no-such-group", []byte("a 1\n")); err == nil || !strings.Contains(err.Error(), "there is no group no-such-group") {
		t.Errorf("without its group: %v", err)
	}
	if _, err := os.Lstat(dir); err == nil {
		t.Error("without its group there is a directory")
	}
	var was os.FileInfo
	for _, text := range []string{"a 1\n", "b 2\n"} {
		if err := writeMetrics(path, g.Name, []byte(text)); err != nil {
			t.Fatal(err)
		}
		d, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if d.Mode() != os.ModeDir|0o750 || f.Mode() != 0o640 {
			t.Errorf("modes %s and %s", d.Mode(), f.Mode())
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != text {
			t.Errorf("%q, %v", b, err)
		}
		if was != nil && !os.SameFile(was, d) {
			t.Error("the directory is another one")
		}
		was = d
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("left in the directory: %v, %v", entries, err)
	}
}
