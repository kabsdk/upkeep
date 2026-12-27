package jobs

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Hand is what a run does for root, who wants the lease to work on the machine (decision 33). Such a run is no job's, and has
// one step without a command. All that it runs are the checks of its guard.
type Hand string

// The values of Hand.
const (
	// It takes the lease, as a job does, and keeps it when it has succeeded.
	Take Hand = "take"
	// It gives that back. If it does not succeed, the machine keeps it.
	Release Hand = "release"
)

func newHand(id runner.RunID, what Hand, by, bootID string, now time.Time) *Run {
	p := Plan{Steps: []Step{{Name: string(what)}}, LeaseTo: 1, NoReturn: -1, Closing: -1}
	return &Run{Format: runFormat, ID: id, Hand: what, By: by, Started: now, Began: now, BootID: bootID, Plan: p, Phase: onlyPhase,
		Steps: make([]StepRecord, 1), Held: what == Release}
}

// isHand says whether a run that was read is one that newHand can have made.
func (r *Run) isHand() bool {
	p := r.Plan
	return r.ID.Job == lease.JobByHand && (r.Hand == Take || r.Hand == Release) && r.Resumes == nil && !r.Running &&
		len(p.Steps) == 1 && p.LeaseFrom == 0 && p.LeaseTo == 1 && p.NoReturn == -1 && p.Closing == -1
}

// byHand is what next does for such a run.
func (r *Run) byHand(now time.Time) {
	switch {
	case !r.checked.IsZero():
		r.Held = r.Hand == Take
		r.finish(Succeeded, now)
	case r.Hand == Release:
		r.Guard = GuardShared
	default:
		r.late(r.Began, now)
		if !r.tooLate(now) { // whoever wanted to work on the machine then has gone home
			r.Guard, r.Began = GuardLease, now
		}
	}
}

const seeLease = "To see whether the machine has the lease: sudo upkeep-agent lease"

// leaseOver is what a run says once the machine does not have the lease any more.
const leaseOver = "the lease is over, and another member can have it"

// handVerdict is what the last event of such a run says.
func (r *Run) handVerdict() string {
	const keeps = ". The machine keeps the lease"
	switch {
	case r.Result == Aborted && r.Hand == Release:
		return r.Why + keeps
	case r.Hand == Take && r.Result == Succeeded:
		return "the machine has the lease, and no other member goes down for a job until it is over. When the machine is well again: sudo upkeep-agent lease release"
	case r.Result == Succeeded:
		return leaseOver
	case r.Hand == Take && r.Held: // it went down meanwhile, or had it before
		return string(r.Result) + ": " + r.Why + ". " + seeLease
	case r.Hand == Take:
		return "the machine does not have the lease: " + r.Why
	}
	return string(r.Result) + ": " + r.Why + keeps
}

// Take takes the lease for whoever by names, who wants to work on the machine (decision 33). It asks for it and checks the
// others as a job does. Until Release, no job runs that needs the lease, here or on another member. A Refused error says why
// nothing was done. there is as for Start.
func (e *Engine) Take(by string, there func() bool) (runner.RunID, error) {
	return e.hand(Take, by, there, func() error {
		v := e.lease.View()
		mine := v.Mine
		switch b := e.first(); {
		case e.lease.Alone():
			return refused("this machine is in no group, so there is no lease to take")
		case e.dropped() != "":
			return refused("%s", e.dropped())
		case mine != nil && !v.Held: // also if the agent is blocked
			return refused("this machine had the lease %s, and is not sure of it since it booted, its group changed or it lost its files. Do not take it down before "+
				"sudo upkeep-agent lease says that it has it. Now: %s", mine.Purpose(), e.whyNot(v))
		case b != nil && b.Forget != "":
			return refused("the machine has the lease already, because %s blocked the agent: %s. %s", b.Run.Title(), b.Why, b.Then())
		case b != nil:
			return refused("the machine has the lease already, because %s blocked the agent. It keeps it until that has been resumed: sudo upkeep-agent resume", b.Run.Title())
		case mine != nil:
			return refused("the machine has the lease already, %s, since %s, asked for by %s", mine.Purpose(), mine.Since.Local().Format(time.DateTime+" MST"), mine.By)
		}
		if why := e.lease.Down(); why != "" {
			return refused("%s", why)
		}
		return nil
	})
}

