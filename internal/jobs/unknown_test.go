package jobs

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// What the agent does while it cannot tell whether something has begun. An OpenAI model found most of these in its review.

// Nobody can tell for long whether the machine goes down for the reboot. Once it is known that it does not, the agent asks again. If it
// never is, the agent is blocked after boot_timeout, with the lease.
func TestNobodyKnowsWhetherItReboots(t *testing.T) {
	for _, c := range []struct {
		name    string
		blind   int
		reboots int
	}{{"it stays up", 20, 2}, {"never", 1 << 30, 1}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cmds.exits["patch"] = []int{10}
				id := one.rebooting("patch")
				one.down()
				one.cmds.blind = c.blind
				one.up()
				time.Sleep(time.Minute)
				if s, err := one.Status(); err != nil || !one.Member().View().Held || s.Running == nil || !strings.Contains(s.Running.Stuck, "cannot tell yet whether it is on its way down") {
					t.Fatalf("%+v, %v", s, err)
				}
				if c.reboots > 1 {
					time.Sleep(45 * time.Second)
					one.untilAsked(2)
					one.boots(time.Minute)
					one.Wait()
					if r := one.read(id); r.Result != Succeeded {
						t.Errorf("%s: %s", r.Result, r.reason())
					}
					return
				}
				one.Wait()
				if r := one.read(id); r.Result != Blocked || !one.Member().View().Held || one.cmds.rebooted() != 1 {
					t.Errorf("%s: %s, %d reboots", r.Result, r.reason(), one.cmds.rebooted())
				}
			})
		})
	}
}

// If the shared check has to wait for long, the peer check before it runs again.
func TestChecksRunAgainAfterAWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.nth("peer app02", 1, func() { one.cmds.unread = 25 })
		one.cmds.set(func(f *fakeCommands) { f.exits["peer app02"] = []int{0, 1} })
		id := one.start("k3s")
		one.Wait()
		if r := one.read(id); r.Result != Deferred || strings.Contains(one.cmds.steps(), "drain") {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), one.cmds.steps())
		}
	})
}

// A service holds up the shutdown for minutes, and the agent restarts meanwhile. If it cannot tell whether the machine is on its way
// down, it keeps the lease, or the next member would go down too.
func TestShutdownTakesLong(t *testing.T) {
	for _, tc := range []struct {
		name         string
		observed     bool
		stable       time.Duration
		changeConfig bool
	}{
		{"visible_default", true, time.Minute, false},
		{"query_failed_default", false, time.Minute, false},
		{"query_failed_one_pass", false, 0, false},
		{"query_failed_new_limit", false, time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				// The group's last step with the lease has to pass for a minute by default, and the window for reboots ends at 00:01.
				for _, m := range n.all {
					m.down()
					for _, j := range m.cfg.Jobs {
						if _, end := j.LeaseSteps(); end > 0 && j.Steps[end-1].Retry != nil {
							j.Steps[end-1].Retry.Stable.Duration = tc.stable
						}
					}
					if m == one && !tc.changeConfig {
						m.cfg.RebootLimit.Window = "00:00-00:01"
					}
					m.up()
				}
				one.cmds.exits["patch"] = []int{10}
				first, second := make(chan time.Time, 1), make(chan time.Time, 1)
				one.cmds.starts = func(c *fakeCommand) {
					if c == nil {
						first <- time.Now()
					}
				}
				two.cmds.starts = func(c *fakeCommand) {
					if c == nil {
						second <- time.Now()
					}
				}
				time.Sleep(50 * time.Second)
				id := one.rebooting("patch")
				synctest.Wait()
				accepted := <-first
				one.has("for patch #1")
				one.down()
				time.Sleep(5 * time.Second) // normal window has just ended, original reboot still pending
				if tc.changeConfig {
					one.cfg.RebootLimit.Window = "02:00-03:00"
				}
				one.cmds.goingDown = true
				if !tc.observed {
					one.cmds.blind = 3
				}
				one.up()
				time.Sleep(tc.stable + 8*time.Second)
				other := two.start("reboot")
				select {
				case at := <-second:
					t.Errorf("second reboot requested %v after first accepted reboot, still on same boot: one=%q, lease released=%t, two holds lease=%t", at.Sub(accepted), one.read(id).Result, one.Member().View().Mine == nil, two.Member().View().Held)
				case <-time.After(10 * time.Second):
					if two.read(other).Result != Deferred || !one.Member().View().Held {
						t.Errorf("control did not keep lease")
					}
				}
			})
		})
	}
}

