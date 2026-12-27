package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// PendingReboot is a reboot that a step asked for and that has not happened yet. It is the agent's until the machine has
// another boot ID, whoever rebooted it (decision 29).
type PendingReboot struct {
	Run    runner.RunID `json:"run"`
	Step   string       `json:"step"`
	Since  time.Time    `json:"since"`
	BootID string       `json:"boot_id"`
}

// rebootWanted is the reboot that a step of this run asked for, if it has not happened.
func (r *Run) rebootWanted() *PendingReboot {
	i := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Name == r.RebootBy })
	if i < 0 {
		return nil
	}
	return &PendingReboot{Run: r.ID, Step: r.RebootBy, Since: cmp.Or(r.Steps[i].Ended, r.Started), BootID: r.BootID}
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

// reboots says whether the machine needs a reboot at the reboot step the run is at. due asks whether it may.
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
	return true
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

// booted goes on after the reboot that the agent asked for. If the machine was away for long, the steps after this one say
// whether it is well all the same (decision 30).
func (r *Run) booted(bootID string, limit time.Duration, now time.Time) {
	if r.Held && r.group.others {
		r.Confirm = ConfirmMay
		if now.Before(r.Began) || now.Sub(r.Began) > limit {
			r.Confirm = ConfirmMust
		}
	}
	took := since(&r.Began, now)
	rec := &r.Steps[r.Step]
	rec.Note = "the machine was back after " + show(took)
	if took > limit {
		rec.Warning = fmt.Sprintf("the machine was away for %s, and reboot_limit.boot_timeout is %s", show(took), show(limit))
	}
	r.BootID, r.Running, r.RebootBy, r.Pending, r.Began, r.Checking = bootID, false, "", nil, now, false
	r.stepPassed(now)
}

// stillUp is for a machine that should have rebooted and has not. It may be half shut down, so a person has to look.
func (r *Run) stillUp(why string, now time.Time) {
	r.Running = false
	r.stepFailed(why, now)
}

// rebootAgain goes back to right before the reboot: the agent has restarted, and the machine has not rebooted and is not on its
// way down. The agent may have stopped before it asked. Whatever says that a reboot may not begin now counts again, such as
// the limit.
func (r *Run) rebootAgain(now time.Time) {
	if r.Checking { // it had not asked yet
		return
	}
	if r.Reboots++; r.Reboots >= maxReboots {
		r.stillUp(fmt.Sprintf("the agent has asked for the reboot %d times, and the machine's boot ID is still the same", r.Reboots), now)
		return
	}
	r.Try = r.Reboots + 1
	r.Steps[r.Step].Tries = r.Try
}

// reboot asks for the machine's reboot, unless an agent before this one has, and waits for it, which ends ctx. It says false
// then. If the machine stays up, the run goes on.
func (e *Engine) reboot(ctx context.Context, r *Run) bool {
	ask := !r.begun
	if ask && !e.mayReboot(ctx, r) {
		return false
	}
	if !r.Running {
		return true
	}
	if ask {
		e.tellReboot(r)
	}
	r.begun = true
	timeout := e.cfg.RebootLimit.BootTimeout.Duration
	waits := "it waits for the machine to reboot; if that is still up after " + show(timeout) + ", the agent is blocked"
	e.waits(waits)
	defer e.waits("")
	type answer struct {
		asked bool
		err   error
	}
	answered := make(chan answer, 1)
	asking, stop := context.WithCancel(ctx)
	defer stop()
	if ask {
		go func() {
			asked, err := e.commands.Reboot(asking)
			answered <- answer{asked, err}
		}()
	}
	looked := make(chan bool, 1)
	if r.blind {
		e.waits(waits + "; the agent cannot tell yet whether it is on its way down")
		go func() {
			for {
				down, err := e.commands.GoingDown(asking)
				if err == nil {
					looked <- down
					return
				}
				select {
				case <-asking.Done():
					return
				case <-time.After(retryDisk):
				}
			}
		}()
	}
	// An agent that comes back does not start the time anew. A minute is left at least, to find out how it stands.
	left := timeout
	if !ask {
		left = max(timeout-since(&r.Began, time.Now()), min(timeout, time.Minute))
	}
	late := time.After(left)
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
				const unsure = "nobody knows whether it comes: "
				e.waits(waits + "; " + unsure + a.err.Error())
				e.tell(Event{Run: r.ID, At: time.Now(), Bad: true, Reboots: true, Text: "it waits for the reboot, though " + unsure + a.err.Error()})
			}
		case down := <-looked:
			if r.blind = false; down {
				e.waits(waits)
				continue
			}
			r.begun = false // it stays up: as takeUp does when it can tell at once
			if r.rebootAgain(time.Now()); r.Running && r.AbortedBy != "" {
				r.giveUp(time.Now())
			}
			return true
		case a := <-e.aborts:
			e.abort(r, a)
		case <-late:
			r.stillUp(fmt.Sprintf("the agent asked for the reboot, and the machine is still up after %s, its reboot_limit.boot_timeout", show(timeout)), time.Now())
			return true
		}
	}
}

