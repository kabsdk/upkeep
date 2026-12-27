package jobs

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// blocked gives a machine whose patch #1 has blocked it, at step patch.
func blocked(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t)
	m.cmds.exits["patch"] = []int{1}
	m.up()
	id := m.start("patch")
	m.Wait()
	if b := m.agent.blocked(); b == nil || b.Run != id || b.Step != "patch" {
		t.Fatalf("blocked: %+v", b)
	}
	m.events = nil
	return m
}

// goOn has root resume the job that blocked the machine, from the step where it stopped or from another one.
func (m *machine) goOn(from string) runner.RunID {
	m.t.Helper()
	id, err := m.Resume("kabs as root", from, false, here)
	if err != nil {
		m.t.Fatal(err)
	}
	return id
}

func TestResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		since := m.agent.blocked().Since
		time.Sleep(time.Hour)
		// The step fails again. Nothing else runs meanwhile, not even a job without the lease.
		m.cmds.exits["patch"] = []int{1}
		id := m.goOn("")
		_, err := m.Start("backup", "root", false, here)
		refuses(t, err, "it is running patch #2, and runs one job at a time")
		_, err = m.Resume("root", "", false, here)
		refuses(t, err, "it is running patch #2")
		m.Wait()
		if r, b := m.read(id), m.agent.blocked(); r.Result != Blocked || b == nil || b.Run != id || b.Step != "patch" || !b.Since.Equal(since) || len(m.agent.Blocked) != 1 {
			t.Errorf("%s: %s; blocked: %+v", r.Result, r.reason(), m.agent.Blocked)
		}
		_, err = m.Start("patch", "root", false, here)
		refuses(t, err, "it is blocked since "+since.Format(time.DateTime+" MST")+", and patch needs the lease. The reason is patch #2, step patch: command 01, /patch: exit code 1. Look at the machine, then run upkeep-agent resume on it, as root")

		// Then it passes, and so does what comes after it. What came before it does not run again.
		ran := len(m.cmds.all)
		m.cmds.set(func(f *fakeCommands) { f.exits["patch"], f.exits["post-check"] = []int{10}, []int{1} })
		id = m.goOn("")
		m.Wait()
		defer m.down()
		r := m.read(id)
		if r.Result != RebootPending || *r.Resumes != (runner.RunID{Job: "patch", Number: 2}) || r.By != "kabs as root" || m.agent.blocked() != nil {
			t.Errorf("%s: %s; %+v; blocked: %+v", r.Result, r.reason(), r, m.agent.blocked())
		}
		if got := m.cmds.since(ran); got != "patch=10 post-check=1 post-check" {
			t.Errorf("ran %s", got)
		}
		if got, want := m.told(), `patch-2: started, to go on with patch #1 from step patch, where it had stopped, asked for by kabs as root
patch-2: step patch: command 01, /patch
patch-2: step patch failed after 1s: command 01, /patch: exit code 1
patch-2: blocked after 1s: step patch: command 01, /patch: exit code 1. Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step patch again and every step after it
patch-3: started, to go on with patch #2 from step patch, where it had stopped, asked for by kabs as root
patch-3: step patch: command 01, /patch
patch-3: command 01 printed nothing, and passed in 1s with exit code 10
patch-3: step patch passed in 1s
patch-3: step reboot: not rebooted: the machine has been up for 1h, and reboot_limit.min_uptime is 2h
patch-3: step post-check: command 02, /post-check
patch-3: step post-check: command 02, /post-check: exit code 1; the next try is in 30s
patch-3: step post-check, try 2: command 03, /post-check
patch-3: command 03 printed nothing, and passed in 1s
patch-3: step post-check passed in 32s
patch-3: reboot pending after 33s: a reboot is still needed: step patch asked for it; not rebooted: the machine has been up for 1h, and reboot_limit.min_uptime is 2h
`; got != want {
			t.Errorf("got\n%s", got)
		}
		_, err = m.Resume("root", "", false, here)
		refuses(t, err, "the agent is not blocked, so there is nothing to go on with. To start a job: sudo upkeep-agent run JOB")
		m.start("patch")
		m.Wait()
	})
}