// A command that has not been started when the run is aborted is not started after that.
func TestAbortBeforeItsFolderCanBeRead(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "recover"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.unread = 100
				m.up()
				id := m.start("backup")
				time.Sleep(time.Second)
				if m.cmds.steps() != "" || !strings.Contains(m.told(), "folder cannot be read") {
					t.Fatal("did not stop before the command")
				}
				if err := m.Abort(t.Context(), id, "root"); err != nil {
					t.Fatal(err)
				}
				if m.read(id).AbortedBy != "root" {
					t.Fatal("abort not saved")
				}
				if restart {
					m.down()
				}
				m.cmds.set(func(f *fakeCommands) { f.unread = 0 })
				if restart {
					m.up()
				}
				m.Wait()
				m.down()
				if r := m.read(id); r.Result != Aborted || m.cmds.steps() != "" {
					t.Errorf("no command existed at acknowledged abort, later started %q, result=%q", m.cmds.steps(), r.Result)
				}
			})
		})
	}
}

// The agent was away for an hour, right before the patch. That its folder cannot be read at first does not say that the patch began.
func TestLateStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread int
	}{
		{"folder_readable", 0}, {"one_read_error", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.full = "patch"
				m.up()
				id := m.start("patch")
				time.Sleep(4 * time.Second)
				m.down()
				if r := m.read(id); !r.Running || r.Command != 3 || m.cmds.steps() != "pre-check pre-check" {
					t.Fatal("wrong stop")
				}
				time.Sleep(time.Hour)
				m.cmds.full, m.cmds.unread = "", tc.unread
				m.up()
				m.Wait()
				m.down()
				if r := m.read(id); r.Result != Deferred || strings.Contains(m.cmds.steps(), "patch") {
					t.Errorf("after 1h offline, got %q with steps %q, expected deferral before patch", r.Result, m.cmds.steps())
				}
			})
		})
	}
}

// The checks before the patch are old once the run's folder can be read again.
func TestFolderUnreadableForLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("patch")
		time.Sleep(1500 * time.Millisecond)
		m.cmds.set(func(f *fakeCommands) { f.unread = 200 })
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Deferred || strings.Contains(m.cmds.steps(), "patch") {
			t.Errorf("folder unreadable for 1000s, ran %q, result=%q", m.cmds.steps(), r.Result)
		}
	})
}

// So are the peer checks, if the agent restarts.
func TestChecksPeerOnRestart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread int
	}{
		{"folder_readable", 0}, {"one_read_error", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cmds.full = "patch"
				one.cmds.exits["peer app02"] = []int{0, 1}
				id := one.start("patch")
				time.Sleep(7 * time.Second)
				one.down()
				if one.cmds.steps() != "pre-check pre-check peer app02 shared" {
					t.Fatalf("wrong stop: %s", one.cmds.steps())
				}
				time.Sleep(2 * time.Minute)
				one.cmds.full, one.cmds.unread = "", tc.unread
				one.up()
				one.Wait()
				if r := one.read(id); r.Result != Deferred || strings.Contains(one.cmds.steps(), "patch") {
					t.Errorf("after 2m away, got %q with steps %q, expected another peer check and no patch", r.Result, one.cmds.steps())
				}
			})
		})
	}
}

