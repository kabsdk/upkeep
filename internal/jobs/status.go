package jobs

import (
	"errors"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// Status is what the agent is doing, and how its jobs ended last.
type Status struct {
	Running *Running       `json:"running,omitempty"`
	Blocked []Block        `json:"blocked,omitempty"` // by what, if it is; upkeep-agent unblock takes the first
	Lease   *Lease         `json:"lease,omitempty"`   // nil on a machine that is in no group
	Reboot  *PendingReboot `json:"reboot,omitempty"`  // the one that the machine still needs, if it does
	Jobs    []LastRun      `json:"jobs"`              // every job of the config, by name
}

// Running is the run that is going on.
type Running struct {
	Run   runner.RunID `json:"run"`
	By    string       `json:"by"`
	Since time.Time    `json:"since"`
	Step  string       `json:"step"`
	// When the step began. Zero before that.
	StepSince time.Time `json:"step_since,omitzero"`
	// Which try of the step it is, or the last one while it waits for the next, and why the last one that ended failed.
	Try     int       `json:"try,omitempty"`
	Failed  string    `json:"failed,omitempty"`
	NextTry time.Time `json:"next_try,omitzero"`
	// How many times in a row the step has passed, if it has to more than once and has, and how many times it has to.
	Passed int `json:"passed,omitempty"`
	Passes int `json:"passes,omitempty"`
	// What keeps the run from going on, such as a full disk.
	Stuck string `json:"stuck,omitempty"`
	// The run that blocked the agent, if this one is to unblock it.
	Unblocks *runner.RunID `json:"unblocks,omitempty"`
}

// LastRun is how a job ended the last time. One that only unblocked the agent does not count.
type LastRun struct {
	Job       string        `json:"job"`
	Run       *runner.RunID `json:"run,omitempty"` // nil if it has never run
	Result    Result        `json:"result,omitempty"`
	Why       string        `json:"why,omitempty"`
	Ended     time.Time     `json:"ended,omitzero"`
	Warned    []string      `json:"warned,omitempty"`    // the steps that passed with a warning
	Unblocked *runner.RunID `json:"unblocked,omitempty"` // the run that unblocked the agent after it
	Rebooted  bool          `json:"rebooted,omitempty"`  // the machine has rebooted since a run that ended as reboot pending
}

// Status reads it from the runs' own files, which say where each run is before it goes on.
func (e *Engine) Status() (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := Status{Blocked: slices.Clone(e.agent.Blocked), Reboot: e.agent.Reboot, Lease: e.leaseStatus()}
	if c := e.agent.Current; c != nil {
		id := c.RunID
		s.Running = &Running{Run: id, Stuck: e.stuck}
		if r, err := e.load(id); err == nil {
			step := r.Steps[r.Step]
			s.Running = &Running{Run: id, By: r.By, Since: r.Started, Step: r.Plan.Steps[r.Step].Name, StepSince: step.Started,
				Try: r.Try, NextTry: r.WaitUntil, Stuck: e.stuck, Unblocks: r.Unblocks}
			if r.Try > 1 || !r.WaitUntil.IsZero() {
				s.Running.Failed = step.Note
			}
			if passes := r.Plan.Steps[r.Step].Passes; r.Passed > 0 && passes > 1 && r.Result == "" {
				s.Running.Passed, s.Running.Passes = r.Passed, passes
			}
		}
	}
	runs, err := e.numbers()
	if err != nil {
		return s, err
	}
	for _, job := range slices.Sorted(maps.Keys(e.cfg.Jobs)) {
		s.Jobs = append(s.Jobs, e.lastRun(job, runs[job]))
	}
	return s, nil
}

// State is what the agent tells the Upkeep server of itself (decision 47): the runs that blocked it, the reboot that the
// machine still needs, the lease, and from when the server may start its jobs again. Unlike Status, it reads the runs' files
// only once agent.json has changed, so the agent can look at it often.
type State struct {
	Blocked []Block
	Reboot  *PendingReboot
	Lease   *Lease // nil on a machine that is in no group
	Again   []Again
	NoLease string // why no run may have the lease now, by the machines that have left the group
}

// State reads it.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return State{Blocked: slices.Clone(e.agent.Blocked), Reboot: e.agent.Reboot, Lease: e.leaseStatus(), Again: e.again(time.Now()), NoLease: e.dropped()}
}

// lastRun looks for the last of a job's runs that has ended.
func (e *Engine) lastRun(job string, numbers []uint64) LastRun {
	l := LastRun{Job: job}
	for _, n := range numbers {
		id := runner.RunID{Job: job, Number: n}
		if c := e.agent.Current; c != nil && c.RunID == id {
			continue // until its first command, its file says that it never began
		}
		r, err := e.load(id)
		switch {
		case errors.Is(err, fs.ErrNotExist): // a folder that is not a run's
		case err != nil:
			l.Run, l.Why = &id, "it cannot be read: "+err.Error()
			return l
		case r.Result == "":
		case r.Unblocks != nil:
			switch {
			case !r.unblocked() || l.Unblocked != nil:
			case r.Unblocks.Job == job && slices.Contains(numbers, r.Unblocks.Number):
				l.Unblocked = &id // that run comes next
			default:
				// The run that blocked the agent is not on this machine, which was restored or rebuilt since. Shown with
				// a run before it, the unblock would seem to be that one's.
				l.Run, l.Result, l.Ended, l.Warned = &id, r.Result, r.Ended, r.warned()
				l.Why = "it unblocked the agent, which " + r.Unblocks.Title() + " had blocked. This machine has no record of " +
					"that run: it was restored or rebuilt since"
				return l
			}
		default:
			l.Run, l.Result, l.Why, l.Ended, l.Warned = &id, r.Result, r.reason(), r.Ended, r.warned()
			if r.BootID != e.bootID {
				l.Why, l.Rebooted = r.Why, r.Result == RebootPending
			}
			return l
		}
	}
	return l
}
