package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	state    string          // agentconfig.StateDir, but for a test
	cfg      *agentconfig.Config
	commands commands
	log      *slog.Logger
	bootID   string
	output   func(run runner.RunID, command int, line runner.Line)

	mu    sync.Mutex // guards agent
	agent agentState // Current is a run that this process is busy with, until life ends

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
	return open(&Engine{life: ctx, state: agentconfig.StateDir, cfg: cfg, commands: r, log: log, output: output, bootID: strings.TrimSpace(string(b))})
}

func open(e *Engine) (*Engine, error) {
	e.aborts = make(chan abortRequest)
	if err := os.MkdirAll(e.state, 0o700); err != nil {
		return nil, err
	}
	err := readJSON(e.agentFile(), &e.agent)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		e.agent = agentState{Format: agentFormat}
		if err := e.recall(); err != nil {
			return nil, err
		}
	case err != nil:
		// It may say that the agent is blocked, so it can't be taken for empty.
		return nil, fmt.Errorf("%w. This file says whether the agent is blocked, and which run was going on. If a newer "+
			"version of the agent wrote it, install that one. If it is damaged, look at the machine first, and then delete "+
			"the file: the agent finds out the same from its runs in %s", err, e.runsDir())
	case e.agent.Format != agentFormat:
		return nil, fmt.Errorf("%s has format %d, and this version of the agent knows %d. A newer version wrote it: install "+
			"that one", e.agentFile(), e.agent.Format, agentFormat)
	}
	if e.agent.Numbers == nil {
		e.agent.Numbers = map[string]uint64{}
	}
	return e, e.resume()
}

// recall finds out from the runs' own files what agent.json would say, when there is none. On a new machine there are no
// runs. But somebody may have deleted the file, and that mustn't make the agent forget that it is blocked or in the
// middle of a run.
func (e *Engine) recall() error {
	last, err := e.lastRuns()
	if err != nil {
		return err
	}
	for _, job := range slices.Sorted(maps.Keys(last)) {
		id := runner.RunID{Job: job, Number: last[job]}
		r, err := e.load(id)
		switch {
		case errors.Is(err, fs.ErrNotExist): // a folder that isn't a run's
		case err != nil:
			e.agent.block(id, "agent.json is gone, and this run can't be read: "+err.Error(), time.Now())
		case r.Result == Blocked:
			e.agent.block(id, r.Why, r.Ended)
		case r.Result != "" || r.Command == 0: // it has ended, or never began
		case e.agent.Current == nil:
			e.agent.Current = &id
		default:
			e.agent.block(id, "agent.json is gone, and two runs haven't ended", time.Now())
		}
	}
	return nil
}

// block notes that the agent is blocked. A reason that is there already stays: it is that run's job whose closing check
// has to pass.
func (a *agentState) block(id runner.RunID, why string, since time.Time) {
	if a.Blocked == nil {
		a.Blocked = &Block{Run: id, Why: why, Since: since}
	}
}

func (e *Engine) agentFile() string { return filepath.Join(e.state, "agent.json") }

func (e *Engine) runsDir() string { return filepath.Join(e.state, "runs") }

