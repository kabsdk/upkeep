package jobs

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// lastIsTheChange is a job whose last step with the lease changes the machine.
const lastIsTheChange = `  change:
    steps:
      - {name: drain, lease: true, run: [/drain]}
      - {name: patch, lease: true, run: [/patch], retry: {every: 30s, for: 1m}}
`

const manyFailures = 20

// pair is a group of two machines, of which the first is blocked by a job that failed at its step.
func pair(t *testing.T, job, step string, story func(t *testing.T, n *network, one, two *member)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2, lastIsTheChange)
		defer n.down()
		one, two := n.all[0], n.all[1]
		for range manyFailures {
			one.cmds.exits[step] = append(one.cmds.exits[step], 1)
		}
		id := one.start(job)
		one.Wait()
		if b := one.block(); b == nil || b.Run != id || b.Step != step {
			t.Fatalf("blocked: %+v", b)
		}
		one.has("for " + id.Title())
		story(t, n, one, two)
	})
}

// repaired is root repairing what made the machine's steps fail.
func (m *member) repaired() { m.cmds.set(func(f *fakeCommands) { clear(f.exits) }) }

// stops has root resume the job, and checks why that has not freed the machine.
func (m *member) stops(from, step string, why ...string) {
	m.t.Helper()
	ran := len(m.cmds.all)
	id := m.goOn(from)
	m.Wait()
	r, b := m.read(id), m.block()
	if r.Result != Blocked || b == nil || b.Run != id || b.Step != step {
		m.t.Fatalf("%s: %s; blocked: %+v", r.Result, r.reason(), b)
	}
	for _, w := range why {
		if !strings.Contains(r.reason(), w) {
			m.t.Errorf("got %s\nwant %s", r.reason(), w)
		}
	}
	if got := m.cmds.since(ran); got != "" && got != "peer app02=1" {
		m.t.Errorf("it ran %s", got)
	}
}

// Before a resumed job goes on, every other member says yes to the lease and passes its peer check, but not the shared checks: the service
// may lack just this machine.
func TestGroupResume(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, _ *network, one, two *member) {
		other := two.start("k3s")
		two.Wait()
		two.ended(other, Deferred, "step drain needs the lease, and app01.example.com has it since ", "pre-check")
		one.repaired()
		ran := len(one.cmds.all)
		one.events = nil
		one.resumes("")
		if got := one.cmds.since(ran); got != "peer app02 patch patch uncordon post-check shared" {
			t.Errorf("ran %s", got)
		}
		if want := "every other member says so"; strings.Count(one.told(), want) != 1 {
			t.Errorf("not asked once:\n%s", one.told())
		}
		one.has("")
		two.resumesNothing()
		two.start("k3s")
		two.Wait()
		two.has("")
	})
}

func (m *member) resumesNothing() {
	m.t.Helper()
	_, err := m.Resume("root", "", false, here)
	refuses(m.t, err, "the agent is not blocked")
}

// A member that is down for another reason keeps the resumed job from going on, and the machine stays blocked where it was.
func TestGroupResumePeerDown(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, _ *network, one, _ *member) {
		since := one.block().Since
		one.repaired()
		one.cmds.exits["peer app02"] = []int{1}
		one.stops("", "patch", "the peer check of app02.example.com")
		if !one.block().Since.Equal(since) {
			t.Errorf("blocked since %s", one.block().Since)
		}
		one.has("for k3s #1")
		one.resumes("")
	})
}

