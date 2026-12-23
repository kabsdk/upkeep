package server

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/promtext"
)

// MetricsFile is where the server writes its metrics for node_exporter's textfile collector (decision 45): in the
// directory that its unit makes, RuntimeDirectory=upkeep-server, which node_exporter on the machine reads as well as its
// own. The unit keeps it when the server stops, so that the file's time says so.
const MetricsFile = "/run/upkeep-server/upkeep-server.prom"

// UseMetricsFile has the server write its metrics to path, MetricsFile for the service, from when it serves. Without it,
// as in tests, it writes none.
func (s *Server) UseMetricsFile(path string) { s.metricsFile = path }

// metricsEvery is how often the server writes its metrics when nothing happens.
const metricsEvery = 30 * time.Second

// writeMetrics writes the server's metrics when it starts, soon after a schedule's state changes, and every
// metricsEvery, until ctx ends. A file that stops changing says that the server has stopped. Nothing reads them back:
// they change nothing that the server does. It logs why it can't write them, once for each new reason.
func (s *Server) writeMetrics(ctx context.Context) {
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	failed := ""
	for {
		why := ""
		if err := durable.WriteReadable(s.metricsFile, s.metrics()); errors.Is(err, fs.ErrNotExist) {
			why = err.Error() + "; " + filepath.Dir(s.metricsFile) + " isn't there. The server's unit makes it " +
				"(RuntimeDirectory=upkeep-server). An older unit in /etc/systemd/system is used instead of the package's: remove " +
				"it, then systemctl daemon-reload, and restart upkeep-server"
		} else if err != nil {
			why = err.Error()
		}
		switch {
		case why == failed:
		case why != "":
			s.log.Warn("the server can't write its metrics: "+why, "file", s.metricsFile)
		default:
			s.log.Info("the server writes its metrics again", "file", s.metricsFile)
		}
		failed = why
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.metricsPoke:
		}
	}
}

// metricsChanged asks for the metrics to be written soon. It never waits, so the scheduler calls it with its lock held.
func (s *Server) metricsChanged() {
	select {
	case s.metricsPoke <- struct{}{}:
	default:
	}
}

// metrics is the file's content. Like the agent's, it has no reasons, runs or people in it, as it is 0644 for
// node_exporter: which run blocked a schedule, and why, is for upkeepctl schedules. Agents' names are in every agent's
// file already.
func (s *Server) metrics() []byte {
	var b promtext.Builder
	b.Gauge("upkeep_server_written_timestamp_seconds", "When the Upkeep server wrote this file. It writes it every 30 seconds.",
		promtext.Labels("server", s.cfg.Name)+" "+promtext.Seconds(s.now()))
	var blocked []string
	for _, x := range s.sched.blocked() {
		blocked = append(blocked, promtext.Labels("server", s.cfg.Name, "schedule", x.schedule, "upkeep_job", x.job, "agent",
			x.agent)+" "+promtext.Seconds(x.since))
	}
	b.Gauge("upkeep_schedule_blocked_since_timestamp_seconds",
		"Since when a failure has blocked the schedule, for each agent that its job has to succeed on first.", blocked...)
	certs := []string{promtext.Labels("use", "server") + " " + promtext.Seconds(s.cert.Leaf.NotAfter)}
	s.mu.Lock()
	if s.people != nil {
		certs = append(certs, promtext.Labels("use", "people")+" "+promtext.Seconds(s.people.cert.Leaf.NotAfter))
	}
	s.mu.Unlock()
	b.Gauge(promtext.CertificateExpiry, promtext.CertificateExpiryHelp, certs...)
	return b.Bytes()
}
