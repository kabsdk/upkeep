package jobs

import (
	"encoding/json"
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

// regroup stops a member's agent, and starts it with other members in its group block; with none, the group's own.
func regroup(m *member, whole *agentconfig.Group, members ...string) {
	m.down()
	g := *whole
	if members != nil {
		g.Members = members
	}
	m.cfg.Group = &g
	m.up()
}

// Two pairs become one group while a job of a member of each has the lease, and is in the middle of its steps. Their
// configs come one after the other. Once both have the new one, neither is sure of the lease, and neither starts another
// command: somebody looks at both.
func TestTwoPairsBecomeOneGroupMidRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 4)
		defer n.down()
		whole := n.all[0].cfg.Group
		for i, m := range n.all {
			pair := i / 2 * 2
			regroup(m, whole, n.all[pair].name, n.all[pair+1].name)
		}
		one, two, three := n.all[0], n.all[1], n.all[2]
		for _, m := range []*member{one, three} {
			m.cmds.takes = time.Minute
		}
		a, b := one.start("k3s"), three.start("k3s")
		time.Sleep(210 * time.Second) // each drains
		one.has("for k3s #1")
		three.has("for k3s #1")
		for _, m := range n.all {
			regroup(m, whole)
			time.Sleep(10 * time.Second)
		}
		one.Wait()
		three.Wait()
		for _, m := range []*member{one, three} {
			id := a
			if m == three {
				id = b
			}
			if r := m.read(id); r.Result != Blocked || !strings.Contains(r.reason(), "another member has the lease now, and this machine had it before it booted or its group changed") {
				t.Errorf("%s: %s: %s\nit ran %s", m.name, r.Result, r.reason(), m.cmds.steps())
			}
			if b := m.agent.blocked(); b.Step != "" { // the run lost the lease between two steps
				t.Errorf("%s says that step %s failed", m.name, b.Step)
			}
			if m.Member().View().Held {
				t.Errorf("%s is sure of the lease", m.name)
			}
		}
		id := two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Deferred {
			t.Errorf("a third member: %s: %s", r.Result, r.reason())
		}
		one.resumes("post-check") // app03 would not say yes to any other step
		three.resumes("post-check")
		one.has("")
		three.has("")
		id = two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Succeeded {
			t.Errorf("afterwards: %s: %s", r.Result, r.reason())
		}
	})
}

// The same, but each run has the lease and has not started its first command with it: each has passed the checks of its own
// pair. Neither goes down.
func TestTwoPairsBecomeOneGroupBeforeTheyGoDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 4)
		defer n.down()
		whole := n.all[0].cfg.Group
		for i, m := range n.all {
			pair := i / 2 * 2
			regroup(m, whole, n.all[pair].name, n.all[pair+1].name)
		}
		one, three := n.all[0], n.all[2]
		for _, m := range []*member{one, three} {
			m.cmds.takes = time.Minute
		}
		a, b := one.start("k3s"), three.start("k3s")
		time.Sleep(90 * time.Second) // the pre-check has passed, and the peer check of the other one in the pair runs
		one.has("for k3s #1")
		three.has("for k3s #1")
		for _, m := range []*member{one, three, n.all[1], n.all[3]} {
			regroup(m, whole)
		}
		one.Wait()
		three.Wait()
		for _, m := range []*member{one, three} {
			id := a
			if m == three {
				id = b
			}
			if r := m.read(id); r.Result != Deferred || strings.Contains(m.cmds.steps(), "drain") {
				t.Errorf("%s: %s: %s\nit ran %s", m.name, r.Result, r.reason(), m.cmds.steps())
			}
			m.has("")
		}
	})
}

// A pair gets a third member, which has no lease, while a job of one of the two is in the middle of its steps with the
// lease. The configs come one after the other, the one that has the lease last or first. Its run goes on, and ends well.
func TestThirdComesWhileAJobHasTheLease(t *testing.T) {
	for _, first := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 3)
			defer n.down()
			whole := n.all[0].cfg.Group
			one, two, three := n.all[0], n.all[1], n.all[2]
			regroup(one, whole, one.name, two.name)
			regroup(two, whole, one.name, two.name)
			three.down()
			three.alone()
			three.up()
			one.cmds.takes = time.Minute
			id := one.start("k3s")
			time.Sleep(210 * time.Second) // it drains
			one.has("for k3s #1")
			order := []*member{three, two, one}
			if first {
				order = []*member{one, two, three}
			}
			for _, m := range order {
				regroup(m, whole)
				time.Sleep(20 * time.Second)
			}
			one.has("for k3s #1")
			other := three.start("k3s")
			three.Wait()
			if r := three.read(other); r.Result != Deferred {
				t.Errorf("the new member: %s: %s", r.Result, r.reason())
			}
			one.Wait()
			if r := one.read(id); r.Result != Succeeded {
				t.Errorf("%s: %s\nit ran %s", r.Result, r.reason(), one.cmds.steps())
			}
			one.has("")
		})
	}
}

