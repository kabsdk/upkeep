// Package jobs runs the jobs in the agent's config: their steps in order, what an exit code means, what is tried again,
// and what is put back when a run ends early (decision 21, and "Jobs and steps" in docs/architecture.md).
//
// Run decides and Engine does. Run is a run as it stands: its methods say what comes next and take in what happened,
// and do nothing else. Engine writes a Run down before it acts on it, so that an agent that restarts reads where the run
// was and carries on.
package jobs

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Result is how a run ended. A job that was refused never became a run: see Refused.
type Result string

// The results, as docs/architecture.md explains them.
const (
	Succeeded     Result = "succeeded"
	RebootPending Result = "reboot pending" // succeeded, and the machine still needs a reboot
	NothingToDo   Result = "nothing to do"
	Deferred      Result = "deferred"
	Aborted       Result = "aborted"
	Failed        Result = "failed"
	Blocked       Result = "blocked"
)

// Phase is which part of a run is going on.
type Phase string

// The phases. When a run ends early, what was done is put back, and then the closing check runs.
const (
	Forward Phase = "steps"
	Back    Phase = "putting back"
	Closing Phase = "closing check"
)

// Plan is a job as the config had it when the run started. A run keeps it, also if the config changes meanwhile: undo
// steps and a closing check only make sense for the steps that went before them.
type Plan struct {
	Steps     []Step `json:"steps"`
	LeaseFrom int    `json:"lease_from"` // the first step that needs the lease, and the one after the last; both 0 for none
	LeaseTo   int    `json:"lease_to"`
	NoReturn  int    `json:"no_return"` // the point of no return, or -1
	Closing   int    `json:"closing"`   // the closing check, or -1
}

// Step is a step of a Plan.
type Step struct {
	Name    string             `json:"name"`
	Run     [][]string         `json:"run,omitempty"`
	Reboot  agentconfig.Reboot `json:"reboot,omitempty"`
	Undo    int                `json:"undo,omitempty"` // the step that puts back what this one did; 0, which is never one, for none
	Timeout time.Duration      `json:"timeout,omitempty"`
	Every   time.Duration      `json:"every,omitempty"` // when a failure is tried again, and until when; 0 for never
	For     time.Duration      `json:"for,omitempty"`
	Passes  int                `json:"passes,omitempty"` // how many times in a row it has to pass; 0 is once
	// How many of the last commands are the group's shared checks, and the timeout of each: see share.
	Shared       int           `json:"shared,omitempty"`
	CheckTimeout time.Duration `json:"check_timeout,omitempty"`
}

func newPlan(j *agentconfig.Job) Plan {
	p := Plan{NoReturn: j.NoReturn(), Closing: j.ClosingCheck()}
	p.LeaseFrom, p.LeaseTo = j.LeaseSteps()
	for _, s := range j.Steps {
		step := Step{Name: s.Name, Reboot: s.Reboot, Timeout: s.Timeout.Duration}
		for _, c := range s.Run {
			step.Run = append(step.Run, c)
		}
		if s.Retry != nil {
			step.Every, step.For, step.Passes = s.Retry.Every.Duration, s.Retry.For.Duration, s.Retry.Passes()
		}
		if s.Undo != "" && s.Undo != agentconfig.UndoNone {
			step.Undo = slices.IndexFunc(j.Steps, func(u *agentconfig.Step) bool { return u.Name == s.Undo })
		}
		p.Steps = append(p.Steps, step)
	}
	return p
}