// Root may have done some of the job by hand, or want to begin before the step that failed.
func TestResumeFromStep(t *testing.T) {
	for _, tc := range []struct{ from, ran, text string }{
		{"", "check patch failback post-check", "from step check, where it had stopped, asked for by kabs as root"},
		{"check", "check patch failback post-check", "from step check, where it had stopped, asked for by kabs as root"},
		{"failover", "failover failover check patch failback post-check", "from step failover, asked for by kabs as root. It had stopped at step check"},
		{"failback", "failback post-check", "from step failback, asked for by kabs as root. It had stopped at step check. kabs as root left out check, patch"},
		{"post-check", "post-check", "from step post-check, asked for by kabs as root. It had stopped at step check. kabs as root left out check, patch, failback"},
	} {
		t.Run("from "+tc.from, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.exits["check"] = []int{1}
				m.up()
				defer m.down()
				m.start("pg")
				m.Wait()
				ran := len(m.cmds.all)
				for _, step := range []string{"pre-check", "nothing", "Patch"} {
					_, err := m.Resume("root", step, false, here)
					refuses(t, err, fmt.Sprintf("job pg, which blocked it, has no step %q with the lease. Its steps with the lease are failover, check, patch, failback, post-check. "+
						"Look at the machine, and name the first one that is still to run: sudo upkeep-agent resume --from-step STEP", step))
				}
				id := m.goOn(tc.from)
				m.Wait()
				r := m.read(id)
				if got := m.cmds.since(ran); got != tc.ran || r.Result != Succeeded || m.agent.blocked() != nil {
					t.Errorf("ran %s; %s: %s; blocked: %+v", got, r.Result, r.reason(), m.agent.blocked())
				}
				if want := "pg-2: started, to go on with pg #1 " + tc.text + "\n"; !strings.Contains(m.told(), want) {
					t.Errorf("got\n%s", m.told())
				}
				for i, rec := range r.Steps {
					if left := i > 0 && !strings.Contains(" "+tc.ran+" ", " "+r.Plan.Steps[i].Name+" "); i == 0 && !rec.Started.IsZero() || i > 0 && rec.Started.IsZero() != left {
						t.Errorf("step %s: %+v", r.Plan.Steps[i].Name, rec)
					}
				}
			})
		})
	}
}

// The steps after the last one with the lease run too. One of them that fails does not block the agent: the machine is well.
func TestResumeToTheEnd(t *testing.T) {
	for _, report := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{1}
			m.up()
			defer m.down()
			m.start("quiet")
			m.Wait()
			ran := len(m.cmds.all)
			m.cmds.exits["report"] = []int{report}
			id := m.goOn("")
			time.Sleep(2500 * time.Millisecond) // it is at step report
			if m.block() != nil || m.Member().View().Mine != nil {
				t.Errorf("blocked: %+v, the lease: %+v", m.block(), m.Member().View())
			}
			m.Wait()
			r, want, ends := m.read(id), "patch post-check report unsilence release", Succeeded
			if report != 0 {
				want, ends = "patch post-check report=1", Failed
			}
			if got := m.cmds.since(ran); got != want || r.Result != ends || m.agent.blocked() != nil {
				t.Errorf("ran %s; %s: %s; blocked: %+v", got, r.Result, r.reason(), m.agent.blocked())
			}
		})
	}
}

// Exit codes that end a run early before it is underway do not end one that goes on with a blocked one: it is underway from its start.
func TestResumeExitCodes(t *testing.T) {
	for code, want := range map[int]Result{runner.ExitNothing: Succeeded, runner.ExitNotNow: Blocked} {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			defer m.down()
			m.cmds.exits["patch"] = []int{code}
			id := m.goOn("")
			m.Wait()
			if r := m.read(id); r.Result != want || (m.agent.blocked() != nil) != (want == Blocked) {
				t.Errorf("exit code %d: %s: %s", code, r.Result, r.reason())
			}
		})
	}
	synctest.Test(t, func(t *testing.T) { // the first step's program is not there: the machine may still be half changed by the run before
		m := newMachine(t)
		m.cmds.exits["failover"] = []int{1}
		m.up()
		defer m.down()
		m.start("pg")
		m.Wait()
		m.cmds.gone = "failover"
		id := m.goOn("")
		m.Wait()
		if r, b := m.read(id), m.agent.blocked(); r.Result != Blocked || b == nil || b.Run != id || b.Step != "failover" {
			t.Errorf("%s: %s; blocked: %+v", r.Result, r.reason(), b)
		}
	})
}

