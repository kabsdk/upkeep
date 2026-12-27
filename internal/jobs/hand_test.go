package jobs

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// hand runs what root asks for, and checks how it has ended.
func (m *member) hand(what func(by string, there func() bool) (runner.RunID, error), as Result, told string) {
	m.t.Helper()
	id, err := what("kabs as root", here)
	if err != nil {
		m.t.Fatal(err)
	}
	m.Wait()
	last := m.events[len(m.events)-1]
	if r := m.read(id); r.Result != as || last.Run != id || last.Result != as || !strings.HasPrefix(last.Text, told) {
		m.t.Errorf("%s: %s\n%s", r.Result, last.Text, m.told())
	}
}

const (
	handTaken    = "the machine has the lease, and no other member goes down for a job until it is over. "
	handReleased = "the lease is over, and another member can have it"
)

func TestByHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.hand(one.Take, Succeeded, handTaken)
		one.has("to work on it by hand")
		if got := one.cmds.steps(); got != "peer app02 shared" {
			t.Errorf("it ran %s", got)
		}

		// Nobody else goes down now, nor does a job here.
		id := two.start("k3s")
		two.Wait()
		two.ended(id, Deferred, "step drain needs the lease, and app01.example.com has it since ", "pre-check")
		if why := two.read(id).Why; !strings.HasSuffix(why, ", to work on it by hand, asked for by kabs as root") {
			t.Error(why)
		}
		_, err := two.Take("root", here)
		if err != nil {
			t.Error(err)
		}
		two.Wait()
		if got := two.told(); !strings.Contains(got, "lease-1: the machine does not have the lease: app01.example.com has it since ") {
			t.Error(got)
		}
		_, err = one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and root has it since ")
		_, err = one.Take("root", here)
		refuses(t, err, "the machine has the lease already, to work on it by hand, since ")
		one.start("backup")
		one.Wait()

		// It is only given back when the service is well.
		one.cmds.set(func(f *fakeCommands) { f.exits["shared"] = []int{1} })
		one.hand(one.Release, Failed, "failed: the shared check did not pass: command 01, /shared: exit code 1. The machine keeps the lease")
		one.has("to work on it by hand")
		one.hand(one.Release, Succeeded, handReleased)
		one.has("")
		_, err = one.Release("root", here)
		refuses(t, err, "the machine does not have the lease")
		id = two.start("k3s")
		two.Wait()
		if r := two.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// Whatever happens meanwhile, the machine keeps the lease that root took until root gives it back.
func TestByHandMeanwhile(t *testing.T) {
	for _, c := range []struct {
		name string
		does func(*testing.T, *network, *member)
	}{
		{"nothing", func(*testing.T, *network, *member) {}},
		{"the agent restarts", func(_ *testing.T, _ *network, m *member) {
			m.down()
			m.up()
		}},
		{"the machine reboots", func(_ *testing.T, _ *network, m *member) { m.boots(time.Hour) }},
		{"it is rebuilt", func(t *testing.T, _ *network, m *member) {
			m.down()
			m.forget()
			m.boot = "another"
			for _, f := range []string{"lease.json", "runs"} {
				m.deletes(f)
			}
			m.up()
			time.Sleep(6 * time.Minute)
		}},
		{"its lease is lost", func(_ *testing.T, _ *network, m *member) {
			m.down()
			m.deletes("lease.json")
			m.boot = "another"
			m.up()
			time.Sleep(6 * time.Minute)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				one.hand(one.Take, Succeeded, handTaken)
				c.does(t, n, one)
				time.Sleep(time.Second)
				one.has("to work on it by hand")
				if b := one.block(); b != nil {
					t.Errorf("it is blocked: %+v", b)
				}
				id := two.start("k3s")
				two.Wait()
				two.ended(id, Deferred, "step drain needs the lease, and app01.example.com has it since ", "pre-check")
				one.hand(one.Release, Succeeded, handReleased)
				one.has("")
			})
		})
	}
}

