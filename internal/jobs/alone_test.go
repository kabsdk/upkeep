package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// alone takes a machine out of its group, as its owner does when the others are gone for good. Its agent is stopped.
func (m *member) alone() { m.cfg.Group = nil }

// The machine goes down with the lease of a group of two, the other one is gone for good, and the owner makes this one a
// single before its run goes on. Nobody is left to ask, so it has the lease.
func TestGroupLeftAlone(t *testing.T) {
	for _, away := range []time.Duration{time.Minute, 3 * time.Hour} {
		t.Run(away.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cmds.exits["patch"] = []int{10}
				id := one.rebooting("patch")
				n.all[1].down()
				one.boots(away)
				time.Sleep(10 * time.Second)
				one.has("again for patch #1")
				one.down()
				one.alone()
				one.up()
				began := time.Now()
				one.Wait()
				one.ended(id, Succeeded, "", "pre-check pre-check peer app02 shared patch=10 peer app02 post-check")
				if took := time.Since(began); took > 10*time.Second {
					t.Errorf("it took %s", took)
				}
				one.has("")
			})
		})
	}
}

// A lease that root took stays until root ends it, also if the machine is in no group any more. The agent says so.
func TestByHandLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.hand(one.Take, Succeeded, handTaken)
		one.down()
		one.alone()
		one.up()
		_, err := one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and root has it since 2000-01-01 ")
		refuses(t, err, "When the machine is well again: sudo upkeep-agent lease release")
		if s, err := one.Status(); err != nil || s.Lease == nil || s.Lease.Mine == nil || s.Lease.Group != "" {
			t.Errorf("the status says %+v, %v", s.Lease, err)
		}
		one.hand(one.Release, Succeeded, handReleased)
		if s, err := one.Status(); err != nil || s.Lease != nil {
			t.Errorf("the status still says %+v, %v", s.Lease, err)
		}
		one.start("k3s")
		one.Wait()
	})
}

// An agent from before lease.json has unblocked the machine, and has left that file as it was.
func TestLeaseOfAnOlderAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.down()
		one.alone()
		one.up()
		one.cmds.exits["post-check"] = []int{1, 1, 1, 1, 1, 1, 1, 1}
		id := one.start("k3s")
		one.Wait()
		one.has("for k3s #1")
		if r := one.read(id); r.Result != Blocked {
			t.Fatalf("%s: %s", r.Result, r.reason())
		}
		file := filepath.Join(one.dir, "lease.json")
		old, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, unblock := range []bool{false, true} {
			if unblock {
				one.cmds.set(func(f *fakeCommands) { f.exits = map[string][]int{} })
				if _, err := one.Unblock("root", here); err != nil {
					t.Fatal(err)
				}
				one.Wait()
			}
			one.down()
			if err := os.WriteFile(file, old, 0o600); err != nil {
				t.Fatal(err)
			}
			one.up()
			if b := one.block(); (b == nil) != unblock {
				t.Errorf("unblocked: %t, and the block is %+v", unblock, b)
			}
		}
		one.has("")
	})
}

// The owner makes this machine a single while the other member has the lease that it said yes to. That one may be down in
// the middle of its run, so no job that needs the lease runs here until root says that it is gone for good (decision 43).
func TestLeftAloneWithANote(t *testing.T) {
	const why = "this machine said yes to the lease of app02.example.com since 2000-01-01 "
	const then = ", to work on it by hand, asked for by kabs as root, and has not heard that it is over, and app02.example.com is not in the " +
		"group's members any more. It may be down in the middle of its run, and this machine waits until it says that it is over. If it cannot, " +
		"put it back in the group, or if it will never come back: sudo upkeep-agent lease forget app02.example.com"
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		two.hand(two.Take, Succeeded, handTaken)
		two.down()
		one.down()
		one.alone()
		one.up()
		_, err := one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and "+why)
		refuses(t, err, then)
		if a := one.Requested(1, one.boot, "k3s", "kabs"); a.Run.Number != 0 || !strings.HasPrefix(a.Refused, "k3s needs the lease, and "+why) {
			t.Errorf("the server's request got %+v", a) // the same start
		}
		if no := one.State().NoLease; !strings.HasPrefix(no, why) {
			t.Errorf("the server hears %q", no)
		}
		s, err := one.Status()
		if err != nil || s.Lease == nil || s.Lease.Group != "" || len(s.Lease.Dropped) != 1 || s.Lease.Dropped[0].Member != two.name {
			t.Errorf("the status says %+v, %v", s.Lease, err)
		}
		if g := one.Gauges(); len(g.Noted) != 1 || g.Noted[0].Member != two.name {
			t.Errorf("the metrics say %+v", g.Noted)
		}
		backup := one.start("backup") // it needs no lease
		one.Wait()
		one.ended(backup, Succeeded, "", "dump copy")

		said, err := one.Forget("app03.example.com", "root") // no mistake: as run on each member
		if want := "this machine has noted no lease of app03.example.com, so there is nothing to forget. It has noted the lease of " +
			"app02.example.com"; err != nil || said != want {
			t.Errorf("%q, %v", said, err)
		}
		said, err = one.Forget(two.name, "root")
		if err != nil || !strings.HasPrefix(said, "this machine has forgotten that app02.example.com has the lease since 2000-01-01 ") ||
			strings.Contains(said, "still a member") {
			t.Errorf("%q, %v", said, err)
		}
		if s, err := one.Status(); err != nil || s.Lease != nil {
			t.Errorf("the status still says %+v, %v", s.Lease, err)
		}
		k3s := one.start("k3s")
		one.Wait()
		if r := one.read(k3s); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// A run that began before the owner made the machine a single goes on after the agent's restart, and is Deferred at its
// first step with the lease.
func TestLeftAloneWithANoteMidRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		two.hand(two.Take, Succeeded, handTaken)
		one.cmds.takes = 10 * time.Second
		id := one.start("k3s")
		time.Sleep(5 * time.Second) // in its pre-check
		one.down()
		one.alone()
		one.up()
		one.Wait()
		one.ended(id, Deferred, "step drain needs the lease, and this machine said yes to the lease of app02.example.com since ", "pre-check")
		one.has("")
	})
}