// It runs the job as the config has it now: what was wrong may have been there.
func TestResumeByTheConfig(t *testing.T) {
	const then = "in /etc/upkeep/agent.yaml, and then: sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent && sudo upkeep-agent resume"
	for name, c := range map[string]struct {
		change func(c *agentconfig.Config)
		why    string // why a plain resume is refused
		from   string // what works
		ran    string
	}{
		"repaired": {func(c *agentconfig.Config) { c.Jobs["patch"].Steps[1].Run[0][0] = "/repaired" }, "", "", "/repaired /post-check"},
		"a new step": {func(c *agentconfig.Config) {
			j := c.Jobs["patch"]
			clean := *j.Steps[1]
			clean.Name, clean.Run = "clean", agentconfig.Run{{"/clean"}}
			j.Steps = slices.Insert(j.Steps, 1, &clean)
		}, "", "clean", "/clean /patch /post-check"},
		"the job is gone": {func(c *agentconfig.Config) { delete(c.Jobs, "patch") },
			"patch #1 blocked it, and the config that the agent runs with has no job patch any more. Put the job back " + then, "", ""},
		"the step is gone": {func(c *agentconfig.Config) { c.Jobs["patch"].Steps = slices.Delete(c.Jobs["patch"].Steps, 1, 2) },
			"patch #1 blocked it at step patch, and in the config that the agent runs with the job has no such step with the lease. Its steps with the lease are reboot, post-check. Look at the machine, " +
				"and name the first one that is still to run: sudo upkeep-agent resume --from-step STEP", "post-check", "/post-check"},
		"the step has another name": {func(c *agentconfig.Config) { c.Jobs["patch"].Steps[1].Name = "update" },
			"the job has no such step with the lease. Its steps with the lease are update, reboot, post-check.", "update", "/patch /post-check"},
		"the step is without the lease": {func(c *agentconfig.Config) { c.Jobs["patch"].Steps[1].Lease = new(false) },
			"the job has no such step with the lease. Its steps with the lease are reboot, post-check.", "post-check", "/post-check"},
		"no step has the lease": {func(c *agentconfig.Config) {
			for _, s := range c.Jobs["patch"].Steps {
				s.Lease = nil
			}
		}, "patch #1 blocked it, and in the config that the agent runs with no step of job patch has the lease any more. Give the step that changes the machine lease: true, " +
			"and put a check after it, with lease: true and retry, " + then + " --from-step with the name of the check", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := blocked(t)
				m.down()
				ran := len(m.cmds.all)
				c.change(m.cfg)
				m.up()
				defer m.down()
				if c.why != "" {
					_, err := m.Resume("root", "", false, here)
					refuses(t, err, c.why)
					if m.agent.blocked() == nil || m.agent.Current != nil || m.agent.Numbers["patch"] != 1 || len(m.cmds.all) != ran {
						t.Errorf("%+v", m.agent)
					}
				}
				if c.ran == "" {
					return
				}
				m.goOn(c.from)
				m.Wait()
				var got []string
				for _, c := range m.cmds.all[ran:] {
					got = append(got, c.Argv[0])
				}
				if strings.Join(got, " ") != c.ran || m.agent.blocked() != nil {
					t.Errorf("ran %s; blocked: %+v", got, m.agent.blocked())
				}
			})
		})
	}
}

// Nobody knows at which step a run stopped that cannot be read, and neither does an agent.json of 0.1.0. A person has to say it.
func TestResumeNobodyKnows(t *testing.T) {
	const choose = "Its steps with the lease are patch, reboot, post-check. Look at the machine, and name the first one that is still to run: sudo upkeep-agent resume --from-step STEP"
	for name, c := range map[string]struct {
		lose func(m *machine)
		why  string
	}{
		"unreadable": {func(m *machine) {
			if err := os.WriteFile(m.runFile(runner.RunID{Job: "patch", Number: 1}), nil, 0o600); err != nil {
				m.t.Fatal(err)
			}
			m.forget()
		}, "agent.json is gone, and this run cannot be read: "},
		"0.1.0": {func(m *machine) {
			b := m.agent.blocked()
			b.Step, b.Closing = "", new("post-check")
			if err := durable.WriteJSON(m.agentFile(), m.agent); err != nil {
				m.t.Fatal(err)
			}
		}, "step patch: command 03, /patch: exit code 1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := blocked(t)
				m.down()
				ran := len(m.cmds.all)
				c.lose(m)
				m.up()
				defer m.down()
				m.Wait()
				_, err := m.Resume("root", "", false, here)
				refuses(t, err, "patch #1 blocked it, and the agent does not know from which step it can go on: "+c.why)
				refuses(t, err, choose)
				m.events = nil
				m.goOn("post-check")
				m.Wait()
				if got := m.cmds.since(ran); got != "post-check" || m.agent.blocked() != nil {
					t.Errorf("ran %s; blocked: %+v", got, m.agent.blocked())
				}
				if want := "patch-2: started, to go on with patch #1 from step post-check, asked for by kabs as root. Nobody knows where it had stopped. kabs as root left out patch, reboot\n"; !strings.HasPrefix(m.told(), want) {
					t.Errorf("got\n%s", m.told())
				}
			})
		})
	}
}

