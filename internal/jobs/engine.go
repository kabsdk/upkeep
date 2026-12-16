package jobs

import (
	"context"
	"encoding/json"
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
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/runner"
)

// commands is what the engine asks of the command runner, or of a test's.
type commands interface {
	Run(ctx context.Context, c runner.Command, out func(runner.Line)) (runner.Exit, error)
	Attach(ctx context.Context, run runner.RunID, n int, from int64, out func(runner.Line)) (runner.Exit, error)
	Stop(ctx context.Context, run runner.RunID, n int) error
	Last(run runner.RunID) (int, error)
	Dir(run runner.RunID) string
}

// Engine runs the agent's jobs, one at a time.
type Engine struct {
	life     context.Context // when it ends, the agent stops; commands carry on
	cfg      *agentconfig.Config
	commands commands
	log      *slog.Logger
	bootID   string
	output   func(run runner.RunID, command int, line runner.Line)

	mu    sync.Mutex // guards agent and busy
	agent agentState
	busy  bool // a run is going on in this process

	aborts chan abortRequest // to the run that is going on
	runs   sync.WaitGroup
}

type abortRequest struct {
	run   runner.RunID
	by    string
	reply chan error // holds one, so that a run never waits for whoever asked
}

// agentState is what the agent knows apart from its runs, in agent.json in its state directory.
type agentState struct {
	Format  int               `json:"format"`
	Numbers map[string]uint64 `json:"numbers"`           // the number of each job's last run
	Current *runner.RunID     `json:"current,omitempty"` // the run that is going on, or was when the agent stopped
	Blocked *Block            `json:"blocked,omitempty"`
}

// Block says why the agent takes no more jobs that need the lease, until root has looked at the machine.
type Block struct {
	Run   runner.RunID `json:"run"`
	Why   string       `json:"why"`
	Since time.Time    `json:"since"`
}

const agentFormat = 1

// Refused says why a job wasn't started, or a run wasn't aborted.
type Refused struct{ Why string }

func (r Refused) Error() string { return "refused: " + r.Why }

func refused(format string, a ...any) error { return Refused{fmt.Sprintf(format, a...)} }

// Open makes the engine for a config that check-config accepts, and carries on with the run that was going on when the
// agent stopped. When ctx ends, the engine stops: a command that runs carries on, and the next Open finds it again.
//
// output gets every line that a command writes, and mustn't take long. After a restart it gets the running command's
// lines from the first one again.
func Open(ctx context.Context, cfg *agentconfig.Config, r *runner.Runner, log *slog.Logger, output func(runner.RunID, int, runner.Line)) (*Engine, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	return open(&Engine{life: ctx, cfg: cfg, commands: r, log: log, output: output, bootID: strings.TrimSpace(string(b))})
}

func open(e *Engine) (*Engine, error) {
	e.aborts = make(chan abortRequest)
	if err := os.MkdirAll(e.cfg.Paths.State, 0o700); err != nil {
		return nil, err
	}
	err := readJSON(e.agentFile(), &e.agent)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		e.agent = agentState{Format: agentFormat}
	case err != nil:
		// It may say that the agent is blocked, so it can't be taken for empty.
		return nil, err
	case e.agent.Format != agentFormat:
		return nil, fmt.Errorf("%s has format %d, and this version of the agent knows %d: was it written by a newer one?",
			e.agentFile(), e.agent.Format, agentFormat)
	}
	if e.agent.Numbers == nil {
		e.agent.Numbers = map[string]uint64{}
	}
	return e, e.resume()
}

func (e *Engine) agentFile() string { return filepath.Join(e.cfg.Paths.State, "agent.json") }

func (e *Engine) runFile(id runner.RunID) string {
	return filepath.Join(e.commands.Dir(id), "run.json")
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return durable.WriteFile(path, append(b, '\n'))
}

// Start starts a job, for whoever by names, and says which run it became. A Refused error says why it wasn't started.
func (e *Engine) Start(job, by string) (runner.RunID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	none := runner.RunID{}
	if e.life.Err() != nil {
		return none, refused("the agent is stopping")
	}
	j, ok := e.cfg.Jobs[job]
	if !ok {
		return none, refused("the config has no job %q; its jobs are %s", job, strings.Join(slices.Sorted(maps.Keys(e.cfg.Jobs)), ", "))
	}
	if c := e.agent.Current; c != nil {
		return none, refused("it is running %s, and runs one job at a time", c.Title())
	}
	if _, to := j.LeaseSteps(); to > 0 {
		if b := e.agent.Blocked; b != nil {
			return none, refused("it is blocked since %s, and %s needs the lease. The reason is %s, %s. Look at the machine, "+
				"then run upkeep unblock on it, as root", b.Since.Format(time.DateTime), job, b.Run.Title(), b.Why)
		}
		if g := e.cfg.Group; g != nil {
			return none, refused("%s needs the lease of group %s, and this version of the agent can't take one yet", job, g.Name)
		}
	}
	number, err := e.number(job)
	if err != nil {
		return none, err
	}
	// The run's own file first: the agent's then never names a run that isn't there.
	r := newRun(runner.RunID{Job: job, Number: number}, j, by, e.bootID, time.Now())
	if err := os.MkdirAll(e.commands.Dir(r.ID), 0o700); err != nil {
		return none, err
	}
	if err := errors.Join(writeJSON(e.runFile(r.ID), r), durable.Sync(e.cfg.Runs.Spool)); err != nil {
		return none, err
	}
	err = e.change(func(a *agentState) {
		a.Numbers[job] = number
		a.Current = &runner.RunID{Job: job, Number: number}
	})
	if err != nil {
		return none, err
	}
	e.spawn(r)
	return r.ID, nil
}