// Run is one run of a job, as it is written to run.json in the run's folder. A newer agent may read what an older one
// wrote: a field keeps its meaning, or format changes.
type Run struct {
	Format  int          `json:"format"`
	ID      runner.RunID `json:"run"`
	By      string       `json:"by"` // who asked for it
	Started time.Time    `json:"started"`
	BootID  string       `json:"boot_id"`
	Plan    Plan         `json:"plan"`
	// The run that blocked the agent, if this one is to unblock it. The closing check is all that it runs.
	Unblocks *runner.RunID `json:"unblocks,omitempty"`
	// What it does for root, who works on the machine by hand, if it is no job's.
	Hand      Hand  `json:"hand,omitempty"`
	MaxOutput int64 `json:"max_output,omitempty"` // how many bytes of its output it keeps; 0 for all
	Cut       int64 `json:"cut,omitempty"`        // how many were cut, once it has ended
	// Whoever asked for it lets it reboot the machine whatever the reboot limit says.
	IgnoreLimit bool `json:"ignore_reboot_limit,omitempty"`
	// The reboot that an earlier run asked for, and that had not happened when this one began.
	Pending *PendingReboot `json:"pending,omitempty"`

	Phase     Phase         `json:"phase"`
	Step      int           `json:"step"`                // the step it is at
	Try       int           `json:"try"`                 // which try of that step, from 1; 0 before the first
	Passed    int           `json:"passed,omitempty"`    // how many times in a row the step has passed, if it has to more than once
	Next      int           `json:"next"`                // the command of the step that runs, or is next
	Command   int           `json:"command"`             // the number of the run's last command, as in 04.out
	Running   bool          `json:"running"`             // that command was started, or was about to be, and nobody has seen its end; or the machine's reboot was
	Began     time.Time     `json:"began,omitzero"`      // when that was; while none runs, when this try or the last command's end was
	Quiet     string        `json:"quiet,omitempty"`     // what to say of the last command that passed and printed nothing
	StepSince time.Time     `json:"step_since"`          // when the step began, for its retry: see late
	WaitUntil time.Time     `json:"wait_until,omitzero"` // when the next try starts, while a step waits for it
	Used      time.Duration `json:"used,omitempty"`      // how long this try's commands have run
	Away      time.Duration `json:"away,omitempty"`      // how long it stood still before its point of no return, because the agent was away
	Waited    time.Duration `json:"waited,omitempty"`    // and for another reason, mostly a full disk: see late
	Lost      time.Duration `json:"lost,omitempty"`      // how long it stood still since the step began, where that counts for its retry
	Unwritten bool          `json:"unwritten,omitempty"` // its files could not be written at some time

	Held      bool    `json:"held"`                 // the agent has the lease; on a single, the machine may be down
	Guard     Guard   `json:"guard,omitempty"`      // what it has to get past now, before anything else happens
	Confirm   Confirm `json:"confirm,omitempty"`    // it has booted with the lease, and has to get past GuardBoot
	Checking  bool    `json:"checking,omitempty"`   // the last command is a check for that, or before a reboot, and nobody has seen its end
	Reboots   int     `json:"reboots,omitempty"`    // how often the agent has asked for the reboot, and the machine has come back with the same boot ID
	RebootBy  string  `json:"reboot_by,omitempty"`  // the first step that asked for a reboot, which has not happened
	AbortedBy string  `json:"aborted_by,omitempty"` // who aborted it
	Early     Result  `json:"early,omitempty"`      // what it will have ended as, once things are put back

	Result Result `json:"result,omitempty"` // empty while it runs
	Why    string `json:"why,omitempty"`    // what made it end as it did
	// The reboot that the machine still needed then. Once it has rebooted, nobody is told of that any more.
	Needs string       `json:"needs,omitempty"`
	Ended time.Time    `json:"ended,omitzero"`
	Steps []StepRecord `json:"steps"` // what became of each step
	Facts Facts        `json:"facts"`

	group    group
	checked  time.Time                  // when the checks of its guard passed in this process, or those before a reboot; zero if they have not
	limit    func(now time.Time) string // why the machine may not reboot now, or nothing if it may
	begun    bool                       // the running command, or the reboot, may have been started; if not, it can still be taken back
	blind    bool                       // nobody could tell whether the machine goes down for the reboot that it was asked for
	refusals int                        // the aborts that were refused since the agent started
	gaveBack bool                       // the machine does not have the lease any more, and that is not told yet
	silent   bool                       // the command that has just ended printed nothing
	back     time.Time                  // when the agent took the run up again after it was away; zero if it was not
	told     *Run                       // the run as the last event told it: see news
}

// StepRecord is what became of a step. One that ran again to put things back tells about that time.
type StepRecord struct {
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	Tries   int       `json:"tries,omitempty"`
	// How many commands it has started, in all its tries, also before things were put back. Without any, it has changed
	// nothing. A reboot counts as one.
	Commands int    `json:"commands,omitempty"`
	Passed   bool   `json:"passed,omitempty"`
	Failed   bool   `json:"failed,omitempty"`
	Undo     bool   `json:"undo,omitempty"` // it ran because the run ended early
	Note     string `json:"note,omitempty"` // why it failed, or why a reboot did not happen
	// What there is to say about the commands of its last try that passed all the same, such as that output was lost.
	Warning string `json:"warning,omitempty"`
}

const runFormat = 1

func newRun(id runner.RunID, j *agentconfig.Job, by, bootID string, now time.Time) *Run {
	p := newPlan(j)
	return &Run{Format: runFormat, ID: id, By: by, Started: now, Began: now, BootID: bootID, Plan: p, Phase: Forward,
		Steps: make([]StepRecord, len(p.Steps))}
}