// Whatever happens to the agent and the machine meanwhile, only a run that has passed the last step with the lease ends the block.
func TestResumeInterrupted(t *testing.T) {
	for name, c := range map[string]struct {
		meanwhile func(m *machine)
		well      bool
	}{
		"the agent restarts":                       {func(m *machine) {}, true},
		"the agent is away for hours":              {func(m *machine) { time.Sleep(5 * time.Hour) }, true},
		"the machine reboots":                      {func(m *machine) { m.boot = "two" }, false},
		"agent.json is gone":                       {func(m *machine) { m.forget() }, true},
		"agent.json is gone, and the machine down": {func(m *machine) { m.forget(); m.boot = "two" }, false},
	} {
		// Before it, under the patch, under the check, between two tries of that, and under its second one.
		for at, step := range map[time.Duration]string{0: "patch", 500 * time.Millisecond: "patch", 1500 * time.Millisecond: "post-check", 10 * time.Second: "post-check", 32500 * time.Millisecond: "post-check"} {
			t.Run(name+", "+at.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := blocked(t)
					m.cmds.exits["post-check"] = []int{1}
					if at == 0 {
						m.cmds.notMade = 1 << 30
					}
					id := m.goOn("")
					time.Sleep(max(at, time.Millisecond))
					m.down()
					c.meanwhile(m)
					m.cmds.notMade = 0
					m.up()
					if s, err := m.Status(); err != nil || len(s.Blocked) == 0 {
						t.Errorf("it is not blocked meanwhile: %+v, %v", s, err)
					}
					m.Wait()
					m.down()
					is := func(when string) {
						r, b := m.read(id), m.agent.blocked()
						if (r.Result == Blocked) == c.well || (b == nil) != c.well || b != nil && (b.Run != id || b.Step != step) || len(m.agent.Blocked) > 1 || m.cmds.twice {
							t.Errorf("%s: %s: %s; blocked: %+v", when, r.Result, r.reason(), m.agent.Blocked)
						}
						if v := m.Member().View(); (v.Mine == nil) != c.well {
							t.Errorf("%s: the lease: %+v", when, v)
						}
					}
					is("at the end")
					for _, v := range m.events {
						if tells := v.Step != "" || v.Result != "" || strings.HasPrefix(v.Text, "the agent is back"); tells && v.Run == id && (v.Resumes == nil || v.Resumes.Number != 1) {
							t.Errorf("this does not name the run that it goes on with: %+v", v)
						}
					}
					// The runs alone say the same.
					m.forget()
					m.up()
					defer m.down()
					is("without agent.json")
				})
			})
		}
	}
}

// Another member tells the machine meanwhile that it had a later lease for the job. However the resumed run ends, that is still to be cleared up.
func TestResumeLaterLease(t *testing.T) {
	for _, c := range []struct {
		later uint64 // the run that this lease names: also the one that is resumed, as a lease keeps the name of the first
		at    time.Duration
		well  bool
		ends  Result
	}{
		{7, 500 * time.Millisecond, true, Blocked}, // under the patch: no step begins after that
		{1, 500 * time.Millisecond, true, Blocked},
		{7, 1500 * time.Millisecond, true, Succeeded}, // under the last step with the lease
		{1, 1500 * time.Millisecond, true, Succeeded},
		{7, 1500 * time.Millisecond, false, Blocked},
		{1, 1500 * time.Millisecond, false, Blocked},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			defer m.down()
			since := m.agent.blocked().Since
			if !c.well {
				m.cmds.exits["post-check"] = slices.Repeat([]int{1}, manyFailures)
			}
			id, later := m.goOn(""), runner.RunID{Job: "patch", Number: c.later}
			time.Sleep(c.at)
			if err := m.forgot(lease.Lease{ID: "later", Run: later}, ""); err != nil {
				t.Fatal(err)
			}
			m.Wait()
			if r := m.read(id); r.Result != c.ends || m.Member().View().Mine == nil {
				t.Errorf("%+v: %s: %s; the lease: %+v", c, r.Result, r.reason(), m.Member().View().Mine)
			}
			if b := m.agent.blocked(); b == nil || b.Run != later || b.Step != "" || !b.Since.Equal(since) || len(m.agent.Blocked) != 1 {
				t.Errorf("%+v: blocked: %+v", c, m.agent.Blocked)
			}
			clear(m.cmds.exits)
			m.goOn("patch") // now somebody has looked at it
			m.Wait()
			if m.agent.blocked() != nil || m.Member().View().Mine != nil {
				t.Errorf("%+v: blocked: %+v; the lease: %+v", c, m.agent.Blocked, m.Member().View().Mine)
			}
		})
	}
}

