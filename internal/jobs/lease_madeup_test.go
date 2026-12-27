package jobs

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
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

// asks has a member ask another one about a lease that this one never had, for the first run of a job.
func (n *network) asks(from, to *member, id, job string) {
	n.deliver(lease.Message{Kind: lease.Open, Block: to.cfg.GroupHash(), From: from.name, To: to.name,
		Lease: lease.Lease{ID: id, Run: runner.RunID{Job: job, Number: 1}, By: "root", Since: time.Now()}})
}

// without takes a member out of the others' configs and lists.
func (n *network) without(gone *member) {
	for _, m := range n.all {
		if m == gone {
			continue
		}
		m.down()
		g := *m.cfg.Group
		g.Members = slices.DeleteFunc(slices.Clone(g.Members), func(o string) bool { return o == gone.name })
		m.cfg.Group = &g
		m.up()
	}
	if !gone.off {
		gone.down()
	}
}

// changes gives a member's config other jobs, once its agent starts again.
func (m *member) changes(how func(jobs map[string]*agentconfig.Job)) {
	c := *m.cfg
	c.Jobs = maps.Clone(c.Jobs)
	how(c.Jobs)
	m.cfg = &c
}

// forgets has root end a member's stray block, and checks how what they are told begins, and what else it has.
func (m *member) forgets(told string, also ...string) {
	m.t.Helper()
	said, err := m.Forget(m.name, "kabs as root")
	if err != nil || !strings.HasPrefix(said, told) || slices.ContainsFunc(also, func(x string) bool { return !strings.Contains(said, x) }) {
		m.t.Errorf("%q, %v, want %q", said, err, append(also, told))
	}
}

// patchOneByOne checks that nothing blocks the members any more: each has the lease for its job, one after the other.
func patchOneByOne(t *testing.T, all ...*member) {
	t.Helper()
	for _, m := range all {
		id := m.start("k3s")
		m.Wait()
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s: %s", m.name, r.Result, r.reason())
		}
	}
}

func forgetsItself(m *member) string { return "sudo upkeep-agent lease forget " + m.name }

// Somebody has broken into a member, which asks about leases that never were, for jobs that this machine does not have or that never need
// the lease. However many they are, they block it once, and root ends that with one command, which the refusals name.
func TestMadeUpJobsBlockOnce(t *testing.T) {
	for name, silent := range map[string]bool{"it answers as it should": false, "it answers nothing": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 3)
				defer n.down()
				one, two, three := n.all[0], n.all[1], n.all[2]
				if silent {
					three.down()
				}
				for i := range 500 {
					n.asks(three, one, fmt.Sprintf("neverwas%d", i), fmt.Sprintf("made-up-%d", i))
				}
				n.asks(three, one, "neverwas", "backup") // it is in the config, and has no step with the lease
				time.Sleep(10 * time.Second)
				s, err := one.Status()
				if err != nil || len(s.Blocked) != 1 {
					t.Errorf("%d blocks, %v", len(s.Blocked), err)
				}
				if info, err := os.Stat(filepath.Join(one.dir, "agent.json")); err != nil || info.Size() > 4<<10 {
					t.Errorf("agent.json has %d bytes, %v", info.Size(), err)
				}
				if told := strings.Count(one.told(), ": blocked: "); told != 1 {
					t.Errorf("it told of %d blocks", told)
				}
				end := forgetsItself(one)
				_, err = one.Start("k3s", "root", false, here)
				refuses(t, err, end)
				_, err = one.Resume("root", "", false, here)
				refuses(t, err, end)
				if silent { // the machine is not sure of the lease until it is out of the group
					_, err = one.Take("root", here)
					refuses(t, err, "this machine had the lease")
					n.without(three)
					time.Sleep(10 * time.Second)
				}
				_, err = one.Take("root", here)
				refuses(t, err, end)
				_, err = one.Release("root", here)
				refuses(t, err, end)
				if one.block() == nil {
					t.Fatal("the block has ended without root")
				}
				one.forgets("this machine has forgotten that it had the lease for made-up-0 #1, and for the others that it was told of, the last: ", ". That lease is over, and another member can have it")
				if b := one.block(); b != nil {
					t.Errorf("still blocked by %s: %s", b.Run.Title(), b.Why)
				}
				one.has("")
				one.forgets("no other member has told this machine")
				patchOneByOne(t, two, one)
			})
		})
	}
}

