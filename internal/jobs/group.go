package jobs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Guard is what a run in a group has to get past before its next step. After a restart of the agent it starts anew.
type Guard string

// The guards.
const (
	// Before the first step with the lease: the lease, and then the peer and shared checks. Nothing has changed yet, so a
	// run that does not get past it is Deferred.
	GuardLease Guard = "lease"
	// After a boot, and before a blocked run goes on: the lease again. The machine may have been restored from a backup of when it had it.
	GuardBoot Guard = "boot"
	// Before the first command of a run that goes on with a blocked one: the peer checks.
	GuardPeers Guard = "peers"
	// Before root's lease is over: the shared checks (decision 33).
	GuardShared Guard = "shared"
)

// Confirm says what a run does if somebody does not say whether the machine still has the lease, after a boot or before a blocked run goes on.
type Confirm string

// The values of Confirm.
const (
	// The machine was back in time, or only its group has changed: the run goes on. An Upkeep server that is down must not keep a patched
	// machine out of service.
	ConfirmMay Confirm = "may"
	// It was away for long, or its clock is behind, so it may be a restored one: the agent is blocked. So is one that is to go on with a
	// blocked run: nobody looked at the lease since, and the machine may have been set back to when it had it.
	ConfirmMust Confirm = "must"
	// Nobody is asked, and no peer is checked: root goes on at the last step with the lease, by name. Otherwise two machines of which each
	// says that it has the lease could never be unblocked.
	ConfirmNever Confirm = "never"
)

const (
	// askFor is how long a run waits for members that do not answer. One may just be restarting its agent.
	askFor = time.Minute
	// fresh is how old the checks of the others may be when the command or the reboot that they were for starts.
	fresh = time.Minute
)

// What a Run decides about the lease.

// group is what a run has to know of the group that the machine is in now.
type group struct {
	others bool // there is somebody to ask
	// why no run may have the lease now, or nothing: this machine said yes to the lease of one that is not a member any more
	dropped func() string
	gone    func() string // why the run may not go on with the lease that it had, or nothing if it may
	third   func() bool   // another member may have got the lease since, and nobody knows: see confirm
	shared  func() ([]agentconfig.Command, time.Duration)
}

// withLease says whether the run is at a step that needs the lease.
func (r *Run) withLease() bool { return r.Step >= r.Plan.LeaseFrom && r.Step < r.Plan.LeaseTo }

// leased says whether the run has the lease and has started a command with it. Until then it has changed nothing, and an
// agent that restarts asks for the lease again: it may have a config that puts the machine in a group.
func (r *Run) leased() bool { return r.Held && r.underway() }

// beforeFirst says whether the run's next command is its first one that relies on the lease, so that the peers are checked right before it.
func (r *Run) beforeFirst() bool {
	switch {
	case !r.withLease() || r.Confirm == ConfirmNever:
		return false
	case r.Resumes != nil:
		return !r.touched() && !slices.ContainsFunc(r.Steps[:r.Step], func(s StepRecord) bool { return s.Commands > 0 })
	}
	return !r.leased()
}

// guards says whether the run has to get past a guard before anything else happens, or has to end.
func (r *Run) guards(now time.Time) bool {
	switch {
	case r.Running && r.begun:
		return false
	case r.Held && (r.Confirm == ConfirmMay || r.Confirm == ConfirmMust):
		if r.Running {
			r.takeBack()
		}
		r.Guard = GuardBoot
		return true
	case r.unsure():
		if why := r.group.gone(); why != "" {
			r.lose(why, now)
			return true
		}
		if r.Running {
			r.takeBack()
		}
		r.Guard, r.Confirm = GuardBoot, ConfirmMay
		return true
	}
	if !r.beforeFirst() {
		return false
	}
	if r.Resumes != nil {
		if !r.group.others || !r.old(now) {
			return false
		}
		if r.Running {
			r.takeBack()
		}
		r.Guard = GuardPeers
		return true
	}
	if r.unchecked() {
		if r.Running {
			r.takeBack()
		}
		r.Held = false // it has changed nothing with it yet
		r.notNow(needsLease, noCheck+". Start it again, or wait for its next run: that has the job as it is now", now)
		return true
	}
	if r.group.dropped != nil {
		if why := r.group.dropped(); why != "" {
			r.Held = false // it has changed nothing with it yet
			r.notNow(needsLease, why, now)
			return true
		}
	}
	if r.group.others && r.old(now) {
		if r.Running {
			r.late(r.Began, now)
			if r.tooLate(now) {
				return true
			}
			r.takeBack()
		}
		r.Held, r.Guard, r.Began = false, GuardLease, now
		return true
	}
	r.Held = true
	return false
}

