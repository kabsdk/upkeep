package jobs

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// remote says why the Upkeep server may not start this job now, or nothing if it may (decisions 35 and 52).
func (e *Engine) remote(job string, j *agentconfig.Job) error {
	if !j.RemoteAllowed() {
		return refused("the config has remote: false for %s, so only root on this machine can start it: sudo upkeep run %s", job, job)
	}
	l := j.RemoteLimit
	if l == nil {
		l = &agentconfig.RemoteLimit{}
	}
	no := func(why string) error {
		return refused("the config doesn't let the Upkeep server start %s now: %s. Root on this machine can: sudo upkeep run %s", job, why, job)
	}
	now, err := localTime(time.Now(), e.zone)
	if err != nil && (*l != (agentconfig.RemoteLimit{}) || j.NeedsLease()) { // as before the count: no other job was refused for it
		return no("the agent can't tell the machine's local time: " + err.Error())
	}
	if why := l.WhyNot(now); why != "" {
		return no(why)
	}
	// No setting is in the way here, and nobody should ever meet it: it is a program that went wrong, or somebody who got into the server.
	many := func(what, free string) error {
		return refused("%s isn't started: the Upkeep server started %s in the last hour, and the agent takes no more than %d an hour from it, so not "+
			"before %s by this machine's clock. No setting changes that. If nobody meant to start that many, the server's journal says who asked. "+
			"Root on this machine can: sudo upkeep run %s", job, what, agentconfig.StartsAnHour, free, job)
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
	last, err := e.lastChange(job)
	if err != nil {
		return no("the agent can't tell when the job ran last: " + err.Error())
	}
	// The job's last run by agent.json, if what the agent kept of it is gone: it can't tell whether that run counts, and
	// takes it that it does.
	id := runner.RunID{Job: job, Number: e.agent.Numbers[job]}
	if at, ok := e.agent.Began[job]; ok && now.Sub(at) < l.MinInterval.Duration {
		if _, err := e.load(id); errors.Is(err, fs.ErrNotExist) {
			began := at.In(now.Location())
			return no(fmt.Sprintf("%s began at %s, and what the agent kept of it in %s is gone, so it takes it that the run changed the machine: "+
				"remote_limit.min_interval is %s, so not before %s by this machine's clock", id.Title(), began.Format(time.DateTime+" MST"), e.runsDir(),
				l.MinInterval, began.Add(l.MinInterval.Duration).Format(time.DateTime+" MST")))
		}
	}
	switch {
	case last == nil:
		return nil
	case now.Sub(last.Started) < l.MinInterval.Duration:
		began := last.Started.In(now.Location())
		return no(fmt.Sprintf("%s began at %s, and remote_limit.min_interval is %s, so not before %s by this machine's clock", last.ID.Title(),
			began.Format(time.DateTime+" MST"), l.MinInterval, began.Add(l.MinInterval.Duration).Format(time.DateTime+" MST")))
	}
	return nil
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
		case errors.Is(err, fs.ErrNotExist): // a folder that isn't a run's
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
// script said, before that step, that there is nothing to do or that it isn't the moment.
func (r *Run) counts() bool {
	steps := r.Steps
	if r.Plan.LeaseTo > 0 && (r.Result == NothingToDo || r.Result == Deferred) {
		steps = steps[r.Plan.LeaseFrom:r.Plan.LeaseTo]
	}
	return r.Unblocks == nil && slices.ContainsFunc(steps, func(s StepRecord) bool { return s.Commands > 0 })
}
