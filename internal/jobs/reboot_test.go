package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	m.t.Fatalf("it has not asked for the reboot %d times:\n%s", times, m.told())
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
		refuses(t, m.Abort(t.Context(), id, "root"), "k3s #1 has begun its first step with the lease, drain")
		m.boots(90 * time.Second)
		m.Wait()
		r := m.read(id)
		if r.Result != Succeeded || r.reason() != "" || r.Held || r.BootID != "one+" || m.cmds.steps() != "pre-check drain patch patch=10 uncordon post-check" || m.cmds.reboots != 1 {
			t.Errorf("%s: %s: %s, %d reboots", r.Result, r.reason(), m.cmds.steps(), m.cmds.reboots)
		}
		_, told, _ := strings.Cut(m.told(), "step patch passed in 2s\n")
		want := `k3s-1: step reboot: the agent asks systemd to reboot the machine, because step patch asked for it. The run goes on after the boot
k3s-1: an abort is refused: k3s #1 has begun its first step with the lease, drain: the machine may be half changed, so the run goes on to its end
k3s-1: the agent is back after a reboot
k3s-1: step reboot: the machine was back after 1m30s
k3s-1: step uncordon: command 05, /uncordon
`
		if !strings.HasPrefix(told, want) {
			t.Errorf("it told\n%s\nwant\n%s", told, want)
		}
		for _, v := range m.events {
			if v.Reboots != strings.HasPrefix(v.Text, "step reboot: the agent asks systemd") {
				t.Errorf("%+v", v)
			}
		}
		if p := m.pending(); p != nil {
			t.Errorf("it has rebooted, and still needs to: %+v", p)
		}
		m.down()
	})
}

// A boot that took long is a warning. The step after it says whether the machine is well (decision 30).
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
		m.up()
		m.untilAsked(2)
		m.boots(time.Minute)
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || r.Steps[1].Tries != 2 {
			t.Errorf("%s: %s: %+v", r.Result, r.reason(), r.Steps[1])
		}
	})
	// A shutdown that has begun goes on, however often the agent restarts and whatever the limit says by now.
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.rebooting("reboot")
		m.upFor, m.cmds.goingDown = 0, true
		for range maxReboots + 1 {
			m.down()
			m.up()
			time.Sleep(time.Second)
		}
		m.boots(time.Minute)
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || r.Steps[1].Tries != 1 || m.cmds.reboots != 1 {
			t.Errorf("%s: %s: %+v, %d reboots", r.Result, r.reason(), r.Steps[1], m.cmds.reboots)
		}
	})
	// A machine whose boot ID never changes, such as some containers, does not reboot for ever.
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
			!strings.Contains(r.reason(), "the agent has asked for the reboot 3 times, and the machine's boot ID is still the same") {
			t.Errorf("%s: %s, %d reboots", r.Result, r.reason(), m.cmds.reboots)
		}
	})
}