// unchecked says whether the lease would end with a reboot, so that nothing has checked the machine when the next member goes. check-config
// refuses such a job in a group, but the run may have begun when the machine was a single.
func (r *Run) unchecked() bool { return r.group.others && r.Hand == "" && r.Plan.Closing < 0 }

const noCheck = "the run began with a config in which a reboot is the last step of its job with the lease, and the machine is in a group now"

// unsure says whether the run had the lease, and has heard since that another member has it, or may have it.
func (r *Run) unsure() bool {
	return r.Held && r.Confirm != ConfirmNever && r.group.gone != nil && (r.group.gone() != "" || r.group.third())
}

// old says whether the checks of the others have not passed yet in this process, or too long ago.
func (r *Run) old(now time.Time) bool { return r.checked.IsZero() || now.Sub(r.checked) > fresh }

// needsChecks says whether the first command with the lease, or the reboot, has waited for so long that the checks of the
// others are old by now.
func (r *Run) needsChecks(now time.Time) bool {
	return r.group.others && r.beforeFirst() && r.old(now)
}

// pass goes on after a guard. How long that took does not count as standing still.
func (r *Run) pass(now time.Time) {
	r.Guard, r.Began = "", now
	if r.Confirm != ConfirmNever {
		r.Confirm = ""
	}
}

// notNow ends a run that does not get past the lease's guard.
func (r *Run) notNow(so, why string, now time.Time) {
	r.pass(now)
	if r.Hand == "" {
		why = "step " + r.Plan.Steps[r.Step].Name + " " + so + why
	}
	r.end(Deferred, why, now)
}

// What so says in notNow.
const (
	needsLease = "needs the lease, and "
	notStarted = "is not started, because "
)

// lose ends a run whose machine had the lease before it booted or its group changed, and cannot have it again.
func (r *Run) lose(why string, now time.Time) {
	if r.Running {
		r.takeBack()
	}
	r.pass(now)
	if r.Resumes == nil {
		r.Confirm = ConfirmMust // the machine may have been restored, and then the step that its files name is an old one: see stoppedAt
	}
	if rec := &r.Steps[r.Step]; !rec.Started.IsZero() && rec.Ended.IsZero() {
		rec.failed("the run ended", now)
	}
	r.failed(why, true, now)
}

// unconfirmed adds a warning to the reboot step.
func (r *Run) unconfirmed(why string) {
	i := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Reboot != "" })
	if i < 0 {
		return
	}
	rec := &r.Steps[i]
	rec.Warning = strings.TrimPrefix(rec.Warning+"; nobody knows whether the machine still has the lease: "+why, "; ")
}

// atLast says whether the run is at the step with which the group's shared checks run: the last one with the lease.
func (r *Run) atLast() bool {
	return r.group.shared != nil && r.Hand == "" && r.Step == r.Plan.LeaseTo-1 && !r.atReboot()
}

// newShared says whether the try of that step began with other shared checks than the group has now: the agent has restarted
// with another config. What that try says does not count.
func (r *Run) newShared() bool {
	if !r.atLast() || r.Try == 0 {
		return false
	}
	checks, timeout := r.group.shared()
	s := r.Plan.Steps[r.Step]
	return s.CheckTimeout != timeout || !slices.EqualFunc(s.Run[len(s.Run)-s.Shared:], checks, func(a []string, b agentconfig.Command) bool { return slices.Equal(a, b) })
}

// share gives the last step with the lease the group's shared checks, as they are now. They are tried again with it, and the lease is
// only over once they have passed too, as often as the step has to.
func (r *Run) share() {
	if !r.atLast() {
		return
	}
	if r.newShared() {
		r.Passed = 0
	}
	checks, timeout := r.group.shared()
	s := &r.Plan.Steps[r.Step]
	s.Run = slices.Clone(s.Run[:len(s.Run)-s.Shared])
	for _, c := range checks {
		s.Run = append(s.Run, c)
	}
	s.Shared, s.CheckTimeout = len(checks), timeout
}

// isShared says whether a command of a step is one of the group's shared checks.
func (s Step) isShared(n int) bool { return n >= len(s.Run)-s.Shared }