// Nobody aborts it, at any time: the machine is half changed. The agent stays blocked if it does not get to its end.
func TestResumeNoAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		defer m.down()
		m.cmds.full, m.cmds.takes = "patch", time.Minute
		id := m.goOn("")
		refused := func(step string, stuck bool) {
			t.Helper()
			synctest.Wait()
			if s, err := m.Status(); err != nil || s.Running == nil || s.Running.Step != step || (s.Running.Stuck != "") != stuck {
				t.Errorf("%+v, %v", s.Running, err)
			}
			refuses(t, m.Abort(t.Context(), id, "root"), "patch #2 goes on with patch #1, which had blocked the agent: it gets to its end, or leaves the agent blocked again")
		}
		time.Sleep(time.Second)
		refused("patch", true)
		m.cmds.set(func(f *fakeCommands) { f.full = "" })
		time.Sleep(30 * time.Second)
		refused("patch", false)
		time.Sleep(time.Minute)
		refused("post-check", false)
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || r.AbortedBy != "" {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// Before it has run anything, it must not make the agent forget that it is blocked either.
func TestResumeNotBegun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		room := m.full(m.agentFile())
		if _, err := m.Resume("root", "", false, here); err == nil || m.agent.blocked() == nil {
			t.Errorf("err = %v; blocked: %+v", err, m.agent.blocked())
		}
		room()
		id := runner.RunID{Job: "patch", Number: 2}
		if r := m.read(id); r.Result != Blocked || !strings.HasPrefix(r.reason(), "it never began") {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		// Whoever asked for one had stopped waiting.
		if _, err := m.Resume("root", "", false, func() bool { return false }); err != nil {
			t.Fatal(err)
		}
		m.Wait()
		if r, b := m.read(runner.RunID{Job: "patch", Number: 3}), m.agent.blocked(); r.Result != Blocked || r.reason() != "root had stopped waiting before it could begin" || b == nil || b.Step != "patch" {
			t.Errorf("%s: %s; blocked: %+v", r.Result, r.reason(), b)
		}
		m.down()
		// The runs alone say the same. The disk was already full when the last one was to be written down.
		if err := os.Mkdir(m.cmds.Dir(runner.RunID{Job: "patch", Number: 4}), 0o700); err != nil {
			t.Fatal(err)
		}
		m.forget()
		m.up()
		defer m.down()
		if b := m.agent.blocked(); b == nil || b.Run.Number != 3 || b.Step != "patch" {
			t.Errorf("blocked: %+v", b)
		}
		m.goOn("")
		m.Wait()
		if m.agent.blocked() != nil {
			t.Errorf("blocked: %+v", m.agent.Blocked)
		}
	})
}