// The agent comes back on a machine that has not rebooted, and the reboot may not begin any more.
func TestNoRebootAgain(t *testing.T) {
	for _, c := range []struct {
		name, job  string
		away       time.Duration
		meanwhile  func(m *machine)
		as         Result
		why, steps string
	}{
		{"the window has closed", "patch", 8 * time.Hour, func(*machine) {}, RebootPending,
			"a reboot is still needed: step patch asked for it; not rebooted: it is ", "pre-check pre-check patch=10 post-check"},
		// Decision 28: nothing has changed yet, and the pre-check is old.
		{"the checks are old", "reboot", 8 * time.Hour, func(m *machine) { m.cfg.RebootLimit.Window = "" }, Deferred,
			"held up for 8h in all because the agent was away; its checks are old by now, so step reboot is not started until the job runs again; " +
				"a reboot is still needed: step reboot asked for it, and the run ended before its reboot step", "pre-check"},
		{"it is in a group by now", "reboot", time.Minute, func(m *machine) {
			m.cfg.Group = &agentconfig.Group{Name: "app", Members: []string{"app01.example.com", "app02.example.com"}}
		}, Deferred, "step reboot needs the lease, and " + noConnection + "; ", "pre-check"},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			now := time.Now().UTC()
			m.cfg.RebootLimit.Window = now.Format("15:04") + "-" + now.Add(time.Hour).Format("15:04")
			m.cmds.exits["patch"] = []int{10}
			m.up()
			id := m.rebooting(c.job)
			m.down()
			time.Sleep(c.away)
			c.meanwhile(m)
			m.up()
			m.Wait()
			defer m.down()
			if r := m.read(id); r.Result != c.as || !strings.HasPrefix(r.reason(), c.why) || m.cmds.steps() != c.steps || m.cmds.reboots != 1 {
				t.Errorf("%s: %s: %s: %s, %d reboots", c.name, r.Result, r.reason(), m.cmds.steps(), m.cmds.reboots)
			}
			if p := m.pending(); p == nil {
				t.Errorf("%s: no reboot is pending", c.name)
			}
		})
	}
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
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// The agent asked for the reboot, and the machine is still up long after. It may be half shut down.
func TestStillUp(t *testing.T) {
	for _, unsure := range []error{nil, errors.New("systemd did not answer")} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{10}
			m.cmds.unsure = unsure
			m.up()
			id := m.rebooting("patch")
			time.Sleep(14 * time.Minute)
			if r := m.read(id); r.Result != "" {
				t.Errorf("after 14 minutes: %s: %s", r.Result, r.reason())
			}
			s, err := m.Status()
			if err != nil || s.Running == nil {
				t.Fatalf("after 14 minutes: %+v, %v", s, err)
			}
			stuck := s.Running.Stuck
			m.Wait()
			defer m.down()
			if r := m.read(id); r.Result != Blocked || m.cmds.steps() != "pre-check pre-check patch=10" || r.reason() != "step reboot: the agent asked for the reboot, and "+
				"the machine is still up after 15m, its reboot_limit.boot_timeout; a reboot is still needed: step patch asked for it" {
				t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
			} else if took := r.Ended.Sub(r.Started); took > 16*time.Minute {
				t.Errorf("it waited for %s", took)
			}
			_, waits, _ := strings.Cut(stuck, "the agent is blocked")
			if want := map[bool]string{false: "", true: "; nobody knows whether it comes: systemd did not answer"}[unsure != nil]; waits != want ||
				!strings.HasPrefix(stuck, "it waits for the machine to reboot; if that is still up after 15m, ") {
				t.Errorf("status says %q", stuck)
			}
			if s, err := m.Status(); err != nil || s.Running != nil || m.stuck != "" {
				t.Errorf("it still waits: %+v, %q, %v", s.Running, m.stuck, err)
			}
			if told := strings.Contains(m.told(), "it waits for the reboot, though nobody knows whether it comes: systemd did not answer"); told != (unsure != nil) {
				t.Errorf("it told\n%s", m.told())
			}
			if p := m.pending(); p == nil || p.Step != "patch" {
				t.Errorf("pending: %+v", p)
			}
		})
	}
}

// A reboot that does not happen is the agent's until the machine reboots, and no later run hides it (decision 29).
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
		if r := run("patch", 10); r.Result != RebootPending || r.reason() != "a reboot is still needed: step patch asked for it"+limit {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		is("patch")
		restart()
		is("patch")
		if r := run("patch", 0); r.Result != RebootPending || r.reason() != "a reboot is still needed: step patch of patch #1 asked for it"+limit {
			t.Errorf("nothing new: %s: %s", r.Result, r.reason())
		}
		for code, want := range map[int]string{
			11: "reboot pending: step pre-check: command 01, /pre-check a: exit code 11 (nothing to do); a reboot is still needed: step patch of patch #1 asked for it, and the run ended before its reboot step",
			12: "deferred: step pre-check: command 01, /pre-check a: exit code 12 (not now)",
		} {
			m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{code} })
			if r := run("patch", 0); string(r.Result)+": "+r.reason() != want {
				t.Errorf("%s: %s", r.Result, r.reason())
			}
		}
		if r := run("backup", 0); r.Result != Succeeded || r.reason() != "" {
			t.Errorf("a job without a reboot step: %s: %s", r.Result, r.reason())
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
		if want := "step reboot: the agent asks systemd to reboot the machine, because step patch of patch #1 asked for it."; !strings.Contains(m.told(), want) {
			t.Errorf("it told\n%s", m.told())
		}
		id, _ := m.Current()
		m.boots(time.Minute)
		m.Wait()
		if p := m.pending(); p != nil {
			t.Errorf("pending: %+v", p)
		}
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("the run that rebooted: %s: %s", r.Result, r.reason())
		}
		if r := run("patch", 0); r.Result != Succeeded {
			t.Errorf("after the reboot: %s: %s", r.Result, r.reason())
		}
	})
}