// What the Engine does about it.

// check is a command that looks at another member, or at the service as a whole.
type check struct {
	what string
	peer string
	argv []string
}

func (e *Engine) peerChecks() (all []check) {
	g := e.cfg.Group
	if g == nil {
		return nil
	}
	for _, m := range g.Members {
		if m == e.cfg.AgentName {
			continue
		}
		for _, c := range g.PeerCheck {
			all = append(all, check{"the peer check of " + m, m, c.ForPeer(m)})
		}
	}
	return all
}

// shared are the group's shared checks, and how long each may take.
func (e *Engine) shared() ([]agentconfig.Command, time.Duration) {
	if e.cfg.Group == nil {
		return nil, 0
	}
	return e.cfg.Group.SharedCheck, e.cfg.CheckTimeout.Duration
}

// inGroup is what a run has to know of the group now.
func (e *Engine) inGroup(r *Run) group {
	g := group{others: !e.lease.Alone(), shared: e.shared}
	g.gone = func() string { return e.gone(r) }
	g.third = func() bool { v := e.lease.View(); return v.Again && v.Third != "" }
	if r.Hand != Release {
		g.dropped = e.dropped
	}
	return g
}

// dropped says why no run may have the lease now, or nothing if one may: this machine said yes to the lease of a machine
// that was taken out of the group since, and has not heard that it is over. That one may be down in the middle of its run
// (decision 43).
func (e *Engine) dropped() string {
	v := e.lease.View()
	var all []string
	for _, o := range v.Gone {
		all = append(all, lease.Gone(o, v.Notes[o])+". It may be down in the middle of its run, and this machine waits until it says that it "+
			"is over. If it cannot, put it back in the group, or if it will never come back: sudo upkeep-agent lease forget "+o)
	}
	return strings.Join(all, "; ")
}

// gone says why a run that had the lease may not go on. The machine asks for it again, and another member has it, or says that this
// machine had another one since.
func (e *Engine) gone(r *Run) string {
	v := e.lease.View()
	other := v.Forgot || v.Mine != nil && v.Again && v.Mine.Run != r.ID
	if r.Resumes != nil { // the lease was that of the run it goes on with, or of one before that, and the machine may have forgotten it then too
		e.mu.Lock()
		b := e.agent.blockOf(r.ID.Job)
		other = b != nil && !e.agent.goesOnWith(r, b)
		e.mu.Unlock()
	}
	switch {
	case v.Mine == nil || !other && !v.Again:
		return ""
	case other:
		return "the machine may have been restored from a backup: another member says that it had the lease " + v.Mine.Purpose() + " since"
	case v.Refused != "":
		return "another member has the lease now, and this machine had it before it booted or its group changed: " + v.Refused +
			". Do not take this one down before that is over"
	}
	return ""
}

// block is what blocks the agent now, or nil.
func (e *Engine) block() *Block {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.first()
}

// guard finds out what the run is to get past. It says false when ctx ended.
func (e *Engine) guard(ctx context.Context, r *Run) bool {
	defer e.waits("")
	var all []check
	switch r.Guard {
	case GuardBoot:
		return e.confirm(ctx, r)
	case GuardLease:
		if !e.getLease(ctx, r) || r.Guard == "" {
			return ctx.Err() == nil
		}
		all = e.peerChecks()
	case GuardPeers: // not the shared checks: the service may lack just this machine
		all = e.peerChecks()
	}
	if r.Guard != GuardPeers {
		checks, _ := e.shared()
		for _, c := range checks {
			all = append(all, check{"the shared check", "", c})
		}
	}
	why, ok := e.checks(ctx, r, all)
	if b := e.block(); ok && why == "" && b != nil && r.Hand == Release { // since it has started
		why = b.Run.Title() + " blocked the agent meanwhile, " + b.Why
	}
	switch now := time.Now(); {
	case !ok:
		return false
	case r.Result != "": // aborted
	case why != "" && r.Hand == Release:
		r.pass(now)
		r.because(why)
		r.finish(Failed, now)
	case why != "":
		r.notNow(notStarted, why, now)
	default:
		r.checked = now
		r.pass(now)
	}
	return true
}

