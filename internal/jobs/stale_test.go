package jobs

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
)

// What a run in a group has found out may not hold any more when it acts on it: the disk was full for hours, the agent was
// away, or another member has said something since.

// nth calls do when the machine starts a command for the nth time.
func (m *member) nth(name string, n int, do func()) {
	m.cmds.set(func(f *fakeCommands) {
		f.starts = func(c *fakeCommand) {
			if c != nil && c.name == name {
				if n--; n == 0 {
					do()
				}
			}
		}
	})
}

// The peer checks before a reboot have passed, and then the disk is full for hours.
func TestGroupRebootHeldUp(t *testing.T) {
	const before = "pre-check pre-check peer app02 shared patch=10 peer app02 "
	for _, c := range []struct {
		name, window, why, steps string
		peer                     int // how the second of these checks ends
		reboots                  int
	}{
		{name: "the window has closed", window: "00:00-01:00", steps: before + "post-check shared",
			why: "a reboot is still needed: step patch asked for it; not rebooted: it is "},
		{name: "the peer has gone", steps: before + "peer app02=1 post-check shared", peer: 1,
			why: "a reboot is still needed: step patch asked for it; not rebooted: the peer check of app02.example.com did not pass: command 07, "},
		{name: "all is well", steps: before + "peer app02 post-check shared", reboots: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cfg.RebootLimit.Window = c.window
				one.cmds.exits["patch"], one.cmds.exits["peer app02"] = []int{10}, []int{0, 0, c.peer}
				one.nth("peer app02", 2, func() { one.fills("runs/patch-1/run.json") })
				id := one.start("patch")
				time.Sleep(10 * time.Hour)
				if one.cmds.rebooted() > 0 {
					t.Error("it rebooted with a full disk")
				}
				one.room()
				if c.reboots > 0 {
					one.untilAsked(1)
					one.boots(time.Minute)
				}
				one.Wait()
				as := RebootPending
				if c.reboots > 0 {
					as = Succeeded
				}
				one.ended(id, as, c.why, c.steps)
				if one.cmds.reboots != c.reboots {
					t.Errorf("%d reboots", one.cmds.reboots)
				}
				one.has("")
			})
		})
	}
}

// The checks before the first command with the lease have passed, and that cannot be written down for a while.
func TestGroupHeldUp(t *testing.T) {
	const why = "its checks are old by now, so step patch is not started until the job runs again"
	for _, c := range []struct {
		name   string
		away   time.Duration
		agent  bool // it stops meanwhile
		as     Result
		why    string
		steps  string
		checks bool
	}{
		{"for a moment", 20 * time.Second, false, Succeeded, "", "pre-check pre-check peer app02 shared patch post-check shared", false},
		{"for minutes", 10 * time.Minute, false, Succeeded, "", "pre-check pre-check peer app02 shared peer app02 shared patch post-check shared", true},
		{"for hours", 10 * time.Hour, false, Deferred, why, "pre-check pre-check peer app02 shared post-check shared", false},
		{"for hours, without the agent", 10 * time.Hour, true, Deferred, why, "pre-check pre-check peer app02 shared post-check shared", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				id := one.start("patch")
				if c.agent { // it has written down that the patch starts, and stops right there
					one.cmds.set(func(f *fakeCommands) { f.full = "patch" })
				} else {
					one.nth("shared", 1, func() { one.fills("runs/patch-1/run.json") })
				}
				time.Sleep(10 * time.Second)
				if c.agent {
					one.down()
					time.Sleep(c.away)
					one.cmds.set(func(f *fakeCommands) { f.full = "" })
					one.up()
				} else {
					time.Sleep(c.away)
					one.room()
				}
				one.Wait()
				if r := one.read(id); r.Result != c.as || !strings.HasSuffix(r.reason(), c.why) || one.cmds.steps() != c.steps {
					t.Errorf("%s: %s\nit ran %s\n%s", r.Result, r.reason(), one.cmds.steps(), one.told())
				}
				one.has("")
			})
		})
	}
}

// In a container that keeps its boot ID, also in a group, and also if the reboot is the first step with the lease.
func TestGroupRebootsForEver(t *testing.T) {
	for _, job := range []string{"reboot", "patch"} {
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 2)
			defer n.down()
			one := n.all[0]
			one.cmds.exits["patch"] = []int{10}
			id := one.start(job)
			for range maxReboots + 3 {
				time.Sleep(10 * time.Second)
				one.down()
				one.up()
			}
			one.Wait()
			if r := one.read(id); r.Result != Blocked || one.cmds.reboots != maxReboots ||
				!strings.Contains(r.reason(), "the agent has asked for the reboot 3 times, and the machine's boot ID is still the same") {
				t.Errorf("%s: %s: %s, %d reboots\n%s", job, r.Result, r.reason(), one.cmds.reboots, one.told())
			}
		})
	}
}

