package jobs

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Dates says when the agent first had a job in its config, and when the job last succeeded.
type Dates struct {
	Known time.Time `json:"known"`
	// When its last run that succeeded, or had nothing to do, ended. Zero if none has since the agent had the job.
	Succeeded time.Time `json:"succeeded,omitzero"`
}

// success says whether a run counts as a success of its job: it succeeded, or had nothing to do. A run that ended as
// reboot pending is not one, as the job is not done until the machine has booted. One of 0.1.0 that only unblocked the agent
// is not either.
func (r *Run) success() bool {
	return !r.onlyChecked() && (r.Result == Succeeded || r.Result == NothingToDo)
}

// date reads when each job of the config was first known and last succeeded, from jobs.json. That file is only for the
// metrics, so an older version of the agent, which does not know it, leaves it alone. A job that it does not name was
// first known now. The last success may be in the runs too, also if an older version of the agent ran it, so the agent
// takes the later of the two. A job that has left the config is forgotten. If jobs.json cannot be read or written, the
// runs count, and the dates of jobs first known now are noted later.
func (e *Engine) date() {
	e.mu.Lock()
	defer e.mu.Unlock()
	var was map[string]Dates
	if err := durable.ReadJSON(e.datesFile(), &was); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.log.Warn("the agent cannot tell when its jobs were first known and last succeeded: " + err.Error() +
			". It takes their last successes from their runs")
	}
	runs, err := e.numbers()
	if err != nil {
		e.log.Warn("the agent cannot tell when its jobs last succeeded", "error", err)
	}
	now, dates := time.Now(), map[string]Dates{}
	for job := range e.cfg.Jobs {
		d, ok := was[job]
		if !ok || d.Known.IsZero() {
			d.Known = now
		}
		if last := e.lastSuccess(job, runs[job]); last.After(d.Succeeded) {
			d.Succeeded = last
		}
		dates[job] = d
	}
	e.dates = dates
	if !maps.EqualFunc(dates, was, func(a, b Dates) bool { return a.Known.Equal(b.Known) && a.Succeeded.Equal(b.Succeeded) }) {
		e.saveDates()
	}
}

// succeeded notes when a run that was a success of its job ended.
func (e *Engine) succeeded(r *Run) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if d, ok := e.dates[r.ID.Job]; ok && r.success() && r.Ended.After(d.Succeeded) {
		d.Succeeded = r.Ended
		e.dates[r.ID.Job] = d
		e.saveDates()
	}
}

// saveDates writes jobs.json. If it cannot, the dates count until the agent stops, and the runs say the same afterwards.
func (e *Engine) saveDates() {
	if err := durable.WriteJSON(e.datesFile(), e.dates); err != nil {
		e.log.Warn("the agent cannot note when its jobs were first known and last succeeded", "error", err)
	}
}

func (e *Engine) datesFile() string { return filepath.Join(e.state, "jobs.json") }

// lastSuccess is when the last of a job's runs that succeeded ended, or zero.
func (e *Engine) lastSuccess(job string, numbers []uint64) time.Time {
	for _, n := range numbers {
		r, err := e.load(runner.RunID{Job: job, Number: n})
		switch {
		case errors.Is(err, fs.ErrNotExist): // a folder that is not a run's
		case err != nil:
		case r.success():
			return r.Ended
		}
	}
	return time.Time{}
}

// Gauges is what the agent's metrics say about its jobs, its runs and the lease.
type Gauges struct {
	Blocked []Block          // one for each job that blocked the agent
	Jobs    map[string]Dates // every job of the config
	Reboot  *PendingReboot   // the reboot that the machine still needs, if it does
	Step    *StepGauge       // the step that runs now, or nil
	Group   string           // the group's name, or nothing on a single
	Lease   *lease.Lease     // the one that this machine has in its group, or nil
	Noted   []Other          // the leases of other members that this machine has said yes to, and has not heard are over
}

// StepGauge is the step that runs now.
type StepGauge struct {
	Job, Step string
	Since     time.Time
	Limit     time.Duration // the longest it can take by its timeout and retry
}

// Gauges reads them. Unlike Status, it reads no run's file but the one going on.
func (e *Engine) Gauges() Gauges {
	v := e.lease.View()
	e.mu.Lock()
	defer e.mu.Unlock()
	g := Gauges{Blocked: slices.Clone(e.agent.Blocked), Jobs: maps.Clone(e.dates), Reboot: e.agent.Reboot}
	if e.cfg.Group != nil {
		g.Group = e.cfg.Group.Name
		for _, m := range e.cfg.Group.Members {
			if o, ok := v.Notes[m]; ok {
				g.Noted = append(g.Noted, Other{m, o})
			}
		}
	}
	for _, m := range v.Gone { // they hold this machine up all the same (decision 43)
		g.Noted = append(g.Noted, Other{m, v.Notes[m]})
	}
	if v.Mine != nil && v.Held && e.cfg.Group != nil { // a single has its own lease at once, and holds nobody up
		g.Lease = v.Mine
	}
	if c := e.agent.Current; c != nil {
		if r, err := e.load(c.RunID); err == nil && r.Result == "" {
			if started := r.Steps[r.Step].Started; !started.IsZero() {
				s := r.Plan.Steps[r.Step]
				checks := time.Duration(len(e.peerChecks())) * e.cfg.CheckTimeout.Duration
				g.Step = &StepGauge{Job: r.ID.Job, Step: s.Name, Since: started, Limit: s.limit(e.cfg.RebootLimit.BootTimeout.Duration, checks)}
			}
		}
	}
	return g
}

// limit is the longest that a step can take by its timeout and retry. One try is its timeout, and its shared checks'.
// With a retry, the last try begins no later than its for, and if the step has to pass more than once, each further
// pass waits its every and takes a try. A reboot step runs the peer checks one after the other first, which take
// peerChecks at most, and then lasts until the machine is back, which is boot_timeout at most.
func (s Step) limit(bootTimeout, peerChecks time.Duration) time.Duration {
	if s.Reboot != "" {
		return peerChecks + bootTimeout
	}
	try := s.Timeout + time.Duration(s.Shared)*s.CheckTimeout
	if s.Every == 0 {
		return try
	}
	return s.For + try + time.Duration(max(s.Passes, 1)-1)*(s.Every+try)
}