// Release ends the lease that Take took, if the group's shared checks pass. Not while the agent is blocked: the machine may
// be down or half changed, and only the last step of the job with the lease says whether it is well.
func (e *Engine) Release(by string, there func() bool) (runner.RunID, error) {
	return e.hand(Release, by, there, func() error {
		switch l, b := e.lease.View().Mine, e.agent.blocked(); {
		case l == nil:
			return refused("the machine does not have the lease")
		case !l.ByHand():
			return refused("the machine has the lease %s, and not to work on it by hand. It is over once the job has passed its last step with the lease. If the agent is "+
				"blocked: %s", l.Purpose(), cmp.Or(Ends(e.shown(e.agent.Blocked)), "sudo upkeep-agent resume"))
		case b != nil:
			return refused("%s blocked the agent, so the machine keeps the lease. First: %s. Then end the lease", b.Run.Title(), Ends(e.shown(e.agent.Blocked)))
		}
		return nil
	})
}

func (e *Engine) hand(what Hand, by string, there func() bool, may func() error) (id runner.RunID, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = e.takes(by); err == nil {
		err = may()
	}
	if err == nil {
		id, err = e.begin(lease.JobByHand, there, func(id runner.RunID) *Run { return newHand(id, what, by, e.bootID, time.Now()) })
	}
	if err != nil {
		e.log.Warn("the lease: not done", "what", string(what), "by", by, "error", err)
	}
	return id, err
}

// Forget is root's word that a machine whose lease this one said yes to is gone for good, or that its lease is over
// (decision 43). This machine says yes to the other members again, and may have the lease itself. A Refused error says why
// nothing was done; otherwise it says what was forgotten. With this machine's own name it is the lease of its stray block.
func (e *Engine) Forget(o, by string) (string, error) {
	if by == "" {
		return "", refused("nobody is named who asks for it")
	}
	if o == e.cfg.AgentName {
		return e.forgetOwn(by)
	}
	l, ok, err := e.lease.Forget(o)
	switch {
	case err != nil:
		e.log.Warn("the lease: not forgotten", "member", o, "by", by, "error", err)
		return "", err
	case !ok: // as after it heard that the lease is over: run on each member, that is no mistake
		said := "this machine has noted no lease of " + o + ", so there is nothing to forget"
		if v := e.lease.View(); len(v.Notes) > 0 {
			said += ". It has noted the lease of " + strings.Join(slices.Sorted(maps.Keys(v.Notes)), " and ")
		}
		e.log.Info("the lease: "+said, "member", o, "by", by)
		return said, nil
	}
	e.log.Warn("forgot that "+o+" has the lease "+l.Purpose()+", which this machine had said yes to", "member", o, "lease", l.ID, "by", by)
	said := fmt.Sprintf("this machine has forgotten that %s has the lease since %s, %s, asked for by %s", o, l.Since.Local().Format(time.DateTime+" MST"),
		l.Purpose(), l.By)
	if g := e.cfg.Group; g != nil && slices.Contains(g.Members, o) {
		said += ". " + o + " is still a member, so nobody gets the lease while it does not answer. If its own agent is blocked, that has not ended: see sudo upkeep-agent status there"
	}
	return said, nil
}