// The agent restarts right after an abort, before the check that it stops has ended.
func TestGroupAbortAndRestart(t *testing.T) {
	for _, c := range []struct {
		name  string
		after time.Duration
		cut   bool // nobody answers
		steps string
	}{
		{"while it asks", 10 * time.Second, true, "silence hold pre-check unsilence release"},
		{"in a peer check", 3500 * time.Millisecond, false, "silence hold pre-check peer app02 stopped unsilence release"},
		{"in a shared check", 4500 * time.Millisecond, false, "silence hold pre-check peer app02 shared stopped unsilence release"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				if c.cut {
					n.cut = two.name
				}
				id := one.start("quiet")
				time.Sleep(c.after)
				one.cmds.set(func(f *fakeCommands) { f.stopLate = 1000 }) // the check goes on, and then the agent is killed
				one.aborts(t)
				one.down()
				one.read(id)
				one.cmds.set(func(f *fakeCommands) { f.stopLate = 0 })
				one.up()
				one.Wait()
				one.ended(id, Aborted, "aborted by kabs", c.steps)
				one.has("")
				if s, _ := one.Status(); len(s.Blocked) > 0 {
					t.Errorf("it is blocked: %+v", s.Blocked)
				}
			})
		})
	}
}

// The machine goes down by itself while the agent looks whether it may reboot it: that is not the agent's reboot.
func TestGroupDownBeforeTheReboot(t *testing.T) {
	for _, goingDown := range []bool{false, true} { // the agent comes back once while the machine goes down
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 2)
			defer n.down()
			one := n.all[0]
			one.cmds.exits["patch"] = []int{10}
			id := one.start("patch")
			time.Sleep(5500 * time.Millisecond)
			if goingDown {
				one.cmds.set(func(f *fakeCommands) { f.takes, f.goingDown = time.Hour, true })
				one.down()
				one.up()
				time.Sleep(time.Second)
			}
			one.boots(time.Minute)
			one.Wait()
			const steps = "pre-check pre-check peer app02 shared patch=10 peer app02"
			if r := one.read(id); goingDown {
				if r.Result != Blocked || one.cmds.reboots > 0 {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), one.cmds.steps())
				}
			} else if one.ended(id, Blocked, "the machine rebooted, and not because the agent rebooted it", steps); one.cmds.reboots > 0 {
				t.Error("the agent rebooted it too")
			}
		})
	}
}

// Another member says that it has the lease while this machine is about to do something with it. Two singles have come into
// one group in the middle of their runs, and both are down.
func TestGroupHearsItInTime(t *testing.T) {
	for _, c := range []struct {
		name, job, steps string
		until            func(one *member, hears func())
	}{
		{"during the peer checks before the reboot", "patch", "pre-check pre-check patch=10 peer app02", func(one *member, hears func()) {
			one.nth("peer app02", 1, func() { time.AfterFunc(0, hears) })
			time.Sleep(time.Hour)
		}},
		{"while the disk is full, before the reboot", "patch", "pre-check pre-check patch=10", fullDisk("patch")},
		{"while the disk is full, before a command", "k3s", "pre-check drain patch=10", fullDisk("k3s")},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				group := one.cfg.Group
				joins := func(g *agentconfig.Group) {
					for _, m := range n.all {
						m.down()
						m.cfg.Group = g
						m.up()
					}
				}
				joins(nil)
				one.cmds.exits["patch"] = []int{10}
				one.cmds.takes, two.cmds.takes = 10*time.Second, 2*time.Hour
				id := one.start(c.job)
				two.start("move")
				time.Sleep(25 * time.Second) // one patches
				two.has("for move #1")
				n.set(func(n *network) { n.cut = one.name })
				joins(group)
				c.until(one, func() {
					n.set(func(n *network) { n.cut = "" })
					two.Member().Connected()
					one.Member().Connected()
				})
				one.Wait()
				one.ended(id, Blocked, "another member has the lease now, and this machine had it before it booted or its group changed: app02.example.com has it since ", c.steps)
				if one.cmds.reboots > 0 {
					t.Error("it rebooted")
				}
			})
		})
	}
}

