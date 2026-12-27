package jobs

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// A pair becomes a group of three while one of the two has the lease, and the new member has none. That stays as it is:
// the new one cannot get the lease before it is over.
func TestThirdJoinsWhileOneHasTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		whole := n.all[0].cfg.Group
		pair := *whole
		pair.Members = pair.Members[:2]
		config := func(m *member, g *agentconfig.Group) {
			m.down()
			m.cfg.Group = g
			m.up()
		}
		one, two, three := n.all[0], n.all[1], n.all[2]
		config(one, &pair)
		config(two, &pair)
		config(three, nil)
		one.hand(one.Take, Succeeded, handTaken)
		for _, m := range []*member{three, two, one} {
			config(m, whole)
			for _, other := range []*member{two, three} {
				if other == three && other.cfg.Group == nil {
					continue
				}
				id := other.start("k3s")
				other.Wait()
				if r := other.read(id); r.Result != Deferred {
					t.Errorf("%s: %s: %s", other.name, r.Result, r.reason())
				}
			}
		}
		one.has("to work on it by hand")
	})
}

// A machine was restored to the moment of its reboot, and hears that it had the lease for a later run too. The run that it
// was in does not go on, though the machine gets the lease again.
func TestRestoredRunWithALaterLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["patch"] = []int{10}
		id := one.rebooting("patch")
		later := lease.Lease{ID: "later", Run: runner.RunID{Job: "k3s", Number: 9}, By: "root", Since: time.Now()}
		n.set(func(n *network) { n.cut = one.name })
		one.boots(time.Minute)
		time.Sleep(10 * time.Second)
		n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name, Lease: later})
		n.set(func(n *network) { n.cut = "" })
		one.Wait()
		if r := one.read(id); r.Result != Blocked {
			t.Errorf("%s: %s\n%s", r.Result, r.reason(), one.cmds.steps())
		}
	})
}

// The clock is behind what it was before the reboot, so nobody knows how old the files are: the machine may have been
// restored, and must not go on without the others.
func TestClockBehindAfterTheBoot(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		began time.Time
		want  Confirm
	}{{now.Add(-time.Minute), ConfirmMay}, {now.Add(-24 * time.Hour), ConfirmMust}, {now.Add(time.Hour), ConfirmMust}} {
		r := newRun(runner.RunID{Job: "patch", Number: 1}, testConfig(t).Jobs["patch"], "root", "one", now)
		r.Step = slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Reboot != "" })
		r.Held, r.Running, r.Try, r.Began, r.group.others = true, true, 1, c.began, true
		if r.booted("two", 15*time.Minute, now); r.Confirm != c.want {
			t.Errorf("it asked for the reboot at %s, and it is %s: %q, want %q", c.began, now, r.Confirm, c.want)
		}
	}
}

// The agent is blocked and lease.json is gone. The machine says no from the moment that the agent is back, before any other
// member has told it of its lease.
func TestBlockedWithoutLeaseFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.cmds.exits["patch"] = []int{1}
		one.start("patch")
		one.Wait()
		one.down()
		one.deletes("lease.json")
		n.set(func(n *network) { n.cut = one.name })
		one.up()
		one.has("again for patch #1")
	})
}

// lease.json says that the machine has the lease for a run that ended as Blocked, and agent.json does not say so. The agent is
// blocked then, and does not give the lease back.
func TestLeaseOfABlockedRunNobodyRemembers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.cmds.exits["patch"] = []int{1}
		one.start("patch")
		one.Wait()
		if err := one.change(func(a *agentState) { a.Blocked = nil }); err != nil {
			t.Fatal(err)
		}
		one.down()
		one.up()
		one.has("for patch #1")
		if one.block() == nil {
			t.Error("the agent is not blocked")
		}
	})
}