// newUnblock is the run that unblocks the agent: the closing check of the job that blocked it, as the config has it now.
// The owner may have had to repair that check. The agent still has the lease. If the job has no closing check, there is
// nothing to run: see next.
func newUnblock(id, blocked runner.RunID, j *agentconfig.Job, by, bootID string, now time.Time) *Run {
	r := newRun(id, j, by, bootID, now)
	if r.Plan.Closing < 0 {
		r.Unblocks = &blocked
		return r
	}
	r.Plan = Plan{Steps: r.Plan.Steps[r.Plan.Closing:][:1], LeaseTo: 1, NoReturn: -1}
	r.Steps = make([]StepRecord, 1)
	r.Phase, r.Early, r.Held, r.Unblocks = Closing, Succeeded, true, &blocked
	return r
}

// neverBegan is the run as it is written down until it begins.
func (r *Run) neverBegan(now time.Time) *Run {
	n := r.snapshot()
	n.endEarly(Aborted, "it never began, because the agent stopped or its disk was full", now)
	return n
}

// closing is the name of the run's closing check, or empty if it has none.
func (r *Run) closing() *string {
	name := ""
	if c := r.Plan.Closing; c >= 0 {
		name = r.Plan.Steps[c].Name
	}
	return &name
}

// failedAt is the name of the step that the run is at, if that step has failed.
func (r *Run) failedAt() string {
	if !r.Steps[r.Step].Failed {
		return ""
	}
	return r.Plan.Steps[r.Step].Name
}

// action is what a run needs next: a command, the machine's reboot, or a while of waiting. None means that it has ended, or
// has to get past its Guard first.
type action struct {
	argv    []string
	timeout time.Duration
	reboot  bool
	wait    time.Duration
}

// next says what the run needs next. A command that it says is to run counts as running from then on: until ended, next
// gives the same one. So does a reboot: see booted.
func (r *Run) next(now time.Time) action {
	if r.Unblocks != nil && r.Plan.Closing < 0 && r.Result == "" {
		r.because("nothing was checked, because job " + r.ID.Job + " has no closing check")
		r.finish(Succeeded, now)
	}
	r.Guard = ""
	if r.Hand != "" && r.Result == "" {
		r.byHand(now)
	}
	for r.Result == "" && r.Guard == "" {
		s := &r.Plan.Steps[r.Step]
		if r.newShared() && r.WaitUntil.IsZero() && !(r.Running && r.begun) {
			if r.Running {
				r.takeBack()
			}
			if r.Try > 0 { // else the step begins below
				r.startTry(now)
			}
		}
		if r.Try == 0 {
			r.late(r.Began, now)
			if r.tooLate(now) {
				continue
			}
		}
		if r.guards(now) {
			continue
		}
		if r.Try == 0 {
			r.begin(now)
			if s.Reboot != "" && !r.reboots(now) {
				continue
			}
		}
		if s.Reboot != "" {
			return action{reboot: true}
		}
		if !r.WaitUntil.IsZero() {
			if left := min(r.WaitUntil.Sub(now), s.Every); left > 0 { // min: the clock may have been set back
				r.WaitUntil = now.Add(left)
				return action{wait: left}
			}
			r.late(r.WaitUntil, now)
			r.startTry(now)
		}
		left := s.Timeout - r.Used
		if s.isShared(r.Next) { // each has its own
			left = s.CheckTimeout
		}
		if !r.Running {
			if left < time.Millisecond {
				r.tryFailed("its commands together took longer than its timeout, "+show(s.Timeout), now)
				continue
			}
			r.Command++
			r.Steps[r.Step].Commands++
			r.Running, r.begun = true, false
		}
		return action{argv: s.Run[r.Next], timeout: max(left, time.Millisecond)}
	}
	return action{}
}

// due notes, just before the run is written down, that the command or the reboot that next gave starts now. If the agent was
// away, or the run had to wait because the disk was full, it may have become too late for it.
func (r *Run) due(now time.Time) {
	if !r.Running || r.begun {
		return
	}
	r.late(r.Began, now)
	r.Began = now
	if r.tooLate(now) {
		return
	}
	if r.unsure() || r.needsChecks(now) { // then next has it get past its guard first
		r.takeBack()
		return
	}
	if r.Next > 0 {
		return
	}
	if r.Try == 1 {
		r.StepSince, r.Steps[r.Step].Started, r.Lost = now, now, 0
	}
	switch {
	case r.atReboot():
		r.mayReboot(now)
	case r.Try > 1 && r.Passed == 0 && since(&r.StepSince, now) > r.Plan.Steps[r.Step].For+slack:
		r.takeBack()
		r.missed(now)
	}
}