func fullDisk(job string) func(one *member, hears func()) {
	return func(one *member, hears func()) {
		synctest.Wait() // until nobody writes: the agents have just been started again
		one.fills("runs/" + job + "-1/run.json")
		time.Sleep(3 * time.Minute)
		hears()
		time.Sleep(time.Second)
		one.room()
	}
}

// A machine is restored to the moment of its reboot, so soon after that nothing tells the two boots apart. Meanwhile a third
// member has got the lease and reboots, so it cannot answer. But the second one can, and knows of that lease.
func TestGroupRestoredWhileAThirdReboots(t *testing.T) {
	for _, back := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 3)
			defer n.down()
			one, three := n.all[0], n.all[2]
			id := one.rebooting("reboot")
			restore := one.keep()
			one.boots(time.Minute)
			one.Wait()
			other := three.rebooting("reboot")
			three.down()
			one.down()
			restore()
			one.boot = "a third"
			one.up()
			ran := one.cmds.steps()
			time.Sleep(5 * time.Minute) // the two boots together took less than boot_timeout
			if got := one.cmds.steps(); got != ran {
				t.Errorf("it went on while app03 was down: %s", got)
			}
			if !back {
				one.Wait()
				one.ended(id, Blocked, "another member may have the lease now, and this machine had it before it booted or its group changed: "+
					"app02.example.com has not heard whether the lease that app03.example.com got for reboot #1 is over", ran)
				one.has("again for reboot #1")
				three.boot += "+"
				three.up()
				three.Wait()
				return
			}
			three.boot += "+"
			three.up()
			three.Wait()
			// Both have the lease from before a boot, and neither can have it as long as the other does.
			if r := three.read(other); r.Result != Blocked && r.Result != Succeeded {
				t.Errorf("app03: %s: %s", r.Result, r.reason())
			}
			one.Wait()
			if a, b := one.read(id).Result, three.read(other).Result; a != Blocked && b != Blocked {
				t.Errorf("app01: %s, app03: %s", a, b)
			}
		})
	}
}

// While it waits for the lease of the third one, that ends, and the run goes on.
func TestGroupThirdIsWell(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id := one.rebooting("reboot")
		// app02 has noted a lease of app03's that is over, and has not heard that.
		old := lease.Lease{ID: "old", Run: id, By: "root", Since: time.Now()}
		two.down()
		s := two.Member().View().State
		s.Notes = map[string]lease.Lease{"app03.example.com": old}
		if err := durable.WriteJSON(two.dir+"/lease.json", s); err != nil {
			t.Fatal(err)
		}
		two.up()
		n.set(func(n *network) { n.cut = "app03.example.com" })
		one.boots(time.Minute)
		time.Sleep(3 * time.Minute)
		if got := one.cmds.steps(); got != "pre-check peer app02 peer app03 shared" {
			t.Errorf("it went on: %s", got)
		}
		if s, _ := one.Status(); s.Running == nil || !strings.HasPrefix(s.Running.Stuck, "another member may have the lease now: app02.example.com has not heard ") {
			t.Errorf("%+v", s.Running)
		}
		two.down()
		s.Notes = nil
		if err := durable.WriteJSON(two.dir+"/lease.json", s); err != nil {
			t.Fatal(err)
		}
		two.up()
		n.set(func(n *network) { n.cut = "" })
		one.Wait()
		one.ended(id, Succeeded, "", "pre-check peer app02 peer app03 shared post-check shared")
	})
}

// Nobody answered after the boot, so the run went on. Then a member says that a third one may have the lease: nothing more
// starts until that is known.
func TestGroupHearsOfAThirdLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["post-check"] = []int{1}
		id := one.rebooting("reboot")
		two.down()
		s := two.Member().View().State
		s.Notes = map[string]lease.Lease{"app03.example.com": {ID: "old", Run: id, By: "root", Since: time.Now()}}
		if err := durable.WriteJSON(two.dir+"/lease.json", s); err != nil {
			t.Fatal(err)
		}
		two.up()
		n.set(func(n *network) { n.cut = one.name })
		one.boots(time.Minute)
		time.Sleep(70 * time.Second)
		const ran = "pre-check peer app02 peer app03 shared post-check=1"
		if got := one.cmds.steps(); got != ran {
			t.Fatalf("it ran %s", got)
		}
		n.set(func(n *network) { n.cut = "app03.example.com" })
		one.Wait()
		one.ended(id, Blocked, "another member may have the lease now, and this machine had it before it booted or its group changed: app02.example.com has not heard ", ran)
	})
}