// number is the next run's number: higher than the last one's, and than any folder's, in case agent.json was deleted.
func (e *Engine) number(job string) (uint64, error) {
	last := e.agent.Numbers[job]
	entries, err := os.ReadDir(e.cfg.Runs.Spool)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	for _, d := range entries {
		if s, ok := strings.CutPrefix(d.Name(), job+"-"); ok {
			if n, err := strconv.ParseUint(s, 10, 63); err == nil {
				last = max(last, n)
			}
		}
	}
	return last + 1, nil
}

// change changes agent.json. If it can't be written, nothing has changed.
func (e *Engine) change(how func(*agentState)) error {
	a := e.agent
	a.Numbers = maps.Clone(a.Numbers)
	how(&a)
	if err := writeJSON(e.agentFile(), a); err != nil {
		return err
	}
	e.agent = a
	return nil
}

// Current is the run that is going on, if there is one.
func (e *Engine) Current() (runner.RunID, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.busy || e.agent.Current == nil {
		return runner.RunID{}, false
	}
	return *e.agent.Current, true
}

// Abort ends a run that is going on, for whoever by names. It comes back when the run has taken it in, not when it has
// ended. A Refused error says why the run goes on.
func (e *Engine) Abort(ctx context.Context, run runner.RunID, by string) error {
	a := abortRequest{run: run, by: by, reply: make(chan error, 1)}
	for {
		if now, ok := e.Current(); !ok || now != run {
			return refused("%s isn't running", run.Title())
		}
		select {
		case e.aborts <- a:
			return <-a.reply
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond): // it may have ended meanwhile
		}
	}
}

// abort takes in an abort, and says whether to stop the command that runs. It is written down before whoever asked hears
// that it worked, so that a restart doesn't forget it.
func (e *Engine) abort(r *Run, a abortRequest) (stop bool) {
	if a.run != r.ID {
		a.reply <- refused("%s isn't running", a.run.Title())
		return false
	}
	stop, err := r.abort(a.by, time.Now())
	if err != nil {
		a.reply <- Refused{err.Error()}
		return false
	}
	if err := writeJSON(e.runFile(r.ID), r); err != nil { // it will be when the command has ended
		e.log.Error("the abort can't be written down yet", "run", r.ID.String(), "error", err)
	}
	a.reply <- nil
	return stop
}

// Wait comes back when no run is going on in this process.
func (e *Engine) Wait() { e.runs.Wait() }

// resume carries on with the run that was going on when the agent stopped, if there was one.
func (e *Engine) resume() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.agent.Current == nil {
		return nil
	}
	id := *e.agent.Current
	r := new(Run)
	err := readJSON(e.runFile(id), r)
	if err == nil {
		err = r.usable(id)
	}
	if err != nil {
		// Nobody knows whether the machine is down or half changed, so a person has to look.
		why := fmt.Sprintf("the agent restarted and can't carry on: %v", err)
		e.log.Error("blocked", "run", id.String(), "why", why)
		return e.change(func(a *agentState) {
			a.Current = nil
			a.Blocked = &Block{Run: id, Why: why, Since: time.Now()}
		})
	}
	if r.BootID != e.bootID {
		r.rebooted(e.bootID, time.Now())
	}
	e.spawn(r)
	return nil
}

// usable says whether this version of the agent can carry on with a run that it read.
func (r *Run) usable(id runner.RunID) error {
	switch {
	case r.Format != runFormat:
		return fmt.Errorf("its run.json has format %d, and this version of the agent knows %d", r.Format, runFormat)
	case r.ID != id:
		return fmt.Errorf("its run.json is %s's", r.ID)
	case len(r.Plan.Steps) == 0 || len(r.Steps) != len(r.Plan.Steps) || r.Step < 0 || r.Step >= len(r.Steps) ||
		r.Next < 0 || r.Try > 0 && r.Plan.Steps[r.Step].Reboot == "" && r.Next >= len(r.Plan.Steps[r.Step].Run):
		return errors.New("its run.json makes no sense")
	}
	return nil
}

