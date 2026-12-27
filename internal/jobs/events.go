package jobs

import (
	"cmp"
	"fmt"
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
	// The run that blocked the agent, if this one goes on with it.
	Resumes *runner.RunID
	// The facts that the step has just reported.
	Facts []Fact
	// link.LeaseTaken when the run has got the group's lease, and link.LeaseOver when the machine does not have it any more.
	Lease string
}

// ThenResume is what to do once the agent is blocked, by a run that stopped at a step, or nobody knows where.
func ThenResume(step string) string {
	if step == "" {
		return "Look at the machine, repair what is wrong, and name the step to go on from: sudo upkeep-agent resume --from-step STEP"
	}
	return "Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step " + step + " again and every step after it"
}

// Then is what to do about a block that Status or State gave.
func (b Block) Then() string {
	if b.Forget == "" {
		return ThenResume(b.Step)
	}
	member, log, broken := "", "", " If nobody knows such a job, somebody may have broken into "
	_, n, last := b.others()
	switch {
	case b.teller() != "" || slices.ContainsFunc(last, func(x string) bool { return strings.Contains(x, toldBy) }):
		member = broken + "the member that says so: quarantine that one first, or it can say so again."
	case n > 0 || strings.HasPrefix(b.Why, hadForgotten): // 0.1.0 did not write down who said so
		member = broken + "another member, and nothing here says which: find that one and quarantine it first, or it can say so again."
	}
	if n > len(last) {
		log = " Its log may name a job that you know."
	}
	return "Look at the machine, as such a job may have left it half changed." + log + " Its config has no such job with a step that needs the lease, so there is nothing to resume." + member +
		" Once the machine is well, run on " + b.Forget + ", as root: " + b.ends()
}

func (b Block) ends() string {
	if b.Forget != "" {
		return "sudo upkeep-agent lease forget " + b.Forget
	}
	return "sudo upkeep-agent resume"
}

// Ends are the commands that end blocks that Status or State gave, one after the other.
func Ends(blocked []Block) string {
	var all []string
	for _, b := range blocked {
		if cmd := b.ends(); !slices.Contains(all, cmd) {
			all = append(all, cmd)
		}
	}
	return strings.Join(all, ", and then ")
}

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
	was.Facts.All = slices.Clone(r.Facts.All)
	return &was
}

// news is what has happened to a run since the last time it was asked, but for its end: see verdict.
func (r *Run) news(now time.Time) []Event {
	was := r.told
	r.told = r.snapshot()
	var all []Event
	add := func(step string, bad bool, format string, a ...any) {
		all = append(all, Event{Run: r.ID, At: now, Step: step, Bad: bad, Text: fmt.Sprintf(format, a...), Resumes: r.Resumes})
	}
	if r.AbortedBy != was.AbortedBy {
		add("", false, "aborted by %s", r.AbortedBy)
		all[0].By = r.AbortedBy
	}
	// Before what became of the step: they are of its time.
	for _, f := range r.Facts.since(was.Facts) {
		if last := len(all) - 1; last < 0 || all[last].Facts == nil || all[last].Step != f.Step {
			add(f.Step, false, "")
		}
		e := &all[len(all)-1]
		e.Facts = append(e.Facts, f)
	}
	for i, e := range all {
		if e.Facts != nil {
			slices.SortFunc(e.Facts, func(a, b Fact) int { return cmp.Compare(a.Key, b.Key) })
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
	e := Event{Run: r.ID, At: now, Result: r.Result, Changed: &changed, Bad: r.Result == Failed || r.Result == Blocked, Resumes: r.Resumes}
	if r.Hand != "" {
		e.Text = r.handVerdict()
		if r.Hand == Release && r.Result == Succeeded {
			e.Lease = link.LeaseOver
		}
		return e
	}
	e.Text = fmt.Sprintf("%s after %s%s", r.Result, show(r.Ended.Sub(r.Started)), WithWarning(r.warned()))
	if why := r.reason(); why != "" {
		e.Text += ": " + why
	}
	other := left != nil && left.Run != r.ID && (r.Result == Blocked || r.Resumes != nil)
	if r.Result == Blocked && (!other || left.Forget != "") { // otherwise the other one has to go first
		e.Text += ". " + ThenResume(r.stoppedAt())
	}
	if other {
		e.Text += ". " + left.Run.Title() + " still blocks the agent: " + left.Why + ". " + left.Then()
	}
	return e
}
