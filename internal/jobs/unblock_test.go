package jobs

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/runner"
)

// blocked gives a machine whose patch #1 has blocked it.
func blocked(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t)
	m.cmds.exits["patch"] = []int{1}
	m.up()
	id := m.start("patch")
	m.Wait()
	if b := m.agent.blocked(); b == nil || b.Run != id {
		t.Fatalf("blocked: %+v", b)
	}
	m.events = nil
	return m
}

// unblock asks for it, and waits until it is over.
func (m *machine) unblock() runner.RunID {
	m.t.Helper()
	id, err := m.Unblock("kabs as root", here)
	if err != nil {
		m.t.Fatal(err)
	}
	return id
}

func TestUnblock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		// The check fails, and is tried again as its retry says. Nothing else runs meanwhile, not even a job without the
		// lease.
		m.cmds.exits["post-check"] = []int{1, 1, 1, 1, 1, 1}
		id := m.unblock()
		_, err := m.Start("backup", "root", false, here)
		refuses(t, err, "it is running patch #2, and runs one job at a time")
		_, err = m.Unblock("root", here)
		refuses(t, err, "it is running patch #2")
		m.Wait()
		if r := m.read(id); r.Result != Blocked || m.agent.blocked() == nil || m.agent.blocked().Run.Number != 1 || m.agent.blocked().Step != "patch" {
			t.Errorf("%s: %s; blocked: %+v", r.Result, r.reason(), m.agent.blocked())
		}
		_, err = m.Start("patch", "root", false, here)
		refuses(t, err, "blocked since")

		// Then it passes at the second try.
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 10} })
		id = m.unblock()
		m.Wait()
		defer m.down()
		r := m.read(id)
		if r.Result != RebootPending || *r.Unblocks != (runner.RunID{Job: "patch", Number: 1}) || r.By != "kabs as root" || m.agent.blocked() != nil {
			t.Errorf("%s: %s; %+v; blocked: %+v", r.Result, r.reason(), r, m.agent.blocked())
		}
		if got, want := m.told(), `patch-2: started, to unblock the agent, which patch #1 blocked, asked for by kabs as root
patch-2: step post-check, closing check: command 01, /post-check
patch-2: step post-check: command 01, /post-check: exit code 1; the next try is in 30s
patch-2: step post-check, try 2, closing check: command 02, /post-check
patch-2: step post-check: command 02, /post-check: exit code 1; the next try is in 30s
patch-2: step post-check, try 3, closing check: command 03, /post-check
patch-2: step post-check: command 03, /post-check: exit code 1; the next try is in 30s
patch-2: step post-check, try 4, closing check: command 04, /post-check
patch-2: step post-check failed after 1m34s: command 04, /post-check: exit code 1
patch-2: the agent stays blocked: step post-check, try 4 in 1m34s: command 04, /post-check: exit code 1. Look at the machine, do what is left, and then: sudo upkeep-agent unblock
patch-3: started, to unblock the agent, which patch #1 blocked, asked for by kabs as root
patch-3: step post-check, closing check: command 01, /post-check
patch-3: step post-check: command 01, /post-check: exit code 1; the next try is in 30s
patch-3: step post-check, try 2, closing check: command 02, /post-check
patch-3: command 02 printed nothing, and passed in 1s with exit code 10
patch-3: step post-check passed in 32s
patch-3: the closing check passed, so the agent takes every job again: a reboot is still needed: step post-check asked for it
`; got != want {
			t.Errorf("got\n%s", got)
		}
		_, err = m.Unblock("root", here)
		refuses(t, err, "it is not blocked")
		m.start("patch")
		m.Wait()
	})
}