// getLease asks for the lease. If it did not get it, the run ends early and has no guard any more. It says false when ctx
// ended.
func (e *Engine) getLease(ctx context.Context, r *Run) bool {
	abort := func(a abortRequest) { e.abort(r, a) }
	if !e.insist(ctx, r.ID, func() error { return e.lease.Want(r.ID, r.By) }, abort) {
		return false
	}
	const asks = "it asks the other members of the group for the lease"
	e.waits(asks)
	e.tell(Event{Run: r.ID, At: time.Now(), Text: asks})
	for late := time.After(askFor); ; {
		v, now := e.lease.View(), time.Now()
		b := e.block()
		switch {
		case r.Result != "": // aborted
			return true
		case b != nil: // since it has started: another member has told the machine of a lease that it had
			r.notNow(needsLease, "the agent is blocked by "+b.Run.Title()+", "+b.Why, now)
			return true
		case r.Hand == Take && v.Forgot: // it is not this run's, also if that has the same number
			r.pass(now)
			r.Held = true
			r.because("root had the lease before, and this machine had forgotten that. Another member says so")
			r.finish(Deferred, now)
			return true
		case v.Mine == nil || v.Mine.Run != r.ID:
			r.notNow(needsLease, "the machine has it for something else: see upkeep-agent status", now)
			return true
		case v.Held:
			e.tell(Event{Run: r.ID, At: now, Text: "every other member says yes to the lease", Lease: link.LeaseTaken})
			return true
		case v.Refused != "":
			r.notNow(needsLease, v.Refused, now)
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case a := <-e.aborts:
			abort(a)
		case <-v.Changed:
		case <-late:
			why, then := e.silent()
			r.notNow(needsLease, why+then, time.Now())
			return true
		}
	}
}

// silent says why the machine does not have its lease, when nobody said no, and what to do about that.
func (e *Engine) silent() (why, then string) {
	if why := e.lease.Down(); why != "" {
		return why, ""
	}
	v := e.lease.View()
	switch {
	case slices.ContainsFunc(v.Mute, func(o string) bool { _, ok := v.Notes[o]; return ok }):
		// Letting that one go is what would let this machine go down while it is down (decision 43).
		var forget []string
		for _, o := range v.Mute {
			if _, ok := v.Notes[o]; ok {
				forget = append(forget, "sudo upkeep-agent lease forget "+o)
			}
		}
		then = ". Nobody gets the lease until every member answers. One that has the lease may be down in the middle of its run: bring it " +
			"back, and see with upkeep-agent status on it whether its run goes on or it is blocked. Only if it will never come back, run on this " +
			"machine and on every other member that is left: " + strings.Join(forget, ", and ") + ", and then take it out of the group's members"
	case len(v.Mute) > 0:
		then = ". Nobody gets the lease until every member answers: see whether each is up and its agent runs, and take one that is gone for good " +
			"out of the group's members. One that is up may have an old key of this machine, or this machine an old one of its: " +
			"sudo upkeep-agent lease there says which, and what to do. If it says nothing of that, both may have an old one: sudo upkeep-agent key on each prints its line for the other"
	}
	return v.Waits, then
}

// confirm waits until the other members have said yes again after a boot (decision 31). If they do not, and the run goes on
// all the same, it may still hear a no later: see unsure.
//
// One that answers may have noted the lease of a third member, which may be down now. Then the run waits for longer, also if
// the machine was back in time, and does not go on until that lease is over.
func (e *Engine) confirm(ctx context.Context, r *Run) bool {
	long := max(askFor, e.cfg.RebootLimit.BootTimeout.Duration)
	waits, limit := "it asks the other members of the group for the lease again, because the machine has booted or its group has changed. ", askFor
	resumes := r.Resumes != nil && r.beforeFirst()
	switch {
	case resumes:
		waits = "it asks the other members of the group for the lease again, before it goes on. If one does not answer within " + show(limit) + ", the agent stays blocked"
	case r.Confirm == ConfirmMust:
		limit = long
		waits += "It was away for long, or its clock is behind, so if one does not answer within " + show(limit) + ", the agent is blocked"
	default:
		waits += "If one does not answer within " + show(limit) + ", the run goes on"
	}
	say := func(what string) {
		e.waits(what)
		e.tell(Event{Run: r.ID, At: time.Now(), Text: what})
	}
	say(waits)
	if resumes && !e.insist(ctx, r.ID, e.lease.Anew, func(a abortRequest) { e.abort(r, a) }) {
		return false
	}
	waited := false // for a third one
	for late := time.After(limit); ; {
		v := e.lease.View()
		if why := e.gone(r); why != "" {
			if resumes {
				why += e.alone(r.ID.Job)
			}
			r.lose(why, time.Now())
			return true
		}
		if v.Held {
			e.tell(Event{Run: r.ID, At: time.Now(), Text: "the machine still has the lease: every other member says so"})
			r.pass(time.Now())
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case a := <-e.aborts:
			e.abort(r, a)
		case <-v.Changed:
		case <-late:
			why, then := e.silent()
			third := e.lease.View().Third
			switch {
			case resumes:
				r.lose("not every other member has said yes to the lease: "+why+then+e.alone(r.ID.Job), time.Now())
			case r.Confirm == ConfirmMust:
				r.lose("the machine was away for longer than reboot_limit.boot_timeout, "+show(e.cfg.RebootLimit.BootTimeout.Duration)+", or its clock is "+
					"behind. So it may have been restored from a backup of when it had the lease: "+why+then, time.Now())
			case third == "":
				r.unconfirmed(why)
				r.pass(time.Now())
			case waited:
				r.lose("another member may have the lease now, and this machine had it before it booted or its group changed: "+third, time.Now())
			default:
				waited, late = true, time.After(long)
				say("another member may have the lease now: " + third + ". Unless that changes within " + show(long) + ", the agent is blocked")
				continue
			}
			return true
		}
	}
}

