// Package agent is upkeep-agent as a service: it runs the jobs of its config, and root on the machine asks for them on a
// local socket (decision 26).
package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/setup"
	"github.com/kabsdk/upkeep/internal/text"
	"github.com/kabsdk/upkeep/internal/version"
)

// Daemon runs the agent until ctx ends. A command that runs then carries on, and the next Daemon finds it again.
func Daemon(ctx context.Context, log *slog.Logger) error {
	if os.Geteuid() != 0 {
		return errors.New("the agent runs as root only")
	}
	syscall.Umask(0o077)
	r := agentconfig.CheckFile(agentconfig.DefaultPath, agentconfig.Machine)
	if !r.OK() {
		for _, p := range r.Problems {
			log.Error(agentconfig.DefaultPath + ": " + p.String())
		}
		return fmt.Errorf("%s cannot be used. Once it is repaired, the agent starts by itself", agentconfig.DefaultPath)
	}
	for _, w := range r.Warnings {
		log.Warn(agentconfig.DefaultPath + ": " + w.String())
	}
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	program, err := os.Stat("/proc/self/exe") // the program that runs, also when there is another at its path by now
	if err != nil {
		return err
	}
	machine := setup.Agent()
	id := machine.Identity(r.Config.AgentName)
	r.Config.Keys = id.Agents()
	warnings, _ := machine.Check()
	for _, w := range warnings {
		log.Warn(w)
	}
	files := []file{{path: agentconfig.DefaultPath, sum: r.Sum}, asRead(machine.AgentKey, id.KeyData)}
	service, old, err := runner.Service(ctx)
	if err != nil {
		log.Warn("cannot tell whether systemd has read the agent's service file since it changed", "error", err)
	}
	files = append(files, serviceFiles(serviceDirs, service, old, err != nil)...)
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	w := newWire(r.Config, id, strings.TrimSpace(string(boot)), log, time.Now)
	ctx, stop := context.WithCancel(ctx)
	h := new(hub)
	var e *jobs.Engine
	m := newMetrics(r.Config, log, func() jobs.Gauges { return e.Gauges() }, w)
	h.changed = m.changed
	o := newOutbox(agentconfig.RunsDir, r.Config, log, w.post)
	o.load()
	rep := newReporter(func() jobs.State { return e.State() }, w.noLease, w.post)
	e, err = jobs.Open(ctx, r.Config, runner.New(agentconfig.RunsDir, helper), log, watchers{h, o, rep}, w)
	if err != nil {
		stop()
		return err
	}
	defer e.Close()
	defer stop()
	go m.run(ctx)
	o.end = e.EndOf
	o.finish()
	w.to(e.Member())
	w.reports(rep.again)
	go rep.run(ctx)
	go o.run(ctx)
	requests, aborts := make(chan *link.Request, 16), make(chan *link.Abort, 4)
	go answer(ctx, e, requests, w.post, log)
	go func() { // one at a time, as each waits for its run's end
		for {
			select {
			case <-ctx.Done():
				return
			case a := <-aborts:
				abort(ctx, e, a, log)
			}
		}
	}()
	queue := func(a *link.Abort) {
		select {
		case aborts <- a:
		default:
			log.Warn("the Upkeep server asks to abort more runs than the agent takes; one was dropped", "run", plain(a.Run),
				"by", a.By)
		}
	}
	w.serveServer(requests, queue, o.acknowledged, o.again, e.LastRequest)
	l, err := listen(agentconfig.Socket)
	if err != nil {
		return fmt.Errorf("the local socket: %w", err)
	}
	defer l.Close()
	wl, err := w.listen(link.Socket)
	if err != nil {
		return fmt.Errorf("the socket for upkeep-connect: %w", err)
	}
	if wl != nil {
		defer wl.Close()
		defer context.AfterFunc(ctx, func() { wl.Close() })()
		go w.serve(wl)
		go w.watch(ctx, 30*time.Second)
	} else {
		why := w.Connection().Why
		log.Warn(why, "why", why)
	}
	log.Info("the agent is ready", "agent", r.Config.AgentName, "version", version.Version)
	if err := notify(os.Getenv, "READY=1"); err != nil {
		return err
	}
	go alive(ctx, os.Getenv, func() { // each part's lock, as whoever waits for one does
		e.State()
		w.Connection()
		o.waiting()
	}, log)
	more := func() (all []string) {
		if listChanged(machine, r.Config, id) {
			all = append(all, machine.List)
		}
		if why := w.changed(); why != "" {
			all = append(all, why)
		}
		return all
	}
	s := &server{engine: e, hub: h, log: log, changed: changes(files, program, helper, more), connection: w.Connection,
		noMetrics: m.why}
	err = s.serve(ctx, l)
	log.Info("the agent stops")
	return err
}

