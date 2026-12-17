package jobs

import (
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// rebooting starts a job on a machine that may reboot, and waits until the agent has asked for that.
func (m *machine) rebooting(job string) runner.RunID {
	m.t.Helper()
	m.upFor = 100 * time.Hour
	id := m.start(job)
	m.untilAsked(1)
	return id
}

func (m *machine) untilAsked(times int) {
	m.t.Helper()
	for range 100 {
		time.Sleep(100 * time.Millisecond)
		m.cmds.mu.Lock()
		asked := m.cmds.reboots
		m.cmds.mu.Unlock()
		if asked == times {
			return
		}
	}
	m.t.Fatalf("it hasn't asked for the reboot %d times:\n%s", times, m.told())
}

// boots is the machine going down, and coming back after a while.
func (m *machine) boots(away time.Duration) {
	m.t.Helper()
	m.down()
	time.Sleep(away)
	m.boot += "+"
	m.up()
}

func (m *machine) pending() *PendingReboot {
	m.t.Helper()
	s, err := m.Status()
	if err != nil {
		m.t.Fatal(err)
	}
	return s.Reboot
}

// The agent asks for the reboot, and carries on after the boot with the steps after it.
func TestReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["patch"] = []int{0, 10}
		m.up()
		id := m.rebooting("k3s")
		if r := m.read(id); !r.Running || r.Plan.Steps[r.Step].Name != "reboot" || r.BootID != "one" || !r.Held {
			t.Errorf("it is written down as %+v", r)
		}
		refuses(t, m.Abort(t.Context(), id, "root"), "k3s #1 is past its point of no return, step patch")
		m.boots(90 * time.Second)
		m.Wait()
		r := m.read(id)
		if r.Result != Succeeded || r.Why != "" || r.Held || r.BootID != "one+" || m.cmds.steps() != "pre-check drain patch patch=10 uncordon post-check" || m.cmds.reboots != 1 {
			t.Errorf("%s: %s: %s, %d reboots", r.Result, r.Why, m.cmds.steps(), m.cmds.reboots)
		}
		_, told, _ := strings.Cut(m.told(), "step patch passed in 2s\n")
		want := `k3s-1: step reboot: the machine reboots now, because step patch asked for it. The run goes on after the boot
k3s-1: the agent is back after a reboot
k3s-1: step reboot: the machine was back after 1m30s
k3s-1: step uncordon: command 05, /uncordon
`
		if !strings.HasPrefix(told, want) {
			t.Errorf("it told\n%s\nwant\n%s", told, want)
		}
		if p := m.pending(); p != nil {
			t.Errorf("it has rebooted, and still needs to: %+v", p)
		}
		m.down()
	})
}

// A boot that took long is a warning. The closing check says whether the machine is well (decision 30).
func TestSlowBoot(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			id := m.rebooting("reboot")
			if !healthy {
				m.cmds.exits["post-check"] = []int{1, 1}
			}
			m.boots(40 * time.Minute)
			m.Wait()
			m.down()
			r, end := m.read(id), m.events[len(m.events)-1].Text
			if healthy && (r.Result != Succeeded || !strings.HasSuffix(end, ", with a warning at step reboot")) || !healthy && r.Result != Blocked {
				t.Errorf("healthy %v: %s: %s", healthy, r.Result, end)
			}
			if want := "step reboot: warning: the machine was away for 40m, and reboot_limit.boot_timeout is 15m"; !strings.Contains(m.told(), want) {
				t.Errorf("it told\n%s", m.told())
			}
		})
	}
}

// The agent goes down after it has written down that it reboots, and nobody knows whether it has asked.
func TestRebootAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.rebooting("reboot")
		m.down()
		m.upFor = 0 // whatever the limit says by now: the machine may be on its way down
		m.up()
		m.untilAsked(2)
		m.boots(time.Minute)
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || r.Steps[1].Tries != 2 {
			t.Errorf("%s: %s: %+v", r.Result, r.Why, r.Steps[1])
		}
	})
	// A machine whose boot ID never changes, such as some containers, doesn't reboot for ever.
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.rebooting("reboot")
		for n := 2; n <= maxReboots; n++ {
			m.down()
			m.up()
			m.untilAsked(n)
		}
		m.down()
		m.up()
		m.Wait()
		defer m.down()
		if r := m.read(id); r.Result != Blocked || m.cmds.reboots != maxReboots ||
			!strings.Contains(r.Why, "the agent has asked for the reboot 3 times, and the machine's boot ID is still the same") {
			t.Errorf("%s: %s, %d reboots", r.Result, r.Why, m.cmds.reboots)
		}
	})
}

