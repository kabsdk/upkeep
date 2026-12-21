package jobs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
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
		l = &agentconfig.RemoteLimit{}
	}
	if *l == (agentconfig.RemoteLimit{}) && !j.CountsStarts() {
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
	if j.CountsStarts() {
		began, err := e.lastStarts(now.Add(-time.Hour), now)
		switch {
		case err != nil:
			return no("the agent can't tell how many runs began in the last hour: " + err.Error())
		case len(began) >= agentconfig.StartsAnHour:
			free := began[agentconfig.StartsAnHour-1].Add(time.Hour).In(now.Location())
			return no(fmt.Sprintf("%d runs with the lease began in the last hour, and it may start no more than %d an hour of a job without "+
				"remote_limit.min_interval, so not before %s by this machine's clock", len(began), agentconfig.StartsAnHour,
				free.Format(time.DateTime+" MST")))
		}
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

// lookBack is how many of each job's latest runs lastStarts reads.
const lookBack = 100

// lastStarts are when the runs with the lease began that began after since and count, of every job and whoever started
// them, the latest first. Not one that began after now: the clock was wrong then, and it could be years.
func (e *Engine) lastStarts(since, now time.Time) ([]time.Time, error) {
	runs, err := e.numbers()
	if err != nil {
		return nil, err
	}
	var began []time.Time
	for job, all := range runs {
		for _, n := range all[:min(len(all), lookBack)] { // not only until one that began earlier: the clock may have been set back
			id := runner.RunID{Job: job, Number: n}
			r, err := e.load(id)
			if err != nil {
				fi, gone := os.Stat(e.runFile(id))
				if errors.Is(gone, fs.ErrNotExist) || gone == nil && !fi.ModTime().After(since) { // not a run's folder, or an old one that can't be read
					continue
				}
				return nil, fmt.Errorf("%s in %s can't be read: %w. Look at it, and move it away if nothing needs it", id, e.runsDir(), err)
			}
			if r.Started.After(since) && !r.Started.After(now) && r.Plan.LeaseTo > 0 && r.counts() {
				began = append(began, r.Started)
			}
		}
	}
	slices.SortFunc(began, func(a, b time.Time) int { return b.Compare(a) })
	return began, nil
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