// Taking it, or giving it back, is cut short.
func TestByHandCutShort(t *testing.T) {
	for _, c := range []struct {
		name  string
		what  Hand
		does  func(*testing.T, *network, *member)
		as    Result
		told  string
		still string // what it has the lease for then
	}{
		{"nobody answers", Take, func(_ *testing.T, n *network, _ *member) { n.all[1].down() }, Deferred,
			"the machine does not have the lease: app02.example.com did not answer", ""},
		{"a peer is not healthy", Take, func(_ *testing.T, _ *network, m *member) {
			m.cmds.set(func(f *fakeCommands) { f.exits["peer app02"] = []int{1} })
		}, Deferred,
			"the machine does not have the lease: the peer check of app02.example.com did not pass: command 01, /peer app02.example.com: exit code 1", ""},
		{"taking it is aborted", Take, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.aborts(t)
		}, Aborted, "the machine does not have the lease: aborted by kabs", ""},
		{"giving it back is aborted", Release, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.aborts(t)
		}, Aborted, "aborted by kabs. The machine keeps the lease", "to work on it by hand"},
		{"the agent restarts while it takes it", Take, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.down()
			m.up()
		}, Succeeded, handTaken, "to work on it by hand"},
		{"the agent restarts while it gives it back", Release, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.down()
			m.up()
		}, Succeeded, handReleased, ""},
		{"the agent is away for long while it takes it", Take, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.down()
			time.Sleep(time.Hour)
			m.up()
		}, Deferred, "the machine does not have the lease: held up for 1h1s in all because the agent was away", ""},
		// It may be a backup of that moment.
		{"the machine goes down while it takes it", Take, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.boots(time.Minute)
			time.Sleep(time.Second)
		}, Failed, "failed: the machine rebooted, and not because the agent rebooted it, and may have had the lease. To see whether the machine has the lease: sudo upkeep-agent lease",
			"to work on it by hand"},
		{"the machine goes down while it gives it back", Release, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.boots(time.Minute)
			time.Sleep(time.Second)
		}, Failed, "failed: the machine rebooted, and not because the agent rebooted it. The machine keeps the lease", "to work on it by hand"},
		{"its file cannot be written for a while", Release, func(t *testing.T, _ *network, m *member) {
			time.Sleep(500 * time.Millisecond)
			m.fills("lease.json")
			time.Sleep(time.Minute)
			m.has("to work on it by hand")
			m.room()
		}, Succeeded, handReleased, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				what := one.Take
				if c.what == Release {
					one.hand(one.Take, Succeeded, handTaken)
					what = one.Release
				}
				id, err := what("kabs as root", here)
				if err != nil {
					t.Fatal(err)
				}
				c.does(t, n, one)
				one.Wait()
				if r := one.read(id); r.Result != c.as || !strings.HasPrefix(r.handVerdict(), c.told) {
					t.Errorf("%s: %s\n%s", r.Result, r.handVerdict(), one.told())
				}
				one.has(c.still)
				if b := one.block(); b != nil {
					t.Errorf("it is blocked: %+v", b)
				}
				if _, ok := one.Current(); ok {
					t.Error("it is still running")
				}
			})
		})
	}
}

// The agent cannot read the run with which root takes the lease, or ends it. That blocks nothing: no job could be resumed
// for it. The machine keeps what it had.
func TestByHandUnreadable(t *testing.T) {
	for _, c := range []struct {
		name  string
		what  Hand
		gone  string // a file that is deleted as well
		still string
	}{
		{"taking it", Take, "", "to work on it by hand"},
		{"taking it, and agent.json is gone", Take, "agent.json", "to work on it by hand"},
		{"giving it back", Release, "", "to work on it by hand"},
		{"giving it back, and agent.json is gone", Release, "agent.json", "to work on it by hand"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				what := one.Take
				if c.what == Release {
					one.hand(one.Take, Succeeded, handTaken)
					what = one.Release
				}
				id, err := what("kabs as root", here)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(500 * time.Millisecond) // it checks
				if s, err := one.Status(); err != nil || s.Lease == nil || (s.Lease.Checks == ChecksRun) != (c.what == Take) {
					t.Errorf("%+v, %v", s.Lease, err)
				}
				one.down()
				if err := os.WriteFile(one.runFile(id), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				if c.gone != "" {
					one.deletes(c.gone)
				}
				one.up()
				one.Wait()
				if b := one.block(); b != nil {
					t.Errorf("it is blocked: %+v", b)
				}
				if s, err := one.Status(); err != nil || s.Running != nil || s.Lease == nil || (s.Lease.Checks == ChecksCut) != (c.what == Take) {
					t.Errorf("%+v, %+v, %v", s.Running, s.Lease, err)
				}
				one.has(c.still)
				one.hand(one.Release, Succeeded, handReleased)
				one.has("")
				one.start("k3s")
				one.Wait()
			})
		})
	}
}