// A job without a closing check has nothing to run, and neither has one that left the config. The closing check is the
// one that the config has now.
func TestUnblockByTheConfig(t *testing.T) {
	t.Run("no closing check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cmds.exits["patch"] = []int{1, 1}
			m.up()
			defer m.down()
			m.start("unchecked")
			m.Wait()
			m.events = nil
			ran := len(m.cmds.all)
			// One that was written down, and then the disk was full and it could not begin, has unblocked nothing.
			id := runner.RunID{Job: "unchecked", Number: 2}
			if err := errors.Join(os.Mkdir(m.cmds.Dir(id), 0o700),
				durable.WriteJSON(m.runFile(id), newUnblock(id, runner.RunID{Job: "unchecked", Number: 1}, m.cfg.Jobs["unchecked"], "root", m.boot, time.Now()))); err != nil {
				t.Fatal(err)
			}
			if s, err := m.Status(); err != nil || s.Blocked == nil || slices.ContainsFunc(s.Jobs, func(l LastRun) bool { return l.Unblocked != nil }) {
				t.Errorf("%+v, %v", s, err)
			}
			id = m.unblock()
			m.Wait()
			if r := m.read(id); r.Result != Succeeded || r.Unblocks == nil || m.agent.blocked() != nil || len(m.cmds.all) != ran {
				t.Errorf("%+v; blocked: %+v", r, m.agent.blocked())
			}
			if got, want := m.told(), `unchecked-3: started, to unblock the agent, which unchecked #1 blocked, asked for by kabs as root
unchecked-3: the agent takes every job again: nothing was checked, because job unchecked has no closing check
`; got != want {
				t.Errorf("got\n%s", got)
			}
			// Another job blocks the agent. Without agent.json, the runs still say which one that was.
			m.start("patch")
			m.Wait()
			m.down()
			m.forget()
			m.up()
			if b := m.agent.blocked(); b == nil || b.Run.Job != "patch" {
				t.Errorf("blocked: %+v", b)
			}
		})
	})
	t.Run("the job is gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := blocked(t)
			m.down()
			job := m.cfg.Jobs["patch"]
			delete(m.cfg.Jobs, "patch")
			m.up()
			_, err := m.Unblock("root", here)
			refuses(t, err, "it was blocked by patch #1, and the config that the agent runs with has no job patch any more. Put the job back in /etc/upkeep/agent.yaml, and then: ")
			m.down()
			m.cfg.Jobs["patch"] = job
			job.Steps[3].Run[0][0] = "/repaired"
			m.up()
			defer m.down()
			m.unblock()
			m.Wait()
			if last := m.cmds.all[len(m.cmds.all)-1]; last.Argv[0] != "/repaired" || m.agent.blocked() != nil {
				t.Errorf("it ran %v; blocked: %+v", last.Argv, m.agent.blocked())
			}
		})
	})
	// Else a retry that somebody took out would unblock the agent without a check, or with the patch as its check.
	for name, c := range map[string]struct {
		change func(j *agentconfig.Job)
		why    string
	}{
		"no retry": {func(j *agentconfig.Job) { j.Steps[3].Retry = nil }, "step post-check has no retry"},
		"gone":     {func(j *agentconfig.Job) { j.Steps = j.Steps[:3] }, "the job has no step post-check"},
		"renamed":  {func(j *agentconfig.Job) { j.Steps[3].Name = "healthy" }, "the job has no step post-check"},
		"without the lease, and patch is the last with it": {func(j *agentconfig.Job) {
			j.Steps[3].Lease = nil
			j.Steps[0].Lease, j.Steps[0].Undo = new(true), ""
			j.Steps = []*agentconfig.Step{j.Steps[0], j.Steps[1], j.Steps[3]}
			j.Steps[1].Retry = j.Steps[2].Retry
		}, "step post-check has no lease: true"},
	} {
		t.Run("the closing check: "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := blocked(t)
				m.down()
				as := m.cfg
				m.cfg = testConfig(t)
				c.change(m.cfg.Jobs["patch"])
				ran := len(m.cmds.all)
				for _, forget := range []bool{false, true} {
					if forget {
						m.forget()
					}
					m.up()
					_, err := m.Unblock("root", here)
					refuses(t, err, "it was blocked by patch #1, and only its closing check, step post-check, can unblock it. In the config that the agent "+
						"runs with, that is not the closing check of job patch any more: "+c.why+". Repair that in /etc/upkeep/agent.yaml, and then: "+
						"sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent && sudo upkeep-agent unblock")
					if m.agent.blocked() == nil || m.agent.Current != nil || m.agent.Numbers["patch"] > 1 || len(m.cmds.all) != ran {
						t.Errorf("%+v", m.agent)
					}
					m.down()
				}
				m.cfg = as
				m.up()
				defer m.down()
				m.unblock()
				m.Wait()
				if m.agent.blocked() != nil || m.cmds.all[ran].Argv[0] != "/post-check" || len(m.cmds.all) != ran+1 {
					t.Errorf("blocked: %+v", m.agent.blocked())
				}
			})
		})
	}
}