// forgetOwn is root's word that the lease of the stray block is over. That ends the machine's lease, unless another block or root needs it, and
// then the block: a lease without its block would have the others wait, and nobody would know why. If one of the two cannot be written down, the
// block stays, and root asks again.
func (e *Engine) forgetOwn(by string) (string, error) {
	e.mu.Lock()
	err, heard := e.takes(by), e.heard
	var stray, left *Block
	for _, b := range e.shown(e.agent.Blocked) {
		if b.Forget != "" {
			stray = &b
		} else if left == nil {
			left = &b
		}
	}
	e.mu.Unlock()
	const roots = ". Root still has the lease, until sudo upkeep-agent lease release"
	also := ""
	switch mine := e.lease.View().Mine; {
	case left != nil:
		also = ". " + left.Run.Title() + " still blocks the agent: " + left.Why + ". " + left.Then()
	case stray == nil && mine != nil && mine.ByHand():
		also = roots
	case stray != nil && err == nil:
		also = ". That lease is over, and another member can have it"
		if err = e.lease.Over(func(l lease.Lease) bool {
			if l.ByHand() { // another member may have said so just now
				also = roots
				return false
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.heard == heard
		}); err != nil {
			err = fmt.Errorf("nothing has ended, as this machine cannot write that down: %w. Once it can, run this again", err)
		}
	}
	if err == nil && stray != nil {
		e.mu.Lock()
		if e.heard != heard {
			err = refused("the machine was told of such a lease again just now, so it is still blocked. See sudo upkeep-agent status, and then run this again")
		} else if err = e.change(func(a *agentState) { a.Blocked = slices.DeleteFunc(a.Blocked, e.stray) }); err != nil {
			err = fmt.Errorf("the block has not ended, as this machine cannot write that down: %w. Once it can, run this again", err)
		}
		e.mu.Unlock()
	}
	if err != nil {
		e.log.Warn("the lease: not forgotten", "member", e.cfg.AgentName, "by", by, "error", err)
		return "", err
	}
	if stray == nil {
		said := "no other member has told this machine of a lease that no job in its config can have had, so there is nothing to forget" + also
		e.log.Info("the lease: "+said, "by", by)
		return said, nil
	}
	e.log.Warn("forgot that this machine had the lease for "+stray.Run.Title()+", of which it knows nothing itself", "run", stray.Run.String(), "why", stray.Why, "by", by)
	said := "this machine has forgotten that it had the lease for " + stray.Run.Title()
	if _, n, last := stray.others(); n > 0 {
		said += ", and for the others that it was told of, the last: " + strings.Join(last, ", ")
	}
	return said + also, nil
}

// whyNot says why a machine that asks for the lease does not have it yet.
func (e *Engine) whyNot(v lease.View) string {
	if v.Refused != "" {
		return v.Refused
	}
	why, then := e.silent()
	return why + then
}

// Checks is how far the checks are that Take runs once every other member has said yes.
type Checks string

// The values of Checks, beside nothing: they have passed.
const (
	ChecksRun Checks = "running"
	// The run ended before they had passed, because the machine or the agent went down.
	ChecksCut Checks = "cut off"
)

// handChecks is for a lease that root has.
func (e *Engine) handChecks(take runner.RunID) Checks {
	r, err := e.load(take)
	switch c := e.agent.Current; {
	case c != nil && c.RunID == take && (err != nil || r.Result == ""):
		return ChecksRun
	case err != nil || r.Result != Succeeded:
		return ChecksCut
	}
	return ""
}

// Lease is what the agent knows of its group's lease.
type Lease struct {
	Group string       `json:"group"`          // nothing if the machine is in none any more, and root took the lease while it was
	Mine  *lease.Lease `json:"mine,omitempty"` // the one that this machine has, or asks for
	// The machine has it for sure. Otherwise it asks for it, and Waits says what it waits for, or why it cannot have it.
	Held  bool   `json:"held,omitempty"`
	Waits string `json:"waits,omitempty"`
	// It had it before it booted or lost its files, and asks for it again.
	Again bool `json:"again,omitempty"`
	// Root has it, and does not know yet whether the other members are well.
	Checks Checks `json:"checks,omitempty"`
	// Those of the other members that this machine has said yes to, and has not heard are over, by member.
	Others []Other `json:"others,omitempty"`
	// Why the machine cannot ask anybody now, or nothing if it can.
	Down string `json:"down,omitempty"`
	// Why it answers nobody now, so that no other member gets the lease either.
	Mute string `json:"mute,omitempty"`
	// The leases that this machine has said yes to, and has not heard are over, of machines that are not members any more.
	// Until root forgets them, no job that needs the lease runs here, and no other member gets it (decision 43).
	Dropped []Other `json:"dropped,omitempty"`
	// The members whose last lease message counted for nothing, as one of the two has another key for the other.
	OtherKeys []OtherKey `json:"other_keys,omitempty"`
}

// OtherKey is the key that such a member showed or, with Mine, the one that it has for this machine, and when that was.
type OtherKey struct {
	Member string    `json:"member"`
	Key    keys.Hash `json:"key"`
	Mine   bool      `json:"mine,omitempty"`
	At     time.Time `json:"at"`
}

// Other is the lease of another member.
type Other struct {
	Member string `json:"member"`
	lease.Lease
}

// leaseStatus is nil on a machine that is in no group, unless root still has the lease from when it was in one. No job that
// needs it runs then.
func (e *Engine) leaseStatus() *Lease {
	g, v := e.cfg.Group, e.lease.View()
	dropped := v.Gone
	if g == nil {
		if (v.Mine == nil || !v.Mine.ByHand()) && len(dropped) == 0 {
			return nil
		}
		g = new(agentconfig.Group)
	}
	l := &Lease{Group: g.Name, Mine: v.Mine, Held: v.Held, Again: v.Again, Down: e.lease.Down(), Mute: v.Lost}
	if v.Mine != nil && !v.Held {
		l.Waits = e.whyNot(v)
	}
	if v.Held && v.Mine.ByHand() {
		l.Checks = e.handChecks(v.Mine.Run)
	}
	for _, m := range g.Members {
		if o, ok := v.Notes[m]; ok {
			l.Others = append(l.Others, Other{m, o})
		}
		if o, ok := v.Strange[m]; ok {
			l.OtherKeys = append(l.OtherKeys, OtherKey{m, o.Key, o.Mine, o.At})
		}
	}
	for _, m := range dropped {
		l.Dropped = append(l.Dropped, Other{m, v.Notes[m]})
	}
	return l
}