// The check that is wrong may be the group's own. It is repaired on every member while the blocked one has the lease, which nobody forgets.
func TestGroupResumeWithARepairedSharedCheck(t *testing.T) {
	guidetest.Says(t, "recover", "If the check is in the block group, resume only after every member has the new block. app01 keeps the lease meanwhile.")
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["shared"] = append([]int{0}, slices.Repeat([]int{1}, manyFailures)...)
		one.start("k3s")
		one.Wait()
		one.has("for k3s #1")
		repair := func(m *member) {
			m.down()
			m.cfg.Group.SharedCheck = agentconfig.Commands{{"/serves"}}
			m.up()
		}
		repair(one)
		one.stops("", "post-check", "the group block in the config of app02.example.com, or the key of a member in its list of machines, is not the same as here")
		repair(two)
		other := two.start("patch")
		two.Wait()
		two.ended(other, Deferred, "step patch needs the lease, and app01.example.com has it since ", "pre-check pre-check")
		one.resumes("")
		if !strings.Contains(one.told(), "step post-check: command 03, /serves") {
			t.Errorf("not the new check:\n%s", one.told())
		}
		one.has("")
	})
}

// Nobody can say whether another machine is down, so the job does not go on. The last step with the lease can, by its name.
func TestGroupResumeNobodyAnswers(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, n *network, one, two *member) {
		const alone = ". If this machine is well already and step post-check only looks at it, that step can run without them: sudo upkeep-agent resume --from-step post-check"
		one.repaired()
		two.down()
		one.stops("", "patch", "not every other member has said yes to the lease: app02.example.com did not answer", alone)
		one.stops("uncordon", "uncordon", alone)
		// Whoever comes next still reads what is to be repaired, once, and why it did not go on.
		if why := one.block().Why; !strings.HasPrefix(why, "it goes on with k3s #1, which had blocked the agent: step patch, try 5 in ") || strings.Count(why, ranNoStep) != 1 || strings.Count(why, alone) != 1 {
			t.Errorf("blocked: %s", why)
		}
		one.down()
		one.forget()
		one.up()
		if b := one.block(); b == nil || b.Step != "uncordon" || !strings.HasPrefix(b.Why, "it goes on with k3s #2"+ranNoStep+"not every other member has said yes to the lease: ") {
			t.Errorf("without agent.json: %+v", b)
		}

		n.set(func(n *network) { n.cut = one.name })
		_, err := one.Resume("root", "", false, here)
		refuses(t, err, "it needs the lease before it goes on, and "+noConnection+alone)

		ran := len(one.cmds.all)
		one.resumes("post-check")
		if got := one.cmds.since(ran); got != "post-check shared" {
			t.Errorf("ran %s", got)
		}
		if want := "from step post-check, asked for by kabs as root, without asking the other members of the group for the lease, and without the peer checks. It had stopped at step uncordon"; !strings.Contains(one.told(), want) {
			t.Errorf("got\n%s\nwant %s", one.told(), want)
		}
		n.set(func(n *network) { n.cut = "" })
		two.up()
		two.start("k3s")
		two.Wait()
		two.has("")
	})
}

// Files that are put back, or a snapshot with its memory, have the same boot ID. The other member has the lease by now.
func TestGroupResumeSnapshot(t *testing.T) {
	for _, job := range []string{"k3s", "change"} { // with change, patch is the last step with the lease
		t.Run(job, func(t *testing.T) {
			pair(t, job, "patch", func(t *testing.T, _ *network, one, two *member) {
				restore := one.keep()
				one.repaired()
				one.resumes("")
				two.cmds.takes = 10 * time.Minute
				other := two.start("k3s")
				time.Sleep(55 * time.Minute)
				two.has("for k3s #1")

				one.down()
				restore()
				one.up()
				time.Sleep(time.Minute)
				one.stops("", "patch", "another member has the lease now, and this machine had it before it booted or its group changed: app02.example.com has it since ",
					"Do not take this one down before that is over")
				two.Wait()
				if r := two.read(other); r.Result != Succeeded {
					t.Errorf("%s: %s", r.Result, r.reason())
				}
				one.resumes("")
			})
		})
	}
}