// The reboot step of a job that goes on reboots the machine as ever, within the reboot limit, and what is left of the job runs after the boot.
func TestResumeReboots(t *testing.T) {
	for name, c := range map[string]struct {
		upFor  time.Duration
		ignore bool
		boots  bool
	}{
		"too soon":                   {time.Hour, false, false},
		"later":                      {100 * time.Hour, false, true},
		"too soon, and root says so": {time.Hour, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := blocked(t)
				m.upFor = c.upFor
				m.cmds.exits["patch"] = []int{10}
				id, err := m.Resume("root", "", c.ignore, here)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * time.Second)
				if got := m.cmds.rebooted() == 1; got != c.boots {
					t.Fatalf("rebooted: %v", got)
				}
				if c.boots {
					if b := m.block(); b == nil || b.Run.Number != 1 {
						t.Errorf("blocked: %+v", b)
					}
					m.down()
					m.boot, m.upFor = "two", time.Minute
					m.up()
				}
				defer m.down()
				m.Wait()
				want := RebootPending
				if c.boots {
					want = Succeeded
				}
				if r := m.read(id); r.Result != want || m.agent.blocked() != nil || !strings.HasSuffix(m.cmds.steps(), "patch=1 patch=10 post-check") {
					t.Errorf("%s: %s; ran %s; blocked: %+v", r.Result, r.reason(), m.cmds.steps(), m.agent.blocked())
				}
			})
		})
	}
	t.Run("root has done the patch by hand, and names the reboot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			m.upFor = 100 * time.Hour
			id := m.goOn("reboot")
			time.Sleep(time.Second)
			if m.cmds.rebooted() != 1 {
				t.Fatalf("it did not reboot; ran %s", m.cmds.steps())
			}
			m.down()
			m.boot, m.upFor = "two", time.Minute
			m.up()
			defer m.down()
			m.Wait()
			if r := m.read(id); r.Result != Succeeded || m.cmds.steps() != "pre-check pre-check patch=1 post-check" {
				t.Errorf("%s: %s; ran %s", r.Result, r.reason(), m.cmds.steps())
			}
		})
	})
	t.Run("root has done the patch and the reboot by hand", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{10}
			m.upFor = 100 * time.Hour
			m.up()
			m.start("patch")
			m.Wait() // the machine stays up
			if b := m.block(); b == nil || b.Step != "reboot" {
				t.Fatalf("blocked: %+v", b)
			}
			m.down()
			m.boot, m.upFor = "two", time.Minute
			m.up()
			defer m.down()
			id := m.goOn("")
			m.Wait()
			if r := m.read(id); r.Result != Succeeded || !strings.Contains(m.told(), "step reboot: "+notNeeded+"\n") || m.cmds.rebooted() != 1 || m.block() != nil {
				t.Errorf("%s: %s; rebooted %d times; ran %s", r.Result, r.reason(), m.cmds.rebooted(), m.cmds.steps())
			}
		})
	})
	t.Run("the reboot limit says no to the reboot that root names", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			defer m.down()
			m.upFor = time.Hour
			_, err := m.Resume("root", "reboot", false, here)
			refuses(t, err, "the machine cannot reboot now: ")
			refuses(t, err, ". To reboot it all the same: sudo upkeep-agent resume --from-step reboot --ignore-reboot-limit. To go on without the reboot: sudo upkeep-agent resume --from-step post-check")
			if b := m.block(); b == nil || b.Run.Number != 1 || m.cmds.rebooted() != 0 {
				t.Errorf("blocked: %+v; ran %s", b, m.cmds.steps())
			}
			if _, err := m.Resume("root", "reboot", true, here); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			if m.cmds.rebooted() != 1 {
				t.Errorf("it did not reboot; ran %s", m.cmds.steps())
			}
		})
	})
	t.Run("there is no reboot step from there on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			defer m.down()
			_, err := m.Resume("root", "post-check", true, here)
			refuses(t, err, "patch has no reboot step from step post-check on, so there is no reboot limit to ignore")
		})
	})
}

// A machine that is going down would go down in the middle of a step.
func TestResumeGoingDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		defer m.down()
		m.cmds.goingDown = true
		for _, from := range []string{"", "post-check"} {
			_, err := m.Resume("root", from, false, here)
			refuses(t, err, "the machine is going down. Resume the job once it has booted")
		}
		m.cmds.goingDown, m.cmds.blind = false, 1
		_, err := m.Resume("root", "", false, here)
		refuses(t, err, "the agent cannot tell whether the machine is going down: systemd-logind did not answer")
		m.goOn("")
		m.Wait()
		if m.agent.blocked() != nil {
			t.Errorf("blocked: %+v", m.agent.blocked())
		}
	})
}

// Every message that tells a person to resume the job names the step that then runs.
func TestThenResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		defer m.down()
		m.cmds.exits["post-check"] = []int{1, 1, 1, 1, 1}
		m.goOn("")
		m.Wait()
		const then = "Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step post-check again and every step after it"
		if b := m.agent.blocked(); b.Step != "post-check" || !strings.HasSuffix(m.told(), ". "+then+"\n") || ThenResume(b.Step) != then {
			t.Errorf("blocked: %+v, got\n%s", b, m.told())
		}
	})
}