// missed ends a step whose next try did not come in time, because the run stood still. Where the run can still turn back
// this is no failure, or a short while of standing still would end worse than a long one, which tooLate ends (decision
// 28). A job without the lease has nothing to turn back for, and has failed.
func (r *Run) missed(now time.Time) {
	why := r.Steps[r.Step].Note
	if r.canTurnBack() && (r.Plan.NoReturn >= 0 || r.Held) {
		r.endEarly(Deferred, r.where(now)+why+"; then "+r.heldUp()+", and it was too late for another try", now)
		return
	}
	r.stepFailed(why+"; by the time the agent could try again, it was too late for that", now)
}

// late notes that the run stood still for a while: the agent was away, or waited for room on the disk. For the closing
// check and the steps that put things back, that time does not count for their retry: they bring the machine back, and
// are as good an hour later. Any other step may change the machine, and is not tried again after the time its owner gave
// it. Before the point of no return the run may not stand still for long at all: see tooLate.
func (r *Run) late(from, to time.Time) {
	by := to.Sub(from)
	keeps := r.Step == r.Plan.Closing || r.isUndo()
	if keeps {
		r.StepSince = r.StepSince.Add(by)
	}
	// The agent always sees the end of a command a moment late, and a step may have thousands.
	if by < retryDisk/2 || !r.canTurnBack() {
		return
	}
	if !keeps {
		r.Lost += by
	}
	if r.back.After(from) {
		r.Away += by
	} else {
		r.Waited += by
	}
}

// heldUp says for how long the run stood still before its point of no return, and why.
func (r *Run) heldUp() string {
	var why []string
	if r.Away > 0 {
		why = append(why, "the agent was away")
	}
	switch {
	case r.Waited == 0:
	case r.Unwritten:
		why = append(why, "its files could not be written (is the disk full? See journalctl -t upkeep-agent _UID=0)")
	default:
		why = append(why, "the machine stood still")
	}
	return "held up for " + show(r.Away+r.Waited) + " in all because " + strings.Join(why, " and ")
}

// maxHeldUp is how long a run may stand still before its point of no return (decision 28).
const maxHeldUp = 15 * time.Minute

// tooLate ends the run early if it was held up for so long that its checks are old, and that this may be a bad moment to
// patch the machine. As after an abort, a step with an undo finishes the try it is in first. A run without a point of no
// return goes on, unless it has not run anything yet: whoever asked for it does not expect it any more.
func (r *Run) tooLate(now time.Time) bool {
	if !r.canTurnBack() || r.Away+r.Waited <= maxHeldUp || r.halfway() {
		return false
	}
	why := "it had run nothing yet, and is not started this late"
	if n := r.Plan.NoReturn; n >= 0 {
		why = fmt.Sprintf("its checks are old by now, so step %s is not started until the job runs again", r.Plan.Steps[n].Name)
	} else if r.touched() || r.Step > 0 {
		return false
	}
	if r.Running {
		r.takeBack()
	}
	r.endEarly(Deferred, r.heldUp()+"; "+why, now)
	return true
}

// takeBack takes back the command or the reboot that next gave, which has not been started.
func (r *Run) takeBack() {
	r.Running = false
	if !r.atReboot() {
		r.Command--
	}
	r.Steps[r.Step].Commands--
	if r.Next > 0 {
		return
	}
	r.Try--
	r.Steps[r.Step].Tries = r.Try
	if r.atReboot() { // the machine is still up, however often the agent has asked; Reboots says how often
		r.Try = 0
	}
	if r.Try == 0 { // the step has not started
		r.Steps[r.Step] = StepRecord{Commands: r.Steps[r.Step].Commands}
	}
}

// slack is how much later than it was due a step's last try may start, on a machine that is busy.
const slack = 10 * time.Second

// since is how long ago t was. A clock that was set back makes it now.
func since(t *time.Time, now time.Time) time.Duration {
	if now.Before(*t) {
		*t = now
	}
	return now.Sub(*t)
}

// begin starts the step the run is at.
func (r *Run) begin(now time.Time) {
	r.StepSince, r.Passed = now, 0
	r.Steps[r.Step] = StepRecord{Started: now, Commands: r.Steps[r.Step].Commands, Undo: r.Phase == Back}
	r.startTry(now)
}