func (e *Engine) runFile(id runner.RunID) string {
	return filepath.Join(e.commands.Dir(id), "run.json")
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	// A newer agent may have written something that this one would lose, such as a lease.
	d.DisallowUnknownFields()
	err = d.Decode(v)
	if err == nil {
		if _, more := d.Token(); more != io.EOF {
			err = errors.New("there is more after its end")
		}
	} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = errors.New("it is empty or cut off")
	}
	if err != nil {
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
	switch {
	case e.life.Err() != nil:
		return none, refused("the agent is stopping")
	case by == "":
		return none, refused("nobody is named who asks for it")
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
		if why := e.noLease(); why != "" {
			return none, refused("%s needs the lease, and %s", job, why)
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
	if err := errors.Join(writeJSON(e.runFile(r.ID), r), durable.Sync(e.runsDir())); err != nil {
		return none, err
	}
	err = e.change(func(a *agentState) {
		a.Numbers[job] = number
		a.Current = &runner.RunID{Job: job, Number: number}
	})
	if err != nil {
		// It may be on the disk all the same. Then the next start of the agent must find a run that has ended.
		r.because("never started: " + err.Error())
		r.finish(Failed, time.Now())
		if again := writeJSON(e.runFile(r.ID), r); again != nil {
			return none, fmt.Errorf("%w; %s wasn't started, but may be when the agent restarts", err, r.ID.Title())
		}
		return none, err
	}
	e.spawn(r)
	return r.ID, nil
}

// noLease says why the agent can't take the lease now, or nothing if it can: on a single there is none to take.
func (e *Engine) noLease() string {
	if g := e.cfg.Group; g != nil {
		return fmt.Sprintf("this version of the agent can't take the lease of group %s yet", g.Name)
	}
	return ""
}

// number is the next run's number: higher than the last one's, and than any folder's, in case agent.json was deleted.
func (e *Engine) number(job string) (uint64, error) {
	last, err := e.lastRuns()
	return max(e.agent.Numbers[job], last[job]) + 1, err
}

// lastRuns is the highest number of each job that has a folder.
func (e *Engine) lastRuns() (map[string]uint64, error) {
	entries, err := os.ReadDir(e.runsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	last := map[string]uint64{}
	for _, d := range entries {
		i := strings.LastIndexByte(d.Name(), '-')
		if i < 1 {
			continue
		}
		if n, err := strconv.ParseUint(d.Name()[i+1:], 10, 63); err == nil {
			last[d.Name()[:i]] = max(last[d.Name()[:i]], n)
		}
	}
	return last, nil
}

// change changes agent.json. If it says that it couldn't, the agent goes on as if nothing had changed, but the file may
// have.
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
	if e.agent.Current == nil {
		return runner.RunID{}, false
	}
	return *e.agent.Current, true
}

// Abort ends a run that is going on, for whoever by names. It comes back when the run has taken it in, not when it has
// ended. A Refused error says why the run goes on. Any other error means that it is being aborted, but that a restart of
// the agent would forget that.
func (e *Engine) Abort(ctx context.Context, run runner.RunID, by string) error {
	if by == "" {
		return refused("nobody is named who asks for it")
	}
	a := abortRequest{run: run, by: by, reply: make(chan error, 1)}
	for {
		if now, ok := e.Current(); !ok || now != run {
			return refused("%s isn't running", run.Title())
		}
		if e.life.Err() != nil {
			return refused("the agent is stopping; %s goes on when it is back, and can be aborted then", run.Title())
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
	if err := writeJSON(e.runFile(r.ID), r); err != nil {
		e.log.Error("the abort can't be written down yet", "run", r.ID.String(), "error", err)
		a.reply <- fmt.Errorf("%s is being aborted, but that couldn't be written down: %w. If the agent restarts before "+
			"the run has ended, abort it again", r.ID.Title(), err)
		return stop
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
	r, err := e.load(id)
	if err != nil {
		// Nobody knows whether the machine is down or half changed, so a person has to look.
		why := "the agent restarted and can't carry on with it: " + err.Error()
		e.log.Error("blocked", "run", id.String(), "why", why)
		if err := e.change(func(a *agentState) { a.block(id, why, time.Now()) }); err != nil {
			return err
		}
		e.runs.Go(func() { e.outlast(e.life, id) })
		return nil
	}
	if r.Running {
		n, err := e.commands.Last(id)
		r.begun = err != nil || n >= r.Command // if that can't be told, it may have
	}
	if r.BootID != e.bootID {
		r.rebooted(e.bootID, time.Now())
	}
	r.back = time.Now()
	e.spawn(r)
	return nil
}

// load reads a run that this version of the agent can carry on with.
func (e *Engine) load(id runner.RunID) (*Run, error) {
	r := new(Run)
	if err := readJSON(e.runFile(id), r); err != nil {
		return nil, err
	}
	return r, r.usable(id)
}

// outlast waits for the last command of a run that the agent can't carry on with. Until it has ended, no other job runs
// beside it.
func (e *Engine) outlast(ctx context.Context, id runner.RunID) {
	no := func(a abortRequest) {
		a.reply <- refused("the agent can't carry on with %s, and only waits for its last command to end", id.Title())
	}
	done := make(chan bool, 1)
	go func() {
		n, ok := e.last(ctx, id)
		if ok && n > 0 {
			_, err := e.follow(ctx, runner.Command{Run: id, N: n})
			ok = ctx.Err() == nil || err == nil
		}
		done <- ok
	}()
	for {
		select {
		case ok := <-done:
			if ok {
				e.insist(ctx, id, func() error {
					e.mu.Lock()
					defer e.mu.Unlock()
					return e.change(func(a *agentState) { a.Current = nil })
				}, no)
			}
			return
		case a := <-e.aborts:
			no(a)
		}
	}
}

// usable says whether this version of the agent can carry on with a run that it read.
func (r *Run) usable(id runner.RunID) error {
	switch {
	case r.Format != runFormat:
		return fmt.Errorf("its run.json has format %d, and this version of the agent knows %d", r.Format, runFormat)
	case r.ID != id:
		return fmt.Errorf("its run.json is %s's", r.ID)
	case !r.Plan.sound() || !r.placed():
		return errors.New("its run.json makes no sense")
	}
	return nil
}

// placed says whether a run is at a place in its plan that it can have come to, as far as it relies on that.
func (r *Run) placed() bool {
	if len(r.Steps) != len(r.Plan.Steps) || r.Step < 0 || r.Step >= len(r.Steps) || r.Try < 0 || r.Command < 0 || r.Next < 0 ||
		r.Used < 0 || r.Away < 0 || r.Waited < 0 || r.Lost < 0 {
		return false
	}
	s := r.Plan.Steps[r.Step]
	if r.Next > 0 && r.Next >= len(s.Run) || r.Phase != Forward && r.Early == "" {
		return false
	}
	going := r.Result == "" // once it has ended, only its result counts
	if going && (r.Running && r.Try == 0 || s.Reboot != "" && r.Try > 0) {
		return false
	}
	switch r.Phase {
	case Forward:
		return true
	case Back:
		return !going || r.isUndo()
	case Closing:
		return r.Step == r.Plan.Closing
	}
	return false
}

// sound says whether a plan is one that newPlan could have made, as far as a run relies on it.
func (p Plan) sound() bool {
	n := len(p.Steps)
	if n == 0 || p.LeaseFrom < 0 || p.LeaseFrom > p.LeaseTo || p.LeaseTo > n || p.NoReturn < -1 || p.NoReturn >= n ||
		p.Closing < -1 || p.Closing >= n || p.Closing >= 0 && p.Closing != p.LeaseTo-1 {
		return false
	}
	for i, s := range p.Steps {
		runs := len(s.Run) > 0 && !slices.ContainsFunc(s.Run, func(argv []string) bool { return len(argv) == 0 })
		if runs == (s.Reboot != "") || runs && s.Timeout <= 0 || !runs && (i == p.Closing || s.Every != 0) || s.Every < 0 ||
			s.Undo != 0 && (s.Undo <= i || s.Undo >= n || p.Steps[s.Undo].Reboot != "") {
			return false
		}
	}
	return true
}

func (e *Engine) spawn(r *Run) {
	r.noLease = e.noLease
	e.runs.Go(func() { e.drive(e.life, r) })
}

// drive takes a run to its end. When ctx ends first, the run is as it was last written down.
func (e *Engine) drive(ctx context.Context, r *Run) {
	abort := func(a abortRequest) { e.abort(r, a) }
	var said time.Time
	for ctx.Err() == nil {
		next := r.next(time.Now())
		// Before it happens: an agent that finds a command's number used knows that it may have run.
		written := e.insist(ctx, r.ID, func() error {
			r.due(time.Now())
			err := writeJSON(e.runFile(r.ID), r)
			r.Unwritten = r.Unwritten || err != nil
			return err
		}, abort)
		switch { // by the run and not by next: if that had to wait, the run may have been aborted, or it was too late
		case !written:
			return
		case r.Result != "":
			e.over(ctx, r)
			return
		case !r.WaitUntil.IsZero():
			if !e.pause(ctx, r, min(next.wait, time.Until(r.WaitUntil))) {
				return
			}
		case r.Running:
			r.begun = true
			exit, err := e.command(ctx, r, next)
			switch now := time.Now(); {
			case err == nil:
				r.report(filepath.Join(e.commands.Dir(r.ID), fmt.Sprintf("%02d.facts", r.Command)), now)
				r.ended(exit, now)
			case !errors.Is(err, runner.ErrNotMade): // ctx ended
				return
			default:
				if now.Sub(said) >= time.Minute {
					e.log.Error("the run waits, because a command can't be started", "run", r.ID.String(), "error", err)
					said = now
				}
				r.begun, r.Unwritten = false, true
				if r.AbortedBy != "" {
					r.giveUp(now)
				}
				if r.Running && !e.pause(ctx, r, retryDisk) {
					return
				}
			}
		}
	}
}

// over notes in agent.json that a run has ended, and that the agent is blocked if it is.
func (e *Engine) over(ctx context.Context, r *Run) {
	e.insist(ctx, r.ID, func() error {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.change(func(a *agentState) {
			a.Current = nil
			if r.Result == Blocked {
				a.block(r.ID, r.Why, r.Ended)
			}
		})
	}, func(a abortRequest) { e.abort(r, a) })
}

// retryDisk is how long a run waits before it tries again to write something down.
const retryDisk = 5 * time.Second

// insist writes something down, again and again until it works or ctx ends. Without it nothing more may happen: after a
// restart the agent would do the same thing twice. A full disk is the usual reason, and it says so in the journal. A
// person may abort the run meanwhile.
func (e *Engine) insist(ctx context.Context, id runner.RunID, write func() error, abort func(abortRequest)) bool {
	for tries := 0; ; tries++ {
		err := write()
		if err == nil {
			return true
		}
		if tries%12 == 0 { // once a minute
			e.log.Error("the run waits, because where it is can't be written down", "run", id.String(), "error", err)
		}
		select {
		case <-ctx.Done():
			return false
		case a := <-e.aborts:
			abort(a)
		case <-time.After(retryDisk):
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

// command runs the command that a run is at, or follows it if it was started before the agent restarted. An error is
// runner.ErrNotMade, and it wasn't started; or ctx ended, and it carries on.
func (e *Engine) command(ctx context.Context, r *Run, next action) (runner.Exit, error) {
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
			switch {
			case d.err == nil:
				return d.exit, nil
			case errors.Is(d.err, runner.ErrNotMade) || ctx.Err() != nil && errors.Is(d.err, ctx.Err()):
				return runner.Exit{}, d.err
			}
			// It wasn't started, or nobody can tell how it ended: it has failed either way.
			note := d.err.Error()
			if d.exit.NeverStarted {
				note = "couldn't be started: " + note
			}
			return runner.Exit{Code: -1, Note: note, NeverStarted: d.exit.NeverStarted}, nil
		case a := <-e.aborts:
			if e.abort(r, a) {
				go e.stop(stopping, c)
			}
		}
	}
}

func (e *Engine) follow(ctx context.Context, c runner.Command) (runner.Exit, error) {
	out := func(l runner.Line) { e.output(c.Run, c.N, l) }
	last, ok := e.last(ctx, c.Run)
	switch {
	case !ok:
		return runner.Exit{}, ctx.Err()
	case last < c.N:
		return e.commands.Run(ctx, c, out)
	}
	return e.commands.Attach(ctx, c.Run, c.N, 0, out)
}

// last is the number of the last command that a run started. While that can't be told, nothing is started a second time:
// it waits. It says false when ctx ended.
func (e *Engine) last(ctx context.Context, id runner.RunID) (int, bool) {
	for {
		n, err := e.commands.Last(id)
		if err == nil {
			return n, true
		}
		e.log.Error("can't read the run's folder", "run", id.String(), "error", err)
		select {
		case <-ctx.Done():
			return 0, false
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
		again := 100 * time.Millisecond
		if !errors.Is(err, fs.ErrNotExist) && ctx.Err() == nil {
			e.log.Error("an aborted command couldn't be stopped yet", "run", c.Run.String(), "command", c.N, "error", err)
			again = 5 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(again):
		}
	}
}
