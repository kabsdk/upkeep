package server

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/promtext"
	"github.com/kabsdk/upkeep/internal/version"
)

// UseMetricsFile has the server write its metrics to path, from when it serves: that of scrape.Server for the service, in
// the directory that its unit makes, RuntimeDirectory=upkeep-server, and keeps when the server stops. Without it, as in
// tests, it writes none.
func (s *Server) UseMetricsFile(path string) { s.metricsFile = path }

// metricsEvery is how often the server writes its metrics when nothing happens.
const metricsEvery = 30 * time.Second

// writeMetrics writes the server's metrics when it starts, soon after a schedule's state changes, and every
// metricsEvery, until ctx ends. A file that stops changing says that the server has stopped. Nothing reads them back:
// they change nothing that the server does. It logs why it cannot write them, once for each new reason.
func (s *Server) writeMetrics(ctx context.Context) {
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	failed := ""
	for {
		why := ""
		if err := durable.WriteReadable(s.metricsFile, s.metrics()); errors.Is(err, fs.ErrNotExist) {
			why = err.Error() + "; " + filepath.Dir(s.metricsFile) + " is not there. The Upkeep server's unit makes it " +
				"(RuntimeDirectory=upkeep-server). An older unit in /etc/systemd/system is used instead of the package's: remove " +
				"it, then systemctl daemon-reload, and restart upkeep-server"
		} else if err != nil {
			why = err.Error()
		}
		switch {
		case why == failed:
		case why != "":
			s.log.Warn("the Upkeep server cannot write its metrics: "+why, "file", s.metricsFile)
		default:
			s.log.Info("the Upkeep server writes its metrics again", "file", s.metricsFile)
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

// metrics is the file's content. Like the agent's, it has no reasons, runs or people in it, as whoever reaches the port
// gets it: which run blocked a schedule, and why, is for upkeepctl schedules.
func (s *Server) metrics() []byte {
	var b promtext.Builder
	b.Gauge("upkeep_server_info", "The Upkeep server and its version.",
		promtext.Labels("server", s.cfg.Name, "version", version.Version)+" 1")
	var agents []string
	for _, a := range s.list.Load().names {
		agents = append(agents, promtext.Labels("server", s.cfg.Name, "agent", a)+" 1")
	}
	b.Gauge("upkeep_server_agent_info", "Each agent in the Upkeep server's list.", agents...)
	usable := " 1"
	if s.listProblem() != "" {
		usable = " 0"
	}
	b.Gauge("upkeep_server_list_usable", "1 if the Upkeep server can use its list of machines. 0 while it goes on with the one that it had, or knows no agent.",
		promtext.Labels("server", s.cfg.Name)+usable)
	b.Gauge("upkeep_server_written_timestamp_seconds", "When the Upkeep server wrote this file. It writes it every 30 seconds.",
		promtext.Labels("server", s.cfg.Name)+" "+promtext.Seconds(s.now()))
	var blocked []string
	for _, x := range s.sched.blocked() { // not each schedule with each agent: that can be a quarter of a million
		blocked = append(blocked, promtext.Labels("server", s.cfg.Name, "schedule", x.schedule, "upkeep_job", x.job, "agent",
			x.agent)+" "+promtext.Seconds(x.since))
	}
	b.Gauge("upkeep_schedule_blocked_since_timestamp_seconds", "Since when a failure on the agent has blocked the schedule, "+
		"until its job succeeds there. After that it is 0 for an hour.", s.metricsGone.Add(blocked, s.now())...)
	var until []string
	s.mu.Lock()
	if s.people != nil {
		until = append(until, promtext.Labels("server", s.cfg.Name)+" "+promtext.Seconds(s.people.cert.Leaf.NotAfter))
	}
	s.mu.Unlock()
	b.Gauge("upkeep_server_people_certificate_expiry_timestamp_seconds", "When the certificate expires that people.tls names.", until...)
	return b.Bytes()
}
