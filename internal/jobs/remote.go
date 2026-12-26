package jobs

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// remote says why the Upkeep server may not start this job now, or nothing if it may (decisions 35 and 52).
func (e *Engine) remote(job string, j *agentconfig.Job) error {
	if !j.RemoteAllowed() {
		return refused("the config has remote: false for %s, so only root on this machine can start it: sudo upkeep-agent run %s", job, job)
	}
	l := j.RemoteLimit
	if l == nil {
		l = &agentconfig.RemoteLimit{}
	}
	no := func(why string) error {
		return refused("the config does not let the Upkeep server start %s now: %s. Root on this machine can: sudo upkeep-agent run %s", job, why, job)
	}
	now, err := localTime(time.Now(), e.zone)
	if err != nil && (*l != (agentconfig.RemoteLimit{}) || j.NeedsLease()) { // as before the count: no other job was refused for it
		return no("the agent cannot tell the machine's local time: " + err.Error())
	}
	if why := l.WhyNot(now); why != "" {
		return no(why)
	}
	// No setting is in the way here, and nobody should ever meet it: it is a program that went wrong, or somebody who got into the server.
	many := func(what, free string) error {
		return refused("%s is not started: the Upkeep server started %s in the last hour, and the agent takes no more than %d an hour from it, so not "+
			"before %s by this machine's clock. No setting changes that. If nobody meant to start that many, the server's journal says who asked. "+
			"Root on this machine can: sudo upkeep-agent run %s", job, what, agentconfig.StartsAnHour, free, job)
	}
	if began := e.started(job, j, time.Now()); len(began) >= agentconfig.StartsAnHour {
		free := began[len(began)-agentconfig.StartsAnHour].Add(time.Hour).In(now.Location()).Format(time.DateTime + " MST")
		if j.NeedsLease() {
			return many(fmt.Sprintf("%d runs of the jobs that need the lease", len(began)), free)
		}
		return many(fmt.Sprintf("it %d times", len(began)), free)
	}
	if l.MinInterval.Duration <= 0 {
		return nil
	}
	c := e.counted(job)
	switch {
	case c.err != nil:
		return no("the agent cannot tell when the job ran last: " + c.err.Error())
	case c.began.IsZero() || now.Sub(c.began) >= l.MinInterval.Duration:
		return nil
	}
	gone := ""
	if c.gone {
		gone = fmt.Sprintf("what the agent kept of it in %s is gone, so it takes it that the run changed the machine: ", e.runsDir())
	}
	return no(fmt.Sprintf("%s began at %s, and %sremote_limit.min_interval is %s, so not before %s by this machine's clock", c.run.Title(),
		c.began.In(now.Location()).Format(time.DateTime+" MST"), gone, l.MinInterval,
		c.began.Add(l.MinInterval.Duration).In(now.Location()).Format(time.DateTime+" MST")))
}

// counted is the run from whose start min_interval counts, and when it began: zero if no run of the job does.
type counted struct {
	run   runner.RunID
	began time.Time
	gone  bool // what the agent kept of it
	err   error
}

func (e *Engine) counted(job string) (c counted) {
	last, err := e.lastChange(job)
	if err != nil {
		return counted{err: err}
	}
	if last != nil {
		c = counted{run: last.ID, began: last.Started}
	}
	// The job's last run by agent.json, if what the agent kept of it is gone: it cannot tell whether that run counts, and
	// takes it that it does.
	id := runner.RunID{Job: job, Number: e.agent.Numbers[job]}
	if at, ok := e.agent.Began[job]; ok && at.After(c.began) {
		if _, err := e.load(id); errors.Is(err, fs.ErrNotExist) {
			c = counted{run: id, began: at, gone: true}
		}
	}
	return c
}

// Again is from when the agent lets the Upkeep server start a job again, going by remote_limit.min_interval and by
// StartsAnHour. The server shows it; the agent looks anew at each request.
type Again struct {
	Job  string
	From time.Time    // zero if neither is in the way
	Run  runner.RunID // the run that min_interval counts from; none if it is for the starts of the last hour
}

// again has each job with a min_interval that the server may start, except one of which the agent cannot tell when it ran
// last, and each other one that has had its starts of the hour.
func (e *Engine) again(now time.Time) (all []Again) {
	if e.since == nil {
		e.since = map[string]counted{}
	}
	for _, job := range slices.Sorted(maps.Keys(e.cfg.Jobs)) {
		j, a := e.cfg.Jobs[job], Again{Job: job}
		if !j.RemoteAllowed() {
			continue
		}
		every := j.RemoteLimit != nil && j.RemoteLimit.MinInterval.Duration > 0
		if every {
			c, ok := e.since[job]
			if !ok {
				c = e.counted(job)
				e.since[job] = c
			}
			if c.err != nil {
				continue
			}
			if !c.began.IsZero() {
				a.From, a.Run = c.began.Add(j.RemoteLimit.MinInterval.Duration), c.run
			}
		}
		if began := e.started(job, j, now); len(began) >= agentconfig.StartsAnHour {
			if free := began[len(began)-agentconfig.StartsAnHour].Add(time.Hour); free.After(a.From) {
				a.From, a.Run = free, runner.RunID{}
			}
		}
		if every || !a.From.IsZero() {
			all = append(all, a)
		}
	}
	return all
}

// started are when the runs began that the Upkeep server started within the last hour and that count for the limit on this
// job, the earliest first: its own, and for a job that needs the lease those of every job that does, as each may take the
// machine down. Every run counts, whatever it did and however it ended.
//
// A start that the clock puts after now counts as one of now, and is noted so: the clock was set back, and waiting until
// it has caught up could take years.
func (e *Engine) started(job string, j *agentconfig.Job, now time.Time) (began []time.Time) {
	for name, all := range e.agent.Starts {
		for i, at := range all {
			if at.After(now) {
				all[i] = now
			}
		}
		other := e.cfg.Jobs[name]
		if name != job && !(j.NeedsLease() && other != nil && other.NeedsLease()) {
			continue
		}
		for _, at := range all {
			if now.Sub(at) < time.Hour {
				began = append(began, at)
			}
		}
	}
	slices.SortFunc(began, func(a, b time.Time) int { return a.Compare(b) })
	return began
}

// lastChange is the job's last run that counts for min_interval, or nil.
func (e *Engine) lastChange(job string) (*Run, error) {
	runs, err := e.numbers()
	if err != nil {
		return nil, err
	}
	for _, n := range runs[job] {
		id := runner.RunID{Job: job, Number: n}
		r, err := e.load(id)
		switch {
		case err != nil && e.aside(id):
		case errors.Is(err, fs.ErrNotExist): // a folder that is not a run's
		case err != nil:
			return nil, err
		case r.counts():
			return r, nil
		}
	}
	return nil, nil
}

// counts says whether the server has to wait for min_interval after this run. Every run does that has run a command, also
// one that was aborted or failed before its first step with the lease: otherwise the server could start and abort a job
// without end, and the steps before the lease with it. Only a job that needs the lease may be started again when its own
// script said, before that step, that there is nothing to do or that it is not the moment.
func (r *Run) counts() bool {
	steps := r.Steps
	if r.Plan.LeaseTo > 0 && (r.Result == NothingToDo || r.Result == Deferred) {
		steps = steps[r.Plan.LeaseFrom:r.Plan.LeaseTo]
	}
	return r.Unblocks == nil && slices.ContainsFunc(steps, func(s StepRecord) bool { return s.Commands > 0 })
}