// A machine has the lease when its agent is replaced by one that writes down who said yes: its lease.json does not say. It
// asks again, as after a boot, and has the lease again once every member has answered. The run waits for them
// before its next command.
func TestLeaseFromBeforeYesWasWrittenDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.cmds.takes = time.Minute
		id := one.start("k3s")
		time.Sleep(210 * time.Second) // it drains
		one.has("for k3s #1")
		one.down()
		file := filepath.Join(one.dir, "lease.json")
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var old map[string]any
		if err := json.Unmarshal(data, &old); err != nil || old["yes"] == nil {
			t.Fatalf("lease.json does not say who said yes: %v\n%s", err, data)
		}
		delete(old, "yes")
		if data, err = json.Marshal(old); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		n.set(func(n *network) { n.cut = one.name })
		one.up()
		one.has("again for k3s #1")
		n.set(func(n *network) { n.cut = "" })
		time.Sleep(10 * time.Second)
		one.has("for k3s #1")
		one.Wait()
		if r := one.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s\nit ran %s", r.Result, r.reason(), one.cmds.steps())
		}
	})
}

// Two pairs become one group while root has the lease on a member of each. Neither is sure of it after that, no job of
// another member gets it, and root can end each of the two: once one is over, the other machine is sure of its own again.
func TestTwoPairsBecomeOneGroupByHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 4)
		defer n.down()
		whole := n.all[0].cfg.Group
		for i, m := range n.all {
			pair := i / 2 * 2
			regroup(m, whole, n.all[pair].name, n.all[pair+1].name)
		}
		one, two, three := n.all[0], n.all[1], n.all[2]
		one.hand(one.Take, Succeeded, handTaken)
		three.hand(three.Take, Succeeded, handTaken)
		for _, m := range n.all {
			regroup(m, whole)
			time.Sleep(10 * time.Second)
		}
		time.Sleep(10 * time.Minute)
		one.has("again to work on it by hand")
		three.has("again to work on it by hand")
		if s, err := one.Status(); err != nil || s.Lease == nil || !strings.Contains(s.Lease.Waits, three.name+" has it since") {
			t.Errorf("upkeep-agent status on %s does not say who else has the lease: %v, %+v", one.name, err, s.Lease)
		}
		id := two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Deferred {
			t.Errorf("a third member: %s: %s", r.Result, r.reason())
		}
		one.hand(one.Release, Succeeded, handReleased)
		time.Sleep(10 * time.Second)
		one.has("")
		three.has("to work on it by hand")
		id = two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Deferred {
			t.Errorf("a third member, while one still has it: %s: %s", r.Result, r.reason())
		}
		three.hand(three.Release, Succeeded, handReleased)
		id = two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Succeeded {
			t.Errorf("afterwards: %s: %s", r.Result, r.reason())
		}
	})
}

// Two pairs become one group while both agents are stopped, and the command that each was running ends meanwhile. Neither goes on to the next one, or
// to its reboot, before it has asked the others, however long an answer takes.
func TestTwoPairsBecomeOneGroupWithSlowAnswers(t *testing.T) {
	for _, slow := range []time.Duration{10 * time.Millisecond, 5 * time.Second, 25 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 4)
			defer n.down()
			whole := n.all[0].cfg.Group
			for i, m := range n.all {
				pair := i / 2 * 2
				regroup(m, whole, n.all[pair].name, n.all[pair+1].name)
			}
			one, three := n.all[0], n.all[2]
			var ran [2]string
			var ids [2]runner.RunID
			for i, m := range []*member{one, three} {
				m.cmds.takes = time.Minute
				m.cmds.exits["patch"] = []int{10}
				ids[i] = m.start("k3s")
			}
			time.Sleep(210 * time.Second) // each drains
			for i, m := range []*member{one, three} {
				m.has("for k3s #1")
				m.down()
				m.cfg.Group = whole
				ran[i] = m.cmds.steps()
			}
			time.Sleep(2 * time.Minute)
			n.set(func(n *network) { n.how = func(lease.Message) []time.Duration { return []time.Duration{slow} } })
			for _, m := range []*member{one, three} {
				m.cmds.set(func(c *fakeCommands) { c.takes = time.Second })
				m.up()
			}
			regroup(n.all[1], whole)
			regroup(n.all[3], whole)
			one.Wait()
			three.Wait()
			for i, m := range []*member{one, three} {
				if r := m.read(ids[i]); r.Result != Blocked || m.cmds.steps() != ran[i] || m.cmds.reboots > 0 {
					t.Errorf("answers after %s: %s: %s: %s\nit ran %s, and before %s, and was asked to reboot %d times", slow, m.name, r.Result, r.reason(), m.cmds.steps(), ran[i], m.cmds.reboots)
				}
			}
		})
	}
}

// A new member never answers, as its agent is not there yet. The run waits a minute for it, and ends well: only the next one needs its yes.
func TestNewMemberIsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		whole := n.all[0].cfg.Group
		one, two, three := n.all[0], n.all[1], n.all[2]
		three.down()
		regroup(one, whole, one.name, two.name)
		regroup(two, whole, one.name, two.name)
		one.cmds.takes = time.Minute
		id := one.start("k3s")
		time.Sleep(210 * time.Second) // it drains
		one.has("for k3s #1")
		regroup(one, whole)
		regroup(two, whole)
		one.Wait()
		if r := one.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s\nit ran %s", r.Result, r.reason(), one.cmds.steps())
		}
	})
}