// Whoever rebooted the machine, the reboot is not pending any more, also if nothing ran meanwhile.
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
			last := func() LastRun {
				s, err := m.Status()
				if err != nil {
					t.Fatal(err)
				}
				return s.Jobs[slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "patch" })]
			}
			if l := last(); l.Result != RebootPending || !l.Rebooted {
				t.Errorf("without agent.json %v: the last run says %+v", lost, l)
			}
			id := m.start("patch")
			m.Wait()
			if r := m.read(id); r.Result != Succeeded {
				t.Errorf("without agent.json %v: %s: %s", lost, r.Result, r.reason())
			}
			m.boots(time.Minute)
			if l := last(); l.Rebooted {
				t.Errorf("without agent.json %v: a run that needed no reboot says %+v", lost, l)
			}
		})
	}
}

// A run that blocked the agent may have needed one too. Once the machine has rebooted, nothing says so any more.
func TestBlockedAndRebooted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["pre-check"], m.cmds.exits["patch"] = []int{10}, []int{1}
		m.up()
		m.start("patch")
		m.Wait()
		const needs = "a reboot is still needed: step pre-check asked for it"
		if !strings.Contains(m.told(), needs) {
			t.Errorf("it told\n%s", m.told())
		}
		for _, rebooted := range []bool{false, true} {
			s, err := m.Status()
			i := slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "patch" })
			if err != nil || len(s.Blocked) != 1 || strings.Contains(s.Blocked[0].Why, "reboot") {
				t.Fatalf("%+v, %v", s, err)
			}
			if l := s.Jobs[i]; l.Result != Blocked || l.Rebooted || !strings.HasPrefix(l.Why, s.Blocked[0].Why) || strings.Contains(l.Why, needs) == rebooted {
				t.Errorf("rebooted %v: %+v", rebooted, l)
			}
			m.boots(time.Minute)
		}
		m.down()
	})
}

// The machine reboots after a run has ended, and before the agent could note that in agent.json.
func TestRebootedAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["patch"] = []int{10}
		m.up()
		id := m.start("patch")
		time.Sleep(500 * time.Millisecond)
		room := m.full(m.agentFile())
		time.Sleep(time.Minute)
		if r := m.read(id); r.Result != RebootPending {
			t.Fatalf("%s: %s", r.Result, r.reason())
		}
		m.down()
		room()
		m.boot = "two"
		m.up()
		m.Wait()
		defer m.down()
		s, err := m.Status()
		i := slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "patch" })
		if err != nil || s.Running != nil || s.Reboot != nil || s.Jobs[i].Result != RebootPending || !s.Jobs[i].Rebooted {
			t.Errorf("%+v, %v", s, err)
		}
	})
}

// Without agent.json, a reboot that has happened does not hide one that has not.
func TestPendingInTwoBoots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		m.cmds.exits["patch"] = []int{10, 10}
		m.start("k3s")
		m.Wait()
		m.boots(time.Minute)
		m.cmds.exits["patch"] = []int{10}
		m.start("patch")
		m.Wait()
		m.down()
		if err := os.Remove(m.agentFile()); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer m.down()
		if p := m.pending(); p == nil || p.Run.String() != "patch-1" {
			t.Errorf("pending: %+v", p)
		}
	})
}

// A run that goes on after the job's reboot step says that a reboot is still needed, and why it did none.
func TestResumeAfterTheRebootStep(t *testing.T) {
	r := newResume(runner.RunID{Job: "patch", Number: 2}, runner.RunID{Job: "patch", Number: 1}, testConfig(t).Jobs["patch"], 3, "", "root", "one", start)
	r.Pending = &PendingReboot{Run: *r.Resumes, Step: "patch", Since: start, BootID: "one"}
	r.next(start)
	r.due(start)
	r.begun = true
	r.ended(exit(0), start)
	if r.next(start); r.Result != RebootPending || r.reason() != "a reboot is still needed: step patch of patch #1 asked for it, and the run began after its reboot step" {
		t.Errorf("%s: %s", r.Result, r.reason())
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
			r.reason() != "a reboot is still needed: step reboot asked for it; not rebooted: RPM keeps the machine from shutting down" || r.Steps[1].Commands != 0 {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
		}
	})
	// It becomes too late while the run is being written down.
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		asked := 0
		m.uptime = func() (time.Duration, error) {
			if asked++; asked == 1 {
				return 100 * time.Hour, nil
			}
			return 0, nil
		}
		id := m.start("reboot")
		m.Wait()
		if r := m.read(id); r.Result != RebootPending || m.cmds.reboots != 0 {
			t.Errorf("%s: %s, %d reboots", r.Result, r.reason(), m.cmds.reboots)
		}
	})
	// The window closes while the disk is full.
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		now := time.Now().UTC()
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
		if r := m.read(id); r.Result != RebootPending || m.cmds.reboots != 0 || !strings.Contains(r.reason(), "; not rebooted: it is ") || m.cmds.steps() != "pre-check pre-check patch=10 post-check" {
			t.Errorf("%s: %s: %s, %d reboots", r.Result, r.reason(), m.cmds.steps(), m.cmds.reboots)
		}
	})
}