func (r *Run) startTry(now time.Time) {
	r.Try++
	if r.atReboot() {
		r.Try = r.Reboots + 1
	}
	r.Next, r.Used, r.Began, r.WaitUntil = 0, 0, now, time.Time{}
	r.Steps[r.Step].Tries, r.Steps[r.Step].Warning = r.Try, ""
	r.share()
}

// ended takes in how the running command ended. All of it counts from when it ended, which is a while ago if the agent
// was away.
func (r *Run) ended(e runner.Exit, now time.Time) {
	if !e.At.IsZero() && e.At.Before(now) {
		now = e.At.In(now.Location())
	}
	r.Running = false
	if e.NeverStarted {
		r.Steps[r.Step].Commands--
	}
	if (e.At.IsZero() || e.NeverStarted) && r.back.After(r.Began) { // nobody saw its end, because the agent was away
		until := r.back
		if now.Before(until) {
			until = now
		}
		r.late(r.Began, until)
	}
	took := max(0, now.Sub(r.Began))
	r.Used += took
	r.Began = now
	code, isShared := exitCode(e), r.Plan.Steps[r.Step].isShared(r.Next)
	if code == runner.ExitReboot && r.RebootBy == "" && !isShared {
		r.RebootBy = r.Plan.Steps[r.Step].Name
	}
	if r.stops() {
		r.Steps[r.Step].Note = "stopped: the run was aborted"
		r.endEarly(Aborted, "aborted by "+r.AbortedBy, now)
		return
	}
	if (code == runner.ExitNothing || code == runner.ExitNotNow) && r.Phase == Forward && r.mayEnd() {
		switch {
		case r.AbortedBy != "":
			r.endEarly(Aborted, "aborted by "+r.AbortedBy, now)
		case code == runner.ExitNothing:
			r.endEarly(NothingToDo, r.where(now)+r.at(code, e.Note), now)
		default:
			r.endEarly(Deferred, r.where(now)+r.at(code, e.Note), now)
		}
		return
	}
	// Past the point of no return, 11 says that there was nothing to do here. A check that decides whether the lease may
	// be given back, and what puts things back, has to say that all is well.
	fine := code == 0 || code == runner.ExitReboot && !isShared || code == runner.ExitNothing && r.Phase == Forward && r.Step != r.Plan.Closing
	if fine && r.silent && e.Note == "" { // a note may say that output was lost
		r.Quiet = quiet(r.Command, code, took)
	}
	if rec := &r.Steps[r.Step]; fine && e.Note != "" {
		rec.Warning = strings.TrimPrefix(rec.Warning+"; "+r.at(code, e.Note), "; ")
	}
	switch {
	case !fine:
		r.tryFailed(r.at(code, e.Note)+r.whyNot(code), now)
	case r.newShared(): // next starts another try
		r.Next = 0
	case r.Next+1 < len(r.Plan.Steps[r.Step].Run):
		r.Next++
	default:
		r.tryPassed(now)
	}
}

// quiet is what the run says of a command that passed and printed nothing.
func quiet(command, code int, took time.Duration) string {
	s := fmt.Sprintf("command %02d printed nothing, and passed in %s", command, show(took))
	if code != 0 {
		s += fmt.Sprintf(" with exit code %d", code)
	}
	return s
}

// tryPassed goes on after a try of a step that passed. A step that has to stay well is tried again all the same. That is
// counted and not timed, because the clock may be set right soon after a boot. An abort does not wait for it, but the
// closing check that runs then does.
func (r *Run) tryPassed(now time.Time) {
	r.Passed++
	s := r.Plan.Steps[r.Step]
	if r.Passed >= s.Passes || r.AbortedBy != "" && r.Phase == Forward {
		r.stepPassed(now)
		return
	}
	r.Steps[r.Step].Note = ""
	r.WaitUntil = now.Add(s.Every)
}

// where says which step the run is at, and which try of it: "step post-check, try 120 in 59m30s: ".
func (r *Run) where(now time.Time) string {
	s := "step " + r.Plan.Steps[r.Step].Name
	if r.Try > 1 {
		s += fmt.Sprintf(", try %d in %s", r.Try, show(since(&r.StepSince, now)))
	}
	return s + ": "
}

// exitCode is the exit code of a command, or -1 if it has none.
func exitCode(e runner.Exit) int {
	if e.Exited {
		return e.Code
	}
	return -1
}

// at says how the command that the run is at ended.
func (r *Run) at(code int, note string) string {
	s := r.Plan.Steps[r.Step]
	if s.isShared(r.Next) {
		return "the shared check, " + ending(r.Command, s.Run[r.Next], "check_timeout is "+show(s.CheckTimeout), code, note)
	}
	return ending(r.Command, s.Run[r.Next], "the timeout of the step is "+show(s.Timeout), code, note)
}

