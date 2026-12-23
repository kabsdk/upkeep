package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/promtext"
	"github.com/kabsdk/upkeep/internal/scrape"
	"github.com/kabsdk/upkeep/internal/version"
)

// metrics writes the agent's metrics to the file that upkeep-metrics answers Prometheus with (decision 62): when the agent
// starts, after each event of a run, and every metricsEvery, so that a file that stops changing says that the agent has
// stopped. Nothing ever reads them back: they change nothing that the agent does.
type metrics struct {
	write      func(data []byte) error
	mu         sync.Mutex
	failed     string // why the last write failed
	log        *slog.Logger
	now        func() time.Time
	gauges     func() jobs.Gauges
	connection func() Connection
	lost       func() int
	fixed      fixed
	gone       promtext.Gone
	poke       chan struct{}
}

// metricsEvery is how often the agent writes its metrics when nothing happens.
const metricsEvery = 30 * time.Second

// fixed is what the metrics say that doesn't change while the agent runs: it restarts for a new config or certificate.
type fixed struct {
	agent, version, group, block, server string
	expiry                               map[string]time.Time // by use: connection, lease and ca
}

func newMetrics(cfg *agentconfig.Config, id agentconfig.Identity, log *slog.Logger, gauges func() jobs.Gauges, w *wire) *metrics {
	f := fixed{agent: cfg.AgentName, version: version.Version, server: cfg.UpkeepServer.Name, expiry: map[string]time.Time{}}
	if g := cfg.Group; g != nil {
		f.group, f.block = g.Name, g.Hash()[:12]
	}
	if c := id.Connection.Cert; c != nil {
		f.expiry["connection"] = c.NotAfter
	}
	if c := id.Lease.Cert; c != nil {
		f.expiry["lease"] = c.NotAfter
	}
	if id.CA != nil {
		f.expiry["ca"] = id.CA.Until()
	}
	return &metrics{write: func(data []byte) error { return writeMetrics(scrape.Agent.Path, scrape.Agent.User, data) }, log: log, now: time.Now,
		gauges: gauges, connection: w.Connection, lost: w.Lost, fixed: f, poke: make(chan struct{}, 1)}
}

// run writes the metrics until ctx ends.
func (m *metrics) run(ctx context.Context) {
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	for {
		m.update()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.poke:
		}
	}
}

// changed asks for the metrics to be written soon. It never waits.
func (m *metrics) changed() {
	select {
	case m.poke <- struct{}{}:
	default:
	}
}

// update writes them, and logs why it can't, once for each new reason.
func (m *metrics) update() {
	why := ""
	if err := m.write(m.render()); err != nil {
		why = err.Error()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case why == m.failed:
	case why != "":
		m.log.Warn("the agent can't write its metrics: " + why)
	default:
		m.log.Info("the agent writes its metrics again")
	}
	m.failed = why
}

// why is why the agent can't write them, or empty.
func (m *metrics) why() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed
}

// render is the file's content, in Prometheus's text format.
func (m *metrics) render() []byte {
	var b promtext.Builder
	now, g, c, f := m.now(), m.gauges(), m.connection(), m.fixed
	metric, gauge, labels, seconds := b.Metric, b.Gauge, promtext.Labels, promtext.Seconds
	gauge("upkeep_agent_info",
		"The agent, its version, its server, and its group with the first 12 characters of the group block's hash.",
		labels("agent", f.agent, "version", f.version, "server", f.server, "group", f.group, "block", f.block)+" 1")
	gauge("upkeep_agent_written_timestamp_seconds", "When the agent wrote this file. It writes it every 30 seconds.",
		" "+seconds(now))
	since := map[string]string{}
	for job := range g.Jobs {
		since[job] = "0" // said, so that an alert can tell it from metrics that don't come
	}
	for _, k := range g.Blocked {
		since[k.Run.Job] = seconds(k.Since)
	}
	var blocked []string
	for _, job := range slices.Sorted(maps.Keys(since)) {
		blocked = append(blocked, labels("upkeep_job", job)+" "+since[job])
	}
	gauge("upkeep_blocked_since_timestamp_seconds", "Since when a run of the job has blocked the agent, or 0 while none does.",
		m.gone.Add(blocked, now)...)
	var known, succeeded []string
	for _, job := range slices.Sorted(maps.Keys(g.Jobs)) {
		d := g.Jobs[job]
		known = append(known, labels("upkeep_job", job)+" "+seconds(d.Known))
		if !d.Succeeded.IsZero() {
			succeeded = append(succeeded, labels("upkeep_job", job)+" "+seconds(d.Succeeded))
		}
	}
	gauge("upkeep_job_last_success_timestamp_seconds", "When the job's last run that succeeded, or had nothing to do, ended.",
		succeeded...)
	gauge("upkeep_job_known_since_timestamp_seconds", "When the agent first had the job in its config.", known...)
	if p := g.Reboot; p != nil {
		gauge("upkeep_reboot_pending_since_timestamp_seconds", "Since when the machine needs a reboot that the step of the job asked for.",
			labels("upkeep_job", p.Run.Job, "step", p.Step)+" "+seconds(p.Since))
	}
	if s := g.Step; s != nil {
		l := labels("upkeep_job", s.Job, "step", s.Step)
		gauge("upkeep_step_started_timestamp_seconds", "When the step that runs now began.", l+" "+seconds(s.Since))
		gauge("upkeep_step_limit_seconds", "The longest that the step that runs now can take, by its timeout and retry.",
			l+" "+strconv.FormatFloat(s.Limit.Seconds(), 'f', -1, 64))
	}
	if l := g.Lease; l != nil {
		gauge("upkeep_lease_since_timestamp_seconds", "When this machine asked for the lease that it has.",
			labels("group", g.Group, "upkeep_job", l.Run.Job)+" "+seconds(l.Since))
	}
	var noted []string
	for _, o := range g.Noted {
		noted = append(noted, labels("group", g.Group, "member", o.Member)+" "+seconds(o.Since))
	}
	gauge("upkeep_lease_noted_since_timestamp_seconds",
		"Since when the member has the lease that this machine said yes to, and hasn't heard is over.", noted...)
	up := "0"
	if c.Up {
		up = "1"
	}
	gauge("upkeep_connected", "1 while the agent is connected to the Upkeep server, 0 when it isn't.",
		labels("server", f.server)+" "+up)
	gauge("upkeep_connected_changed_timestamp_seconds", "When the agent was last connected or cut off.",
		labels("server", f.server)+" "+seconds(c.Since))
	metric("counter", "upkeep_connection_lost_total", "How many times the agent was cut off from the Upkeep server since it started.",
		labels("server", f.server)+" "+strconv.Itoa(m.lost()))
	var expiry []string
	for _, use := range slices.Sorted(maps.Keys(f.expiry)) {
		expiry = append(expiry, labels("use", use)+" "+seconds(f.expiry[use]))
	}
	gauge(promtext.CertificateExpiry, promtext.CertificateExpiryHelp,
		expiry...)
	return b.Bytes()
}

// writeMetrics puts data in place of the file at path, which only root writes and the group may read. It makes the
// directory, and never another in its place: see scrape.Agent.
func writeMetrics(path, group string, data []byte) error {
	g, err := user.LookupGroup(group)
	if err != nil {
		return fmt.Errorf("there is no group %s, which upkeep-metrics runs as: make it, a system user and group with no shell "+
			"and no home (%w)", group, err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.Chown(dir, -1, gid); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		return err
	}
	return durable.WriteForGroup(path, data, gid)
}
