package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// metricsServer is a server with three schedules, of which one is blocked and one paused, as the metrics see it.
func metricsServer(now func() time.Time, log *slog.Logger) *Server {
	sch := newScheduler(nil, NewMemoryStore(), log, now, time.UTC)
	sch.doc = Document{Revision: 3, Schedules: []Schedule{{Name: "lb-nightly", Job: "patch"}, {Name: "backup", Job: "backup"},
		{Name: "ldap", Job: "patch"}}}
	sch.states = map[string]*schedState{"lb-nightly": {Blocked: &Block{At: 1797584400500, Run: 4,
		Failed: []Failure{{Agent: "lb01.example.com", Why: "patch-3 failed"}, {Agent: "lb02.example.com", Why: "lost"}}}},
		"ldap": {Paused: &Action{}}}
	return &Server{cfg: &Config{Name: "upkeep.example.com"}, log: log, now: now, sched: sch, metricsPoke: make(chan struct{}, 1),
		cert: tls.Certificate{Leaf: &x509.Certificate{NotAfter: time.UnixMilli(1829124000000)}}}
}

// The metrics' text, which make alerts-test checks with promtool, from the file that UPKEEP_SERVER_METRICS_SAMPLE names.
func TestServerMetricsText(t *testing.T) {
	s := metricsServer(func() time.Time { return time.UnixMilli(1797588000500) }, slog.New(slog.DiscardHandler))
	got := string(s.metrics())
	want := `# HELP upkeep_server_written_timestamp_seconds When the Upkeep server wrote this file. It writes it every 30 seconds.
# TYPE upkeep_server_written_timestamp_seconds gauge
upkeep_server_written_timestamp_seconds{server="upkeep.example.com"} 1797588000.5
# HELP upkeep_schedule_blocked_since_timestamp_seconds Since when a failure has blocked the schedule, for each agent that its job has to succeed on first.
# TYPE upkeep_schedule_blocked_since_timestamp_seconds gauge
upkeep_schedule_blocked_since_timestamp_seconds{server="upkeep.example.com",schedule="lb-nightly",upkeep_job="patch",agent="lb01.example.com"} 1797584400.5
upkeep_schedule_blocked_since_timestamp_seconds{server="upkeep.example.com",schedule="lb-nightly",upkeep_job="patch",agent="lb02.example.com"} 1797584400.5
# HELP upkeep_certificate_expiry_timestamp_seconds When the certificate of this use, which the program read when it started, expires.
# TYPE upkeep_certificate_expiry_timestamp_seconds gauge
upkeep_certificate_expiry_timestamp_seconds{use="server"} 1829124000
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if p := os.Getenv("UPKEEP_SERVER_METRICS_SAMPLE"); p != "" {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The file is written at the start, soon after a change and every 30 seconds, for node_exporter to read; a file that can't
// be written is logged once for each new reason.
func TestWriteMetrics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		l := &logs{}
		s := metricsServer(time.Now, slog.New(slog.NewTextHandler(l, nil)))
		s.metricsFile = filepath.Join(dir, "upkeep-server.prom")
		ctx, stop := context.WithCancel(context.Background())
		go s.writeMetrics(ctx)
		synctest.Wait()
		read := func() string {
			t.Helper()
			fi, err := os.Stat(s.metricsFile)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o644 {
				t.Errorf("mode %04o, and node_exporter isn't the server's user", fi.Mode().Perm())
			}
			data, _ := os.ReadFile(s.metricsFile)
			return string(data)
		}
		if got := read(); !strings.Contains(got, `schedule="lb-nightly"`) || !strings.Contains(got, " 946684800\n") {
			t.Errorf("at the start:\n%s", got)
		}

		s.sched.mu.Lock()
		s.sched.states["lb-nightly"].Blocked = nil
		s.sched.mu.Unlock()
		s.metricsChanged()
		synctest.Wait()
		if got := read(); strings.Contains(got, "upkeep_schedule_blocked") {
			t.Errorf("after the block ended:\n%s", got)
		}

		time.Sleep(metricsEvery)
		synctest.Wait()
		if got := read(); !strings.Contains(got, " 946684830\n") {
			t.Errorf("30 seconds later:\n%s", got)
		}
		if _, err := os.Stat(s.metricsFile + ".tmp"); err == nil {
			t.Error("the new file was left beside it")
		}

		// The directory goes: one warning, however often it fails, and one line when it works again.
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * metricsEvery)
		synctest.Wait()
		if n := strings.Count(l.String(), "the server can't write its metrics"); n != 1 {
			t.Errorf("%d warnings:\n%s", n, l)
		}
		if !strings.Contains(l.String(), "isn't there. The server's unit makes it (RuntimeDirectory=upkeep-server)") {
			t.Errorf("not said what to do:\n%s", l)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		time.Sleep(metricsEvery)
		synctest.Wait()
		if !strings.Contains(l.String(), "the server writes its metrics again") {
			t.Errorf("not said that it works again:\n%s", l)
		}
		stop()
		synctest.Wait()
	})
}
