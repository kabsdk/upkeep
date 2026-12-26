package jobs

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Event is something that happened in a run. It goes to the job log, and to whoever watches the run.
type Event struct {
	Run    runner.RunID
	At     time.Time
	Text   string // as a person reads it, without the run's name
	Step   string // the step it is about, if any
	By     string // who asked for it, if somebody did
	Begins bool   // the run's first event
	Bad    bool   // something failed, or passed with a warning
	Result Result // how the run ended; only its last event has one
	// The agent has asked for the machine's reboot, so this may be the last thing it says before that.
	Reboots bool
	// With Result, whether the run may have changed the machine; nil if the agent cannot tell, as from a run that it cannot read.
	Changed *bool
	// The run that blocked the agent, if this one is to unblock it.
	Unblocks *runner.RunID
	// The run that blocks the agent now that this one has unblocked it from another.
	StillBlocks *runner.RunID
	// The facts that the step has just reported.
	Facts []FactNews
	// link.LeaseTaken when the run has got the group's lease, and link.LeaseOver when the machine does not have it any more.
	Lease string
}

// FactNews is a fact that a step has just reported, and whether it is one from before the first step that needs the lease.
type FactNews struct {
	Key, Value string
	Before     bool
}

// ThenUnblock is what to do once a run has blocked the agent.
const ThenUnblock = "Look at the machine, do what is left, and then: sudo upkeep-agent unblock"

// Watcher gets what happens in the runs. Neither may take long: the run waits for it.
type Watcher interface {
	Event(Event)
	// Output gets every line that a command writes. After a restart of the agent it gets the running command's lines from
	// the first one again.
	Output(run runner.RunID, command int, line runner.Line)
}

// snapshot is a run as it is now, to compare it with later.
func (r *Run) snapshot() *Run {
	was := *r
	was.Steps, was.told = slices.Clone(r.Steps), nil
	was.Facts.Before, was.Facts.After = maps.Clone(r.Facts.Before), maps.Clone(r.Facts.After)
	return &was
}

// news is what has happened to a run since the last time it was asked, but for its end: see verdict.
func (r *Run) news(now time.Time) []Event {
	was := r.told
	r.told = r.snapshot()
	var all []Event
	add := func(step string, bad bool, format string, a ...any) {
		all = append(all, Event{Run: r.ID, At: now, Step: step, Bad: bad, Text: fmt.Sprintf(format, a...), Unblocks: r.Unblocks})
	}
	if r.AbortedBy != was.AbortedBy {
		finishes := ""
		if r.Running && r.Phase == Forward && r.finishes() {
			finishes = fmt.Sprintf("; step %s finishes its try first, which can take up to %s", r.Plan.Steps[r.Step].Name,
				show(r.Plan.Steps[r.Step].Timeout))
		}
		add("", false, "aborted by %s%s", r.AbortedBy, finishes)
		all[0].By = r.AbortedBy
	}
	// Before what became of the step: they are of its time.
	for _, f := range r.Facts.since(was.Facts) {
		if last := len(all) - 1; last < 0 || all[last].Facts == nil || all[last].Step != f.step {
			add(f.step, false, "")
		}
		e := &all[len(all)-1]
		e.Facts = append(e.Facts, f.FactNews)
	}
	for i, e := range all {
		if e.Facts != nil {
			all[i].Text = "step " + e.Step + " reported " + showFacts(e.Facts)
		}
	}
	if r.Quiet != was.Quiet {
		add(r.Plan.Steps[was.Step].Name, false, "%s", r.Quiet)
	}
	if d := r.Facts.Dropped; d != "" && was.Facts.Dropped == "" {
		add("", false, "not every fact was kept: %s", d)
	}
	for i, rec := range r.Steps {
		name := r.Plan.Steps[i].Name
		if rec.Warning != "" && rec.Warning != was.Steps[i].Warning {
			add(name, true, "step %s: warning: %s", name, strings.TrimPrefix(rec.Warning, was.Steps[i].Warning+"; "))
		}
		switch {
		case rec == was.Steps[i]:
		case rec.Failed && !(was.Steps[i].Failed && rec.Ended.Equal(was.Steps[i].Ended)):
			add(name, true, "step %s failed after %s: %s", name, show(rec.Ended.Sub(rec.Started)), rec.Note)
		case rec.Passed && r.Plan.Steps[i].Reboot != "" && was.Steps[i].Passed && rec.Note == was.Steps[i].Note: // only another warning
		case rec.Passed && r.Plan.Steps[i].Reboot != "":
			add(name, false, "step %s: %s", name, rec.Note)
		case rec.Passed && !(was.Steps[i].Passed && rec.Ended.Equal(was.Steps[i].Ended)):
			add(name, false, "step %s passed in %s", name, show(rec.Ended.Sub(rec.Started)))
		}
	}
	if r.Phase != Forward && was.Phase == Forward && r.Result == "" && r.Early != Aborted {
		add("", r.Early == Failed, "it ends early, as %s: %s", r.Early, r.Why)
	}
	s := r.Plan.Steps[r.Step]
	switch {
	case !r.WaitUntil.IsZero() && r.Passed > 0:
		if r.Command != was.Command || r.Passed != was.Passed {
			add(s.Name, false, "step %s passed %d of %d times in a row; the next try is in %s", s.Name, r.Passed, s.Passes,
				show(r.WaitUntil.Sub(now)))
		}
	case !r.WaitUntil.IsZero() && (was.WaitUntil.IsZero() || r.Command != was.Command):
		add(s.Name, true, "step %s: %s; the next try is in %s", s.Name, r.Steps[r.Step].Note, show(r.WaitUntil.Sub(now)))
	case r.Running && !r.atReboot() && (!was.Running || r.Command != was.Command):
		what := "step " + s.Name
		if r.Try > 1 {
			what += fmt.Sprintf(", try %d", r.Try)
		}
		if r.Phase != Forward {
			what += ", " + string(r.Phase)
		}
		add(s.Name, false, "%s: command %02d, %s", what, r.Command, ShowArgv(s.Run[r.Next]))
	}
	return all
}