// The machine is rebuilt while a job has the lease, and the config that the deployment brings it back with does not have that job any more. The
// lease was real, so the machine keeps it, also when it boots, and nobody else goes down, until root has looked. Then it goes on for all.
func TestForgottenLeaseOfAJobThatLeft(t *testing.T) {
	for name, gone := range map[string]func(map[string]*agentconfig.Job){
		"the config has no such job":      func(jobs map[string]*agentconfig.Job) { delete(jobs, "pg") },
		"the job does not need the lease": func(jobs map[string]*agentconfig.Job) { jobs["pg"] = jobs["backup"] },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				one.start("pg")
				time.Sleep(3500 * time.Millisecond)
				one.has("for pg #1")
				one.down()
				if err := os.RemoveAll(one.dir); err != nil {
					t.Fatal(err)
				}
				one.boot = "another"
				one.changes(gone)
				one.up()
				time.Sleep(6 * time.Minute)
				for range 2 {
					one.has("for pg #1")
					if b := one.block(); b == nil || !strings.Contains(b.Why, "app02.example.com says so") || !strings.Contains(b.Then(), forgetsItself(one)) {
						t.Fatalf("blocked: %+v", b)
					}
					id := two.start("k3s")
					two.Wait()
					if r := two.read(id); r.Result != Deferred {
						t.Errorf("nobody has looked at app01, and app02 got the lease: %s", r.Result)
					}
					one.boots(time.Minute)
					time.Sleep(10 * time.Second)
				}
				n.asks(two, one, "neverwas", "made-up") // that is no other block, and changes nothing about the first
				time.Sleep(10 * time.Second)
				if b := one.block(); b == nil || b.Run.Job != "pg" {
					t.Errorf("blocked: %+v", b)
				}
				one.forgets("this machine has forgotten that it had the lease for pg #1. That lease is over, and another member can have it")
				patchOneByOne(t, two, one)
			})
		})
	}
}

// Of the machine's files only lease.json is left, and the job has left the config: nobody told of that lease, and root ends it with the same command.
func TestOnlyLeaseLeftOfAJobThatLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.start("pg")
		time.Sleep(3500 * time.Millisecond)
		one.has("for pg #1")
		one.down()
		one.deletes("agent.json")
		one.deletes("runs")
		one.changes(func(jobs map[string]*agentconfig.Job) { delete(jobs, "pg") })
		one.up()
		for range 2 { // the second time it is in agent.json
			time.Sleep(10 * time.Second)
			b := one.block()
			if b == nil || b.Why != "the machine has the lease for it, and there is no such run" || strings.Contains(b.Then(), "broken into") {
				t.Fatalf("blocked: %+v", b)
			}
			_, err := one.Start("k3s", "root", false, here)
			refuses(t, err, forgetsItself(one))
			one.boots(time.Minute)
		}
		one.forgets("this machine has forgotten that it had the lease for pg #1. That lease is over, and another member can have it")
		patchOneByOne(t, two, one)
	})
}

// The machine was restored while root had the lease, and an honest member says so after a broken one has made up another. What root says of the
// made-up one ends the block, and not their own lease.
func TestForgetKeepsRootsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two, three := n.all[0], n.all[1], n.all[2]
		three.down() // so the machine asks for the lease, and has not got it
		n.asks(three, one, "neverwas", "made-up")
		time.Sleep(10 * time.Second)
		n.asks(two, one, "roots", lease.JobByHand)
		time.Sleep(10 * time.Second)
		one.forgets("this machine has forgotten that it had the lease for made-up #1. Root still has the lease, until sudo upkeep-agent lease release")
		if b := one.block(); b != nil {
			t.Errorf("still blocked by %s: %s", b.Run.Title(), b.Why)
		}
		one.has("again to work on it by hand")
	})
}

