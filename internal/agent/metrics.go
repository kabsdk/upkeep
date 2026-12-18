package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/version"
)

// metrics writes the agent's metrics for node_exporter's textfile collector (decision 12): when the agent starts, after
// each event of a run, and every metricsEvery, so that a file that stops changing says that the agent has stopped.
// Nothing ever reads them back: they change nothing that the agent does.
type metrics struct {
	path       string
	files      agentconfig.Files
	log        *slog.Logger
	now        func() time.Time
	gauges     func() jobs.Gauges
	connection func() Connection
	lost       func() int
	fixed      fixed
	poke       chan struct{}
	failed     string // why the last write failed, so that the log says it once
}

// metricsEvery is how often the agent writes its metrics when nothing happens.
const metricsEvery = 30 * time.Second

// fixed is what the metrics say that doesn't change while the agent runs: it restarts for a new config or certificate.
type fixed struct {
	agent, version, group, block, server string
	expiry                               map[string]time.Time // by use: connection, lease and ca
}

func newMetrics(cfg *agentconfig.Config, id agentconfig.Identity, files agentconfig.Files, log *slog.Logger,
	gauges func() jobs.Gauges, w *wire) *metrics {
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
	return &metrics{path: cfg.Metrics.Textfile, files: files, log: log, now: time.Now, gauges: gauges, connection: w.Connection,
		lost: w.Lost, fixed: f, poke: make(chan struct{}, 1)}
}

// run writes the metrics until ctx ends.
func (m *metrics) run(ctx context.Context) {
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	for {
		m.write()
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

// write writes them, and logs why it can't, once for each new reason.
func (m *metrics) write() {
	err := writeTextfile(m.files, m.path, m.render())
	why := ""
	if err != nil {
		why = err.Error()
	}
	switch {
	case why == m.failed:
	case why != "":
		m.log.Warn("the agent can't write its metrics: "+why, "file", m.path)
	default:
		m.log.Info("the agent writes its metrics again", "file", m.path)
	}
	m.failed = why
}

// render is the file's content, in the text format that node_exporter reads.
func (m *metrics) render() []byte {
	var b strings.Builder
	now, g, c, f := m.now(), m.gauges(), m.connection(), m.fixed
	metric := func(kind, name, help string, series ...string) {
		if len(series) == 0 {
			return
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
		for _, s := range series {
			b.WriteString(name + s + "\n")
		}
	}
	gauge := func(name, help string, series ...string) { metric("gauge", name, help, series...) }
	gauge("upkeep_agent_info",
		"The agent, its version, its server, and its group with the first 12 characters of the group block's hash.",
		labels("agent", f.agent, "version", f.version, "server", f.server, "group", f.group, "block", f.block)+" 1")
	gauge("upkeep_agent_written_timestamp_seconds", "When the agent wrote this file. It writes it every 30 seconds.",
		" "+seconds(now))
	var blocked []string
	for _, k := range g.Blocked {
		blocked = append(blocked, labels("upkeep_job", k.Run.Job)+" "+seconds(k.Since))
	}
	gauge("upkeep_blocked_since_timestamp_seconds", "Since when a run of the job has blocked the agent, while it does.",
		blocked...)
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
	gauge("upkeep_certificate_expiry_timestamp_seconds", "When the certificate that the agent read at its start expires.",
		expiry...)
	return []byte(b.String())
}

// labels writes pairs of names and values as Prometheus does: {name="value",...}.
func labels(pairs ...string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pairs[i] + `="` + labelEscaper.Replace(pairs[i+1]) + `"`)
	}
	b.WriteByte('}')
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// seconds is a time as Prometheus has it: Unix seconds, to the millisecond.
func seconds(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

// writeTextfile puts data in place of the file at path, so that node_exporter never reads half of it. Its directory, and
// those on the way, may be other users' (MetricsDir). The agent opens them without following a link, makes a new file
// there that can't be there already, never through a link, and renames it over the old one, which replaces a link
// instead of writing through it. Only these calls act on names in that directory: any other, such as a plain open or
// stat, would follow a link that the directory's owner put there.
func writeTextfile(files agentconfig.Files, path string, data []byte) error {
	dir, name := filepath.Split(path)
	d, real, err := openMetricsDir(files, dir)
	if err != nil {
		return err
	}
	defer unix.Close(d)
	tmp := "." + name + ".new" // node_exporter reads only files that end in .prom
	if err := unix.Unlinkat(d, tmp, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%s: %w", filepath.Join(real, tmp), err)
	}
	fd, err := unix.Openat(d, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Join(real, tmp), err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(real, tmp))
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644) // the agent's umask is 077, and node_exporter isn't root
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if err = unix.Renameat(d, tmp, d, name); err != nil {
			err = fmt.Errorf("%s: %w", filepath.Join(real, name), err)
		}
	}
	if err != nil {
		unix.Unlinkat(d, tmp, 0)
	}
	return err
}

// removeTextfile removes the file that the agent wrote before at path, which its config doesn't name any more: only a
// regular file, in a directory that MetricsDir allows. It says whether there was one. A file or directory that isn't
// there is no error.
func removeTextfile(files agentconfig.Files, path string) (bool, error) {
	dir, name := filepath.Split(path)
	d, real, err := openMetricsDir(files, dir)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(d)
	var st unix.Stat_t
	switch err := unix.Fstatat(d, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%s: %w", filepath.Join(real, name), err)
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return false, fmt.Errorf("%s isn't a regular file, so the agent leaves it", filepath.Join(real, name))
	}
	if err := unix.Unlinkat(d, name, 0); errors.Is(err, unix.ENOENT) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("%s: %w", filepath.Join(real, name), err)
	}
	return true, nil
}

// openMetricsDir checks the directory of the metrics with MetricsDir, and opens where that says it is, one name at a
// time from /, without following a link: if one was put on the way since, it fails.
func openMetricsDir(files agentconfig.Files, dir string) (int, string, error) {
	real, err := files.MetricsDir(dir)
	if err != nil {
		return -1, "", err
	}
	d, err := openNoLinks(real)
	return d, real, err
}

// openNoLinks opens the directory at path, which has no links in it, one name at a time from /, and never follows one.
func openNoLinks(path string) (int, error) {
	d, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(d, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(d)
		switch {
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
			return -1, fmt.Errorf("%s: something on the way to it isn't a directory any more, such as a link put there since "+
				"it was checked", path)
		case err != nil:
			return -1, fmt.Errorf("%s: %w", path, err)
		}
		d = next
	}
	return d, nil
}

// tidyTextfile removes the metrics file that the agent wrote under an earlier config, if this one names another or none,
// and notes the one that it writes now, in metrics.json in its own directory.
func tidyTextfile(files agentconfig.Files, state, now string, log *slog.Logger) {
	type written struct {
		Textfile string `json:"textfile"`
	}
	p := filepath.Join(state, "metrics.json")
	var was written
	err := durable.ReadJSON(p, &was)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		log.Warn("the agent can't tell which metrics file it wrote before, and leaves it: "+err.Error(), "file", p)
	case was.Textfile == now:
		return
	case was.Textfile != "":
		if gone, err := removeTextfile(files, was.Textfile); err != nil {
			log.Warn("the agent can't remove the metrics file that its config doesn't name any more: "+err.Error(), "file", was.Textfile)
		} else if gone {
			log.Info("the agent removed the metrics file that its config doesn't name any more", "file", was.Textfile)
		}
	}
	if now == "" {
		err = os.Remove(p)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		err = durable.WriteJSON(p, written{now})
	}
	if err != nil {
		log.Warn("the agent can't note which metrics file it writes", "error", err)
	}
}
