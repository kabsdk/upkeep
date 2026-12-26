package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// forgottenByHand is a machine that root took the lease on, and that was restored to before that. Root takes the lease again,
// and that run has the number of the first one. It gives the run, and the lease that the machine has forgotten.
func forgottenByHand(t *testing.T, n *network) (runner.RunID, lease.Lease) {
	t.Helper()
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
	return id, old
}

// The same as TestAbortedTakeKeepsForgottenLease, but nobody aborts the run: its minute is over, and the other member's
// word arrives before the run's end can be written down.
func TestLateTakeKeepsForgottenLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id, old := forgottenByHand(t, n)
		time.Sleep(55 * time.Second)
		synctest.Wait()
		one.fills("runs/" + id.String() + "/run.json")
		time.Sleep(10 * time.Second) // the minute is over
		synctest.Wait()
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

// What root is told when the run that was to take the lease ends while the machine has a lease that it had forgotten: not
// that the machine does not have the lease.
func TestAbortedTakeSaysThatTheMachineHasTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id, old := forgottenByHand(t, n)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		one.fills("runs/" + id.String() + "/run.json")
		_ = one.Abort(t.Context(), id, "kabs as root")
		n.set(func(n *network) { n.cut = "" })
		n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name, Lease: old})
		one.room()
		one.Wait()
		last := one.events[len(one.events)-1]
		if last.Run != id || strings.HasPrefix(last.Text, "the machine does not have the lease") && !strings.Contains(last.Text, "sudo upkeep-agent lease") {
			t.Errorf("root is told: %s", last.Text)
		}
	})
}

// A machine was rebuilt while a job had the lease, and ran the same job again before it heard of that: a run with the name of
// the one that had the lease, which ended without it. Then somebody deletes agent.json, which says that the agent is blocked.
// The lease is not that run's, so its end says nothing about it: the machine keeps the lease, and is blocked.
func TestForgottenLeaseWithoutAgentFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.start("k3s")
		time.Sleep(6500 * time.Millisecond) // it patches
		one.has("for k3s #1")
		one.down()
		_ = os.RemoveAll(one.dir)
		one.boot = "another"
		one.up()
		one.cmds.set(func(f *fakeCommands) { f.all = nil })
		id := one.start("k3s")
		one.Wait()
		if r := one.read(id); id.Number != 1 || r.Result != Deferred {
			t.Fatalf("%s: %s: %s: this test is about a run with the same number, which ended without the lease", id, r.Result, r.reason())
		}
		time.Sleep(6 * time.Minute)
		one.has("for k3s #1")
		if one.block() == nil {
			t.Fatal("the agent is not blocked")
		}
		one.down()
		if err := os.Remove(filepath.Join(one.dir, "agent.json")); err != nil {
			t.Fatal(err)
		}
		one.up()
		time.Sleep(10 * time.Second)
		one.has("for k3s #1")
		if one.block() == nil {
			t.Error("the agent is not blocked any more, and nothing has checked the machine")
		}
		other := two.start("k3s")
		two.Wait()
		if r := two.read(other); r.Result != Deferred {
			t.Errorf("nothing checked app01, and app02 got the lease: %s", r.Result)
		}
	})
}

// A machine hears of a lease that it had forgotten, for a run with a number that it has not reached. Its runs go on from its
// own last number, and none takes the name of that run while a block or the lease names it.
func TestRunsCountFromTheMachinesOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name,
			Lease: lease.Lease{ID: "old", Run: runner.RunID{Job: "k3s", Number: 3}, By: "root", Since: time.Now()}})
		time.Sleep(10 * time.Second)
		one.has("for k3s #3")
		one.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 1, 1, 1} }) // two tries each
		for _, want := range []uint64{1, 2, 4} {
			id, err := one.Unblock("root", here)
			if err != nil {
				t.Fatal(err)
			}
			one.Wait()
			if r := one.read(id); id.Number != want || r.Unblocks == nil || r.Unblocks.Number != 3 {
				t.Errorf("%s, want #%d: %s: %s", id.Title(), want, r.Result, r.reason())
			}
		}
		one.has("")
		if b := one.block(); b != nil {
			t.Errorf("the agent is blocked by %s", b.Run.Title())
		}
		// agent.json is gone: the folders say the same.
		one.down()
		one.deletes("agent.json")
		one.up()
		if id := one.start("backup"); id.Number != 1 {
			t.Errorf("%s", id.Title())
		}
		one.Wait()
		id := one.start("k3s")
		one.Wait()
		if r := one.read(id); id.Number != 5 || r.Result != Succeeded {
			t.Errorf("%s: %s: %s", id.Title(), r.Result, r.reason())
		}
		other := two.start("k3s")
		two.Wait()
		if r := two.read(other); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// A member asks about a lease that never was, of a job that this machine's config does not have. upkeep-agent unblock says to
// put the job back, and a job of that name with a closing check is the way out: nothing else has to be deleted.
func TestMadeUpLeaseOfAnUnknownJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name,
			Lease: lease.Lease{ID: "neverwas", Run: runner.RunID{Job: "nosuch", Number: runner.MaxNumber}, By: "root", Since: time.Now()}})
		time.Sleep(10 * time.Second)
		one.has("for nosuch #9007199254740992")
		_, err := one.Unblock("root", here)
		refuses(t, err, "it was blocked by nosuch #9007199254740992, and the config that the agent runs with has no job nosuch any more. Put the job back in ")
		_, err = one.Release("root", here)
		refuses(t, err, "the machine has the lease for nosuch #9007199254740992, and not to work on it by hand")
		one.down()
		c, err := agentconfig.Parse([]byte("version: 1\nagent_name: " + one.name + "\nupkeep_server: {name: patch01.example.com}" +
			fmt.Sprintf(groupConfig, one.name+", "+two.name) + "jobs:" + testJobs +
			"  nosuch:\n    steps:\n      - {name: post-check, lease: true, undo: none, run: [/post-check], retry: {every: 30s, for: 1m}}\n"))
		if err != nil {
			t.Fatal(err)
		}
		c.Jobs["nosuch"].Steps[0].Retry.Stable.Duration = 0
		one.cfg = c
		one.up()
		id, err := one.Unblock("root", here)
		if err != nil {
			t.Fatal(err)
		}
		one.Wait()
		if r := one.read(id); r.Result != Succeeded || id.Number != 1 {
			t.Errorf("%s: %s: %s", id.Title(), r.Result, r.reason())
		}
		one.has("")
		other := two.start("k3s")
		two.Wait()
		if r := two.read(other); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}
