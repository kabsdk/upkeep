package jobs

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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

// Nobody can say whether another machine is down, so the job does not go on. The last step with the lease can, by its name.
func TestGroupResumeNobodyAnswers(t *testing.T) {
	pair(t, "k3s", "patch", func(t *testing.T, n *network, one, two *member) {
		const alone = ". If this machine is well already, its last step with the lease can run without them: sudo upkeep-agent resume --from-step post-check"
		one.repaired()
		two.down()
		one.stops("", "patch", "not every other member has said yes to the lease: app02.example.com did not answer", alone)
		one.stops("uncordon", "uncordon", alone)

		n.set(func(n *network) { n.cut = one.name })
		_, err := one.Resume("root", "", false, here)
		refuses(t, err, "it needs the lease before it goes on, and "+noConnection+alone)

		ran := len(one.cmds.all)
		one.resumes("post-check")
		if got := one.cmds.since(ran); got != "post-check shared" {
			t.Errorf("ran %s", got)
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
