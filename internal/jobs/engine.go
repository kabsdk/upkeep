package jobs

import (
	"cmp"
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
	"sync"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// commands is what the engine asks of the command runner, or of a test's.
type commands interface {
	Run(ctx context.Context, c runner.Command, out func(runner.Line)) (runner.Exit, error)
	Attach(ctx context.Context, c runner.Command, from int64, out func(runner.Line)) (runner.Exit, error)
	Stop(ctx context.Context, run runner.RunID, n int) error
	Last(run runner.RunID) (int, error)
	Dir(run runner.RunID) string
	Trim(run runner.RunID, limit int64) (int64, error)
	Trimmed(run runner.RunID) error
	Reboot(ctx context.Context) (asked bool, err error)
	GoingDown(ctx context.Context) (bool, error)
}

// Engine runs the agent's jobs, one at a time.
type Engine struct {
	life     context.Context // when it ends, the agent stops; commands carry on
	state    string          // agentconfig.StateDir, but for a test
	cfg      *agentconfig.Config
	commands commands
	log      *slog.Logger
	bootID   string
	uptime   func() (time.Duration, error)
	zone     string // the file with the machine's time zone
	watcher  Watcher
	wire     lease.Wire
	locked   *os.File // held open for its lock
	lease    *lease.Member

	// mu guards agent, stuck and telling. The lease calls forgot while it is locked itself, so nobody may have mu and then call it,
	// but for View, Down and Alone, which wait for nobody who may want mu.
	mu    sync.Mutex
	agent agentState // Current is a run that this process is busy with, until life ends
	stuck string     // what keeps that run from going on, if anything does
	// The run that has just ended, until the watcher has heard so: whoever asks how it ended hears it from there.
	telling runner.RunID
	heard   int // how often blockFor was called
	// The number of the Upkeep server's request that begin starts a run for, to write down with it; 0 for none.
	request uint64
	// The run that begin starts is one that the Upkeep server asked for, and counts as one of its starts.
	asked bool
	dates map[string]Dates
	// What again has read of each job's runs since agent.json last changed, as it does when a run begins and once one has ended.
	since map[string]counted

	aborts chan abortRequest // to the run that is going on
	runs   sync.WaitGroup
	beside sync.WaitGroup // what goes on beside the runs
}

type abortRequest struct {
	run   runner.RunID
	by    string
	reply chan error // holds one, so that a run never waits for whoever asked
}

// agentState is what the agent knows apart from its runs, in agent.json in its state directory.
type agentState struct {
	Format  int               `json:"format"`
	Numbers map[string]uint64 `json:"numbers"` // the number of each job's last run
	// When that run began, whoever started it. If what the agent kept of the run is gone, this is all that it knows of it,
	// and min_interval goes by it. Nothing for a job whose last run an older version of the agent started.
	Began   map[string]time.Time `json:"began,omitempty"`
	Current *current             `json:"current,omitempty"` // the run that is going on, or was when the agent stopped
	Blocked []Block              `json:"blocked,omitempty"` // one for each job that blocked it; upkeep-agent resume takes the first that is not a stray one
	Reboot  *PendingReboot       `json:"reboot,omitempty"`
	Request *Answered            `json:"request,omitempty"` // the Upkeep server's last job request, and its answer
	// When the runs began that the Upkeep server started, of each job, the latest last: no more than StartsAnHour of each.
	// Here and not read from the runs, so that neither the clean-up, nor a run that cannot be read, nor a hundred runs that
	// did nothing make the agent lose count. A machine that was rebuilt has none, and starts anew.
	Starts map[string][]time.Time `json:"starts,omitempty"`
}

// GoingOn is the run that has not ended, by what agent.json in the agent's state directory has, or "". It can be asked while the agent
// does not run.
func GoingOn(data []byte) (string, error) {
	var a agentState
	if err := durable.DecodeJSON("agent.json", data, &a); err != nil {
		return "", err
	}
	if a.Format != agentFormat {
		return "", fmt.Errorf("agent.json has format %d, and this version of the agent knows %d", a.Format, agentFormat)
	}
	if a.Current == nil {
		return "", nil
	}
	return a.Current.Title(), nil
}

// blocked is the first block, or nil if the agent is not blocked.
func (a *agentState) blocked() *Block {
	if len(a.Blocked) == 0 {
		return nil
	}
	return &a.Blocked[0]
}

// first is that one, as others are shown it.
func (e *Engine) first() *Block {
	if len(e.agent.Blocked) == 0 {
		return nil
	}
	return &e.shown(e.agent.Blocked[:1])[0]
}

// current is the run that is going on.
type current struct {
	runner.RunID
	Lease   string  `json:"lease,omitempty"`   // that of the block when the run went on with it
	Closing *string `json:"closing,omitempty"` // only read, from 0.1.0
}

// Block says why the agent takes no more jobs that need the lease, until the run that it names has been resumed.
type Block struct {
	Run   runner.RunID `json:"run"`
	Why   string       `json:"why"`
	Since time.Time    `json:"since"` // also after a run that went on with it and stopped again
	// The step at which the job stopped, and from which it can go on. Empty if nobody knows, as on a machine that may have been restored, and
	// then a person has to name the step.
	Step string `json:"step,omitempty"`
	// The ID of the lease that blocked it, if the machine did not know how that had ended: see blockFor.
	Lease   string  `json:"lease,omitempty"`
	Closing *string `json:"closing,omitempty"` // only read, from 0.1.0
	// The machine's own name if the block is a stray one, in what others are shown. It goes by the config, so agent.json does not have it.
	Forget string `json:"forget,omitempty"`
}

// stray says whether what blocks the agent is a lease that it knows nothing of, such as one that another member told it of, and no job in the
// config can have it. So no run can go on with that, and root ends the block with upkeep-agent lease forget. The machine has one of them at
// most: a member that somebody has broken into can make up as many leases as it likes (decision 88). 0.1.0 wrote no ID with such a block.
func (e *Engine) stray(b Block) bool {
	if b.Lease == "" && (b.Step != "" || !strings.HasPrefix(b.Why, hadLease) && !strings.HasPrefix(b.Why, hadForgotten)) {
		return false
	}
	return !e.leases(b.Run.Job)
}

// leases says whether the config has that job, with a step that needs the lease.
func (e *Engine) leases(job string) bool {
	j := e.cfg.Jobs[job]
	if j == nil {
		return false
	}
	_, end := j.LeaseSteps()
	return end > 0
}

// shown are blocks as others are shown them.
func (e *Engine) shown(blocks []Block) []Block {
	all := slices.Clone(blocks)
	for i, b := range all {
		if e.stray(b) {
			all[i].Forget = e.cfg.AgentName
		}
	}
	return all
}

// gather makes one of all stray blocks, the first: agent.json may be from 0.1.0, or the config may have lost a job since.
func (e *Engine) gather() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var kept []Block
	first := -1
	for _, b := range e.agent.Blocked {
		switch {
		case !e.stray(b):
			kept = append(kept, b)
		case first < 0:
			first, kept = len(kept), append(kept, b)
		default:
			kept[first].Why = kept[first].with(b)
			e.log.Warn(b.Run.Title()+" blocks the agent together with "+kept[first].Run.Title()+" from now on: no job in the config can have had the lease for either", "why", b.Why)
		}
	}
	if len(kept) == len(e.agent.Blocked) {
		return nil
	}
	return e.change(func(a *agentState) { a.Blocked = kept })
}