// An agent that restarts while the machine goes down does not give it the whole boot_timeout again.
func TestRebootTimeIsntStartedAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.rebooting("reboot")
		limit := m.cfg.RebootLimit.BootTimeout.Duration
		for range 2 {
			time.Sleep(limit - time.Minute)
			m.down()
			m.cmds.goingDown = true
			m.up()
		}
		time.Sleep(3 * time.Minute)
		elapsed := time.Since(m.read(id).Began)
		m.down()
		if r := m.read(id); r.Result != Blocked || m.cmds.rebooted() != 1 {
			t.Errorf("reboot requested once, after %v still on same boot, result=%q (limit %v)", elapsed.Round(time.Second), r.Result, limit)
		}
	})
}

// The shared checks are those of the config that the agent has when they run, also if it restarts while they run.
func TestNewSharedCheckMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		a, b := n.all[0], n.all[1]
		id := a.start("k3s")
		time.Sleep(7500 * time.Millisecond)
		synctest.Wait()
		if steps := a.cmds.steps(); !strings.HasSuffix(steps, "uncordon post-check") {
			t.Fatalf("expected the job's own check to run, saw %s", steps)
		}
		a.down()
		a.cfg.Group.SharedCheck = append(a.cfg.Group.SharedCheck, agentconfig.Command{"/added-check"})
		a.cmds.set(func(f *fakeCommands) {
			f.starts = func(c *fakeCommand) {
				if c != nil && c.Argv[0] == "/added-check" {
					c.exit.Code = 1
				}
			}
		})
		a.up()
		a.Wait()
		r := a.read(id)
		var commands []string
		a.cmds.set(func(f *fakeCommands) {
			for _, c := range f.all {
				if c.Step == "post-check" {
					commands = append(commands, c.Argv[0])
				}
			}
		})
		if r.Result != Blocked || !a.Member().View().Held || !slices.Contains(commands, "/added-check") {
			t.Errorf("checks %v, job %s, lease held %t; want /added-check to block release", commands, r.Result, a.Member().View().Held)
		}
		// Confirm that both peers agree on the new checks before the next job.
		b.down()
		b.cfg.Group.SharedCheck = append(b.cfg.Group.SharedCheck, agentconfig.Command{"/added-check"})
		b.up()
		second := b.start("patch")
		b.Wait()
		if r := b.read(second); r.Result != Deferred {
			t.Errorf("next member %s, ran %s; expected deferred", r.Result, b.cmds.steps())
		}
	})
}

// A single is put in a group during its last step with the lease: the group's shared check has to pass too before the lease is over.
func TestJoinsDuringTheLastStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		a, b := n.all[0], n.all[1]
		a.down()
		g := a.cfg.Group
		a.alone()
		a.up()
		id := a.start("patch")
		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		if steps := a.cmds.steps(); steps != "pre-check pre-check patch post-check" {
			t.Fatal(steps)
		}
		a.down()
		a.cfg.Group = g
		a.cmds.set(func(f *fakeCommands) { f.exits["shared"] = []int{1, 1, 1, 1, 1} })
		a.up()
		time.Sleep(100 * time.Millisecond)
		a.has("for patch #1") // the other member has granted the new lease
		a.Wait()
		if r := a.read(id); r.Result != Blocked || !a.Member().View().Held {
			t.Errorf("joining member %s, lease held %t, ran %s; expected blocked after failing /shared", r.Result, a.Member().View().Held, a.cmds.steps())
		}
		next := b.start("patch")
		b.Wait()
		if r := b.read(next); r.Result != Deferred {
			t.Errorf("next member %s, ran %s; expected deferred", r.Result, b.cmds.steps())
		}
	})
}

// The first command with the lease was never started, and its peer is down since. The checks run again, also if the folder cannot be
// read at first.
func TestRestartBeforeTheFirstLeaseCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread int
	}{{"control", 0}, {"read-error", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				a, b := n.all[0], n.all[1]
				a.cmds.set(func(f *fakeCommands) { f.full = "drain" })
				id := a.start("k3s")
				time.Sleep(6 * time.Second)
				a.down()
				if steps := a.cmds.steps(); steps != "pre-check peer app02 shared" {
					t.Fatal(steps)
				}
				if r := a.read(id); !r.Running || !r.Held {
					t.Fatal("command not recorded")
				}
				b.down()
				time.Sleep(2 * time.Minute)
				a.cmds.set(func(f *fakeCommands) {
					f.full = ""
					f.unread = tc.unread
					f.exits["peer app02"] = []int{1}
				})
				a.up()
				a.Wait()
				if r := a.read(id); r.Result != Deferred || strings.Contains(a.cmds.steps(), " drain") {
					t.Errorf("peer offline, first command never started before restart: %s, ran %s; expected fresh peer check and deferral", r.Result, a.cmds.steps())
				}
			})
		})
	}
}