// ending says which command ended how: "command 04, /usr/libexec/upkeep/checks/tcp 127.0.0.1:636: exit code 1". Its number
// is in the name of the file with its output.
func ending(number int, argv []string, timeout string, code int, note string) string {
	s := fmt.Sprintf("command %02d, %s: ", number, ShowArgv(argv))
	switch {
	case code < 0 && note == runner.NoteTimedOut:
		return s + "timed out; " + timeout
	case code < 0:
		return s + note
	}
	s += fmt.Sprintf("exit code %d", code)
	switch code {
	case runner.ExitNothing:
		s += " (nothing to do)"
	case runner.ExitNotNow:
		s += " (not now)"
	}
	if note != "" {
		s += "; " + note
	}
	return s
}

// whyNot says why an exit code that can be fine is not here.
func (r *Run) whyNot(code int) string {
	switch {
	case r.Plan.Steps[r.Step].isShared(r.Next) && code > 0:
		return ", and it passes only with 0"
	case code != runner.ExitNothing && code != runner.ExitNotNow:
		return ""
	case r.Step == r.Plan.Closing:
		return ", but the closing check passes only with 0 or 10"
	case r.Phase == Back:
		return ", but putting things back passes only with 0 or 10"
	}
	return fmt.Sprintf(", but the run is past its point of no return, step %s", r.Plan.Steps[r.Plan.NoReturn].Name)
}

func inARow(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times in a row", n)
}

func show(d time.Duration) string {
	return agentconfig.Duration{Duration: d.Round(time.Second)}.String()
}

// ShowArgv is a command as a person reads it. The config shows it to everybody who may see the agent, so it holds no
// secrets.
func ShowArgv(argv []string) string {
	var parts []string
	for _, a := range argv {
		if a == "" || strings.ContainsFunc(a, func(c rune) bool { return unicode.IsSpace(c) || !unicode.IsPrint(c) }) {
			a = strconv.Quote(a)
		}
		parts = append(parts, a)
	}
	s := []rune(strings.Join(parts, " "))
	if len(s) > 200 {
		return string(s[:200]) + "…"
	}
	return string(s)
}

// mayEnd says whether exit 11 or 12 ends the run here: until the point of no return has run its first command, and never
// in the closing check, which only says whether the machine is healthy.
func (r *Run) mayEnd() bool {
	n := r.Plan.NoReturn
	return r.Step != r.Plan.Closing && (n < 0 || r.Step < n || r.Step == n && r.Steps[n].Commands == 1)
}

// touched says whether a command of the step the run is at has started, at any try, or may have.
func (r *Run) touched() bool {
	n := r.Steps[r.Step].Commands
	if r.Running && !r.begun {
		n--
	}
	return n > 0
}

// finishes says whether the step the run is at finishes its try after an abort: it has an undo step, or is one.
func (r *Run) finishes() bool { return r.Plan.Steps[r.Step].Undo != 0 || r.isUndo() }

// stops says whether an abort stops the command that is running.
func (r *Run) stops() bool {
	return r.AbortedBy != "" && (r.Phase == Forward && !r.finishes() || r.Unblocks != nil || r.Checking)
}

// unblocked says whether this run has unblocked the agent.
func (r *Run) unblocked() bool {
	return r.Unblocks != nil && (r.Result == Succeeded || r.Result == RebootPending)
}

// halfway says whether the next command is in the middle of a try that has to be finished.
func (r *Run) halfway() bool { return r.Running && r.Next > 0 && r.finishes() }

func (r *Run) isUndo() bool { return r.Plan.undoes(r.Step) }

// undoes says whether a step puts back what another did.
func (p Plan) undoes(step int) bool {
	return slices.ContainsFunc(p.Steps, func(s Step) bool { return s.Undo != 0 && s.Undo == step })
}

func (r *Run) tryFailed(why string, now time.Time) {
	if r.Passed > 0 {
		why = fmt.Sprintf("it had passed %s, and then %s", inARow(r.Passed), why)
		r.Passed = 0
	}
	s := r.Plan.Steps[r.Step]
	next := since(&r.StepSince, now) + s.Every
	if s.Every == 0 || next-r.Lost > s.For {
		r.stepFailed(why, now)
		return
	}
	r.Steps[r.Step].Note = why
	switch {
	case r.AbortedBy != "" && r.Phase == Forward:
		r.endEarly(Aborted, "aborted by "+r.AbortedBy, now)
	case next > s.For: // there would be time for another try if the run had not stood still
		r.missed(now)
	default:
		r.WaitUntil = now.Add(s.Every)
	}
}