const agentFormat = 1

// Refused says why a job was not started, or a run was not aborted.
type Refused struct{ Why string }

func (r Refused) Error() string { return "refused: " + r.Why }

func refused(format string, a ...any) error { return Refused{fmt.Sprintf(format, a...)} }

// Open makes the engine for a config that check-config accepts, and carries on with the run that was going on when the
// agent stopped. When ctx ends, the engine stops: a command that runs carries on, and the next Open finds it again.
//
// Only one engine may be open on a machine, whoever started it: two would start the same command twice.
//
// wire takes messages to the other members of the group. What they send goes to Member.
func Open(ctx context.Context, cfg *agentconfig.Config, r *runner.Runner, log *slog.Logger, w Watcher, wire lease.Wire) (*Engine, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	return open(&Engine{life: ctx, state: agentconfig.StateDir, cfg: cfg, commands: r, log: log, watcher: w, wire: wire,
		bootID: strings.TrimSpace(string(b)), uptime: uptime, zone: "/etc/localtime"})
}

func open(e *Engine) (*Engine, error) {
	e.aborts = make(chan abortRequest)
	if err := os.MkdirAll(e.state, 0o700); err != nil {
		return nil, err
	}
	if err := e.lock(); err != nil {
		return nil, err
	}
	if err := e.carryOn(); err != nil {
		e.locked.Close()
		return nil, err
	}
	e.beside.Go(func() { e.tidy(e.life) })
	e.beside.Go(func() { e.lease.Run(e.life) })
	return e, nil
}

// carryOn reads what the agent knows, and carries on with the run that was going on.
func (e *Engine) carryOn() error {
	recalled, err := e.read()
	if err != nil {
		return err
	}
	e.date()
	if err := e.gather(); err != nil {
		return err
	}
	g := lease.Group{Members: []string{e.cfg.AgentName}, Keys: e.cfg.Keys} // a single is one too, so that all of this works the same there
	if e.cfg.Group != nil {
		g.Members, g.Block = e.cfg.Group.Members, e.cfg.GroupHash()
	}
	e.lease, err = lease.Join(filepath.Join(e.state, "lease.json"), e.cfg.AgentName, e.bootID, g, e.wire, e.log, e.forgot)
	if err != nil {
		return err
	}
	if why := e.dropped(); why != "" { // check-config refuses such a config, so somebody went past it (decision 43)
		e.log.Warn("no job that needs the lease runs: " + why)
	}
	if v := e.lease.View(); recalled && v.Forgot && v.Mine != nil && !v.Mine.ByHand() { // the runs know nothing of this lease, or only an older step
		if err := e.blockFor(*v.Mine, hadForgotten); err != nil {
			return err
		}
	}
	if err := e.takeUp(); err != nil {
		return err
	}
	return e.tidyLease()
}

// Member is this machine in its group.
func (e *Engine) Member() *lease.Member { return e.lease }

// read reads agent.json, or recalls what it would say.
func (e *Engine) read() (recalled bool, err error) {
	err = durable.ReadJSON(e.agentFile(), &e.agent)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		e.agent, recalled = agentState{Format: agentFormat}, true
		if err := e.recall(); err != nil {
			return true, err
		}
	case err != nil:
		// It may say that the agent is blocked, so it cannot be taken for empty.
		return false, fmt.Errorf("%w. This file says whether the agent is blocked, and which run was going on. If a newer "+
			"version of the agent wrote it, install that one. If it is damaged, look at the machine first, and then delete "+
			"the file: the agent finds out the same from its runs in %s", err, e.runsDir())
	case e.agent.Format != agentFormat:
		return false, fmt.Errorf("%s has format %d, and this version of the agent knows %d. A newer version wrote it: install "+
			"that one", e.agentFile(), e.agent.Format, agentFormat)
	}
	if e.agent.Numbers == nil {
		e.agent.Numbers = map[string]uint64{}
	}
	if p := e.agent.Reboot; p != nil && p.BootID != e.bootID {
		e.agent.Reboot = nil // it has happened
	}
	return recalled, nil
}

// recall finds out from the runs' own files what agent.json would say, when there is none. On a new machine there are no
// runs. But somebody may have deleted the file, and that must not make the agent forget that it is blocked or in the
// middle of a run.
func (e *Engine) recall() error {
	runs, err := e.numbers()
	if err != nil {
		return err
	}
	var lost *current // the latest run that cannot be read: its last command may still run
	var lostAt time.Time
	for _, job := range slices.Sorted(maps.Keys(runs)) {
		id := runner.RunID{Job: job}
		var r *Run
		for _, id.Number = range runs[job] {
			if e.aside(id) {
				continue
			}
			// Without run.json it is no run's folder, or the disk was full when the run was to begin: unless a command of it
			// has files there, and then it was a run, and nobody knows how far it came.
			if r, err = e.load(id); !errors.Is(err, fs.ErrNotExist) {
				break
			}
			if n, lerr := e.commands.Last(id); lerr != nil || n > 0 {
				err = errors.New("its run.json is gone, and it has started commands")
				break
			}
		}
		if err == nil && r != nil {
			e.agent.needsReboot(r, e.bootID)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err == nil && r == nil: // nothing but copies
		case job == lease.JobByHand && (err != nil || r.Result == "" && e.agent.Current != nil): // it ran nothing but checks
		case err != nil:
			e.agent.block(Block{Run: id, Why: "agent.json is gone, and this run cannot be read: " + err.Error(), Since: time.Now()})
			if info, err := os.Stat(e.commands.Dir(id)); err == nil && (lost == nil || info.ModTime().After(lostAt)) {
				lost, lostAt = &current{RunID: id}, info.ModTime()
			}
		case r.onlyChecked() && r.Result != "" && r.Result != Succeeded && r.Result != RebootPending:
			e.agent.block(Block{Run: *r.Resumes, Why: "agent.json is gone, and " + id.Title() + " did not unblock it: " + r.Why, Since: r.Ended})
		case r.Result == Blocked:
			e.agent.blockedBy(r)
		case r.Result != "":
		case e.agent.Current == nil:
			e.agent.Current = &current{RunID: id}
			if r.Resumes != nil && r.Held {
				e.agent.block(Block{Run: *r.Resumes, Why: "agent.json is gone, and " + id.Title() + ", which goes on with it, has not ended", Since: r.Started})
			}
		default:
			e.agent.block(Block{Run: id, Why: "agent.json is gone, and two runs have not ended", Since: time.Now()})
		}
	}
	if e.agent.Current == nil && lost != nil { // no other job runs beside it: see outlast
		e.agent.Current = lost
	}
	return nil
}