// The machine goes down by itself right after the agent has written down that it reboots it. That is as good.
func TestRebootedBeforeItAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.rebooting("reboot")
		m.cmds.set(func(f *fakeCommands) { f.reboots = 0 })
		m.boots(time.Minute)
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || m.cmds.reboots != 0 {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
	})
}

// The agent asked for the reboot, and the machine is still up long after. It may be half shut down.
func TestStillUp(t *testing.T) {
	for _, unsure := range []error{nil, errors.New("systemd didn't answer")} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{10}
			m.cmds.unsure = unsure
			m.up()
			id := m.rebooting("patch")
			time.Sleep(14 * time.Minute)
			if r := m.read(id); r.Result != "" {
				t.Errorf("after 14 minutes: %s: %s", r.Result, r.Why)
			}
			m.Wait()
			defer m.down()
			if r := m.read(id); r.Result != Blocked || m.cmds.steps() != "pre-check pre-check patch=10" || r.Why != "step reboot: the agent asked for the reboot, and "+
				"the machine is still up after 15m, its reboot_limit.boot_timeout; a reboot is still needed: step patch asked for it" {
				t.Errorf("%s: %s: %s", r.Result, r.Why, m.cmds.steps())
			}
			if told := strings.Contains(m.told(), "it waits for the reboot, though nobody knows whether it comes: systemd didn't answer"); told != (unsure != nil) {
				t.Errorf("it told\n%s", m.told())
			}
			if p := m.pending(); p == nil || p.Step != "patch" {
				t.Errorf("pending: %+v", p)
			}
		})
	}
}

// A reboot that doesn't happen is the agent's until the machine reboots, and no later run hides it (decision 29).
func TestPendingReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		run := func(job string, exit int) Run {
			t.Helper()
			m.cmds.set(func(f *fakeCommands) { f.exits["patch"], f.exits["dump"] = []int{exit}, []int{exit} })
			id := m.start(job)
			m.Wait()
			return m.read(id)
		}
		restart := func() {
			m.down()
			m.up()
		}
		is := func(step string) {
			t.Helper()
			if p := m.pending(); p == nil || p.Run.String() != "patch-1" || p.Step != step || p.BootID != m.boot || p.Since.IsZero() {
				t.Errorf("pending: %+v", p)
			}
		}
		const limit = "; not rebooted: the machine has been up for 1h, and reboot_limit.min_uptime is 2h"
		m.up()
		defer func() { m.down() }()
		if r := run("patch", 10); r.Result != RebootPending || r.Why != "a reboot is still needed: step patch asked for it"+limit {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
		is("patch")
		restart()
		is("patch")
		if r := run("patch", 0); r.Result != RebootPending || r.Why != "a reboot is still needed: step patch of patch #1 asked for it"+limit {
			t.Errorf("nothing new: %s: %s", r.Result, r.Why)
		}
		if r := run("patch", 11); r.Result != RebootPending ||
			r.Why != "step patch: command 03, /patch: exit code 11 (nothing to do); a reboot is still needed: step patch of patch #1 asked for it, and the run ended before its reboot step" {
			t.Errorf("nothing to do: %s: %s", r.Result, r.Why)
		}
		if r := run("patch", 12); r.Result != Deferred || strings.Contains(r.Why, "reboot") {
			t.Errorf("not now: %s: %s", r.Result, r.Why)
		}
		if r := run("backup", 0); r.Result != Succeeded || r.Why != "" {
			t.Errorf("a job without a reboot step: %s: %s", r.Result, r.Why)
		}
		run("patch", 10) // it asks again
		is("patch")
		// Without agent.json, the last runs say so.
		m.down()
		if err := os.Remove(m.agentFile()); err != nil {
			t.Fatal(err)
		}
		m.up()
		is("patch")
		if m.cmds.reboots != 0 {
			t.Errorf("%d reboots", m.cmds.reboots)
		}

		// Now it may. The reboot is for the one that asked first, and then it has happened.
		m.cmds.set(func(f *fakeCommands) { f.exits["patch"] = nil })
		m.rebooting("patch")
		if want := "step reboot: the machine reboots now, because step patch of patch #1 asked for it."; !strings.Contains(m.told(), want) {
			t.Errorf("it told\n%s", m.told())
		}
		m.boots(time.Minute)
		m.Wait()
		if p := m.pending(); p != nil {
			t.Errorf("pending: %+v", p)
		}
		if r := run("patch", 0); r.Result != Succeeded {
			t.Errorf("after the reboot: %s: %s", r.Result, r.Why)
		}
	})
}