func (e *Engine) spawn(r *Run) {
	e.busy = true
	e.runs.Go(func() {
		e.drive(e.life, r)
		e.mu.Lock()
		e.busy = false
		e.mu.Unlock()
	})
}

// drive takes a run to its end. When ctx ends first, the run is as it was last written down.
func (e *Engine) drive(ctx context.Context, r *Run) {
	for ctx.Err() == nil {
		next := r.next(time.Now())
		// Before it happens: an agent that finds a command's number used knows that it may have run.
		if !e.insist(ctx, "run", r.ID, func() error { return writeJSON(e.runFile(r.ID), r) }) {
			return
		}
		switch {
		case r.Result != "":
			e.over(ctx, r)
			return
		case next.wait > 0:
			if !e.pause(ctx, r, next.wait) {
				return
			}
		default:
			exit, ok := e.command(ctx, r, next)
			if !ok {
				return
			}
			now := time.Now()
			r.report(filepath.Join(e.commands.Dir(r.ID), fmt.Sprintf("%02d.facts", r.Command)), now)
			r.ended(exit, now)
		}
	}
}

// over notes in agent.json that a run has ended, and that the agent is blocked if it is.
func (e *Engine) over(ctx context.Context, r *Run) {
	e.insist(ctx, "agent", r.ID, func() error {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.change(func(a *agentState) {
			a.Current = nil
			if r.Result == Blocked {
				a.Blocked = &Block{Run: r.ID, Why: r.Why, Since: r.Ended}
			}
		})
	})
}

// insist writes something down, again and again until it works or ctx ends. Without it nothing more may happen: after a
// restart the agent would do the same thing twice. A full disk is the usual reason, and it says so in the journal.
func (e *Engine) insist(ctx context.Context, what string, id runner.RunID, write func() error) bool {
	for tries := 0; ; tries++ {
		err := write()
		if err == nil {
			return true
		}
		if tries%12 == 0 { // once a minute
			e.log.Error("the run waits, because where it is can't be written down", "file", what+".json", "run", id.String(), "error", err)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Second):
		}
	}
}

// pause waits for a step's next try. It says false when ctx ended.
func (e *Engine) pause(ctx context.Context, r *Run, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
	case a := <-e.aborts:
		e.abort(r, a)
	}
	return true
}

// command runs the command that a run is at, or follows it if it was started before the agent restarted. It says false
// when ctx ended: then the command carries on.
func (e *Engine) command(ctx context.Context, r *Run, next action) (runner.Exit, bool) {
	c := runner.Command{Run: r.ID, N: r.Command, Step: r.Plan.Steps[r.Step].Name, Argv: next.argv, Timeout: next.timeout}
	type end struct {
		exit runner.Exit
		err  error
	}
	done := make(chan end, 1)
	go func() {
		exit, err := e.follow(ctx, c)
		done <- end{exit, err}
	}()
	stopping, stopped := context.WithCancel(ctx)
	defer stopped()
	if r.AbortedBy != "" && r.Phase == Forward && !r.finishes() { // before the restart
		go e.stop(stopping, c)
	}
	for {
		select {
		case d := <-done:
			if ctx.Err() != nil && errors.Is(d.err, ctx.Err()) {
				return runner.Exit{}, false
			}
			if d.err != nil { // it wasn't started, or nobody can tell how it ended: it has failed either way
				d.exit = runner.Exit{Code: -1, Note: d.err.Error()}
			}
			return d.exit, true
		case a := <-e.aborts:
			if e.abort(r, a) {
				go e.stop(stopping, c)
			}
		}
	}
}

func (e *Engine) follow(ctx context.Context, c runner.Command) (runner.Exit, error) {
	out := func(l runner.Line) { e.output(c.Run, c.N, l) }
	for {
		last, err := e.commands.Last(c.Run)
		switch {
		case err == nil && last < c.N:
			return e.commands.Run(ctx, c, out)
		case err == nil:
			return e.commands.Attach(ctx, c.Run, c.N, 0, out)
		}
		// Whether it was started can't be told now, so it isn't started a second time.
		e.log.Error("can't read the run's folder", "run", c.Run.String(), "error", err)
		select {
		case <-ctx.Done():
			return runner.Exit{}, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// stop stops a command, again and again until it works or the command has ended. An abort may come just before the
// command is started, and then there is nothing to stop yet.
func (e *Engine) stop(ctx context.Context, c runner.Command) {
	for ctx.Err() == nil {
		err := e.commands.Stop(ctx, c.Run, c.N)
		if err == nil {
			return
		}
		if !errors.Is(err, fs.ErrNotExist) && ctx.Err() == nil {
			e.log.Error("an aborted command couldn't be stopped yet", "run", c.Run.String(), "command", c.N, "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}