func (r *Run) stepPassed(now time.Time) {
	rec := &r.Steps[r.Step]
	rec.Passed, rec.Ended = true, now
	if r.Plan.Steps[r.Step].Reboot == "" {
		rec.Note = ""
	}
	switch r.Phase {
	case Back:
		r.putBack(r.Step+1, now)
	case Closing:
		r.Held = false
		r.finish(r.Early, now)
	default:
		if r.Step+1 == r.Plan.LeaseTo {
			if r.Held && r.unchecked() {
				r.blockUnchecked(now)
				return
			}
			r.Held = false
		}
		switch {
		case r.AbortedBy != "":
			r.endEarly(Aborted, "aborted by "+r.AbortedBy, now)
		case r.Step+1 < len(r.Plan.Steps):
			r.Step++
			r.Try, r.Next = 0, 0
		default:
			r.finish(Succeeded, now)
		}
	}
}

// stepFailed ends a step that has failed and is not tried again.
func (r *Run) stepFailed(why string, now time.Time) {
	r.Steps[r.Step].failed(why, now)
	blocked := r.Held && !r.unchanged()
	if r.Held && !blocked { // whoever reads that patch has failed must know that it never ran
		why += "; the step has changed nothing"
	}
	r.failed(r.where(now)+why, blocked, now)
}

func (rec *StepRecord) failed(why string, now time.Time) {
	rec.Failed, rec.Ended, rec.Note = true, now, why
}

// canTurnBack says whether what the run did can still be put back: the point of no return has not started a command.
func (r *Run) canTurnBack() bool {
	n := r.Plan.NoReturn
	return r.Phase == Forward && (n < 0 || r.Step < n || r.Step == n && !r.touched())
}

// unchanged says whether the machine is as the steps before this one left it, so that it can be put back: no command of
// this step has started, at any try.
func (r *Run) unchanged() bool { return r.canTurnBack() && !r.touched() }

// failed goes on after a failure. With the lease nothing more runs, no undo either: the machine may be down or half
// changed, and a person has to look at it.
func (r *Run) failed(why string, blocked bool, now time.Time) {
	switch {
	case blocked:
		r.because(why)
		r.finish(Blocked, now)
	case r.Phase == Forward:
		r.endEarly(Failed, why, now)
	default: // the other undo steps still run
		r.because(why)
		r.Early = Failed
		r.putBack(r.Step+1, now)
	}
}

func (r *Run) because(why string) {
	if r.Why != "" {
		why = r.Why + "; then " + why
	}
	r.Why = why
}

// endEarly goes over to putting back what was done.
func (r *Run) endEarly(as Result, why string, now time.Time) {
	if rec := &r.Steps[r.Step]; !rec.Started.IsZero() {
		rec.Ended = now
	}
	r.WaitUntil, r.Guard = time.Time{}, ""
	r.because(why)
	if r.Unblocks != nil || r.Hand == Release { // it has nothing to put back, and the check has not passed
		r.finish(as, now)
		return
	}
	r.Early, r.Phase = as, Back
	r.putBack(0, now)
}

// putBack goes to the next undo step from a step on, in the job's order: one that belongs to a step that has run, and
// has not passed in its own place. After the last one comes the closing check, if the agent has the lease.
func (r *Run) putBack(from int, now time.Time) {
	r.Try, r.Next = 0, 0
	for next := from; next < len(r.Plan.Steps); next++ {
		for i, s := range r.Plan.Steps {
			if s.Undo == next && s.Undo != 0 && r.Steps[i].Commands > 0 && !r.Steps[next].Passed {
				r.Step = next
				return
			}
		}
	}
	if r.Held && r.Plan.Closing >= 0 {
		r.Phase, r.Step = Closing, r.Plan.Closing
		return
	}
	if r.Held && r.unchecked() {
		r.blockUnchecked(now)
		return
	}
	r.Held = false // nothing checks it: check-config warned about that
	r.finish(r.Early, now)
}