// Whoever rebooted the machine, the reboot isn't pending any more, also if nothing ran meanwhile.
func TestRebootedBySomebody(t *testing.T) {
	for _, lost := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{10}
			m.up()
			m.start("patch")
			m.Wait()
			m.down()
			if lost {
				if err := os.Remove(m.agentFile()); err != nil {
					t.Fatal(err)
				}
			}
			m.boot = "two"
			m.up()
			defer m.down()
			if p := m.pending(); p != nil {
				t.Errorf("without agent.json %v: pending: %+v", lost, p)
			}
			id := m.start("patch")
			m.Wait()
			if r := m.read(id); r.Result != Succeeded {
				t.Errorf("without agent.json %v: %s: %s", lost, r.Result, r.Why)
			}
		})
	}
}

// What keeps the machine from rebooting only skips the reboot.
func TestNotRebooted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.upFor = 100 * time.Hour
		m.cmds.staysUp = errors.New("RPM keeps the machine from shutting down")
		m.up()
		defer m.down()
		id := m.start("reboot")
		m.Wait()
		if r := m.read(id); r.Result != RebootPending || m.cmds.steps() != "pre-check post-check" || m.cmds.reboots != 1 ||
			r.Why != "a reboot is still needed: step reboot asked for it; not rebooted: RPM keeps the machine from shutting down" || r.Steps[1].Commands != 0 {
			t.Errorf("%s: %s: %s", r.Result, r.Why, m.cmds.steps())
		}
	})
	// The window closes while the disk is full.
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		now := time.Now().Local()
		m.cfg.RebootLimit.MinUptime.Duration = 0
		m.cfg.RebootLimit.Window = now.Format("15:04") + "-" + now.Add(5*time.Minute).Format("15:04")
		m.cmds.exits["patch"] = []int{10}
		m.cmds.takes = 30 * time.Second
		m.up()
		defer m.down()
		id := m.start("patch")
		time.Sleep(80 * time.Second)
		room := m.full(m.runFile(id))
		time.Sleep(10 * time.Minute)
		room()
		m.Wait()
		if r := m.read(id); r.Result != RebootPending || m.cmds.reboots != 0 || !strings.Contains(r.Why, "; not rebooted: it is ") || m.cmds.steps() != "pre-check pre-check patch=10 post-check" {
			t.Errorf("%s: %s: %s, %d reboots", r.Result, r.Why, m.cmds.steps(), m.cmds.reboots)
		}
	})
}

// Root may ignore the limit for one run (decision 30).
func TestIgnoreLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer func() { m.down() }()
		_, err := m.Start("backup", "kabs as root", true, here)
		refuses(t, err, "backup has no reboot step, so there is no reboot limit to ignore")
		id, err := m.Start("reboot", "kabs as root", true, here)
		if err != nil {
			t.Fatal(err)
		}
		m.untilAsked(1)
		if want := "reboot-1: started, asked for by kabs as root, ignoring the reboot limit\n"; !strings.HasPrefix(m.told(), want) {
			t.Errorf("it told\n%s", m.told())
		}
		m.boots(time.Minute)
		m.Wait()
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
		id = m.start("reboot")
		m.Wait()
		if r := m.read(id); r.Result != RebootPending || m.cmds.reboots != 1 {
			t.Errorf("the next one ignored it too: %s: %s", r.Result, r.Why)
		}
	})
}

// Since its last command the machine has come into a group, whose lease it hasn't got.
func TestRebootInAGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("reboot")
		time.Sleep(500 * time.Millisecond)
		m.down()
		m.upFor, m.cfg = 100*time.Hour, testConfig(t)
		m.cfg.Group = &agentconfig.Group{Name: "app", Members: []string{"app01.example.com", "app02.example.com"}}
		m.up()
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Deferred || m.cmds.reboots != 0 {
			t.Errorf("%s: %s, %d reboots", r.Result, r.Why, m.cmds.reboots)
		}
	})
}