// An agent.json of an older version does not name the closing check. The run does.
func TestUnblockAfterUpdate(t *testing.T) {
	for _, job := range []string{"patch", "unchecked"} {
		t.Run(job, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.exits["patch"] = []int{1}
				m.up()
				m.start(job)
				m.Wait()
				m.down()
				m.agent.blocked().Closing = nil
				if err := durable.WriteJSON(m.agentFile(), m.agent); err != nil {
					t.Fatal(err)
				}
				if job == "patch" {
					m.cfg.Jobs[job].Steps[3].Retry = nil
				}
				m.up()
				defer m.down()
				_, err := m.Unblock("root", here)
				m.Wait()
				if job == "patch" {
					refuses(t, err, "step post-check has no retry")
				} else if err != nil || m.agent.blocked() != nil {
					t.Errorf("err = %v; blocked: %+v", err, m.agent.blocked())
				}
			})
		})
	}
}

// The agent cannot carry on with a run whose file it cannot read. agent.json still says whether that had a closing check.
// Without that too, only a check will do, whatever it is called.
func TestUnblockUnreadable(t *testing.T) {
	for _, c := range []struct {
		job    string
		forget bool
	}{{"patch", false}, {"patch", true}, {"move", true}, {"backup", false}, {"backup", true}} {
		t.Run(fmt.Sprintf("%s, without agent.json: %t", c.job, c.forget), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				id := m.start(c.job)
				time.Sleep(500 * time.Millisecond)
				m.down()
				if err := os.WriteFile(m.runFile(id), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if c.forget {
					m.forget()
				}
				j := m.cfg.Jobs[c.job]
				check := *testConfig(t).Jobs["patch"].Steps[3]
				if c.job != "backup" {
					j.Steps[3].Retry = nil
				}
				m.up()
				m.Wait()
				ran := len(m.cmds.all)
				switch _, err := m.Unblock("root", here); {
				case c.forget && c.job != "backup": // move has no point of no return, so there the check needs undo: none
					refuses(t, err, "it was blocked by "+id.Title()+", and nobody knows any more whether that had a closing check")
					refuses(t, err, "Let its last step with the lease be a check, with undo: none and retry, in /etc/upkeep/agent.yaml")
					j.Steps[3].Undo, j.Steps[3].Retry = agentconfig.UndoNone, check.Retry
				case c.forget:
					refuses(t, err, "Give the job a last step that checks the machine, with lease: true, undo: none and retry, in /etc/upkeep/agent.yaml")
					refuses(t, err, "sudo upkeep-agent unblock. Take the step out again afterwards")
					check.Name, check.Undo, check.Run = "healthy", agentconfig.UndoNone, agentconfig.Run{{"/healthy"}}
					j.Steps = append(j.Steps, &check)
				case c.job == "patch":
					refuses(t, err, "step post-check has no retry")
					j.Steps[3].Retry = check.Retry
				case err != nil:
					t.Error(err)
				}
				if c.job != "backup" || c.forget {
					m.down()
					m.up()
					m.unblock()
					ran++
				}
				defer m.down()
				m.Wait()
				if m.agent.blocked() != nil || len(m.cmds.all) != ran {
					t.Errorf("ran %s; blocked: %+v", m.cmds.steps(), m.agent.blocked())
				}
			})
		})
	}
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
		// Nor does an unblock pass without a word about it.
		m.cmds.set(func(f *fakeCommands) { f.notes = map[string]string{"post-check": lost}; f.exits["patch"] = []int{1} })
		m.up()
		m.start("patch")
		m.Wait()
		m.unblock()
		m.Wait()
		m.down()
		if last := m.events[len(m.events)-1].Text; last != "the closing check passed, with a warning at step post-check, so the agent takes every job again" {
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

// Whatever happens to the agent and the machine while the check runs, only one that passed unblocks it.
func TestUnblockInterrupted(t *testing.T) {
	for name, c := range map[string]struct {
		meanwhile func(m *machine)
		unblocked bool
	}{
		"the agent restarts":                       {func(m *machine) {}, true},
		"the agent is away for hours":              {func(m *machine) { time.Sleep(5 * time.Hour) }, true},
		"the machine reboots":                      {func(m *machine) { m.boot = "two" }, false},
		"agent.json is gone":                       {func(m *machine) { m.forget() }, true},
		"agent.json is gone, and the machine down": {func(m *machine) { m.forget(); m.boot = "two" }, false},
	} {
		for _, at := range []time.Duration{0, 500 * time.Millisecond, 10 * time.Second} { // before it, under it, between two tries
			t.Run(name+", "+at.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := blocked(t)
					m.cmds.exits["post-check"] = []int{1}
					if at == 0 {
						m.cmds.notMade = 1 << 30
					}
					id := m.unblock()
					time.Sleep(max(at, time.Millisecond))
					m.down()
					c.meanwhile(m)
					m.cmds.notMade = 0
					m.up()
					m.Wait()
					m.down()
					r := m.read(id)
					if (m.agent.blocked() == nil) != c.unblocked || (r.Result == Blocked) == c.unblocked {
						t.Errorf("%s: %s; blocked: %+v", r.Result, r.reason(), m.agent.blocked())
					}
					// The runs alone say the same.
					m.forget()
					m.up()
					defer m.down()
					if b := m.agent.blocked(); (b == nil) != c.unblocked || b != nil && (b.Closing == nil || *b.Closing != "post-check") {
						t.Errorf("without agent.json, blocked: %+v", b)
					}
				})
			})
		}
	}
}