func (e *Engine) tellReboot(r *Run) {
	step, why := r.Plan.Steps[r.Step].Name, ""
	if r.RebootBy != step {
		why = ", because " + r.rebootAsked() + " asked for it"
	}
	e.tell(Event{Run: r.ID, At: time.Now(), Step: step, Reboots: true,
		Text: "step " + step + ": the agent asks systemd to reboot the machine" + why + ". The run goes on after the boot"})
}

// mayReboot looks whether the machine may reboot now, with the peer checks if it is in a group. If not, the reboot is skipped
// or taken back, or the run is aborted, and it is not Running any more. It says false when ctx ended.
//
// Whatever it waits for may take hours, such as room on the disk. So it looks at everything again after that.
func (e *Engine) mayReboot(ctx context.Context, r *Run) bool {
	for passed := r.beforeFirst(); ; passed = true { // if nothing has run since, those of the guard are as good
		now := time.Now()
		switch {
		case !r.Running: // aborted
			return true
		case r.unsure():
			r.takeBack()
			return true
		case !r.mayReboot(now) || passed && !r.old(now):
			return true
		}
		checks := e.peerChecks()
		if len(checks) == 0 {
			return true
		}
		why, ok := e.checks(ctx, r, checks)
		if !ok {
			return false
		}
		if !r.Running {
			return true
		}
		now = time.Now()
		if why != "" {
			r.notRebooted(why, now)
			return true
		}
		r.Began, r.checked = now, now
		// From here on, an agent that comes back has to take it that the machine was asked to reboot.
		if !e.insist(ctx, r.ID, func() error { return e.write(r) }, func(a abortRequest) { e.abort(r, a) }) {
			return false
		}
	}
}

// rebootLimit says why the machine may not reboot now, or nothing if it may. It is the limit that the agent runs with now,
// and not the one that a run started with.
func (e *Engine) rebootLimit(now time.Time) string {
	up, err := e.uptime()
	if err != nil {
		return "the agent cannot tell how long the machine has been up: " + err.Error()
	}
	if e.cfg.RebootLimit.Window != "" {
		if now, err = localTime(now, e.zone); err != nil {
			return "the agent cannot tell the machine's local time: " + err.Error()
		}
	}
	return e.cfg.RebootLimit.WhyNot(now, up)
}

// localTime is a time in the machine's time zone. Go goes by the one that it found when the agent started.
func localTime(t time.Time, file string) (time.Time, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return t.UTC(), nil
	}
	if err != nil {
		return t, err
	}
	zone, err := time.LoadLocationFromTZData("Local", b)
	if err != nil {
		return t, fmt.Errorf("%s: %w", file, err)
	}
	return t.In(zone), nil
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
