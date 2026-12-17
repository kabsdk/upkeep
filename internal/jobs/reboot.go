package jobs

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// PendingReboot is a reboot that a step asked for and that hasn't happened yet. It is the agent's until the machine has
// another boot ID, whoever rebooted it (decision 29).
type PendingReboot struct {
	Run    runner.RunID `json:"run"`
	Step   string       `json:"step"`
	Since  time.Time    `json:"since"`
	BootID string       `json:"boot_id"`
}

// rebootWanted is the reboot that a step of this run asked for, if it hasn't happened.
func (r *Run) rebootWanted() *PendingReboot {
	i := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Name == r.RebootBy })
	if i < 0 {
		return nil
	}
	return &PendingReboot{Run: r.ID, Step: r.RebootBy, Since: r.Steps[i].Ended, BootID: r.BootID}
}

// needsReboot notes the reboot that a run asked for, or that was pending when it began. Of two, the one that was asked for
// first stays.
func (a *agentState) needsReboot(r *Run, bootID string) {
	for _, p := range []*PendingReboot{r.Pending, r.rebootWanted()} {
		if p != nil && p.BootID == bootID && (a.Reboot == nil || p.Since.Before(a.Reboot.Since)) {
			a.Reboot = p
		}
	}
}

const (
	notNeeded = "not needed"
	// maxReboots is how often a step asks for its reboot, if the agent comes back and the machine has the same boot ID. In
	// some containers it never changes, and such a machine would reboot for ever.
	maxReboots = 3
)

func (r *Run) atReboot() bool { return r.Plan.Steps[r.Step].Reboot != "" }

// rebootAsked names the step that asked for the reboot: "step patch", or "step patch of patch #15" for an earlier run's.
func (r *Run) rebootAsked() string {
	if r.RebootBy != "" {
		return "step " + r.RebootBy
	}
	return "step " + r.Pending.Step + " of " + r.Pending.Run.Title()
}

// reboots decides at the reboot step whether the machine reboots. If it doesn't, only the reboot is skipped.
func (r *Run) reboots(now time.Time) bool {
	s := r.Plan.Steps[r.Step]
	if s.Reboot == agentconfig.RebootAlways && r.RebootBy == "" {
		r.RebootBy = s.Name
	}
	if r.RebootBy == "" && r.Pending == nil {
		r.Steps[r.Step].Note = notNeeded
		r.stepPassed(now)
		return false
	}
	r.Running, r.begun = true, false
	r.Steps[r.Step].Commands++
	return r.mayReboot(now)
}

// mayReboot asks the reboot limit, and skips the reboot if that says no.
func (r *Run) mayReboot(now time.Time) bool {
	if r.IgnoreLimit {
		return true
	}
	why := r.limit(now)
	if why != "" {
		r.notRebooted(why, now)
	}
	return why == ""
}

// notRebooted goes on without the reboot. The machine stays up, so it is as the steps before left it.
func (r *Run) notRebooted(why string, now time.Time) {
	r.Running = false
	r.Steps[r.Step].Commands--
	r.Steps[r.Step].Note = "not rebooted: " + why
	r.stepPassed(now)
}

// booted goes on after the reboot that the agent asked for. If the machine was away for long, the closing check says
// whether it is well all the same (decision 30).
func (r *Run) booted(bootID string, limit time.Duration, now time.Time) {
	took := since(&r.Began, now)
	rec := &r.Steps[r.Step]
	rec.Note = "the machine was back after " + show(took)
	if took > limit {
		rec.Warning = fmt.Sprintf("the machine was away for %s, and reboot_limit.boot_timeout is %s", show(took), show(limit))
	}
	r.BootID, r.Running, r.RebootBy, r.Pending, r.Began = bootID, false, "", nil, now
	r.stepPassed(now)
}

// stillUp is for a machine that should have rebooted and hasn't. It may be half shut down, so a person has to look.
func (r *Run) stillUp(why string, now time.Time) {
	r.Running = false
	r.stepFailed(why, now)
}

// rebootAgain asks for the reboot again: the agent has restarted, and the machine hasn't rebooted. The agent may have
// stopped right before it asked, or just after.
func (r *Run) rebootAgain(now time.Time) {
	r.begun = true
	if r.Try >= maxReboots {
		r.stillUp(fmt.Sprintf("the agent has asked for the reboot %d times, and the machine's boot ID is still the same", r.Try), now)
		return
	}
	r.Try++
	r.Steps[r.Step].Tries = r.Try
}

// reboot asks for the machine's reboot, and waits for it, which ends ctx. It says false then. If the machine stays up, the
// run goes on.
func (e *Engine) reboot(ctx context.Context, r *Run) bool {
	r.begun = true
	e.waits("")
	type answer struct {
		asked bool
		err   error
	}
	answered := make(chan answer, 1)
	asking, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		asked, err := e.commands.Reboot(asking)
		answered <- answer{asked, err}
	}()
	timeout := e.cfg.RebootLimit.BootTimeout.Duration
	late := time.After(timeout)
	for {
		select {
		case <-ctx.Done():
			return false
		case a := <-answered:
			switch {
			case ctx.Err() != nil:
				return false
			case !a.asked:
				r.notRebooted(a.err.Error(), time.Now())
				return true
			case a.err != nil:
				e.trouble(r.ID, "it waits for the reboot, though nobody knows whether it comes: "+a.err.Error())
			}
		case a := <-e.aborts:
			e.abort(r, a)
		case <-late:
			r.stillUp(fmt.Sprintf("the agent asked for the reboot, and the machine is still up after %s, its reboot_limit.boot_timeout", show(timeout)), time.Now())
			return true
		}
	}
}

// rebootLimit says why the machine may not reboot now, or nothing if it may. It is the limit that the agent runs with now,
// and not the one that a run started with.
func (e *Engine) rebootLimit(now time.Time) string {
	up, err := e.uptime()
	if err != nil {
		return "the agent can't tell how long the machine has been up: " + err.Error()
	}
	return e.cfg.RebootLimit.WhyNot(now, up)
}

// uptime is how long the machine has been up.
func uptime() (time.Duration, error) {
	const path = "/proc/uptime"
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	first, _, _ := strings.Cut(string(b), " ")
	s, err := strconv.ParseFloat(first, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return time.Duration(s * float64(time.Second)), nil
}