// A command that passed may still have something to say, such as that some of its output is lost. That is told, and kept
// with the step, and changes nothing about the result.
func TestWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		const lost = "some of its output is lost: input/output error"
		m.cmds.notes = map[string]string{"pre-check": lost}
		m.cmds.exits["post-check"] = []int{1}
		m.up()
		id := m.start("patch")
		m.Wait()
		m.down()
		const first, second = "command 01, /pre-check a: exit code 0; " + lost, "command 02, /pre-check b: exit code 0; " + lost
		if r := m.read(id); r.Result != Succeeded || r.reason() != "" || r.Steps[0].Warning != first+"; "+second || !r.Steps[0].Passed || r.Steps[1].Warning != "" {
			t.Errorf("%s: %s; %+v", r.Result, r.reason(), r.Steps)
		}
		if got, want := m.told(), `patch-1: started, asked for by root
patch-1: step pre-check: command 01, /pre-check a
patch-1: step pre-check: warning: `+first+`
patch-1: step pre-check: command 02, /pre-check b
patch-1: step pre-check: warning: `+second+`
patch-1: step pre-check passed in 2s
`; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "\npatch-1: succeeded after 35s, with a warning at step pre-check\n") {
			t.Errorf("got\n%s", got)
		}
		for _, v := range m.events {
			if v.Bad != (strings.Contains(v.Text, lost) || strings.Contains(v.Text, "the next try")) {
				t.Errorf("%+v", v)
			}
		}
		// Nor does a resumed run pass without a word about it.
		m.cmds.set(func(f *fakeCommands) { f.notes = map[string]string{"post-check": lost}; f.exits["patch"] = []int{1} })
		m.up()
		m.start("patch")
		m.Wait()
		m.goOn("post-check")
		m.Wait()
		m.down()
		if last := m.events[len(m.events)-1].Text; last != "succeeded after 1s, with a warning at step post-check" {
			t.Error(last)
		}
		m.cmds.set(func(f *fakeCommands) { f.notes = map[string]string{"pre-check": lost} })
		// A step that failed all the same has no warning beside its failure.
		m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{0, 1} })
		m.up()
		id = m.start("patch")
		m.Wait()
		m.down()
		if r, last := m.read(id), m.events[len(m.events)-1]; r.Result != Failed || r.Steps[0].Warning == "" || strings.Contains(last.Text, "with a warning") {
			t.Errorf("%+v; %s", r.Steps[0], last.Text)
		}
		// Each try begins without the warnings of the one before it.
		m.cmds.set(func(f *fakeCommands) { f.notes = map[string]string{"patch": lost}; f.exits["patch"] = []int{0, 1} })
		m.up()
		defer m.down()
		id = m.start("k3s")
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || r.Steps[2].Tries != 2 || strings.Count(r.Steps[2].Warning, lost) != 2 || strings.Contains(r.Steps[2].Warning, "command 03") {
			t.Errorf("%s: %s; %+v", r.Result, r.reason(), r.Steps[2])
		}
		s, err := m.Status()
		if err != nil || !slices.ContainsFunc(s.Jobs, func(l LastRun) bool { return l.Job == "k3s" && slices.Equal(l.Warned, []string{"patch"}) }) {
			t.Errorf("%+v, %v", s, err)
		}
	})
}

func (m *machine) forget() {
	if err := os.Remove(m.agentFile()); err != nil {
		m.t.Fatal(err)
	}
}

// More than one job may have blocked the agent, as when agent.json was lost and a run cannot be read. Each has to be
// resumed, or one job would patch a machine that the other has half changed.
func TestResumeTwo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		k3s := m.start("k3s")
		m.Wait()
		m.cmds.exits["patch"] = []int{1}
		patch := m.start("patch")
		m.Wait()
		m.down()
		m.forget()
		if err := os.WriteFile(m.runFile(k3s), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer func() { m.down() }()
		m.Wait() // for the last command of the one that cannot be read, which has ended
		if s, err := m.Status(); err != nil || len(s.Blocked) != 2 || s.Blocked[0].Run != k3s || s.Blocked[1].Run != patch {
			t.Fatalf("%+v, %v", s, err)
		}
		if id := m.goOn("post-check"); id.Job != "k3s" {
			t.Errorf("it began with %s", id)
		}
		// The disk is full when the first one goes. A try that fails must leave the list as it was.
		room := m.full(m.agentFile())
		time.Sleep(time.Minute)
		room()
		m.Wait()
		if len(m.agent.Blocked) != 1 || m.agent.blocked().Run != patch || m.Member().View().Mine == nil {
			t.Errorf("%+v, the lease: %+v", m.agent.Blocked, m.Member().View())
		}
		_, err := m.Start("patch", "root", false, here)
		refuses(t, err, "The reason is patch #1, step patch: ")
		const want = ". patch #1 still blocks the agent: step patch: command 03, /patch: exit code 1. Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, " +
			"which runs step patch again and every step after it\n"
		if last := m.events[len(m.events)-1]; !strings.HasSuffix(m.told(), want) || last.Result != Succeeded || last.Resumes == nil || *last.Resumes != k3s {
			t.Errorf("%+v, got\n%s", last, m.told())
		}
		// It stays so without agent.json, and after the second one nothing is left.
		m.down()
		m.forget()
		m.up()
		if len(m.agent.Blocked) != 1 || m.agent.blocked().Run != patch {
			t.Errorf("%+v", m.agent.Blocked)
		}
		m.goOn("")
		m.Wait()
		if m.agent.blocked() != nil || m.Member().View().Mine != nil {
			t.Errorf("%+v, the lease: %+v, got\n%s", m.agent.Blocked, m.Member().View(), m.told())
		}
	})
}