// serviceDirs are where the agent's service may be, in the order in which systemd looks: what somebody wrote comes before
// the package's, which is in the last.
var serviceDirs = []string{"/etc/systemd/system", "/run/systemd/system", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system"}

// serviceFiles are the agent's service as systemd read it, from the file used, and the places in dirs before it: one that
// is there was written since systemd looked, and is used from the next time. old says that used has changed since then.
// unsure says that systemd could not be asked: then it is the first that is there, and the agent may run with an older one.
func serviceFiles(dirs []string, used string, old, unsure bool) []file {
	at, err := os.Stat(used)
	var files []file
	for _, dir := range dirs {
		path := filepath.Join(dir, "upkeep-agent.service")
		fi, ferr := os.Stat(path)
		if path == used || err == nil && ferr == nil && os.SameFile(fi, at) { // also /lib/systemd/system, a link to /usr/lib's
			break
		}
		if unsure && ferr == nil {
			used, old = path, true
			break
		}
		files = append(files, file{path: path, absent: true, service: true})
	}
	if used == "" { // systemd did not start the agent
		return nil
	}
	f := asRead(used, nil)
	f.service = true
	if old {
		f.sum, f.absent = [sha256.Size]byte{}, false // the agent may run with one that is not there any more
	}
	return append(files, f)
}

// listChanged says whether the list of machines says something else now of those whom the agent goes by. All machines may have the same list, so
// its other lines come and go without a restart.
func listChanged(m setup.Machine, cfg *agentconfig.Config, was setup.Identity) bool {
	uses := func(id setup.Identity) string { return id.Uses(cfg.UpkeepServer.Name, others(cfg)) }
	return uses(m.Identity(cfg.AgentName)) != uses(was)
}

// file is one that the agent started with, as it was then.
type file struct {
	path    string
	sum     [sha256.Size]byte
	absent  bool // or could not be read
	service bool // the agent's unit, which systemd has to read again
}

// asRead is a file as the agent read it when it started, or as it is now if it could not be read then.
func asRead(path string, data []byte) file {
	if data == nil {
		b, err := os.ReadFile(path)
		if err != nil {
			return file{path: path, absent: true}
		}
		data = b
	}
	return file{path: path, sum: sha256.Sum256(data)}
}

// changes looks which files and whether the program are no longer what the agent started with, and says what to do. more
// says what else changed.
func changes(files []file, program os.FileInfo, path string, more func() []string) func() string {
	return func() string {
		var all []string
		reload := ""
		for _, f := range files {
			b, err := os.ReadFile(f.path)
			if f.absent && err == nil || !f.absent && (err != nil || sha256.Sum256(b) != f.sum) {
				all = append(all, f.path)
				if f.service {
					reload = "sudo systemctl daemon-reload && "
				}
			}
		}
		if fi, err := os.Stat(path); err != nil || !os.SameFile(fi, program) {
			all = append(all, path)
		}
		all = append(all, more()...)
		if len(all) == 0 {
			return ""
		}
		return strings.Join(all, " and ") + " changed, and the agent does not use that yet. To use it: " + reload +
			"sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent"
	}
}

// alive tells systemd every so often that the agent goes on, if the service has a WatchdogSec=: look has to come back each time,
// or systemd ends the agent, whose journal then has where each part of it stood, and starts it again.
func alive(ctx context.Context, getenv func(string) string, look func(), log *slog.Logger) {
	us, err := strconv.ParseInt(getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || us <= 0 {
		return
	}
	t := time.NewTicker(time.Duration(us) * time.Microsecond / 4)
	defer t.Stop()
	for {
		look()
		if err := notify(getenv, "WATCHDOG=1"); err != nil {
			log.Warn("cannot tell systemd that the agent goes on; it ends the agent if that lasts", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// notify tells systemd something about the service, if systemd started it.
func notify(getenv func(string) string, what string) error {
	path := getenv("NOTIFY_SOCKET")
	if path == "" { // systemd did not start it
		return nil
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(what))
	return err
}

// watchers pass what happens in the runs to each of theirs.
type watchers []jobs.Watcher

func (ws watchers) Event(v jobs.Event) {
	for _, w := range ws {
		w.Event(v)
	}
}

func (ws watchers) Output(run runner.RunID, command int, l runner.Line) {
	for _, w := range ws {
		w.Output(run, command, l)
	}
}

// requester is the engine, as answer uses it.
type requester interface {
	Requested(seq uint64, bootID, job, by string) jobs.Answer
}

// answer answers the Upkeep server's job requests, one at a time, in the order they came, until ctx ends.
func answer(ctx context.Context, e requester, requests chan *link.Request, post func(link.Msg) bool, log *slog.Logger) {
	for {
		var q *link.Request
		select {
		case <-ctx.Done():
			return
		case q = <-requests:
		}
		log.Info(fmt.Sprintf("the Upkeep server asks for %s, for %s", text.Line(q.Job), text.Line(q.By)), "request", q.Seq, "job", q.Job,
			"by", q.By, "reason", q.Reason)
		a := e.Requested(q.Seq, q.BootID, q.Job, q.By)
		m := link.Answer{Seq: q.Seq, Job: a.Job, Refused: a.Refused, Last: a.Last}
		if a.Refused == "" {
			m.Run = a.Run.String()
			if !a.Started.IsZero() {
				m.Started = a.Started.UnixMilli()
			}
		}
		// It goes to upkeep-connect even while the stream is down, so that its next Hello says this number, and the
		// server does not ask with it again.
		post(link.Msg{Answer: &m})
	}
}

// abort aborts a run for the Upkeep server. What became of it, the server hears from the run.
func abort(ctx context.Context, e *jobs.Engine, a *link.Abort, log *slog.Logger) {
	id, ok := runner.ParseRunID(a.Run)
	if !ok {
		log.Warn("the Upkeep server asks to abort "+plain(a.Run)+", which is not a run's name", "run", plain(a.Run), "by", a.By)
		return
	}
	log.Info(fmt.Sprintf("the Upkeep server asks to abort %s, for %s", id.Title(), text.Line(a.By)), "run", id.String(), "by", a.By,
		"reason", a.Reason)
	_ = e.Abort(ctx, id, "the Upkeep server, for "+a.By) // which logs why not
}