// The check in the config may be wrong, and then nobody wants to wait until its last try. It can be stopped at any time,
// and the agent stays blocked.
func TestUnblockAborted(t *testing.T) {
	for name, c := range map[string]struct {
		at      time.Duration
		notMade bool // the check cannot start, because the disk is full
		restart bool // while it is being aborted
		forget  bool // agent.json is gone before that, and the agent restarts
	}{
		"while it waits for the disk":  {time.Second, true, false, false},
		"under the check":              {500 * time.Millisecond, false, false, false},
		"and then a restart":           {500 * time.Millisecond, false, true, false},
		"between two tries":            {10 * time.Second, false, false, false},
		"after agent.json was deleted": {500 * time.Millisecond, false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := blocked(t)
				m.cmds.exits["post-check"] = []int{1, 0}
				if c.notMade {
					m.cmds.notMade = 1 << 30
				}
				if c.restart {
					m.cmds.stopLate = 1
				}
				id := m.unblock()
				time.Sleep(c.at)
				if c.forget {
					m.down()
					m.forget()
					m.up()
				}
				if err := m.Abort(t.Context(), id, "kabs as root"); err != nil {
					t.Fatal(err)
				}
				if c.restart {
					m.down()
					m.up()
				}
				refuses(t, m.Abort(t.Context(), id, "root"), "patch #2 ")
				m.Wait()
				if r := m.read(id); r.Result != Aborted || r.reason() != "aborted by kabs as root" || len(m.cmds.all) > 4 {
					t.Errorf("%s: %s, after %d commands", r.Result, r.reason(), len(m.cmds.all))
				}
				if got, want := m.told(), "patch-2: the agent stays blocked: aborted by kabs as root. Look at the machine, do what is left, and then: sudo upkeep-agent unblock\n"; !strings.HasSuffix(got, want) {
					t.Errorf("got\n%s", got)
				}
				if s, err := m.Status(); err != nil || s.Blocked == nil || s.Jobs[slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "patch" })].Unblocked != nil {
					t.Errorf("%+v, %v", s, err)
				}
				if b := m.agent.blocked(); b.Closing == nil || *b.Closing != "post-check" {
					t.Errorf("it has forgotten the closing check: %+v", b)
				}
				m.down()
				m.forget() // the runs alone say the same
				m.cmds.notMade = 0
				m.up()
				defer m.down()
				if b := m.agent.blocked(); b == nil || b.Run.Number != 1 || !strings.Contains(b.Why, "patch #2 did not unblock it: aborted by kabs as root") {
					t.Errorf("blocked: %+v", b)
				}
				m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
				m.unblock()
				m.Wait()
				if m.agent.blocked() != nil {
					t.Errorf("blocked: %+v", m.agent.blocked())
				}
			})
		})
	}
}