// warned names the steps that passed with a warning.
func (r *Run) warned() (steps []string) {
	for i, rec := range r.Steps {
		if rec.Warning != "" && rec.Passed {
			steps = append(steps, r.Plan.Steps[i].Name)
		}
	}
	return steps
}

// WithWarning is what to say after a run's result about the steps that passed with a warning: nothing if there are none.
func WithWarning(steps []string) string {
	switch len(steps) {
	case 0:
		return ""
	case 1:
		return ", with a warning at step " + steps[0]
	}
	return ", with warnings at steps " + strings.Join(steps, ", ")
}

// verdict is a run's last event. left is what blocks the agent after it, if anything does.
func (r *Run) verdict(now time.Time, left *Block) Event {
	changed := r.changed()
	e := Event{Run: r.ID, At: now, Result: r.Result, Changed: &changed, Bad: r.Result == Failed || r.Result == Blocked, Unblocks: r.Unblocks}
	if r.Hand != "" {
		e.Text = r.handVerdict()
		if r.Hand == Release && r.Result == Succeeded {
			e.Lease = link.LeaseOver
		}
		return e
	}
	e.Text = fmt.Sprintf("%s after %s%s", r.Result, show(r.Ended.Sub(r.Started)), WithWarning(r.warned()))
	if r.unblocked() && left != nil { // whoever asked wants to know whether the agent takes every job again
		e.Bad, e.Result, e.StillBlocks = true, Blocked, &left.Run
		passed := "the closing check passed" + WithWarning(r.warned())
		if r.Plan.Closing < 0 {
			passed = r.reason()
		} else if r.Needs != "" {
			passed += " (" + r.Needs + ")"
		}
		e.Text = fmt.Sprintf("%s, so %s does not block the agent any more, but %s does: %s. %s", passed, r.Unblocks.Title(), left.Run.Title(), left.Why, ThenUnblock)
		return e
	}
	if r.Unblocks != nil {
		e.Bad = !r.unblocked()
		switch {
		case e.Bad:
			e.Text = "the agent stays blocked"
		case r.Plan.Closing < 0:
			e.Text = "the agent takes every job again"
		default:
			e.Text = "the closing check passed" + WithWarning(r.warned()) + ", so the agent takes every job again"
		}
	}
	if why := r.reason(); why != "" {
		e.Text += ": " + why
	}
	if r.Result == Blocked || r.Unblocks != nil && e.Bad {
		e.Text += ". " + ThenUnblock
	}
	return e
}
