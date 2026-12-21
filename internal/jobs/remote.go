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

// remote says why the config doesn't let the Upkeep server start this job now, or nothing if it does (decision 35).
func (e *Engine) remote(job string, j *agentconfig.Job) error {
	if !j.RemoteAllowed() {
		return refused("the config has remote: false for %s, so only root on this machine can start it: sudo upkeep run %s", job, job)
	}
	l := j.RemoteLimit
	if l == nil {
		return nil
	}
	no := func(why string) error {
		return refused("the config doesn't let the Upkeep server start %s now: %s. Root on this machine can: sudo upkeep run %s", job, why, job)
	}
	now, err := localTime(time.Now(), e.zone)
	if err != nil {
		return no("the agent can't tell the machine's local time: " + err.Error())
	}
	if why := l.WhyNot(now); why != "" {
		return no(why)
	}
	if l.MinInterval.Duration <= 0 {
		return nil
	}
	last, err := e.lastChange(job)
	switch {
	case err != nil:
		return no("the agent can't tell when the job ran last: " + err.Error())
	case last == nil:
		return nil
	case now.Sub(last.Started) < l.MinInterval.Duration:
		began := last.Started.In(now.Location())
		return no(fmt.Sprintf("%s began at %s, and remote_limit.min_interval is %s, so not before %s by this machine's clock", last.ID.Title(),
			began.Format(time.DateTime+" MST"), l.MinInterval, began.Add(l.MinInterval.Duration).Format(time.DateTime+" MST")))
	}
	return nil
}

// lastChange is the job's last run that counts for min_interval, or nil.
func (e *Engine) lastChange(job string) (*Run, error) {
	runs, err := e.numbers()
	if err != nil {
		return nil, err
	}
	for _, n := range runs[job] {
		r, err := e.load(runner.RunID{Job: job, Number: n})
		switch {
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