// agent.json of before has as many blocks as another member has made up, with a real one of a job that has left the config among them, and one of a
// job that failed. The agent makes one of them that root can end, and the machine keeps the lease until the job that failed has been resumed as well.
// Which of the two goes first does not matter. The block says how many there were and that somebody may have broken into a member, and the log has each.
func TestManyBlocksFromBefore(t *testing.T) {
	why := hadLease + "does not know how that ended: it was rebuilt, restored from a backup, or went down while it asked for the lease"
	for _, c := range []struct {
		name  string
		block func(i int) Block
	}{
		{"0.1.0", func(int) Block { return Block{Why: strings.Replace(why, " not know", "n\u0027t know", 1)} }},
		{"0.1.0, forgotten", func(int) Block { return Block{Why: hadForgotten} }},
		{"an ID with each", func(i int) Block { return Block{Why: why, Lease: fmt.Sprintf("neverwas%d", i)} }},
	} {
		for _, first := range []string{"resume", "forget"} {
			t.Run(c.name+", first "+first, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n := newGroup(t, 2)
					defer n.down()
					one, two := n.all[0], n.all[1]
					one.cmds.exits["post-check"] = slices.Repeat([]int{1}, 20)
					failed := one.start("k3s")
					one.Wait()
					if r := one.read(failed); r.Result != Blocked {
						t.Fatalf("%s: %s", r.Result, r.reason())
					}
					one.cmds.set(func(f *fakeCommands) { clear(f.exits) })
					one.down()
					state := one.agent
					var all []Block
					for i := range 500 {
						b := c.block(i)
						b.Run, b.Since = runner.RunID{Job: fmt.Sprintf("made-up-%d", i), Number: 1}, time.Now()
						if i == 100 {
							b.Run.Job = "gone"
						}
						all = append(all, b)
					}
					state.Blocked = slices.Concat(all[:250], state.Blocked, all[250:])
					if err := durable.WriteJSON(filepath.Join(one.dir, "agent.json"), state); err != nil {
						t.Fatal(err)
					}
					var log bytes.Buffer
					one.logs = &log
					one.up()
					one.logs = io.Discard
					time.Sleep(10 * time.Second)
					s, err := one.Status()
					last := ". Times that it was told of others: 499. Its log has each, and the last: made-up-495 #1, made-up-496 #1, made-up-497 #1, made-up-498 #1, made-up-499 #1"
					if err != nil || len(s.Blocked) != 2 || !strings.HasSuffix(s.Blocked[0].Why, last) || s.Blocked[0].Forget != one.name || s.Blocked[1].Run != failed || s.Blocked[1].Forget != "" {
						t.Fatalf("%v, blocked: %+v", err, s.Blocked)
					}
					if then := s.Blocked[0].Then(); !strings.Contains(then, "somebody may have broken into another member, and nothing here says which") || !strings.Contains(then, "Its log may name a job that you know.") {
						t.Error(then)
					}
					if !strings.Contains(log.String(), "gone #1 blocks the agent together with") {
						t.Error("the log does not have each")
					}
					_, err = one.Take("root", here)
					refuses(t, err, forgetsItself(one))
					if first == "forget" {
						one.forgets("this machine has forgotten that it had the lease for made-up-0 #1, and for the others that it was told of, the last: ", "made-up-499 #1. k3s #1 still blocks the agent: ")
						one.has("for k3s #1")
						one.resumes("")
					} else {
						id := one.goOn("")
						one.Wait()
						if r := one.read(id); r.Result != Succeeded || !strings.Contains(one.told(), "made-up-0 #1 still blocks the agent: ") {
							t.Errorf("%s: %s\n%s", r.Result, r.reason(), one.told())
						}
						other := two.start("k3s")
						two.Wait()
						if r := two.read(other); r.Result != Deferred {
							t.Errorf("nobody has looked at app01, and app02 got the lease: %s", r.Result)
						}
						one.forgets("this machine has forgotten that it had the lease for made-up-0 #1, and for the others that it was told of, the last: ", "made-up-499 #1. That lease is over, ")
					}
					one.has("")
					patchOneByOne(t, two, one)
				})
			})
		}
	}
}