// Root may forget the lease of one that is still a member, before taking it out of the group. It is asked all the same.
func TestForgetAMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		two.hand(two.Take, Succeeded, handTaken)
		two.down()
		said, err := one.Forget(two.name, "root")
		if err != nil || !strings.HasSuffix(said, ". app02.example.com is still a member, so nobody gets the lease while it does not answer") {
			t.Errorf("%q, %v", said, err)
		}
		id := one.start("k3s")
		one.Wait()
		one.ended(id, Deferred, "step drain needs the lease, and app02.example.com did not answer", "pre-check")
	})
}

// A group of three loses the member that has the lease: the owner takes it out of members on the other two. Neither goes
// down until root on each has said that it is gone for good (decision 43).
// A member that is taken out while it has the lease, and cannot be reached, still has the others among its members. When its
// lease is over, it says so, and they go on without root.
func TestTakenOutWhileItHasTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two, three := n.all[0], n.all[1], n.all[2]
		three.hand(three.Take, Succeeded, handTaken)
		three.down()
		g := *one.cfg.Group
		g.Members = []string{one.name, two.name}
		for _, m := range []*member{one, two} {
			m.down()
			m.cfg.Group = &g
			m.up()
		}
		_, err := one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and this machine said yes to the lease of app03.example.com since 2000-01-01 ")

		three.up()
		three.hand(three.Release, Succeeded, handReleased)
		time.Sleep(time.Second)
		id := one.start("k3s")
		one.Wait()
		if r := one.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

func TestGroupMemberTakenOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 3)
		defer n.down()
		one, two, three := n.all[0], n.all[1], n.all[2]
		three.hand(three.Take, Succeeded, handTaken)
		three.down()
		g := *one.cfg.Group
		g.Members = []string{one.name, two.name}
		for _, m := range []*member{one, two} {
			m.down()
			m.cfg.Group = &g
			m.up()
		}
		const noted = "this machine said yes to the lease of app03.example.com since 2000-01-01 "
		_, err := one.Take("root", here)
		refuses(t, err, noted)
		_, err = one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and "+noted)

		if _, err := one.Forget(three.name, "root"); err != nil {
			t.Fatal(err)
		}
		id := one.start("k3s")
		one.Wait()
		one.ended(id, Deferred, "step drain needs the lease, and app02.example.com has not heard whether the lease that app03.example.com got to work on "+
			"it by hand is over", "pre-check")
		if _, err := two.Forget(three.name, "root"); err != nil {
			t.Fatal(err)
		}
		id = one.start("k3s")
		one.Wait()
		if r := one.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// joinsLater gives the agent a single's config, in which the job has only its first steps and no closing check, and says what it had.
func (m *member) joinsLater(job string, steps int) (grouped *agentconfig.Config) {
	m.t.Helper()
	grouped = m.cfg
	m.down()
	m.cfg = testConfig(m.t)
	j := m.cfg.Jobs[job]
	j.Steps = j.Steps[:steps]
	m.cfg.Jobs = map[string]*agentconfig.Job{job: j}
	if j.ClosingCheck() >= 0 {
		m.t.Fatalf("job %s has a closing check", job)
	}
	m.up()
	return grouped
}

