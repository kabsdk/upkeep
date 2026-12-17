package jobs

import (
	"time"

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
	// It gives that back. If it doesn't succeed, the machine keeps it.
	Release Hand = "release"
)

func newHand(id runner.RunID, what Hand, by, bootID string, now time.Time) *Run {
	p := Plan{Steps: []Step{{Name: string(what)}}, LeaseTo: 1, NoReturn: -1, Closing: -1}
	return &Run{Format: runFormat, ID: id, Hand: what, By: by, Started: now, Began: now, BootID: bootID, Plan: p, Phase: Forward,
		Steps: make([]StepRecord, 1), Held: what == Release}
}

// isHand says whether a run that was read is one that newHand can have made.
func (r *Run) isHand() bool {
	p := r.Plan
	return r.ID.Job == lease.JobByHand && (r.Hand == Take || r.Hand == Release) && r.Unblocks == nil && !r.Running &&
		len(p.Steps) == 1 && p.LeaseFrom == 0 && p.LeaseTo == 1 && p.NoReturn == -1 && p.Closing == -1
}

// byHand is what next does for such a run.
func (r *Run) byHand(now time.Time) {
	switch {
	case r.past:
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

// handVerdict is what the last event of such a run says.
func (r *Run) handVerdict() string {
	const keeps = ". The machine keeps the lease"
	switch {
	case r.Hand == Take && r.Result == Succeeded:
		return "the machine has the lease, and no other member goes down for a job until it is over. When the machine is well again: sudo upkeep lease release"
	case r.Result == Succeeded:
		return "the lease is over, and another member can have it"
	case r.Hand == Take && r.Held: // it went down meanwhile
		return string(r.Result) + ": " + r.Why + ", and may have had the lease. To see whether it has it: sudo upkeep lease"
	case r.Hand == Take:
		return "the machine doesn't have the lease: " + r.Why
	}
	return string(r.Result) + ": " + r.Why + keeps
}

// Take takes the lease for whoever by names, who wants to work on the machine (decision 33). It asks for it and checks the
// others as a job does. Until Release, no job runs that needs the lease, here or on another member. A Refused error says why
// nothing was done. there is as for Start.
func (e *Engine) Take(by string, there func() bool) (runner.RunID, error) {
	return e.hand(Take, by, there, func() error {
		mine := e.lease.View().Mine
		switch b := e.agent.blocked(); {
		case e.lease.Alone():
			return refused("this machine is in no group, so there is no lease to take")
		case b != nil:
			return refused("the machine has the lease already, because %s blocked the agent. It keeps it until upkeep unblock", b.Run.Title())
		case mine != nil:
			return refused("the machine has the lease already, %s, since %s, asked for by %s", mine.Purpose(), mine.Since.Local().Format(time.DateTime), mine.By)
		}
		if why := e.lease.Down(); why != "" {
			return refused("%s", why)
		}
		return nil
	})
}

// Release ends the lease that Take took, if the group's shared checks pass.
func (e *Engine) Release(by string, there func() bool) (runner.RunID, error) {
	return e.hand(Release, by, there, func() error {
		switch l := e.lease.View().Mine; {
		case l == nil:
			return refused("the machine doesn't have the lease")
		case !l.ByHand():
			return refused("the machine has the lease %s, and not to work on it by hand. It is over once the closing check has passed: upkeep unblock runs "+
				"that", l.Purpose())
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

// Lease is what the agent knows of its group's lease.
type Lease struct {
	Group string       `json:"group"`
	Mine  *lease.Lease `json:"mine,omitempty"` // the one that this machine has, or asks for
	// The machine has it for sure. Otherwise it asks for it, and Waits says what it waits for, or why it can't have it.
	Held  bool   `json:"held,omitempty"`
	Waits string `json:"waits,omitempty"`
	// It had it before it booted or lost its files, and asks for it again.
	Again bool `json:"again,omitempty"`
	// Those of the other members that this machine has said yes to, and hasn't heard are over, by member.
	Others []Other `json:"others,omitempty"`
	// Why the machine can't ask anybody now, or nothing if it can.
	Down string `json:"down,omitempty"`
}

// Other is the lease of another member.
type Other struct {
	Member string `json:"member"`
	lease.Lease
}

// leaseStatus is nil on a machine that is in no group.
func (e *Engine) leaseStatus() *Lease {
	g := e.cfg.Group
	if g == nil {
		return nil
	}
	v := e.lease.View()
	l := &Lease{Group: g.Name, Mine: v.Mine, Held: v.Held, Again: v.Again, Waits: v.Waits, Down: e.lease.Down()}
	if v.Refused != "" {
		l.Waits = v.Refused
	}
	for _, m := range g.Members {
		if o, ok := v.Notes[m]; ok {
			l.Others = append(l.Others, Other{m, o})
		}
	}
	return l
}