// The machine is restored to when a run blocked it, and has had the lease for another run of that job since. The step that its files name
// is an old one: the machine may be down for the later one's.
func TestGroupResumeOldStep(t *testing.T) {
	pair(t, "k3s", "post-check", func(t *testing.T, _ *network, one, _ *member) {
		restore := one.keep()
		one.repaired()
		one.resumes("")
		for range manyFailures {
			one.cmds.exits["patch"] = append(one.cmds.exits["patch"], 1)
		}
		one.start("k3s")
		one.Wait()
		one.has("for k3s #3")

		one.down()
		restore()
		one.boot = "restored"
		one.repaired()
		one.up()
		time.Sleep(time.Hour)
		one.has("for k3s #3")
		_, err := one.Resume("root", "", false, here)
		refuses(t, err, "blocked it, and the agent does not know from which step it can go on: the machine had the lease for it, or may have had it")
		one.resumes("drain")
		one.has("")
	})
}

// A snapshot from when the run stopped at its check. Since then root went on from an earlier step, and that run stopped too. Its lease has the
// name of the first run, and the machine is as the later one left it.
func TestGroupResumeSameName(t *testing.T) {
	for _, c := range []struct {
		name, boot string
		reminded   bool // another member has told the machine before root resumes
	}{{"snapshot with its memory", "one", false}, {"root is quick", "restored", false}, {"reminded", "restored", true}} {
		t.Run(c.name, func(t *testing.T) {
			pair(t, "k3s", "post-check", func(t *testing.T, n *network, one, two *member) {
				restore := one.keep()
				one.repaired()
				one.cmds.set(func(f *fakeCommands) { f.exits["patch"] = slices.Repeat([]int{1}, manyFailures) })
				one.goOn("drain")
				one.Wait()
				one.has("for k3s #1")

				one.down()
				restore()
				one.boot = c.boot
				one.repaired()
				if !c.reminded {
					two.down()
				}
				one.up()
				ran := len(one.cmds.all)
				if c.reminded {
					time.Sleep(time.Minute)
				} else {
					id := one.goOn("")
					time.Sleep(time.Second)
					two.up()
					one.Wait()
					if r := one.read(id); r.Result != Blocked || !strings.Contains(r.reason(), "another member says that it had the lease for k3s #1 since") {
						t.Errorf("%s: %s", r.Result, r.reason())
					}
				}
				if b := one.block(); b == nil || b.Step != "" || one.cmds.since(ran) != "" {
					t.Errorf("blocked: %+v; it ran %q", b, one.cmds.since(ran))
				}
				_, err := one.Resume("root", "", false, here)
				refuses(t, err, "k3s #1 blocked it, and the agent does not know from which step it can go on: ")
				one.resumes("drain")
				one.has("")
			})
		})
	}
}

// The step in a restored machine's files is an old one, and another member has said so. Without agent.json, the runs alone name it again.
func TestGroupResumeOldStepWithoutAgentFile(t *testing.T) {
	pair(t, "k3s", "post-check", func(t *testing.T, _ *network, one, _ *member) {
		restore := one.keep()
		one.repaired()
		one.resumes("")
		one.cmds.set(func(f *fakeCommands) { f.exits["patch"] = slices.Repeat([]int{1}, manyFailures) })
		one.start("k3s")
		one.Wait()

		one.down()
		restore()
		one.boot = "restored"
		one.repaired()
		one.up()
		time.Sleep(time.Hour)
		one.down()
		one.forget()
		one.up()
		if b := one.block(); b == nil || b.Step != "" || b.Why != hadForgotten || len(one.agent.Blocked) != 1 {
			t.Errorf("blocked: %+v", one.agent.Blocked)
		}
		one.has("for k3s #3")
		_, err := one.Resume("root", "", false, here)
		refuses(t, err, "blocked it, and the agent does not know from which step it can go on: "+hadForgotten)
		one.resumes("drain")
		one.has("")
	})
}