// finish ends the run. As long as the machine needs a reboot, a run that would have ended well says so (decision 29). A job
// without a reboot step only says what its own steps asked for.
func (r *Run) finish(as Result, now time.Time) {
	r.Result, r.Ended = as, now
	step := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Reboot != "" })
	if r.RebootBy == "" && (r.Pending == nil || step < 0 || r.Unblocks != nil || as != Succeeded && as != NothingToDo) {
		return
	}
	if as == Succeeded || as == NothingToDo && step >= 0 {
		r.Result = RebootPending
	}
	why := "a reboot is still needed: " + r.rebootAsked() + " asked for it"
	switch {
	case r.Unblocks != nil:
	case step < 0:
		why += ", and this job has no reboot step"
	case r.Steps[step].Started.IsZero():
		why += ", and the run ended before its reboot step"
	case r.Steps[step].Failed: // the run says why already
	case r.Steps[step].Note == notNeeded || r.Steps[step].Commands > 0:
		why += " after the job's reboot step"
	default:
		why += "; " + r.Steps[step].Note
	}
	r.Needs = why
}

// reason is why the run ended as it did, and which reboot the machine still needed then.
func (r *Run) reason() string {
	if r.Why != "" && r.Needs != "" {
		return r.Why + "; " + r.Needs
	}
	return r.Why + r.Needs
}

// changed says whether the run may have changed the machine: it got past its point of no return, and there ran more than what puts
// back what a step before did, and the closing check. So one that had nothing to do did not, nor one that only skipped its reboot. A
// blocked one may have at any step with the lease, and has if it could not put that back.
func (r *Run) changed() bool {
	from := r.Plan.NoReturn
	switch {
	case r.Result == Blocked && r.isUndo():
		return true
	case r.Early == NothingToDo || r.Early == Deferred:
		return false
	case r.Result == Blocked:
		from = r.Plan.LeaseFrom
	case from < 0:
		return false
	}
	for i := from; i < r.Plan.LeaseTo; i++ {
		if i != r.Plan.Closing && r.Steps[i].Commands > 0 && !r.Plan.undoes(i) {
			return true
		}
	}
	return false
}

// abort ends the run early, because a person asked for it. stop says that the running command is to be stopped: without
// it, the step finishes its try first. An error says why it cannot be aborted.
func (r *Run) abort(by string, now time.Time) (stop bool, err error) {
	switch {
	case r.Result != "":
		return false, fmt.Errorf("%s has ended: %s", r.ID.Title(), r.Result)
	case r.AbortedBy != "":
		return false, fmt.Errorf("%s is being aborted already, by %s", r.ID.Title(), r.AbortedBy)
	case r.Unblocks != nil: // it only checks, so it can be stopped at any time
	case r.Phase != Forward:
		return false, fmt.Errorf("%s is ending already, as %s, and is putting back what it did", r.ID.Title(), r.Early)
	case !r.canTurnBack():
		return false, fmt.Errorf("%s is past its point of no return, step %s: the machine may be half changed, so the run "+
			"goes on to its end", r.ID.Title(), r.Plan.Steps[r.Plan.NoReturn].Name)
	}
	r.AbortedBy = by
	if r.Running && r.begun {
		return !r.finishes(), nil
	}
	r.giveUp(now)
	return r.Checking, nil
}

// giveUp ends an aborted run while nothing runs: it waits for a step's next try, or for room on the disk. If it waits in
// the middle of a try that has to be finished, it goes on with that. Once it is putting things back, there is nothing
// more to give up.
func (r *Run) giveUp(now time.Time) {
	if r.Phase != Forward && r.Unblocks == nil {
		return
	}
	if r.halfway() {
		return
	}
	if r.Running {
		r.takeBack()
	}
	r.endEarly(Aborted, "aborted by "+r.AbortedBy, now)
}

// rebooted ends what was going on when the machine went down without the agent's doing. Nothing is tried again.
func (r *Run) rebooted(bootID string, now time.Time) {
	if r.Result != "" { // it had ended, and its boot ID says that the reboot it may still have needed has happened
		return
	}
	why := "the machine rebooted, and not because the agent rebooted it"
	if r.Running && !r.begun {
		r.takeBack()
	}
	started := r.Try > 0
	r.Held = r.Held || r.Guard == GuardLease // it may have got it since: this may be a backup
	r.BootID, r.Running, r.RebootBy, r.WaitUntil, r.Guard, r.Checking = bootID, false, "", time.Time{}, "", false
	switch {
	case r.Hand != "": // root looks at the machine anyway
		if r.Hand == Take && r.Held {
			why += ", and may have had the lease"
		}
		r.because(why)
		r.finish(Failed, now)
	case started:
		r.Steps[r.Step].failed(why, now)
		r.failed(r.where(now)+why, r.Held, now)
	case r.Phase == Back && !r.Held: // between two undo steps: the next one still runs
		r.because(why)
		r.Early = Failed
	default:
		r.failed(why, r.Held, now)
	}
}