// alone is what root can do if the others do not say yes to a run that is to go on with the blocked one of a job.
func (e *Engine) alone(job string) string {
	const well = ". If this machine is well already"
	j := e.cfg.Jobs[job]
	switch {
	case j == nil: // since the run began, and resume says what to do about that
		return ""
	case j.EndsWithCheck():
		_, end := j.LeaseSteps()
		last := j.Steps[end-1].Name
		return well + " and step " + last + " only looks at it, that step can run without them: sudo upkeep-agent resume --from-step " + last
	}
	return well + ", give job " + job + " a last step that checks it, with lease: true and retry, after another step with the lease, in " + agentconfig.DefaultPath + ". That one can run without them: sudo upkeep-agent " +
		"check-config && sudo systemctl restart upkeep-agent && sudo upkeep-agent resume --from-step with its name"
}

// checks runs checks that belong to no step, one after the other, and says why one did not pass. An abort stops the one that
// runs. It says false when ctx ended.
func (e *Engine) checks(ctx context.Context, r *Run, all []check) (why string, ok bool) {
	defer e.waits("")
	abort := func(a abortRequest) { e.abort(r, a) }
	timeout, before := e.cfg.CheckTimeout.Duration, r.AbortedBy
	var held time.Time // since when one could not be started
	for i := 0; i < len(all); i++ {
		c := all[i]
		r.Command++
		r.Checking = true
		// Before it starts, as for a step's command: an agent that comes back has to find it.
		if !e.insist(ctx, r.ID, func() error { return e.write(r) }, abort) {
			return "", false
		}
		e.tell(Event{Run: r.ID, At: time.Now(), Text: fmt.Sprintf("%s: command %02d, %s", c.what, r.Command, ShowArgv(c.argv))})
		for r.AbortedBy == before {
			e.waits("it runs " + c.what)
			began := time.Now()
			exit, err := e.command(ctx, r, runner.Command{Run: r.ID, N: r.Command, Step: r.Plan.Steps[r.Step].Name, Peer: c.peer, Argv: c.argv,
				Timeout: timeout, Limit: r.MaxOutput}, true)
			if errors.Is(err, runner.ErrNotMade) {
				if held.IsZero() {
					held = began
				}
				e.waits("it waits, because a command cannot be started: " + err.Error())
				if !e.pause(ctx, r, retryDisk) {
					return "", false
				}
				continue
			}
			if err != nil {
				return "", false
			}
			if code := exitCode(exit); code != 0 {
				why = c.what + " did not pass: " + ending(r.Command, c.argv, "check_timeout is "+show(timeout), code, exit.Note)
			} else if e.printedNothing(r) {
				e.tell(Event{Run: r.ID, At: time.Now(), Text: quiet(r.Command, code, time.Since(began))})
			}
			break
		}
		r.Checking = false
		if why != "" || r.AbortedBy != before {
			return why, true
		}
		if !held.IsZero() && i > 0 && time.Since(held) > fresh {
			i = -1 // those before it are old by now
		}
		held = time.Time{}
	}
	return "", true
}