// Root's word ends nothing but a stray block: not the lease of a job that can be resumed, nor of one that is running, nor root's own.
func TestForgetOwnLeaseOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		nothing := "no other member has told this machine of a lease that no job in its config can have had, so there is nothing to forget"
		one.forgets(nothing)

		one.cmds.exits["post-check"] = slices.Repeat([]int{1}, 20)
		one.start("k3s")
		time.Sleep(5500 * time.Millisecond)
		one.has("for k3s #1")
		_, err := one.Forget(one.name, "root")
		refuses(t, err, "it is running k3s #1")
		one.Wait()
		one.forgets(nothing + ". k3s #1 still blocks the agent: ")
		one.has("for k3s #1")
		one.repaired()
		one.resumes("")

		one.hand(one.Take, Succeeded, handTaken)
		one.forgets(nothing + ". Root still has the lease, until sudo upkeep-agent lease release")
		one.has("to work on it by hand")
		one.hand(one.Release, Succeeded, handReleased)
		patchOneByOne(t, two)
	})
}

// The disk is full when root ends the block. Whichever of the two files cannot be written, the block stays and says so, for as long as it takes,
// and root asks again.
func TestForgetOwnLeaseOnFullDisk(t *testing.T) {
	for file, c := range map[string]struct {
		told string
		gets Result // app02, meanwhile
	}{
		"lease.json": {"nothing has ended, ", Deferred},
		"agent.json": {"the block has not ended, ", Succeeded}, // root has said that the lease is over
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted: %t", file, restarted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n := newGroup(t, 2)
					defer n.down()
					one, two := n.all[0], n.all[1]
					n.asks(two, one, "neverwas", "made-up")
					time.Sleep(10 * time.Second)
					synctest.Wait()
					one.fills(file)
					if said, err := one.Forget(one.name, "root"); err == nil || !strings.HasPrefix(err.Error(), c.told) || !strings.HasSuffix(err.Error(), "Once it can, run this again") {
						t.Errorf("%s cannot be written, and root is told: %q, %v", file, said, err)
					}
					id := two.start("k3s")
					two.Wait()
					if r := two.read(id); r.Result != c.gets {
						t.Errorf("app02: %s, want %s", r.Result, c.gets)
					}
					if restarted {
						one.down()
						one.up()
					} else {
						one.room()
					}
					time.Sleep(24 * time.Hour)
					if one.block() == nil {
						t.Fatal("the block has ended without root")
					}
					one.forgets("this machine has forgotten that it had the lease for made-up #1. That lease is over, ")
					one.has("")
					patchOneByOne(t, two, one)
				})
			})
		}
	}
}

// whenOver is a connection on which something happens once the machine says that its lease is over.
type whenOver struct {
	lease.Wire
	then func()
}

func (w whenOver) Send(m lease.Message) {
	if m.Kind == lease.Over {
		w.then()
	}
	w.Wire.Send(m)
}

// Another member tells of one more lease just when root's word has ended the first. The machine has that one now, so the block stays.
func TestToldAgainWhileForgetting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two, three := n.all[0], n.all[1], n.all[2]
		one.down()
		one.wire = whenOver{one.wire, sync.OnceFunc(func() { n.asks(three, one, "neverwas2", "made-up-2") })}
		one.up()
		n.asks(three, one, "neverwas", "made-up")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		_, err := one.Forget(one.name, "root")
		refuses(t, err, "told of such a lease again just now")
		time.Sleep(10 * time.Second)
		one.has("for made-up-2 #1")
		if b := one.block(); b == nil || !strings.HasSuffix(b.Why, ": made-up-2 #1 by app03.example.com") {
			t.Fatalf("blocked: %+v", b)
		}
		one.forgets("this machine has forgotten that it had the lease for made-up #1, ")
		one.has("")
		patchOneByOne(t, two, one)
	})
}

