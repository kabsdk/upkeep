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
	now := time.Now()
	if l.Window != "" {
		at, err := localTime(now, e.zone)
		if err != nil {
			return no("the agent can't tell the machine's local time: " + err.Error())
		}
		if why := l.WhyNot(at); why != "" {
			return no(why)
		}
	}
	if l.MinInterval.Duration <= 0 {
		return nil
	}
	last, err := e.lastChange(job)
	switch {
	case err != nil:
		return no("it can't tell when the job ran last: " + err.Error())
	case last == nil:
		return nil
	case now.Sub(last.Started) < l.MinInterval.Duration:
		return no(fmt.Sprintf("%s began at %s, and remote_limit.min_interval is %s", last.ID.Title(), last.Started.Local().Format(time.DateTime),
			l.MinInterval))
	}
	return nil
}

// lastChange is the job's last run that may have changed the machine, or nil. One that ended before its first step with
// the lease doesn't count: the server may try that again. In a job without such a step, any command does.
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
		case r.Unblocks == nil && r.changed():
			return r, nil
		}
	}
	return nil, nil
}

// changed says whether the run may have changed the machine: see lastChange.
func (r *Run) changed() bool {
	steps := r.Steps
	if r.Plan.LeaseTo > 0 {
		steps = steps[r.Plan.LeaseFrom:r.Plan.LeaseTo]
	}
	return slices.ContainsFunc(steps, func(s StepRecord) bool { return s.Commands > 0 })
}