// checked waits for the end of a check that an agent before this one started. What it says does not count: the guard that
// it was for starts anew. It says false when ctx ended.
func (e *Engine) checked(ctx context.Context, r *Run) bool {
	n, ok := e.last(ctx, r.ID)
	if ok && n >= r.Command {
		_, err := e.command(ctx, r, runner.Command{Run: r.ID, N: r.Command, Step: r.Plan.Steps[r.Step].Name, Timeout: e.cfg.CheckTimeout.Duration,
			Limit: r.MaxOutput}, false)
		ok = err == nil
	}
	r.Checking = !ok
	return ok
}

// write writes down where a run is, and what follows from that for the lease: before anything runs with it, lease.json says
// that this machine has it, and it is only over once the run's own file says so. A single does the same, or it would say yes
// to the others if somebody put it in a group meanwhile.
func (e *Engine) write(r *Run) error {
	if r.Held {
		if err := e.lease.Keep(r.ID, r.By, r.Started); err != nil {
			return err
		}
	}
	if err := durable.WriteJSON(e.runFile(r.ID), r); err != nil {
		return err
	}
	if r.Held || r.Guard == GuardLease || r.Hand == Release { // for the last one, see over
		return nil
	}
	v := e.lease.View()
	if r.Resumes != nil {
		if r.onlyChecked() && r.Result != Succeeded && r.Result != RebootPending { // it never began
			return nil
		}
		if err := e.lift(r); err != nil {
			return err
		}
		if err := e.lease.Over(func(l lease.Lease) bool { return !l.ByHand() && e.block() == nil }); err != nil {
			return err
		}
		r.gaveBack = r.gaveBack || r.group.others && v.Mine != nil && e.lease.View().Mine == nil
		return nil
	}
	// The lease is this run's if it names the run, and the machine had not forgotten it: one that another member told it of
	// is not, also if its run had the same number, as on a machine that was restored. Only upkeep-agent resume or upkeep-agent lease
	// release ends that one. By its ID, which is another one once the machine hears of a lease that it had forgotten: so
	// what the view says of it is still true when it ends.
	if v.Mine == nil || v.Mine.Run != r.ID || v.Forgot {
		return nil
	}
	err := e.lease.Over(func(l lease.Lease) bool { return l.ID == v.Mine.ID && e.block() == nil })
	// One that never got the lease had nothing to give back.
	r.gaveBack = r.gaveBack || err == nil && r.group.others && v.Held && e.lease.View().Mine == nil
	return err
}

// lift ends the block that a run goes on with, once the run has passed the job's last step with the lease.
func (e *Engine) lift(r *Run) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	is := func(b Block) bool { return e.agent.goesOnWith(r, &b) }
	if !slices.ContainsFunc(e.agent.Blocked, is) {
		return nil
	}
	return e.change(func(a *agentState) { a.Blocked = slices.DeleteFunc(a.Blocked, is) })
}

// tidyLease is for an agent that has just started. If the machine has the lease and no run is going on, some run must have
// blocked the agent, or root took it. Otherwise the agent stopped right after a run had ended, or somebody deleted a file.
// If the agent is blocked, the machine has to have the lease, or ask for it, or the others would go.
func (e *Engine) tidyLease() error {
	v := e.lease.View()
	e.mu.Lock()
	b, busy := e.agent.blocked(), e.agent.Current != nil
	e.mu.Unlock()
	switch {
	case b != nil && v.Mine == nil:
		by := "somebody"
		if r, err := e.load(b.Run); err == nil {
			by = r.By
		}
		return e.lease.Keep(b.Run, by, b.Since)
	case b != nil || busy || v.Mine == nil || v.Mine.ByHand():
		return nil
	}
	const has = "the machine has the lease for it, and "
	if v.Forgot { // the run of that name that is here is not the one that had it: its end says nothing
		return e.blockFor(*v.Mine, hadForgotten)
	}
	r, err := e.load(v.Mine.Run)
	switch {
	case err == nil && (r.Result != "" && r.Result != Blocked || e.resumed(r.ID)):
		return e.lease.Over(func(l lease.Lease) bool { return l.ID == v.Mine.ID })
	case err == nil:
		return e.blockFor(*v.Mine, has+"it never ended well")
	case errors.Is(err, fs.ErrNotExist):
		return e.blockFor(*v.Mine, has+"there is no such run")
	}
	return e.blockFor(*v.Mine, has+"it cannot be read: "+err.Error())
}