// A member that cannot write lease.json answers nobody. It says so itself, or nobody would know where to look.
func TestGroupCantWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		two.fills("lease.json")
		mute := func(is bool) {
			t.Helper()
			if s, err := two.Status(); err != nil || s.Lease == nil || (s.Lease.Mute != "") != is {
				t.Errorf("%+v, %v", s.Lease, err)
			}
		}
		mute(false)
		id := one.start("k3s")
		time.Sleep(30 * time.Second)
		mute(true)
		if s, err := one.Status(); err != nil || s.Running == nil || s.Running.Stuck != "it asks the other members of the group for the lease" {
			t.Errorf("%+v, %v", s.Running, err)
		}
		one.Wait()
		one.ended(id, Deferred, "step drain needs the lease, and app02.example.com did not answer. Nobody gets the lease until every member answers: see whether "+
			"each is up and its agent runs, and take one that is gone for good out of the group's members. One that is up may have an old key of this machine, "+
			"or this machine an old one of its: sudo upkeep-agent lease there says which, and what to do. If it says nothing of that, both may have an old one: sudo upkeep-agent key on each prints its line for the other", "pre-check")
		mute(true)
		two.room()
		time.Sleep(10 * time.Second)
		mute(false)
		one.start("k3s")
		time.Sleep(1500 * time.Millisecond)
		if s, err := one.Status(); err != nil || s.Running == nil || s.Running.Stuck != "it runs the peer check of app02.example.com" {
			t.Errorf("%+v, %v", s.Running, err)
		}
		one.Wait()
	})
}

// What has nothing to take, or to give back.
func TestByHandRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		_, err := m.Take("root", here)
		refuses(t, err, "this machine is in no group, so there is no lease to take")
		_, err = m.Release("root", here)
		refuses(t, err, "the machine does not have the lease")
		m.down()
	})
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		n.set(func(n *network) { n.cut = one.name })
		_, err := one.Take("root", here)
		refuses(t, err, noConnection)
		n.set(func(n *network) { n.cut = "" })
		one.cmds.exits["patch"] = []int{1}
		one.start("patch")
		_, err = one.Take("root", here)
		refuses(t, err, "it is running patch #1, and runs one job at a time")
		one.Wait()
		_, err = one.Take("root", here)
		refuses(t, err, "the machine has the lease already, because patch #1 blocked the agent. It keeps it until that has been resumed: sudo upkeep-agent resume")
		_, err = one.Release("root", here)
		refuses(t, err, "the machine has the lease for patch #1, and not to work on it by hand")
		if s, err := one.Status(); err != nil || s.Lease == nil || !s.Lease.Held || s.Lease.Mine.Run.Job != "patch" {
			t.Errorf("%+v, %v", s.Lease, err)
		}
	})
}

// Root has the lease, and a job blocked the agent: the machine does not know of one of the two until later. Neither
// upkeep-agent resume nor upkeep-agent lease release alone ends both.
func TestByHandAndBlocked(t *testing.T) {
	blocks := func(m *member) {
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 1, 1} })
		m.start("k3s")
		m.Wait()
	}
	for _, c := range []struct {
		name string
		job  string // of the block
		from string // the step to go on from
		how  func(t *testing.T, n *network, one *member)
	}{
		// A server that is in bad hands kept a question from long ago, and the machine was rebuilt since.
		{"an old question about a lease by hand", "k3s #1", "", func(t *testing.T, n *network, one *member) {
			one.hand(one.Take, Succeeded, handTaken)
			old := one.Member().View().Mine
			one.hand(one.Release, Succeeded, handReleased)
			one.down()
			one.deletes("")
			one.cmds.set(func(f *fakeCommands) { f.all = nil })
			one.up()
			blocks(one)
			n.set(func(n *network) { n.cut = one.name })
			one.boots(time.Minute)
			n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: n.all[1].name, To: one.name, Lease: *old})
			n.set(func(n *network) { n.cut = "" })
		}},
		{"an old question about a job's, after a restore", "k3s #1", "post-check", func(t *testing.T, n *network, one *member) {
			one.hand(one.Take, Succeeded, handTaken)
			old := *one.Member().View().Mine
			old.ID, old.Run = "old", runner.RunID{Job: "k3s", Number: 1}
			n.set(func(n *network) { n.cut = one.name })
			one.boots(time.Minute)
			n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: n.all[1].name, To: one.name, Lease: old})
			n.set(func(n *network) { n.cut = "" })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				c.how(t, n, one)
				time.Sleep(10 * time.Second)
				one.has("to work on it by hand")
				_, err := one.Start("patch", "root", false, here)
				refuses(t, err, c.job)
				_, err = one.Release("root", here)
				refuses(t, err, c.job+" blocked the agent, so the machine keeps the lease. First: sudo upkeep-agent resume")
				defers := func() {
					t.Helper()
					id := two.start("patch")
					two.Wait()
					if r := two.read(id); r.Result != Deferred {
						t.Errorf("app02 went down: %s: %s", r.Result, r.reason())
					}
				}
				defers()
				one.cmds.set(func(f *fakeCommands) { clear(f.exits) })
				one.resumes(c.from)
				if s, _ := one.Status(); len(s.Blocked) > 0 {
					t.Errorf("%+v", s.Blocked)
				}
				if !strings.HasSuffix(one.told(), "Root has the lease too, until sudo upkeep-agent lease release\n") {
					t.Error(one.told())
				}
				one.has("to work on it by hand")
				defers()
				one.hand(one.Release, Succeeded, handReleased)
				one.has("")
				id := two.start("patch")
				two.Wait()
				if r := two.read(id); r.Result != Succeeded {
					t.Errorf("%s: %s", r.Result, r.reason())
				}
			})
		})
	}
}