// The last step with the lease goes without the others because it only looks. A job's only step with the lease changes the machine.
func TestGroupResumeOnlyStep(t *testing.T) {
	pair(t, "unchecked", "patch", func(t *testing.T, n *network, one, two *member) {
		const alone = ". If this machine is well already, give job unchecked a last step that checks it, with lease: true and retry, after another step with the lease, in /etc/upkeep/agent.yaml. " +
			"That one can run without them: sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent && sudo upkeep-agent resume --from-step with its name"
		one.repaired()
		two.down()
		for i := range 2 {
			if i == 1 { // which makes no check of a job's only step
				one.down()
				one.cfg.Jobs["unchecked"].Steps[0].Retry = one.cfg.Jobs["k3s"].Steps[5].Retry
				one.up()
			}
			for _, from := range []string{"", "patch"} {
				one.stops(from, "patch", "not every other member has said yes to the lease: app02.example.com did not answer", alone)
			}
		}
		n.set(func(n *network) { n.cut = one.name })
		_, err := one.Resume("root", "patch", false, here)
		refuses(t, err, "it needs the lease before it goes on, and "+noConnection+alone)
		n.set(func(n *network) { n.cut = "" })

		one.down() // to do as it says
		one.cfg.Jobs["unchecked"].Steps = append(one.cfg.Jobs["unchecked"].Steps, one.cfg.Jobs["k3s"].Steps[5])
		one.up()
		one.resumes("post-check")
	})
}

// Another member reminds the machine of leases all the time while root resumes the job, also just as a resume begins. In real time, as a lock that
// two wait for stops the clock of a synctest.
func TestGroupResumeUnderReminders(t *testing.T) {
	n := newGroup(t, 2)
	one, two := n.all[0], n.all[1]
	one.cmds.takes = time.Millisecond
	one.cmds.exits["patch"] = slices.Repeat([]int{1}, 1000)
	one.start("patch")
	one.Wait()
	n.set(func(n *network) { n.how = func(lease.Message) []time.Duration { return nil } })
	one.down()
	one.boot = "another"
	one.up() // it asks for the lease again, and nobody answers
	stop, resumed := make(chan bool), make(chan bool)
	var reminders sync.WaitGroup
	reminders.Go(func() {
		for i := uint64(100); ; i++ {
			select {
			case <-stop:
				return
			default:
				one.Member().Receive(lease.Message{Kind: lease.Open, Block: one.cfg.GroupHash(), From: two.name, To: one.name,
					Lease: lease.Lease{ID: fmt.Sprint("old", i), Run: runner.RunID{Job: "patch", Number: i}, By: "root", Since: time.Now()}})
			}
		}
	})
	go func() {
		defer close(resumed)
		for range 100 {
			if _, err := one.Resume("root", "patch", false, here); err != nil {
				t.Error(err)
			}
			one.Wait()
		}
	}()
	select {
	case <-resumed:
	case <-time.After(30 * time.Second):
		panic("the agent does not answer any more") // with all that wait: nothing here could end them
	}
	close(stop)
	reminders.Wait()
	n.down()
}

// A power failure takes both down, just when the second one asks for the lease of the first, which is blocked. Each says that it has had the
// lease, so neither goes on before the other: root frees the one that is well, with its last step.
func TestGroupResumeAfterAPowerFailure(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, n *network, one, two *member) {
		n.set(func(n *network) { n.cut = one.name }) // the server is slow
		two.start("k3s")
		time.Sleep(20 * time.Second)
		one.down()
		two.down()
		n.set(func(n *network) { n.cut = "" })
		one.boot, two.boot = "after", "after"
		one.up()
		two.up()
		one.repaired()
		time.Sleep(48 * time.Hour)
		const alone = "sudo upkeep-agent resume --from-step post-check"
		one.stops("", "patch", "another member has the lease now", "app02.example.com has it since ", alone)
		_, err := two.Resume("root", "", false, here)
		refuses(t, err, "k3s #1 blocked it, and the agent does not know from which step it can go on: ")
		two.stops("drain", "drain", "another member has the lease now", "app01.example.com has it since ", alone)
		two.resumes("post-check")
		one.resumes("")
		other := two.start("k3s")
		two.Wait()
		if r := two.read(other); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		one.has("")
		two.has("")
	})
}