// The disk is full right before the reboot, which is the first step with the lease, for so long that the checks are old.
func TestHeldUpBeforeTheReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.upFor = 100 * time.Hour
		m.up()
		defer m.down()
		id := m.start("reboot")
		time.Sleep(500 * time.Millisecond)
		room := m.full(m.runFile(id))
		time.Sleep(20 * time.Minute)
		room()
		m.Wait()
		if r := m.read(id); r.Result != Deferred || r.Command != 1 || m.cmds.twice || m.cmds.steps() != "pre-check" || m.cmds.reboots != 0 {
			t.Errorf("%s: %s: %s, %d reboots", r.Result, r.reason(), m.cmds.steps(), m.cmds.reboots)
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
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		id = m.start("reboot")
		m.Wait()
		if r := m.read(id); r.Result != RebootPending || m.cmds.reboots != 1 {
			t.Errorf("the next one ignored it too: %s: %s", r.Result, r.reason())
		}
	})
}

// Since its last command the machine has come into a group, whose lease it has not got.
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
			t.Errorf("%s: %s, %d reboots", r.Result, r.reason(), m.cmds.reboots)
		}
	})
}

// The reboot window is in the machine's time zone, also if that has changed since the agent started.
func TestLocalTime(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 18, 0, 0, time.UTC)
	file := filepath.Join(t.TempDir(), "localtime")
	is := func(want string) {
		t.Helper()
		got, err := localTime(now, file)
		if at := got.Format("15:04"); err != nil && want != "" || at != want && want != "" || err == nil && want == "" {
			t.Errorf("it is %s, %v; want %s", at, err, want)
		}
	}
	is("15:18") // without the file it is UTC
	// As zic writes it: the same twice, with UTC as the only zone, and then the rule that counts.
	tz := func(rule string) []byte {
		part := "TZif2" + strings.Repeat("\x00", 15+4*4) + "\x00\x00\x00\x01" + "\x00\x00\x00\x04" + strings.Repeat("\x00", 6) + "UTC\x00"
		return []byte(part + part + "\n" + rule + "\n")
	}
	for rule, want := range map[string]string{"JST-9": "00:18", "CET-1CEST,M3.5.0,M10.5.0/3": "16:18"} {
		if err := os.WriteFile(file, tz(rule), 0o600); err != nil {
			t.Fatal(err)
		}
		is(want)
	}
	if err := os.WriteFile(file, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	is("")

	// The agent asks for it each time.
	c := testConfig(t)
	c.RebootLimit.Window = "00:00-01:00"
	e := &Engine{cfg: c, uptime: func() (time.Duration, error) { return 100 * time.Hour, nil }, zone: file}
	for rule, want := range map[string]string{"JST-9": "", "UTC0": "it is 15:18 by this machine's clock, and reboot_limit.window is 00:00-01:00", "half": "the agent cannot tell the machine's local time: "} {
		text := tz(rule)
		if rule == "half" {
			text = []byte(rule)
		}
		if err := os.WriteFile(file, text, 0o600); err != nil {
			t.Fatal(err)
		}
		if why := e.rebootLimit(now); why != want && (rule != "half" || !strings.HasPrefix(why, want)) {
			t.Errorf("%s: %q", rule, why)
		}
	}
}

// Whoever asks again and again to abort a run that cannot be does not fill what is kept of it.
func TestRefusedAbortsAreCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["patch"] = []int{0, 10}
		m.up()
		id := m.rebooting("k3s")
		for range 5 * maxRefusals {
			refuses(t, m.Abort(t.Context(), id, "root"), "has begun its first step with the lease")
		}
		if n := strings.Count(m.told(), "an abort is refused"); n != maxRefusals {
			t.Errorf("it told of %d", n)
		}
		m.boots(90 * time.Second)
		m.Wait()
		m.down()
	})
}