// resumed says whether a later run of the same job went on with that one, which had blocked the agent, and passed the last step with the
// lease. Then the lease was over too, and only an agent that lost agent.json before it had written that down gets here.
func (e *Engine) resumed(id runner.RunID) bool {
	runs, err := e.numbers()
	return err == nil && slices.ContainsFunc(runs[id.Job], func(n uint64) bool {
		if n <= id.Number {
			return false
		}
		r, err := e.load(runner.RunID{Job: id.Job, Number: n})
		return err == nil && r.Resumes != nil && r.Result != "" && !r.Held
	})
}

// forgot blocks the agent when it turns out that the machine had a lease, or may have had it, and does not know how that
// ended: it may be half changed, or have old data. If root had it, they look at it themselves. told is the member that says so, if one does.
func (e *Engine) forgot(l lease.Lease, told string) error {
	if l.ByHand() {
		return nil
	}
	why := hadLease + "does not know how that ended: it was rebuilt, restored from a backup, or went down while it asked for the lease"
	if told != "" {
		why += ". " + told + saysSo
	}
	return e.blockFor(l, why)
}

// Such a block's reason begins so, also in an agent.json of 0.1.0: see stray.
const hadLease = "the machine had the lease for it, or may have had it, and "

const hadForgotten = "the machine has the lease for it, and had forgotten that until another member said so. Nothing here says how it ended"

// What a stray block's reason has, and is read from it again.
const (
	saysSo   = " says so"
	toldAlso = ". Times that it was told of others: "
	lastOnes = ". Its log has each, and the last: "
	toldBy   = " by "
)

// with is the reason of a stray block that takes in another one: either of them may be real. It has the last one of each member, so that whoever
// makes them up does not push out what another member says.
func (b Block) with(o Block) string {
	why, n, last := b.others()
	_, more, its := o.others()
	is := o.named()
	if !slices.ContainsFunc(append(last, b.named()), func(x string) bool { return x == is || strings.HasPrefix(x, is+toldBy) }) {
		more, its = more+1, append([]string{is}, its...)
	}
	if more == 0 {
		return b.Why
	}
	for _, x := range its {
		if _, by, ok := strings.Cut(x, toldBy); ok {
			last = slices.DeleteFunc(last, func(x string) bool { return strings.HasSuffix(x, toldBy+by) })
		}
		last = append(last, x)
	}
	return why + toldAlso + strconv.Itoa(n+more) + lastOnes + strings.Join(last[max(0, len(last)-5):], ", ")
}

// others is a stray block's reason without what with has added, how often it was told of others, and the last of them.
func (b Block) others() (why string, n int, last []string) {
	why, rest, _ := strings.Cut(b.Why, toldAlso)
	if count, list, ok := strings.Cut(rest, lastOnes); ok {
		n, _ = strconv.Atoi(count)
		last = strings.Split(list, ", ")
	}
	return why, n, last
}

func (b Block) named() string {
	if by := b.teller(); by != "" {
		return b.Run.Title() + toldBy + by
	}
	return b.Run.Title()
}

// teller is the member that told of the block's lease, if one is known.
func (b Block) teller() string {
	why, _, _ := b.others()
	if why, ok := strings.CutSuffix(why, saysSo); ok {
		return why[strings.LastIndexByte(why, ' ')+1:]
	}
	return ""
}

// blockFor blocks the agent for a lease. If its job blocks it already, this one was later, and
// nobody knows at which step the machine is. A stray one joins the stray block that is there.
func (e *Engine) blockFor(l lease.Lease, why string) error {
	b := Block{Run: l.Run, Why: why, Since: time.Now(), Lease: l.ID}
	e.mu.Lock()
	e.heard++
	i, err := -1, error(nil)
	if e.stray(b) {
		i = slices.IndexFunc(e.agent.Blocked, e.stray)
	}
	if i < 0 {
		err = e.change(func(a *agentState) { a.block(b) })
	} else if all := e.agent.Blocked[i].with(b); all != e.agent.Blocked[i].Why {
		err = e.change(func(a *agentState) { a.Blocked[i].Why = all })
	}
	e.mu.Unlock()
	if err == nil && i < 0 {
		e.tell(Event{Run: l.Run, At: time.Now(), Bad: true, Result: Blocked, Text: string(Blocked) + ": " + why + ". " + e.shown([]Block{b})[0].Then()})
	}
	return err
}