// Before it has run anything, the run that unblocks must not make the agent forget that it is blocked either.
func TestUnblockNotBegun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		room := m.full(m.agentFile())
		if _, err := m.Unblock("root", here); err == nil || m.agent.blocked() == nil {
			t.Errorf("err = %v; blocked: %+v", err, m.agent.blocked())
		}
		room()
		id := runner.RunID{Job: "patch", Number: 2}
		if r := m.read(id); r.Result != Aborted || !strings.HasPrefix(r.reason(), "it never began") {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		m.down()
		// The runs alone say the same. The disk was already full when the last one was to be written down.
		if err := os.Mkdir(m.cmds.Dir(runner.RunID{Job: "patch", Number: 3}), 0o700); err != nil {
			t.Fatal(err)
		}
		m.forget()
		m.up()
		defer m.down()
		if b := m.agent.blocked(); b == nil || b.Run.Number != 1 || !strings.Contains(b.Why, "patch #2 did not unblock it: it never began") {
			t.Errorf("blocked: %+v", b)
		}
	})
}

func (m *machine) forget() {
	if err := os.Remove(m.agentFile()); err != nil {
		m.t.Fatal(err)
	}
}

// More than one job may have blocked the agent, as when agent.json was lost and a run cannot be read. Each has to be
// unblocked, or the check of one would let the other patch a machine that is half changed.
func TestUnblockTwo(t *testing.T) {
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
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{10} })
		if id := m.unblock(); id.Job != "k3s" {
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
		const want = "k3s-2: the closing check passed (a reboot is still needed: step post-check asked for it), so k3s #1 does not block the agent any more, but patch #1 does: step patch: command 03, " +
			"/patch: exit code 1. " + ThenUnblock + "\n"
		if last := m.events[len(m.events)-1]; !strings.HasSuffix(m.told(), want) || last.Result != Blocked || last.StillBlocks == nil || *last.StillBlocks != patch {
			t.Errorf("%+v, got\n%s", last, m.told())
		}
		// It stays so without agent.json, and after the second one nothing is left.
		m.down()
		m.forget()
		m.up()
		if len(m.agent.Blocked) != 1 || m.agent.blocked().Run != patch {
			t.Errorf("%+v", m.agent.Blocked)
		}
		m.unblock()
		m.Wait()
		if got := m.told(); !strings.HasSuffix(got, "patch-2: the closing check passed, so the agent takes every job again\n") || m.agent.blocked() != nil || m.Member().View().Mine != nil {
			t.Errorf("%+v, the lease: %+v, got\n%s", m.agent.Blocked, m.Member().View(), got)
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
		if err := m.Abort(t.Context(), runner.RunID{Job: "pg", Number: 1}, "kabs as root"); err != nil {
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
pg-1: aborted by kabs as root; step failover finishes its try first, which can take up to 1h
pg-1: command 02 printed nothing, and passed in 1s
pg-1: step failover: command 03, /failover 2
pg-1: step failover failed after 2s: command 03, /failover 2: exit code 1
pg-1: blocked after 3s: step failover: command 03, /failover 2: exit code 1. Look at the machine, do what is left, and then: sudo upkeep-agent unblock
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

// A run that ends early says so once, and not again when it goes from the undo steps to the closing check. After a reboot
// nothing is carried on with.
func TestEventsOfAnEarlyEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["patch"] = []int{12}
		m.up()
		m.start("k3s")
		m.Wait()
		if got := m.told(); strings.Count(got, "k3s-1: it ends early, as deferred: ") != 1 || !strings.Contains(got, "uncordon passed") {
			t.Errorf("got\n%s", got)
		}
		m.start("k3s")
		time.Sleep(2500 * time.Millisecond)
		m.down()
		m.boot = "two"
		m.up()
		m.Wait()
		m.down()
		if got := m.told(); !strings.Contains(got, "k3s-2: the agent is back after a reboot\nk3s-2: blocked after ") || strings.Contains(got, "carries on") {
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