// The machine said yes to the lease of a member that has left the group since and may be down, and was then restored to that moment. Nobody
// knows of that lease any more but this machine, so the job does not go on before root has let it go (decision 43).
func TestGroupResumeWithANote(t *testing.T) {
	const why = "this machine said yes to the lease of app02.example.com since "
	const alone = "sudo upkeep-agent resume --from-step post-check"
	for _, left := range []int{1, 2} { // with another member, or as a single
		synctest.Test(t, func(t *testing.T) {
			n := newGroup(t, 3)
			defer n.down()
			one, two, three := n.all[0], n.all[1], n.all[2]
			two.hand(two.Take, Succeeded, handTaken)
			restore := one.keep()
			two.hand(two.Release, Succeeded, "the lease is over")
			one.cmds.exits["patch"] = slices.Repeat([]int{1}, manyFailures)
			one.start("k3s")
			one.Wait()
			one.down()
			two.down() // before it can say that its lease is over
			restore()
			one.repaired()
			one.up()
			time.Sleep(time.Minute) // the third member reminds it of its lease
			if b := one.block(); b == nil || b.Step != "" {
				t.Fatalf("blocked: %+v", b)
			}
			leaves := func() {
				for _, m := range []*member{one, three} {
					m.down()
					if g := *m.cfg.Group; left == 1 {
						g.Members = []string{one.name, three.name}
						m.cfg.Group = &g
					} else {
						m.alone()
					}
					m.up()
				}
			}

			// The other left the group while the resumed run was waiting for its answer.
			id := one.goOn("drain")
			ran := len(one.cmds.all)
			time.Sleep(20 * time.Second)
			leaves()
			one.Wait()
			r, b := one.read(id), one.block()
			if got := one.cmds.since(ran); r.Result != Blocked || b == nil || b.Run != id || !strings.Contains(r.reason(), why) || !strings.HasSuffix(r.reason(), alone) || got != "" {
				t.Errorf("%s: %s; blocked: %+v; it ran %q", r.Result, r.reason(), b, got)
			}

			_, err := one.Resume("root", "drain", false, here)
			refuses(t, err, "it needs the lease before it goes on, and "+why)
			refuses(t, err, alone)
			if _, err := one.Forget(two.name, "root"); err != nil {
				t.Fatal(err)
			}
			one.resumes("drain")
			one.has("")
		})
	}
}

// Root has done the patch by hand and names the reboot, and the other member does not answer. The reboot is still to come when it does.
func TestGroupResumeAtTheReboot(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, _ *network, one, two *member) {
		one.repaired()
		one.upFor = 100 * time.Hour
		two.down()
		one.stops("reboot", "reboot", "app02.example.com did not answer")
		if s, err := one.Status(); err != nil || s.Reboot == nil || s.Reboot.Step != "reboot" || time.Since(s.Reboot.Since) > time.Hour { // root's word for it holds until the machine has booted
			t.Errorf("%+v, %v", s.Reboot, err)
		}
		two.up()
		ran := len(one.cmds.all)
		id := one.goOn("")
		time.Sleep(10 * time.Second)
		if one.cmds.rebooted() != 1 {
			t.Fatalf("it did not reboot; ran %s", one.cmds.steps())
		}
		one.boots(time.Minute)
		one.Wait()
		if r, got := one.read(id), one.cmds.since(ran); r.Result != Succeeded || got != "peer app02 uncordon post-check shared" {
			t.Errorf("%s: %s; it ran %q", r.Result, r.reason(), got)
		}
	})
}

// The first command of a resumed run cannot start for a while, because the disk is full. By then the peer checks are old.
func TestGroupResumeOldChecks(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, _ *network, one, _ *member) {
		one.repaired()
		one.cmds.set(func(f *fakeCommands) { f.full = "patch" })
		ran := len(one.cmds.all)
		id := one.goOn("")
		time.Sleep(fresh + 30*time.Second)
		one.cmds.set(func(f *fakeCommands) { f.full = "" })
		one.Wait()
		if r, got := one.read(id), one.cmds.since(ran); r.Result != Succeeded || got != "peer app02 peer app02 patch patch uncordon post-check shared" {
			t.Errorf("%s: %s; it ran %q", r.Result, r.reason(), got)
		}
	})
}
