package jobs

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// tidy deletes old runs, now and once an hour, until ctx ends.
func (e *Engine) tidy(ctx context.Context) {
	for ctx.Err() == nil {
		e.deleteOld(ctx, time.Now())
		select {
		case <-ctx.Done():
		case <-time.After(time.Hour):
		}
	}
}

// deleteOld deletes the runs that nobody needs any more. None of them can be needed again meanwhile, so nothing has to
// wait for this.
func (e *Engine) deleteOld(ctx context.Context, now time.Time) {
	old, err := e.old(now)
	if err != nil {
		e.log.Warn("can't look for old runs", "error", err)
	}
	var gone []string
	for _, id := range old {
		if ctx.Err() != nil {
			break
		}
		if err := os.RemoveAll(e.commands.Dir(id)); err != nil {
			e.log.Warn("this old run couldn't be deleted", "run", id.String(), "error", err)
			continue
		}
		gone = append(gone, id.Title())
	}
	if len(gone) > 0 {
		e.log.Info("deleted what is older than runs.keep, " + e.cfg.Runs.Keep.String() + ": " + strings.Join(gone, ", "))
	}
}

// old are the runs in whose folders nothing has changed for as long as the config says, which is since they ended. Of
// each job the last run that did more than unblock the agent stays, with all that came after it: Status shows those, and
// the highest number must not be given out again if agent.json is lost. So do the runs that blocked the agent, and the one
// that is going on.
func (e *Engine) old(now time.Time) (old []runner.RunID, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	needed := map[runner.RunID]bool{}
	if c := e.agent.Current; c != nil {
		needed[c.RunID] = true
	}
	for _, b := range e.agent.Blocked {
		needed[b.Run] = true
	}
	runs, err := e.numbers()
	for job, numbers := range runs {
		last := numbers[0]
		if l := e.lastRun(job, numbers); l.Run != nil {
			last = l.Run.Number
		}
		for _, n := range numbers {
			id := runner.RunID{Job: job, Number: n}
			if n >= last || needed[id] {
				continue
			}
			// Not what run.json says: a run of another version of the agent may not be readable.
			if fi, err := os.Lstat(e.commands.Dir(id)); err == nil && fi.IsDir() && now.Sub(fi.ModTime()) > e.cfg.Runs.Keep.Duration {
				old = append(old, id)
			}
		}
	}
	return old, err
}