// What whoever watches a run hears.
func TestEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["drain"] = []int{1}
		m.cmds.exits["patch"] = []int{0, 10}
		m.up()
		m.start("k3s")
		m.Wait()
		m.cmds.set(func(f *fakeCommands) { f.exits["failover"] = []int{0, 1}; f.gone = "failback" })
		m.start("pg")
		time.Sleep(1500 * time.Millisecond)
		refuses(t, m.Abort(t.Context(), runner.RunID{Job: "pg", Number: 1}, "kabs as root"), "pg #1 has begun its first step with the lease")
		m.Wait()
		id := m.start("backup")
		time.Sleep(500 * time.Millisecond)
		if err := m.Abort(t.Context(), id, "kabs as root"); err != nil {
			t.Fatal(err)
		}
		m.Wait()
		m.down()
		want := `k3s-1: started, asked for by root
k3s-1: step pre-check: command 01, /pre-check
k3s-1: command 01 printed nothing, and passed in 1s
k3s-1: step pre-check passed in 1s
k3s-1: step drain: command 02, /drain
k3s-1: step drain: command 02, /drain: exit code 1; the next try is in 1m
k3s-1: step drain, try 2: command 03, /drain
k3s-1: command 03 printed nothing, and passed in 1s
k3s-1: step drain passed in 1m2s
k3s-1: step patch: command 04, /patch 1
k3s-1: command 04 printed nothing, and passed in 1s
k3s-1: step patch: command 05, /patch 2
k3s-1: command 05 printed nothing, and passed in 1s with exit code 10
k3s-1: step patch passed in 2s
k3s-1: step reboot: not rebooted: the machine has been up for 1h, and reboot_limit.min_uptime is 2h
k3s-1: step uncordon: command 06, /uncordon
k3s-1: command 06 printed nothing, and passed in 1s
k3s-1: step uncordon passed in 1s
k3s-1: step post-check: command 07, /post-check
k3s-1: command 07 printed nothing, and passed in 1s
k3s-1: step post-check passed in 1s
k3s-1: reboot pending after 1m7s: a reboot is still needed: step patch asked for it; not rebooted: the machine has been up for 1h, and reboot_limit.min_uptime is 2h
pg-1: started, asked for by root
pg-1: step pre-check: command 01, /pre-check
pg-1: command 01 printed nothing, and passed in 1s
pg-1: step pre-check passed in 1s
pg-1: step failover: command 02, /failover 1
pg-1: an abort is refused: pg #1 has begun its first step with the lease, failover: the machine may be half changed, so the run goes on to its end
pg-1: command 02 printed nothing, and passed in 1s
pg-1: step failover: command 03, /failover 2
pg-1: step failover failed after 2s: command 03, /failover 2: exit code 1
pg-1: blocked after 3s: step failover: command 03, /failover 2: exit code 1. Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step failover again and every step after it
backup-1: started, asked for by root
backup-1: step dump: command 01, /dump
backup-1: aborted by kabs as root
backup-1: aborted after 1s: aborted by kabs as root
`
		if got := m.told(); got != want {
			t.Errorf("got\n%s", got)
		}
		for i, v := range m.events {
			if last := strings.Contains(v.Text, " after ") && v.Step == ""; last != (v.Result != "") || v.At.IsZero() {
				t.Errorf("event %d: %+v", i, v)
			}
		}
	})
}

// After a reboot that the agent did not ask for, nothing is carried on with.
func TestEventsOfAReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		m.start("k3s")
		time.Sleep(2500 * time.Millisecond)
		m.down()
		m.boot = "two"
		m.up()
		m.Wait()
		m.down()
		if got := m.told(); !strings.Contains(got, "k3s-1: the agent is back after a reboot\n") || !strings.Contains(got, "\nk3s-1: blocked after ") || strings.Contains(got, "carries on") {
			t.Errorf("got\n%s", got)
		}
	})
}

// Two engines on one machine would start every command twice.
func TestTwoAgents(t *testing.T) {
	m := newMachine(t)
	m.up()
	if _, err := open(&Engine{life: t.Context(), state: m.dir, cfg: m.cfg, commands: m.cmds, log: m.log, watcher: &m.seen}); err == nil ||
		err.Error() != "another upkeep-agent is running on this machine already" {
		t.Errorf("err = %v", err)
	}
	m.down()
	m.up()
	m.down()
}