// A single joined a group before that command. Nobody has said yes to its lease.
func TestJoinsBeforeTheFirstLeaseCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread int
	}{{"control", 0}, {"read-error", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				a, b := n.all[0], n.all[1]
				a.down()
				g := a.cfg.Group
				a.alone()
				a.up()
				a.cmds.set(func(f *fakeCommands) { f.full = "drain" })
				id := a.start("k3s")
				time.Sleep(4 * time.Second)
				a.down()
				if steps := a.cmds.steps(); steps != "pre-check" {
					t.Fatal(steps)
				}
				if r := a.read(id); !r.Running || !r.Held {
					t.Fatal("command not recorded")
				}
				b.down()
				a.cfg.Group = g
				a.cmds.set(func(f *fakeCommands) {
					f.full = ""
					f.unread = tc.unread
					f.exits["peer app02"] = []int{1}
				})
				a.up()
				time.Sleep(500 * time.Millisecond)
				if v := a.Member().View(); !v.Again || v.Held {
					t.Fatal("expected to be waiting for the silent peer")
				}
				a.Wait()
				if r := a.read(id); r.Result != Deferred || strings.Contains(a.cmds.steps(), " drain") {
					t.Errorf("peer never granted the lease: %s, ran %s; expected deferral before drain", r.Result, a.cmds.steps())
				}
			})
		})
	}
}

// The peer goes down while the run's folder cannot be read, after the checks have passed.
func TestFolderUnreadableAfterTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		a, b := n.all[0], n.all[1]
		a.nth("shared", 1, func() { a.cmds.unread = 25 }) // 25 * 5 seconds
		id := a.start("k3s")
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if steps := a.cmds.steps(); steps != "pre-check peer app02 shared" {
			t.Fatal(steps)
		}
		b.down()
		// app02 is out of service. The check would catch this if repeated.
		// Model the protected drain as taking app01 out of service.
		a.cmds.set(func(f *fakeCommands) {
			f.exits["peer app02"] = []int{1}
			f.starts = func(c *fakeCommand) {
				if c != nil && c.name == "drain" && b.off {
					t.Errorf("app01 began drain with app02 still offline")
				}
			}
		})
		a.Wait()
		r := a.read(id)
		if r.Result != Deferred || strings.Contains(a.cmds.steps(), " drain") {
			t.Errorf("peer offline while waiting, after %s: %s, ran %s; expected to repeat checks and defer", r.Ended.Sub(r.Started), r.Result, a.cmds.steps())
		}
	})
}

// The same when the first command of that check had not been started: the step begins as any other.
func TestNewSharedCheckBeforeTheStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.cmds.full = "post-check"
		id := one.start("k3s")
		time.Sleep(20 * time.Second)
		one.down()
		if r := one.read(id); !r.Running || r.Step != r.Plan.LeaseTo-1 {
			t.Fatalf("it is at %+v", r)
		}
		one.cfg.Group.SharedCheck = append(one.cfg.Group.SharedCheck, agentconfig.Command{"/added-check"})
		one.cmds.full = ""
		one.up()
		one.Wait()
		r := one.read(id)
		added := slices.ContainsFunc(one.cmds.all, func(c *fakeCommand) bool { return c.Argv[0] == "/added-check" })
		if last := r.Steps[r.Plan.LeaseTo-1]; r.Result != Succeeded || last.Started.IsZero() || last.Tries != 1 || !added {
			t.Errorf("%s: %+v: %s, with the added check: %v", r.Result, last, one.cmds.steps(), added)
		}
	})
}