// A single joins a group in the middle of a run whose job had no closing check. Before its first command with the lease the run
// is Deferred. After it the machine keeps the lease, until the check that the job has by now has passed: the next member would go down
// while nobody knows whether this one is well.
func TestJoinsWithoutAClosingCheck(t *testing.T) {
	for _, c := range []struct {
		name, job string
		steps     int           // how many of the job's steps the single's config has
		after     time.Duration // how long after its start the agent gets the config with the group
		abort     bool
		as        Result
		why, ran  string
	}{
		{"before the lease", "patch", 2, 500 * time.Millisecond, false, Deferred, "step patch needs the lease, and " + noCheck, "pre-check pre-check"},
		{"with the machine down", "patch", 2, 2500 * time.Millisecond, false, Blocked, "nothing checked the machine: " + noCheck, "pre-check pre-check patch"},
		{"aborted in its last step with the lease", "move", 3, 2500 * time.Millisecond, true, Blocked, "aborted by root; then nothing checked the machine: " + noCheck, "away look back"},
		{"aborted with the machine down", "move", 3, 1500 * time.Millisecond, true, Blocked, "aborted by root; then nothing checked the machine: " + noCheck, "away look stopped back"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				grouped := one.joinsLater(c.job, c.steps)
				id := one.start(c.job)
				time.Sleep(c.after)
				one.down()
				one.cfg = grouped
				one.up()
				if c.abort {
					if err := one.Abort(t.Context(), id, "root"); err != nil {
						t.Fatal(err)
					}
				}
				one.Wait()
				one.ended(id, c.as, c.why, c.ran)
				if c.as == Deferred {
					one.has("")
				} else {
					one.has("for " + id.Title())
					two.start("patch")
					two.Wait()
					if steps := two.cmds.steps(); steps != "pre-check pre-check" {
						t.Errorf("the other one ran %s meanwhile", steps)
					}
					if _, err := one.Unblock("root", here); err != nil {
						t.Fatal(err)
					}
					one.Wait()
					if s, err := one.Status(); err != nil || len(s.Blocked) > 0 {
						t.Errorf("after its check has passed: %+v, %v", s.Blocked, err)
					}
					one.has("")
				}
				two.start("patch")
				two.Wait()
				if steps := two.cmds.steps(); !strings.HasSuffix(steps, " patch post-check shared") {
					t.Errorf("the other one ran %s in the end", steps)
				}
			})
		})
	}
}

// The same before the first command with the lease could start, as the disk was full: the step has done nothing, so nothing is put back.
func TestJoinsBeforeItsCommandStarts(t *testing.T) {
	for _, c := range []struct {
		job, first, ran string
		steps           int
	}{{"move", "away", "", 3}, {"pg", "failover", "pre-check", 5}} {
		t.Run(c.job, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				grouped := one.joinsLater(c.job, c.steps)
				one.cmds.set(func(f *fakeCommands) { f.full = c.first })
				id := one.start(c.job)
				time.Sleep(8 * time.Second)
				one.down()
				one.cfg = grouped
				one.cmds.set(func(f *fakeCommands) { f.full = "" })
				one.up()
				one.Wait()
				one.ended(id, Deferred, "step "+c.first+" needs the lease, and "+noCheck, c.ran)
				one.has("")
			})
		})
	}
}

// In a group, unblock does not end the lease unchecked: the job in the new config may have no closing check either, as no step of it has
// the lease. Once it has one, that runs.
func TestUnblockNeedsACheckInAGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		grouped := one.joinsLater("patch", 2)
		job := grouped.Jobs["patch"]
		without := *job
		without.Steps = nil
		for _, s := range job.Steps[:2] {
			s := *s
			s.Lease = new(bool)
			without.Steps = append(without.Steps, &s)
		}
		grouped.Jobs["patch"] = &without
		id := one.start("patch")
		time.Sleep(2500 * time.Millisecond)
		one.down()
		one.cfg = grouped
		one.up()
		one.Wait()
		one.ended(id, Blocked, "nothing checked the machine: "+noCheck, "pre-check pre-check patch")
		_, err := one.Unblock("root", here)
		refuses(t, err, "it was blocked by patch #1, which had the lease or may have had it, and job patch has no closing check in the config that the agent runs with")
		refuses(t, err, "Give the job a last step that checks the machine, with lease: true")
		one.has("for patch #1")
		one.down()
		grouped.Jobs["patch"] = job
		one.up()
		if _, err := one.Unblock("root", here); err != nil {
			t.Fatal(err)
		}
		one.Wait()
		one.has("")
		two.start("patch")
		two.Wait()
	})
}