// blockOf is what a job blocks the agent for, or nil.
func (a *agentState) blockOf(job string) *Block {
	i := slices.IndexFunc(a.Blocked, func(b Block) bool { return b.Run.Job == job })
	if i < 0 {
		return nil
	}
	return &a.Blocked[i]
}

// goesOnWith says whether a block is the one that a resumed run goes on with. If another member has told of a later lease of the job since the
// run began, it is not, also if that lease names the same run: it keeps the name of the first one however often it is resumed.
func (a *agentState) goesOnWith(r *Run, b *Block) bool {
	return b.Run == *r.Resumes && a.Current != nil && b.Lease == a.Current.Lease
}

// block notes what blocks the agent. A job has one block, its latest, and the machine is blocked since the first.
func (a *agentState) block(by Block) {
	if b := a.blockOf(by.Run.Job); b != nil {
		by.Since = b.Since
		*b = by
		return
	}
	a.Blocked = append(a.Blocked, by)
}

const ranNoStep = ". It has run no step: "

// blockedBy notes a run that ended as blocked. If another member has told of a later lease of the job since it began, that one's block stays.
// If the run goes on with a blocked one and has run no step, what went wrong before it is still to be repaired, and its reason begins with that.
func (a *agentState) blockedBy(r *Run) {
	b, why := a.blockOf(r.ID.Job), r.Why
	if b != nil && (r.Resumes == nil || !a.goesOnWith(r, b)) {
		return
	}
	if r.Resumes != nil && !slices.ContainsFunc(r.Steps, func(s StepRecord) bool { return s.Commands > 0 }) {
		before, again := "it goes on with "+r.Resumes.Title(), false
		if b != nil {
			if before, _, again = strings.Cut(b.Why, ranNoStep); !again {
				before = "it goes on with " + r.Resumes.Title() + ", which had blocked the agent: " + b.Why
			}
		}
		why = before + ranNoStep + r.Why
	}
	a.block(Block{Run: r.ID, Why: why, Since: r.Ended, Step: r.stoppedAt()})
}

