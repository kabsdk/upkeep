package jobs

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Only upkeep-agent lease release ends a lease that root took. A machine was restored and has forgotten it, so root's next run to
// take it has the same number. That run is aborted while its files cannot be written, and before they can, another member
// says that root had the lease. What the aborted run gives back is its own, and not that one.
func TestAbortedTakeKeepsForgottenLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		restore := one.keep()
		one.hand(one.Take, Succeeded, handTaken)
		old := *one.Member().View().Mine
		one.down()
		restore()
		one.boot = "another"
		n.set(func(n *network) { n.cut = two.name })
		one.up()
		id, err := one.Take("kabs as root", here)
		if err != nil || id != old.Run {
			t.Fatalf("%v, %v: this test is about a run with the same number", id, err)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		one.fills("runs/" + id.String() + "/run.json")
		_ = one.Abort(t.Context(), id, "kabs as root") // it says that it cannot be written down
		n.set(func(n *network) { n.cut = "" })
		n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name, Lease: old})
		one.room()
		one.Wait()
		time.Sleep(10 * time.Second)
		one.has("to work on it by hand")
		other := two.start("k3s")
		two.Wait()
		if r := two.read(other); r.Result != Deferred {
			t.Errorf("root never gave the lease of app01 back, and app02 got it: %s", r.Result)
		}
	})
}

// A member asks about a lease that never was, for a run with the highest number there is. That blocks this machine, as is
// known. Once that member is out of the group, root can put this machine right with upkeep-agent's own commands.
func TestMadeUpLeaseCanBeCleared(t *testing.T) {
	for _, job := range []string{"k3s", lease.JobByHand} {
		t.Run(job, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 3)
				defer n.down()
				one, two, three := n.all[0], n.all[1], n.all[2]
				n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: three.name, To: one.name,
					Lease: lease.Lease{ID: "neverwas", Run: runner.RunID{Job: job, Number: runner.MaxNumber}, By: "root", Since: time.Now()}})
				time.Sleep(10 * time.Second)
				g := *one.cfg.Group
				g.Members = slices.Clone(g.Members[:2])
				for _, m := range []*member{one, two} { // it is taken out of both configs and lists
					m.down()
					m.cfg.Group = &g
					m.up()
				}
				three.down()
				time.Sleep(10 * time.Second)
				end := func(by string, there func() bool) (runner.RunID, error) {
					return one.Resume(by, "post-check", false, there)
				}
				if job == lease.JobByHand {
					end = one.Release
				}
				if _, err := end("root", here); err != nil {
					t.Fatalf("the machine keeps its group waiting for good: %v", err)
				}
				one.Wait()
				id := two.start("k3s")
				two.Wait()
				if r := two.read(id); r.Result != Succeeded {
					t.Errorf("%s: %s", r.Result, r.reason())
				}
			})
		})
	}
}