// A machine was restored, and does not know that root has the lease. Root takes it again, and that run has the same number.
// What becomes of it does not end the first one.
func TestByHandForgottenAndTaken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		restore := one.keep()
		one.hand(one.Take, Succeeded, handTaken)
		one.down()
		restore()
		one.boot = "another"
		n.set(func(n *network) { n.cut = one.name })
		one.up()
		n.set(func(n *network) { n.cut = "" })
		one.cmds.set(func(f *fakeCommands) { f.exits["peer app02"] = []int{1} })
		one.hand(one.Take, Deferred, "deferred: root had the lease before, and this machine had forgotten that. Another member says so. "+seeLease)
		time.Sleep(10 * time.Second)
		one.has("to work on it by hand")
		one.hand(one.Release, Succeeded, handReleased)
		one.has("")
	})
}

// A machine was restored, and hears from another member that root has the lease. The release that ends it does not take the
// name of the run that took it.
func TestByHandForgottenAndReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		restore := one.keep()
		one.hand(one.Take, Succeeded, handTaken)
		one.down()
		restore()
		one.boot = "another"
		one.up()
		time.Sleep(6 * time.Minute)
		one.has("to work on it by hand")
		id, err := one.Release("kabs as root", here)
		if err != nil {
			t.Fatal(err)
		}
		one.Wait()
		if r := one.read(id); r.Result != Succeeded || id.Title() != "lease #2" {
			t.Errorf("%s: %s: %s", id.Title(), r.Result, r.reason())
		}
		one.has("")
	})
}

// While the checks of the release run, the machine hears of a job's lease that it had forgotten.
func TestByHandBlockedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.hand(one.Take, Succeeded, handTaken)
		old := *one.Member().View().Mine
		old.ID, old.Run = "old", runner.RunID{Job: "k3s", Number: 1}
		n.set(func(n *network) { n.cut = one.name })
		one.boots(time.Minute)
		time.AfterFunc(500*time.Millisecond, func() {
			n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: n.all[1].name, To: one.name, Lease: old})
		})
		one.hand(one.Release, Failed, "failed: k3s #1 blocked the agent meanwhile, the machine had the lease for it, ")
		n.set(func(n *network) { n.cut = "" })
		time.Sleep(10 * time.Second)
		one.has("to work on it by hand")
		one.resumes("uncordon")
		one.hand(one.Release, Succeeded, handReleased)
		one.has("")
	})
}

// While root asks for the lease, the machine hears of a job's lease that it had forgotten. Root's was never there, so
// resuming the job ends all of it.
func TestByHandAskedAndBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		n.set(func(n *network) { n.cut = n.all[1].name })
		time.AfterFunc(10*time.Second, func() {
			n.deliver(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: n.all[1].name, To: one.name,
				Lease: lease.Lease{ID: "old", Run: runner.RunID{Job: "k3s", Number: 1}, By: "root", Since: time.Now()}})
		})
		one.hand(one.Take, Deferred, "the machine does not have the lease: the agent is blocked by k3s #1, ")
		n.set(func(n *network) { n.cut = "" })
		one.resumes("uncordon")
		one.has("")
	})
}

// The lease's state names a member that has got a key that this machine does not know.
func TestOtherKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		two := n.all[1]
		one, err := keys.New(keys.Agent, "app01.example.com")
		if err != nil {
			t.Fatal(err)
		}
		own := keys.Hash{2}
		two.down()
		two.cfg.Keys = map[string]keys.Hash{one.Name: {1}, two.name: own}
		two.up()
		s, err := lease.Seal(lease.Message{Kind: lease.Ask, From: one.Name, To: two.name, ToKey: own}, one)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := two.Member().Open(s); err == nil {
			t.Error("it opened a message with a key that it does not know")
		}
		if s, err := two.Status(); err != nil || len(s.Lease.OtherKeys) != 1 || s.Lease.OtherKeys[0] != (OtherKey{one.Name, one.Hash(), false, time.Now()}) {
			t.Errorf("%+v, %v", s.Lease, err)
		}
		two.down()
		two.cfg.Keys = map[string]keys.Hash{one.Name: one.Hash(), two.name: {3}}
		two.up()
		two.Member().Open(s)
		if s, err := two.Status(); err != nil || len(s.Lease.OtherKeys) != 1 || s.Lease.OtherKeys[0] != (OtherKey{one.Name, own, true, time.Now()}) {
			t.Errorf("once two has another key: %+v, %v", s.Lease, err)
		}
	})
}