// lock makes sure that this engine is the only one on the machine, until Close or the end of the process.
func (e *Engine) lock() error {
	path := filepath.Join(e.state, "lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errors.New("another upkeep-agent is running on this machine already")
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	e.locked = f
	return nil
}

func (e *Engine) agentFile() string { return filepath.Join(e.state, "agent.json") }

func (e *Engine) runsDir() string { return filepath.Join(e.state, "runs") }

func (e *Engine) runFile(id runner.RunID) string {
	return filepath.Join(e.commands.Dir(id), "run.json")
}

// Start starts a job, for whoever by names, and says which run it became. A Refused error says why it was not started.
//
// With ignoreLimit it reboots the machine also when the reboot limit says no. Only root may ask for that (decision 30).
//
// there says whether whoever asked still waits to hear that. The disk may hang for a while, and they may have given up
// by then: the run ends as aborted, and has run nothing.
func (e *Engine) Start(job, by string, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	return e.startFor(job, by, func(*agentconfig.Job) error { return nil }, ignoreLimit, there)
}

// StartRemote is Start for the Upkeep server, on behalf of whoever by names. It starts only what the config lets the
// server start, and when (decision 35), and never ignores the reboot limit. The agent cannot check who asked the server,
// so the job log says that the server says so.
func (e *Engine) StartRemote(job, by string, there func() bool) (runner.RunID, error) {
	if by != "" {
		by = "the Upkeep server, for " + by
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asking(func() (runner.RunID, error) {
		return e.start(job, by, func(j *agentconfig.Job) error { return e.remote(job, j) }, false, there)
	})
}

// asking runs start, which is for the Upkeep server.
func (e *Engine) asking(start func() (runner.RunID, error)) (runner.RunID, error) {
	e.asked = true
	defer func() { e.asked = false }()
	return start()
}

func (e *Engine) startFor(job, by string, may func(*agentconfig.Job) error, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id, err := e.start(job, by, may, ignoreLimit, there)
	if err != nil {
		e.log.Warn("not started", "job", job, "by", by, "error", err)
	}
	return id, err
}

func (e *Engine) start(job, by string, may func(*agentconfig.Job) error, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	none := runner.RunID{}
	if err := e.takes(by); err != nil {
		return none, err
	}
	j, ok := e.cfg.Jobs[job]
	if !ok {
		return none, refused("the config has no job %q; its jobs are %s", job, strings.Join(slices.Sorted(maps.Keys(e.cfg.Jobs)), ", "))
	}
	if ignoreLimit && !slices.ContainsFunc(j.Steps, func(s *agentconfig.Step) bool { return s.Reboot != "" }) {
		return none, refused("%s has no reboot step, so there is no reboot limit to ignore", job)
	}
	if _, to := j.LeaseSteps(); to > 0 {
		if b := e.first(); b != nil {
			then := "Look at the machine, then run upkeep-agent resume on it, as root"
			if b.Forget != "" {
				then = b.Then()
			}
			return none, refused("it is blocked since %s, and %s needs the lease. The reason is %s, %s. %s", b.Since.Format(time.DateTime+" MST"), job, b.Run.Title(), b.Why, then)
		}
		if l := e.lease.View().Mine; l != nil && l.ByHand() {
			return none, refused("%s needs the lease, and root has it since %s, %s, asked for by %s. When the machine is well again: sudo upkeep-agent lease release", job,
				l.Since.Local().Format(time.DateTime+" MST"), l.Purpose(), l.By)
		}
		if why := e.dropped(); why != "" {
			return none, refused("%s needs the lease, and %s", job, why)
		}
		if why := e.lease.Down(); why != "" {
			return none, refused("%s needs the lease, and %s", job, why)
		}
	}
	if err := may(j); err != nil { // last: what it refuses says that root can start the job
		return none, err
	}
	return e.begin(job, there, func(id runner.RunID) *Run {
		r := newRun(id, j, by, e.bootID, time.Now())
		r.IgnoreLimit = ignoreLimit
		return r
	})
}

// takes says why the agent takes nothing from whoever by names now, or nothing if it does.
func (e *Engine) takes(by string) error {
	switch c := e.agent.Current; {
	case e.life.Err() != nil:
		return refused("the agent is stopping")
	case by == "":
		return refused("nobody is named who asks for it")
	case c != nil:
		return refused("it is running %s, and runs one job at a time", c.Title())
	}
	return nil
}

// Resume goes on with the run that blocked the agent, for whoever by names: from the step at which that stopped, or from the one that from
// names, to the end of the job as the config has it now. It is a run of its own. Once it has passed the last step with the lease, it does not
// block the agent any more. If more than one job did, each needs a Resume of its own; a stray block has no run to go on with, and Forget ends
// it. ignoreLimit and there are as for Start. A Refused error says why nothing was done.
func (e *Engine) Resume(by, from string, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	down, err := e.commands.GoingDown(e.life) // before the lock: systemd may take a while to answer
	e.mu.Lock()
	defer e.mu.Unlock()
	id, err := e.resume(by, from, ignoreLimit, down, err, there)
	if err != nil {
		e.log.Warn("not resumed", "by", by, "error", err)
	}
	return id, err
}

func (e *Engine) resume(by, from string, ignoreLimit, down bool, unsure error, there func() bool) (runner.RunID, error) {
	none := runner.RunID{}
	if err := e.takes(by); err != nil {
		return none, err
	}
	b := e.first()
	if b == nil {
		return none, refused("the agent is not blocked, so there is nothing to go on with. To start a job: sudo upkeep-agent run JOB")
	}
	i := slices.IndexFunc(e.agent.Blocked, func(b Block) bool { return !e.stray(b) })
	if i < 0 {
		return none, refused("%s blocked it: %s. %s", b.Run.Title(), b.Why, b.Then())
	}
	b = &e.agent.Blocked[i]
	const again = "in %s, and then: sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent && sudo upkeep-agent resume"
	job := b.Run.Job
	j, ok := e.cfg.Jobs[job]
	if !ok {
		return none, refused("%s blocked it, and the config that the agent runs with has no job %s any more. Put the job back "+again, b.Run.Title(), job, agentconfig.DefaultPath)
	}
	first, end := j.LeaseSteps()
	if end == 0 {
		return none, refused("%s blocked it, and in the config that the agent runs with no step of job %s has the lease any more. Give the step that changes the machine lease: true, "+
			"and put a check after it, with lease: true and retry, "+again+" --from-step with the name of the check", b.Run.Title(), job, agentconfig.DefaultPath)
	}
	var names []string
	for _, s := range j.Steps[first:end] {
		names = append(names, s.Name)
	}
	name := cmp.Or(from, b.Step)
	step := slices.Index(names, name)
	if choose := fmt.Sprintf("Its steps with the lease are %s. Look at the machine, and name the first one that is still to run: sudo upkeep-agent resume --from-step STEP",
		strings.Join(names, ", ")); step < 0 {
		switch {
		case from != "":
			return none, refused("job %s, which blocked it, has no step %q with the lease. %s", job, from, choose)
		case b.Step == "":
			return none, refused("%s blocked it, and the agent does not know from which step it can go on: %s. %s", b.Run.Title(), b.Why, choose)
		}
		return none, refused("%s blocked it at step %s, and in the config that the agent runs with the job has no such step with the lease. %s", b.Run.Title(), b.Step, choose)
	}
	if ignoreLimit && !slices.ContainsFunc(j.Steps[first+step:], func(s *agentconfig.Step) bool { return s.Reboot != "" }) {
		return none, refused("%s has no reboot step from step %s on, so there is no reboot limit to ignore", job, name)
	}
	switch {
	case unsure != nil:
		return none, refused("the agent cannot tell whether the machine is going down: %v", unsure)
	case down:
		return none, refused("the machine is going down. Resume the job once it has booted")
	}
	reboots := from != "" && j.Steps[first+step].Reboot != ""
	if why := e.rebootLimit(time.Now()); why != "" && reboots && !ignoreLimit {
		without := ""
		if step+1 < len(names) {
			without = ". To go on without the reboot: sudo upkeep-agent resume --from-step " + names[step+1]
		}
		return none, refused("the machine cannot reboot now: %s. To reboot it all the same: sudo upkeep-agent resume --from-step %s --ignore-reboot-limit%s", why, name, without)
	}
	confirm, free := ConfirmMust, from != "" && step == len(names)-1 && j.EndsWithCheck()
	if why := cmp.Or(e.dropped(), e.lease.Down()); why != "" && !free {
		return none, refused("it needs the lease before it goes on, and %s%s", why, e.alone(job))
	}
	switch {
	case e.lease.Alone():
		confirm = ""
	case free:
		confirm = ConfirmNever
	}
	return e.begin(job, there, func(id runner.RunID) *Run {
		r := newResume(id, b.Run, j, first+step, confirm, by, e.bootID, time.Now())
		r.IgnoreLimit = ignoreLimit
		if reboots { // the step before it, which root did by hand, cannot ask for it
			r.RebootBy = name
		}
		return r
	})
}

// begin makes a job's next run and starts it.
func (e *Engine) begin(job string, there func() bool, plan func(runner.RunID) *Run) (runner.RunID, error) {
	none := runner.RunID{}
	number, err := e.number(job)
	if err != nil {
		return none, err
	}
	// The run's own file first: the agent's then never names a run that is not there. It says that the run never began until
	// drive writes it, right before the first command. If the agent goes down in between, whoever asked for the run may have
	// given up, and the next agent must not begin it.
	r := plan(runner.RunID{Job: job, Number: number})
	r.MaxOutput, r.Pending = e.cfg.Runs.MaxOutput.Bytes, e.agent.Reboot
	if err := os.MkdirAll(e.commands.Dir(r.ID), 0o700); err != nil {
		return none, err
	}
	if err := errors.Join(durable.WriteJSON(e.runFile(r.ID), r.neverBegan(time.Now())), durable.Sync(e.runsDir())); err != nil {
		return none, err
	}
	err = e.change(func(a *agentState) {
		a.Numbers[job] = number
		a.Began = maps.Clone(a.Began)
		if a.Began == nil {
			a.Began = map[string]time.Time{}
		}
		a.Began[job] = r.Started
		a.Current = &current{RunID: r.ID}
		if r.Resumes != nil {
			a.Current.Lease = a.blockOf(job).Lease
		}
		if e.request != 0 {
			a.Request = &Answered{Seq: e.request, Job: r.ID.Job, Run: &r.ID, Started: r.Started}
		}
		if e.asked { // in the same write as the run: the two are never apart
			a.Starts = maps.Clone(a.Starts)
			if a.Starts == nil {
				a.Starts = map[string][]time.Time{}
			}
			all := append(slices.Clone(a.Starts[job]), r.Started)
			a.Starts[job] = all[max(0, len(all)-agentconfig.StartsAnHour):]
		}
	})
	if err != nil {
		return none, err
	}
	what := "started"
	leftOut := ""
	if r.Resumes != nil {
		what, leftOut = r.goesOn(e.agent.blockOf(job).Step)
	}
	switch r.Hand {
	case Take:
		what = "started, to take the lease to work on the machine by hand"
	case Release:
		what = "started, to end the lease that the machine has for work by hand"
	}
	what += ", asked for by " + r.By
	if r.IgnoreLimit {
		what += ", ignoring the reboot limit"
	}
	if r.Confirm == ConfirmNever {
		what += ", without asking the other members of the group for the lease, and without the peer checks"
	}
	what += leftOut
	e.tell(Event{Run: r.ID, At: r.Started, By: r.By, Begins: true, Text: what, Resumes: r.Resumes})
	if !there() { // last of all: the disk may hang, and the journal too
		r.end(Aborted, r.By+" had stopped waiting before it could begin", time.Now())
	}
	e.spawn(r, r.snapshot())
	return r.ID, nil
}

// tell notes an event in the job log, and passes it on.
func (e *Engine) tell(v Event) {
	level := slog.LevelInfo
	if v.Bad {
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{slog.String("run", v.Run.String()), slog.String("job", v.Run.Job)}
	if v.Resumes != nil {
		attrs = append(attrs, slog.String("resumes", v.Resumes.String()))
	}
	for _, a := range []slog.Attr{slog.String("step", v.Step), slog.String("by", v.By), slog.String("result", string(v.Result))} {
		if a.Value.String() != "" {
			attrs = append(attrs, a)
		}
	}
	e.log.LogAttrs(context.Background(), level, v.Text, attrs...)
	e.watcher.Event(v)
}

// tellEnd tells a run's end, which over or outlast has noted.
func (e *Engine) tellEnd(v Event) {
	e.tell(v)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.telling == v.Run {
		e.telling = runner.RunID{}
	}
}

func (e *Engine) tellNews(r *Run) {
	for _, v := range r.news(time.Now()) {
		e.tell(v)
	}
	if r.gaveBack {
		r.gaveBack = false
		e.tellOver(r)
	}
}

// tellOver tells that the machine does not have the lease any more.
func (e *Engine) tellOver(r *Run) {
	e.tell(Event{Run: r.ID, At: time.Now(), Text: leaseOver, Resumes: r.Resumes, Lease: link.LeaseOver})
}

// trouble tells what keeps a run from going on.
func (e *Engine) trouble(id runner.RunID, what string) {
	e.tell(Event{Run: id, At: time.Now(), Bad: true, Text: what})
}

// waits notes what the run waits for, until it is called with nothing.
func (e *Engine) waits(what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stuck = what
}

// number is the next run's number: higher than the last one's, and than any folder's, in case agent.json was deleted.
//
// It counts from what this machine did itself, and from nothing else. A machine that was restored or rebuilt hears from the
// others of its lease, and of the run that it was for, which its own files do not have. That name is another member's word:
// the next run does not take it, such as the one that goes on with it, and nothing is counted from it. Else a member
// that says "the highest number there is" would leave this machine without a next run, and so without upkeep-agent resume.
func (e *Engine) number(job string) (uint64, error) {
	runs, err := e.numbers()
	n := max(e.agent.Numbers[job], slices.Max(append(runs[job], 0)))
	if err == nil && n >= runner.MaxNumber {
		err = fmt.Errorf("job %s cannot have another run: its last was #%d, and #%d is the highest that a run can have. The "+
			"number is in %s, and in the names of the folders in %s", job, n, uint64(runner.MaxNumber), e.agentFile(), e.runsDir())
	}
	for n++; err == nil && e.named(runner.RunID{Job: job, Number: n}); n++ { // at most once for a block and once for the lease
	}
	if err == nil && n > runner.MaxNumber {
		err = fmt.Errorf("job %s cannot have another run: #%d is the highest that a run can have", job, uint64(runner.MaxNumber))
	}
	return n, err
}

// named says whether a block or the machine's lease names a run: one that this machine may have no record of.
func (e *Engine) named(id runner.RunID) bool {
	l := e.lease.View().Mine
	return l != nil && l.Run == id || slices.ContainsFunc(e.agent.Blocked, func(b Block) bool { return b.Run == id })
}

// numbers are those of each job's runs that have a folder, the highest first.
func (e *Engine) numbers() (map[string][]uint64, error) {
	entries, err := os.ReadDir(e.runsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	runs := map[string][]uint64{}
	for _, d := range entries {
		i := strings.LastIndexByte(d.Name(), '-')
		if i < 1 {
			continue
		}
		if n, err := strconv.ParseUint(d.Name()[i+1:], 10, 63); err == nil {
			runs[d.Name()[:i]] = append(runs[d.Name()[:i]], n)
		}
	}
	for _, n := range runs {
		slices.SortFunc(n, func(a, b uint64) int { return cmp.Compare(b, a) })
	}
	return runs, nil
}

// change changes agent.json. If it says that it could not, the agent goes on as if nothing had changed, but the file may
// have.
func (e *Engine) change(how func(*agentState)) error {
	a := e.agent
	a.Numbers, a.Blocked = maps.Clone(a.Numbers), slices.Clone(a.Blocked)
	how(&a)
	if err := durable.WriteJSON(e.agentFile(), a); err != nil {
		return err
	}
	e.agent, e.since = a, nil
	return nil
}

// Current is the run that is going on, if there is one.
func (e *Engine) Current() (runner.RunID, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.agent.Current == nil {
		return runner.RunID{}, false
	}
	return e.agent.Current.RunID, true
}

// EndOf is how a run ended, from what the machine keeps of it, for whoever missed that. over is false while it goes on, or
// its end is just being told. An Event without a result says that nobody can know it any more. It is so too for what root did
// to the lease: how that ended depends on what else there was then.
func (e *Engine) EndOf(id runner.RunID) (v Event, over bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.agent.Current; c != nil && c.RunID == id || e.telling == id {
		return v, false
	}
	if r, err := e.load(id); err == nil && r.Result != "" && !r.onlyChecked() && r.Hand == "" {
		v = r.verdict(r.Ended, nil)
	}
	return v, true
}

// Abort ends a run that is going on, for whoever by names. It comes back when the run has taken it in, not when it has
// ended. A Refused error says why the run goes on. Any other error means that it is being aborted, but that a restart of
// the agent would forget that.
func (e *Engine) Abort(ctx context.Context, run runner.RunID, by string) error {
	if by == "" {
		return refused("nobody is named who asks for it")
	}
	err := e.askAbort(ctx, run, by)
	if err != nil {
		e.log.Warn("not aborted, or not written down", "run", run.String(), "by", by, "error", err)
	}
	return err
}

func (e *Engine) askAbort(ctx context.Context, run runner.RunID, by string) error {
	a := abortRequest{run: run, by: by, reply: make(chan error, 1)}
	for {
		if now, ok := e.Current(); !ok || now != run {
			return refused("%s is not running", run.Title())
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

// maxRefusals is how many refused aborts a run tells of, as each stays in it.
const maxRefusals = 10

// abort takes in an abort, and says whether to stop the command that runs. It is written down before whoever asked hears
// that it worked, so that a restart does not forget it.
func (e *Engine) abort(r *Run, a abortRequest) (stop bool) {
	if a.run != r.ID {
		a.reply <- refused("%s is not running", a.run.Title())
		return false
	}
	stop, err := r.abort(a.by, time.Now())
	if err != nil {
		if r.refusals++; r.AbortedBy == "" && r.refusals <= maxRefusals { // the journal has them all
			e.tell(Event{Run: r.ID, At: time.Now(), By: a.by, Text: "an abort is refused: " + err.Error(), Resumes: r.Resumes})
		}
		a.reply <- Refused{err.Error()}
		return false
	}
	e.tellNews(r)
	if err := durable.WriteJSON(e.runFile(r.ID), r); err != nil {
		a.reply <- fmt.Errorf("%s is being aborted, but that could not be written down: %w. If the agent restarts before "+
			"the run has ended, abort it again", r.ID.Title(), err)
		return stop
	}
	a.reply <- nil
	return stop
}

// Wait comes back when no run is going on in this process.
func (e *Engine) Wait() { e.runs.Wait() }

// Close is for an engine whose ctx has ended: it comes back when nothing of it is left, and another may be opened.
func (e *Engine) Close() {
	e.Wait()
	e.beside.Wait()
	e.locked.Close()
}

// takeUp carries on with the run that was going on when the agent stopped, if there was one.
func (e *Engine) takeUp() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.agent.Current == nil {
		return nil
	}
	id := e.agent.Current.RunID
	r, err := e.load(id)
	if err != nil {
		// Nobody knows whether the machine is down or half changed, so a person has to look.
		why := "the agent restarted and cannot carry on with it: " + err.Error()
		e.tell(Event{Run: id, At: time.Now(), Bad: true, Text: why + ". It waits for the last command to end"})
		as := Blocked
		switch {
		case id.Job == lease.JobByHand: // it has changed nothing, and root looks after the machine anyway
			as = Failed
		case r != nil && r.older() && r.Resumes != nil: // what it was to unblock still blocks the agent
		case slices.ContainsFunc(e.agent.Blocked, func(b Block) bool { return b.Run == id }): // recall says why
		default:
			if err := e.change(func(a *agentState) { a.block(Block{Run: id, Why: why, Since: time.Now()}) }); err != nil {
				return err
			}
		}
		e.runs.Go(func() { e.outlast(e.life, id, as, why) })
		return nil
	}
	if r.Running && !r.atReboot() {
		n, err := e.commands.Last(id)
		r.begun = err != nil || n >= r.Command // if that cannot be told, it may have, and follow finds out
	}
	r.group = e.inGroup(r)
	if l := e.lease.View().Mine; r.Guard == GuardLease && (l == nil || l.Run != id) {
		r.Guard = "" // it had not asked for the lease yet
	}
	// Its group has changed while it had the lease (decision 58). What was running goes on, and nothing more begins before the others have had
	// their say: the answers take a moment, and the next command, or the reboot, would not wait for them.
	if e.lease.View().Again && r.BootID == e.bootID && r.Hand == "" && r.group.gone != nil && r.Confirm == "" &&
		r.Held && r.Step >= r.Plan.LeaseFrom && r.leased() {
		r.Confirm = ConfirmMay
	}
	r.back = time.Now()
	if step := r.Plan.Steps[r.Step].Name; r.Result == "" {
		text := "the agent is back, and carries on with step " + step
		if r.BootID != e.bootID {
			text = "the agent is back after a reboot"
		}
		e.tell(Event{Run: id, At: r.back, Step: step, Text: text, Resumes: r.Resumes})
	}
	was := r.snapshot()
	switch rebooting := r.Running && r.atReboot(); {
	case rebooting && r.BootID == e.bootID && !r.Checking: // while it checked the others, it had not asked yet
		// If nobody can tell, the reboot may still come. The lease must not be given back before that is known: see reboot.
		down, err := e.commands.GoingDown(e.life)
		if r.begun, r.blind = down || err != nil, err != nil; !r.begun {
			r.rebootAgain(time.Now())
		}
	case rebooting && r.BootID == e.bootID:
	case rebooting && !r.Checking:
		r.booted(e.bootID, e.cfg.RebootLimit.BootTimeout.Duration, time.Now())
	case r.BootID != e.bootID:
		r.rebooted(e.bootID, time.Now())
		was = r.snapshot() // its end says that
	}
	if r.AbortedBy != "" && r.Running && !r.begun && !r.Checking { // what it was about to do has not begun, and must not now
		r.giveUp(time.Now())
	}
	e.spawn(r, was)
	return nil
}

// load reads a run that this version of the agent can carry on with.
func (e *Engine) load(id runner.RunID) (*Run, error) {
	r := new(Run)
	if err := durable.ReadJSON(e.runFile(id), r); err != nil {
		return nil, err
	}
	return r, r.usable(id)
}

// outlast waits for the last command of a run that the agent cannot carry on with. Until it has ended, no other job runs
// beside it.
func (e *Engine) outlast(ctx context.Context, id runner.RunID, as Result, why string) {
	no := func(a abortRequest) {
		a.reply <- refused("the agent cannot carry on with %s, and only waits for its last command to end", id.Title())
	}
	done := make(chan bool, 1)
	go func() {
		n, ok := e.last(ctx, id)
		if ok && n > 0 {
			_, err := e.follow(ctx, runner.Command{Run: id, N: n, Limit: e.cfg.Runs.MaxOutput.Bytes}, false)
			ok = ctx.Err() == nil || err == nil
		}
		done <- ok
	}()
	for {
		select {
		case ok := <-done:
			if ok {
				e.trimLost(id)
			}
			if ok && e.insist(ctx, id, func() error {
				e.mu.Lock()
				defer e.mu.Unlock()
				return e.change(func(a *agentState) { a.Current, e.telling = nil, id })
			}, no) {
				text := string(as) + ": " + why
				switch b := e.block(); {
				case id.Job == lease.JobByHand:
					text += ". " + seeLease
				case b != nil:
					text += ". " + b.Then()
				}
				e.tellEnd(Event{Run: id, At: time.Now(), Bad: true, Result: as, Text: text})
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
	case r.Hand == "" && !r.Plan.sound() || r.Hand != "" && !r.isHand() || !r.placed():
		return errors.New("its run.json makes no sense")
	case r.older() && r.Phase == onlyPhase:
		return fmt.Errorf("version 0.1.0 of the agent was aborting it at step %s, which has the lease, and this version does not abort a run there", r.Plan.Steps[r.Step].Name)
	case r.older():
		return fmt.Errorf("version 0.1.0 of the agent was at step %s, in the phase %q, which this version does not know", r.Plan.Steps[r.Step].Name, r.Phase)
	}
	return nil
}

// older says whether the run was in a part that only 0.1.0 has, when that agent stopped: it put things back, was at the job's closing check, or
// let the command of a step with the lease end, to abort the run after it.
func (r *Run) older() bool {
	return r.Result == "" && (r.Phase == "putting back" || r.Phase == "closing check" || r.Held && r.AbortedBy != "")
}

// placed says whether a run is at a place in its plan that it can have come to, as far as it relies on that.
func (r *Run) placed() bool {
	if len(r.Steps) != len(r.Plan.Steps) || r.Step < 0 || r.Step >= len(r.Steps) || r.Try < 0 || r.Command < 0 || r.Next < 0 ||
		r.Passed < 0 || r.Started.IsZero() || r.Used < 0 || r.Away < 0 || r.Waited < 0 || r.Lost < 0 || r.MaxOutput < 0 || r.Cut < 0 {
		return false
	}
	s := r.Plan.Steps[r.Step]
	if r.Next > 0 && r.Next >= len(s.Run) {
		return false
	}
	going := r.Result == "" // once it has ended, only its result counts
	if going && r.Phase != onlyPhase && !r.older() {
		return false
	}
	if going && (r.Running && r.Try == 0 || r.Try > 0 && r.Passed > 0 && r.Passed >= s.Passes) {
		return false
	}
	if going && (r.Guard == GuardLease && (r.Held || !r.withLease()) || (r.Guard == GuardBoot || r.Guard == GuardPeers) && !r.Held || r.Reboots < 0 || r.Reboots > maxReboots) {
		return false
	}
	if going && !r.older() && r.Resumes != nil && (r.Step < r.Plan.LeaseFrom || r.Held != r.withLease()) {
		return false
	}
	if going && s.Reboot != "" && (r.Try > 0 && !r.Running || r.Try > maxReboots || r.Running && r.RebootBy == "" && r.Pending == nil) {
		return false
	}
	return true
}

// sound says whether a plan is one that newPlan could have made, as far as a run relies on it.
func (p Plan) sound() bool {
	n := len(p.Steps)
	if n == 0 || p.LeaseFrom < 0 || p.LeaseFrom > p.LeaseTo || p.LeaseTo > n {
		return false
	}
	for i, s := range p.Steps {
		runs := len(s.Run) > 0 && !slices.ContainsFunc(s.Run, func(argv []string) bool { return len(argv) == 0 })
		if runs == (s.Reboot != "") || runs && s.Timeout <= 0 || !runs && s.Every != 0 || s.Every < 0 ||
			s.Passes < 0 || s.Passes > 1 && s.Every == 0 || s.Shared < 0 || s.Shared > 0 && (i != p.LeaseTo-1 || s.Shared >= len(s.Run) || s.CheckTimeout <= 0) {
			return false
		}
	}
	return true
}

// spawn drives a run to its end. told is the run as the last event told it.
func (e *Engine) spawn(r, told *Run) {
	r.group, r.limit, r.told, e.stuck = e.inGroup(r), e.rebootLimit, told, ""
	e.runs.Go(func() { e.drive(e.life, r) })
}

// drive takes a run to its end. When ctx ends first, the run is as it was last written down.
func (e *Engine) drive(ctx context.Context, r *Run) {
	abort := func(a abortRequest) { e.abort(r, a) }
	var said time.Time
	if r.Checking && !e.checked(ctx, r) {
		return
	}
	for ctx.Err() == nil {
		next := r.next(time.Now())
		// Before it happens: an agent that finds a command's number used knows that it may have run.
		written := e.insist(ctx, r.ID, func() error {
			r.due(time.Now())
			err := e.write(r)
			r.Unwritten = r.Unwritten || err != nil
			return err
		}, abort)
		if written {
			e.tellNews(r)
		}
		switch { // by the run and not by next: if that had to wait, the run may have been aborted, or it was too late
		case !written:
			return
		case r.Result != "":
			e.over(ctx, r)
			return
		case r.Guard != "":
			if !e.guard(ctx, r) {
				return
			}
		case !r.WaitUntil.IsZero():
			if !e.pause(ctx, r, min(next.wait, time.Until(r.WaitUntil))) {
				return
			}
		case r.Running && r.atReboot():
			if !e.reboot(ctx, r) {
				return
			}
		case r.Running:
			first := !r.begun
			r.begun = true
			if first { // else the wait for its folder says so itself
				e.waits("")
			}
			exit, err := e.command(ctx, r, runner.Command{Run: r.ID, N: r.Command, Step: r.Plan.Steps[r.Step].Name, Argv: next.argv,
				Timeout: next.timeout, Limit: r.MaxOutput}, first)
			switch now := time.Now(); {
			case err == nil:
				r.report(filepath.Join(e.commands.Dir(r.ID), fmt.Sprintf("%02d.facts", r.Command)), now)
				r.silent = e.printedNothing(r)
				r.ended(exit, now)
			case errors.Is(err, errNotBegun): // so whatever says whether it may start counts again
				if r.begun = false; r.AbortedBy != "" {
					r.giveUp(now)
				}
			case !errors.Is(err, runner.ErrNotMade): // ctx ended
				return
			default:
				why := "it waits, because a command cannot be started: " + err.Error()
				e.waits(why)
				if now.Sub(said) >= time.Minute {
					e.trouble(r.ID, why)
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

// over notes in agent.json that a run has ended, and whether the agent is blocked now. Only then is it told: whoever
// hears it may start the next job at once.
func (e *Engine) over(ctx context.Context, r *Run) {
	if !e.trim(ctx, r) {
		return
	}
	insist := func(write func() error) bool {
		return e.insist(ctx, r.ID, write, func(a abortRequest) { e.abort(r, a) })
	}
	var left *Block
	change := func(how func(*agentState)) bool {
		return insist(func() error {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.change(func(a *agentState) {
				how(a)
				left = nil
				if len(a.Blocked) > 0 {
					left = &e.shown(a.Blocked)[0]
				}
			})
		})
	}
	if r.Hand == Release && r.Result == Succeeded && !insist(func() error {
		return e.lease.Over(func(l lease.Lease) bool { return l.ByHand() && e.block() == nil })
	}) {
		return
	}
	if change(func(a *agentState) {
		if r.Result == Blocked {
			a.blockedBy(r)
		}
		a.Current, e.telling = nil, r.ID
		a.needsReboot(r, e.bootID)
	}) {
		e.succeeded(r)
		v := r.verdict(time.Now(), left)
		now := e.lease.View()
		if l := now.Mine; r.Resumes != nil && !r.Held && left == nil && l != nil && l.ByHand() {
			v.Text += ". Root has the lease too, until sudo upkeep-agent lease release"
		}
		if l := now.Mine; r.Hand == Take && !r.Held && l != nil && l.ByHand() && now.Forgot { // not this run's: write left it
			v.Text = string(r.Result) + ": " + r.Why + ". But root had the lease before, and this machine had forgotten that: another member says so. " + seeLease
		}
		e.tellEnd(v)
	}
}

// trim cuts what is over the limit out of the run's output. First it makes the new files, then the run notes that, and then
// they take the old ones' place: after a restart it goes on where it was. It says false when ctx ended.
func (e *Engine) trim(ctx context.Context, r *Run) bool {
	if r.Cut == 0 {
		cut, err := e.commands.Trim(r.ID, r.MaxOutput)
		if err != nil { // no reason to hold up the run's end
			e.trouble(r.ID, "its output could not be cut, and may have zeros where the middle was: "+err.Error())
		}
		if err != nil || cut == 0 {
			return true
		}
		r.Cut = cut
		if !e.insist(ctx, r.ID, func() error { return durable.WriteJSON(e.runFile(r.ID), r) }, func(a abortRequest) { e.abort(r, a) }) {
			return false
		}
		e.tellTrimmed(r.ID, r.Resumes, r.MaxOutput, cut)
	}
	if err := e.commands.Trimmed(r.ID); err != nil {
		e.trouble(r.ID, "its output without the middle could not be put in place, and is in the files that end in .cut: "+err.Error())
	}
	return true
}

// trimLost does the same for a run whose file cannot be read, with the limit that its last command was followed with.
func (e *Engine) trimLost(id runner.RunID) {
	limit := e.cfg.Runs.MaxOutput.Bytes
	cut, err := e.commands.Trim(id, limit)
	if err == nil && cut > 0 {
		e.tellTrimmed(id, nil, limit, cut)
		err = e.commands.Trimmed(id)
	}
	if err != nil {
		e.trouble(id, "its output could not be cut, and may have zeros where the middle was: "+err.Error())
	}
}

func (e *Engine) tellTrimmed(id runner.RunID, resumes *runner.RunID, limit, cut int64) {
	e.tell(Event{Run: id, At: time.Now(), Resumes: resumes, Text: fmt.Sprintf("its commands wrote more than runs.max_output, %s, so %s was cut "+
		"out of the middle", agentconfig.Size{Bytes: limit}, agentconfig.Size{Bytes: cut}.About())})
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
			if tries > 0 {
				e.waits("")
			}
			return true
		}
		why := "it waits, because where it is cannot be written down: " + err.Error()
		e.waits(why)
		if tries%12 == 0 { // once a minute
			e.trouble(id, why)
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

// errNotBegun says that a command that an agent before this one may have started never was.
var errNotBegun = errors.New("it was never started")

// command runs a run's last command if it is new, or follows it if it may have been started before the agent restarted. An
// error is runner.ErrNotMade or errNotBegun, and it was not started; or ctx ended, and it carries on.
func (e *Engine) command(ctx context.Context, r *Run, c runner.Command, first bool) (runner.Exit, error) {
	type end struct {
		exit runner.Exit
		err  error
	}
	done := make(chan end, 1)
	go func() {
		exit, err := e.follow(ctx, c, first)
		done <- end{exit, err}
	}()
	stopping, stopped := context.WithCancel(ctx)
	defer stopped()
	if r.stops() { // since before the restart
		go e.stop(stopping, c)
	}
	for {
		select {
		case d := <-done:
			switch {
			case d.err == nil:
				return d.exit, nil
			case errors.Is(d.err, runner.ErrNotMade) || errors.Is(d.err, errNotBegun) || ctx.Err() != nil && errors.Is(d.err, ctx.Err()):
				return runner.Exit{}, d.err
			}
			// It was not started, or nobody can tell how it ended: it has failed either way.
			note := d.err.Error()
			if d.exit.NeverStarted {
				note = "could not be started: " + note
			}
			return runner.Exit{Code: -1, Note: note, NeverStarted: d.exit.NeverStarted}, nil
		case a := <-e.aborts:
			if e.abort(r, a) {
				go e.stop(stopping, c)
			}
		}
	}
}

// printedNothing says whether the run's last command did. Then the run says that it passed: whoever reads the output
// would otherwise see only its name, and nothing below it.
func (e *Engine) printedNothing(r *Run) bool {
	info, err := os.Stat(filepath.Join(e.commands.Dir(r.ID), fmt.Sprintf("%02d.out", r.Command)))
	return errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() == 0
}

// follow starts a command only if it is new, and never after a wait: by then the lease, the checks before it or an abort may
// say no. Only the caller looks at those.
func (e *Engine) follow(ctx context.Context, c runner.Command, first bool) (runner.Exit, error) {
	out := func(l runner.Line) { e.watcher.Output(c.Run, c.N, l) }
	if first {
		last, err := e.commands.Last(c.Run)
		switch {
		case err != nil:
			return runner.Exit{}, fmt.Errorf("%w: its folder cannot be read: %w", runner.ErrNotMade, err)
		case last < c.N:
			return e.settled(ctx, c, out, func() (runner.Exit, error) { return e.commands.Run(ctx, c, out) })
		}
	} else {
		last, ok := e.last(ctx, c.Run)
		switch {
		case !ok:
			return runner.Exit{}, ctx.Err()
		case last < c.N:
			return runner.Exit{}, errNotBegun
		}
	}
	return e.settled(ctx, c, out, func() (runner.Exit, error) { return e.commands.Attach(ctx, c, 0, out) })
}

// settled is how a command ended, once that can be told: one that never started, and still could as the disk cannot take back its
// files, is asked about again. Meanwhile the run says what it waits for.
func (e *Engine) settled(ctx context.Context, c runner.Command, out func(runner.Line), end func() (runner.Exit, error)) (runner.Exit, error) {
	for tries := 0; ; tries++ {
		exit, err := end()
		if !errors.Is(err, runner.ErrMayStart) {
			if tries > 0 {
				e.waits("")
			}
			return exit, err
		}
		why := fmt.Sprintf("it waits for command %02d: %v", c.N, err)
		e.waits(why)
		if tries%12 == 0 { // once a minute
			e.trouble(c.Run, why)
		}
		select {
		case <-ctx.Done():
			return runner.Exit{Code: -1}, ctx.Err()
		case <-time.After(retryDisk):
		}
		end = func() (runner.Exit, error) { return e.commands.Attach(ctx, c, 0, out) }
	}
}

// last is the number of the last command that a run started. While that cannot be told, nothing is started a second time:
// it waits. It says false when ctx ended.
func (e *Engine) last(ctx context.Context, id runner.RunID) (int, bool) {
	for tries := 0; ; tries++ {
		n, err := e.commands.Last(id)
		if err == nil {
			if tries > 0 {
				e.waits("")
			}
			return n, true
		}
		why := "it waits, because its folder cannot be read: " + err.Error()
		e.waits(why)
		e.trouble(id, why)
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
			e.trouble(c.Run, fmt.Sprintf("command %02d was aborted, and could not be stopped yet: %v", c.N, err))
			again = 5 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(again):
		}
	}
}