// The same just before root's word ends the first: the machine keeps the lease for the second one, and nobody can get it in between.
func TestToldAgainBeforeForgetting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, three := n.all[0], n.all[2]
		three.down() // so the machine asks for the lease, and has not got it
		n.asks(three, one, "neverwas", "made-up")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		waits := func(what string) { // until that waits for the engine's lock, as synctest does not see
			for all := make([]byte, 1<<20); !slices.ContainsFunc(strings.Split(string(all[:runtime.Stack(all, true)]), "\n\n"), func(g string) bool {
				return strings.Contains(g, "[sync.Mutex.Lock") && strings.Contains(g, what)
			}); {
				runtime.Gosched()
			}
		}
		said := make(chan error)
		one.Engine.mu.Lock()
		go func() { _, err := one.Forget(one.name, "root"); said <- err }()
		waits(".forgetOwn(")
		go n.asks(three, one, "neverwas2", "made-up-2")
		waits(".blockFor(")
		one.Engine.mu.Unlock()
		refuses(t, <-said, "told of such a lease again just now")
		one.has("again for made-up-2 #1")
	})
}

// The machine lost its files in the middle of a job that its config does not have any more. Before an honest member can say so, a broken one tells
// of leases that never were, and of more after that. Whoever looks at the block, and root at the end of it, can see the real one.
func TestRealLeaseAmongMadeUpOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two, three := n.all[0], n.all[1], n.all[2]
		one.start("pg")
		time.Sleep(3500 * time.Millisecond)
		one.has("for pg #1")
		one.down()
		if err := os.RemoveAll(one.dir); err != nil {
			t.Fatal(err)
		}
		one.boot = "another"
		one.changes(func(jobs map[string]*agentconfig.Job) { delete(jobs, "pg") })
		three.down() // what it says from now on is not its agent's
		var log bytes.Buffer
		one.logs = &log
		one.up()
		n.asks(three, one, "neverwas", "made-up")
		time.Sleep(6 * time.Minute)
		two.down()
		for i := range 500 {
			n.asks(three, one, fmt.Sprintf("neverwas%d", i), fmt.Sprintf("made-up-%d", i))
		}
		time.Sleep(10 * time.Second)
		if b := one.block(); b == nil || b.Run.Job != "made-up" || !strings.Contains(b.Why, "pg #1 by app02.example.com") {
			t.Errorf("blocked: %+v", b)
		}
		synctest.Wait()
		if !strings.Contains(log.String(), "this machine had the lease for pg #1, or may have had it, and does not know how that ended. app02.example.com says so") {
			t.Error("the log does not say who told of pg #1")
		}
		one.forgets("this machine has forgotten that it had the lease for made-up #1, ", "pg #1 by app02.example.com")
	})
}

// The block says who told of it only if one is known, and that nobody knows if there are several. One from the machine's own files has nobody.
func TestBlockNamesOnlyWhoSaidSo(t *testing.T) {
	const known, unknown = "somebody may have broken into the member that says so", "somebody may have broken into another member, and nothing here says which"
	also := toldAlso + "7" + lastOnes
	for why, want := range map[string]string{
		hadLease + "doesn\u0027t know how that ended":                                   "",
		"the machine has the lease for it, and there is no such run":                    "",
		hadLease + "does not know how that ended" + also + "pg #1":                      unknown,
		hadLease + "does not know how that ended. app02.example.com says so":            known,
		hadLease + "does not know how that ended" + also + "pg #1 by app02.example.com": known,
		hadForgotten: unknown,
	} {
		then := Block{Run: runner.RunID{Job: "gone", Number: 1}, Why: why, Forget: "app01.example.com"}.Then()
		if !strings.Contains(then, want) || strings.Contains(then, "broken into") != (want != "") || !strings.HasSuffix(then, "run on app01.example.com, as root: sudo upkeep-agent lease forget app01.example.com") {
			t.Errorf("%s: %s", why, then)
		}
	}
}
