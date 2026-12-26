package jobs

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// groupConfig is the group block of every member.
const groupConfig = `
group:
  name: app
  members: [%s]
  peer_check: [[/peer, "{peer}"]]
  shared_check: [[/shared]]
`

// member is a machine in a group.
type member struct {
	*machine
	name  string
	alive sync.RWMutex // held for writing while its agent is not there
	off   bool
}

// network is the Upkeep server to a group: it carries their messages, or does worse.
type network struct {
	t   *testing.T
	all []*member

	mu   sync.Mutex
	how  func(lease.Message) []time.Duration // after what times a message arrives: once, never or several times
	sent []lease.Message
	cut  string // the machine that has no connection
}

// wire is a member's connection.
type wire struct {
	*network
	me string
}

func atOnce(lease.Message) []time.Duration { return []time.Duration{10 * time.Millisecond} }

func (w wire) Send(m lease.Message) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if m.From != w.me {
		w.t.Errorf("%s sends a message from %s", w.me, m.From)
	}
	w.sent = append(w.sent, m)
	if w.cut != m.From && w.cut != m.To {
		for _, late := range w.how(m) {
			time.AfterFunc(late, func() { w.deliver(m) })
		}
	}
}

func (w wire) Down() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cut == w.me {
		return noConnection
	}
	return ""
}

func (n *network) deliver(msg lease.Message) {
	for _, m := range n.all {
		if m.name == msg.To && m.alive.TryRLock() {
			m.Member().Receive(msg)
			m.alive.RUnlock()
		}
	}
}

func (n *network) set(how func(*network)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	how(n)
}

// newGroup makes the machines app01, app02 and so on, and starts their agents.
func newGroup(t *testing.T, size int, more ...string) *network {
	t.Helper()
	n := &network{t: t, how: atOnce}
	var names []string
	for i := range size {
		names = append(names, fmt.Sprintf("app%02d.example.com", i+1))
	}
	for _, name := range names {
		m := &member{machine: newMachine(t), name: name}
		c, err := agentconfig.Parse([]byte("version: 1\nagent_name: " + name + "\nupkeep_server: {name: patch01.example.com}" +
			fmt.Sprintf(groupConfig, strings.Join(names, ", ")) + "jobs:" + testJobs + strings.Join(more, "")))
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range c.Jobs { // for shorter stories, the closing check passes at once
			if i := j.ClosingCheck(); i >= 0 {
				j.Steps[i].Retry.Stable.Duration = 0
			}
		}
		m.cfg, m.upFor, m.machine.wire = c, 100*time.Hour, wire{n, name}
		n.all = append(n.all, m)
	}
	for _, m := range n.all {
		m.machine.up()
	}
	return n
}

// up starts a member's agent, and down stops it. While it is down, somebody makes room on its disk.
func (m *member) up() {
	m.t.Helper()
	m.room()
	m.machine.up()
	m.off = false
	m.alive.Unlock()
}

func (m *member) down() {
	m.alive.Lock()
	m.off = true
	m.machine.down()
}

// fills makes one of the agent's files impossible to write, as on a full disk, and room makes room again. An agent that is
// stopped meanwhile has stopped between two writes. An agent that is writing the file just then makes the disk not full
// at all, so the test's own goroutine calls synctest.Wait first.
func (m *member) fills(file string) {
	if err := os.MkdirAll(filepath.Join(m.dir, file+".tmp", "full"), 0o700); err != nil {
		m.t.Errorf("the disk is not full: %v", err)
	}
}

func (m *member) room() {
	for _, file := range []string{"lease.json", "agent.json", "runs/*/run.json"} {
		all, _ := filepath.Glob(filepath.Join(m.dir, file+".tmp"))
		for _, f := range all {
			_ = os.RemoveAll(f)
		}
	}
}

// boots is the machine going down, and coming back after a while.
func (m *member) boots(away time.Duration) {
	m.t.Helper()
	m.down()
	time.Sleep(away)
	m.boot += "+"
	m.up()
}

func (n *network) down() {
	for _, m := range n.all {
		if !m.off {
			m.down()
		}
	}
}

// rebooting starts a job and waits until the agent has asked for the machine's reboot.
func (m *member) rebooting(job string) runner.RunID {
	m.t.Helper()
	id := m.start(job)
	m.untilAsked(1)
	return id
}

// ended checks how a run has ended, and which commands the machine has run in all.
func (m *member) ended(id runner.RunID, as Result, why, steps string) {
	m.t.Helper()
	if r := m.read(id); r.Result != as || !strings.HasPrefix(r.reason(), why) || why == "" && r.reason() != "" || m.cmds.steps() != steps {
		m.t.Errorf("%s: %s\nit ran %s\n%s", r.Result, r.reason(), m.cmds.steps(), m.told())
	}
}

// has checks whether a member has the lease, and for what.
func (m *member) has(what string) {
	m.t.Helper()
	v := m.Member().View()
	got := ""
	switch {
	case v.Mine == nil:
	case v.Held:
		got = v.Mine.Purpose()
	case v.Again:
		got = "again " + v.Mine.Purpose()
	default:
		got = "wants it " + v.Mine.Purpose()
	}
	if got != what {
		m.t.Errorf("%s has the lease %q, want %q", m.name, got, what)
	}
}

const k3sInGroup = "pre-check peer app02 shared drain patch patch uncordon post-check shared"

func TestGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id := one.start("k3s")
		time.Sleep(4500 * time.Millisecond) // it drains
		one.has("for k3s #1")
		other := two.start("patch")
		two.Wait()
		two.ended(other, Deferred, "step patch needs the lease, and app01.example.com has it since 2000-01-01 ", "pre-check pre-check")
		if why := two.read(other).Why; !strings.HasSuffix(why, ", for k3s #1, asked for by root") {
			t.Error(why)
		}
		one.Wait()
		one.ended(id, Succeeded, "", k3sInGroup)
		one.has("")
		if told := one.seen.told(); strings.Count(told, leaseOver) != 1 || !strings.Contains(told, "k3s-1: "+leaseOver+"\nk3s-1: succeeded after ") {
			t.Errorf("it told, of the lease's end:\n%s", told)
		}
		time.Sleep(time.Second)
		if v := two.Member().View(); len(v.Notes) > 0 {
			t.Errorf("app02 still knows of %+v", v.Notes)
		}
		other = two.start("patch")
		two.Wait()
		two.ended(other, Succeeded, "", "pre-check pre-check pre-check pre-check peer app01 shared patch post-check shared")
	})
}

// A run says when it has got the lease, and when the machine does not have it any more, which may be in another run.
func TestGroupTellsOfTheLease(t *testing.T) {
	for _, c := range []struct {
		name string
		does func(t *testing.T, n *network, one *member)
		want string
	}{
		{"a check of another member fails", func(t *testing.T, _ *network, one *member) {
			one.cmds.set(func(f *fakeCommands) { f.exits["peer app03"] = []int{1} })
			one.start("k3s")
			one.Wait()
		}, "k3s-1 taken, k3s-1 over"},
		{"another member has it", func(t *testing.T, n *network, one *member) {
			n.all[1].hand(n.all[1].Take, Succeeded, handTaken)
			one.start("k3s")
			one.Wait()
		}, ""},
		{"it is blocked, and unblocked at the second try", func(t *testing.T, _ *network, one *member) {
			one.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 1, 1, 1, 1, 1} })
			one.start("k3s")
			one.Wait()
			if _, err := one.Unblock("root", here); err != nil {
				t.Fatal(err)
			}
			one.Wait()
			one.has("for k3s #1")
			one.cmds.set(func(f *fakeCommands) { clear(f.exits) })
			one.unblocks(t)
		}, "k3s-1 taken, k3s-3 over"},
		{"by hand", func(t *testing.T, _ *network, one *member) {
			one.hand(one.Take, Succeeded, handTaken)
			one.hand(one.Release, Succeeded, handReleased)
			if told := one.seen.told(); strings.Count(told, leaseOver) != 1 {
				t.Errorf("it told:\n%s", told)
			}
		}, "lease-1 taken, lease-2 over"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 3)
				defer n.down()
				c.does(t, n, n.all[0])
				if got := n.all[0].seen.leases(); got != c.want {
					t.Errorf("it told of the lease: %q, want %q\n%s", got, c.want, n.all[0].seen.told())
				}
			})
		})
	}
}

// Both ask at once. The one that comes first in the group's members gets the lease.
func TestGroupBothAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		a, b := n.all[0].start("k3s"), n.all[1].start("k3s")
		n.all[0].Wait()
		n.all[1].Wait()
		n.all[0].ended(a, Succeeded, "", k3sInGroup)
		n.all[1].ended(b, Deferred, "step drain needs the lease, and app01.example.com asks for it too, for k3s #1, and comes first in the group's members", "pre-check")
	})
}

// Whatever keeps a run from its first step with the lease: nothing has changed, and the others can have the lease.
func TestGroupNotNow(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(*testing.T, *network, *member)
		took  time.Duration // at least, after the pre-check
		as    Result
		why   string
		steps string
	}{
		{"a member's agent is down", func(_ *testing.T, n *network, _ *member) { n.all[2].down() }, time.Minute, Deferred,
			"step drain needs the lease, and app03.example.com did not answer", "pre-check"},
		{"this machine has lost its connection", func(_ *testing.T, n *network, _ *member) {
			time.Sleep(500 * time.Millisecond)
			n.set(func(n *network) { n.cut = "app01.example.com" })
		}, time.Minute, Deferred, "step drain needs the lease, and " + noConnection, "pre-check"},
		{"a member has another group block", func(_ *testing.T, n *network, _ *member) {
			n.all[2].down()
			n.all[2].cfg.Group.SharedCheck = nil
			n.all[2].up()
		}, 0, Deferred, "step drain needs the lease, and the group block in the config of app03.example.com, or the key of a member in its list of machines, is not the same as here", "pre-check"},
		{"a member has another key for a third one", func(_ *testing.T, n *network, _ *member) {
			n.all[2].down()
			n.all[2].cfg.Keys = map[string]keys.Hash{"app02.example.com": {1}}
			n.all[2].up()
		}, 0, Deferred, "step drain needs the lease, and the group block in the config of app03.example.com, or the key of a member in its list of machines, is not the same as here", "pre-check"},
		{"a peer is not healthy", func(_ *testing.T, _ *network, m *member) {
			m.cmds.set(func(f *fakeCommands) { f.exits["peer app03"] = []int{1} })
		}, 0, Deferred,
			"step drain is not started, because the peer check of app03.example.com did not pass: command 03, /peer app03.example.com: exit code 1",
			"pre-check peer app02 peer app03=1"},
		{"nor the service", func(_ *testing.T, _ *network, m *member) {
			m.cmds.set(func(f *fakeCommands) { f.exits["shared"] = []int{timedOut} })
		}, 0, Deferred,
			"step drain is not started, because the shared check did not pass: command 04, /shared: timed out; check_timeout is 2m",
			"pre-check peer app02 peer app03 shared timed out"},
		{"only 0 is healthy", func(_ *testing.T, _ *network, m *member) {
			m.cmds.set(func(f *fakeCommands) { f.exits["shared"] = []int{10} })
		}, 0, Deferred,
			"step drain is not started, because the shared check did not pass: command 04, /shared: exit code 10", "pre-check peer app02 peer app03 shared=10"},
		{"a check's program is missing", func(_ *testing.T, _ *network, m *member) { m.cmds.set(func(f *fakeCommands) { f.gone = "peer app02" }) }, 0, Deferred,
			"step drain is not started, because the peer check of app02.example.com did not pass: command 02, /peer app02.example.com: could not be started: /peer does not exist",
			"pre-check"},
		{"it is aborted while it asks", func(t *testing.T, n *network, m *member) {
			n.all[1].down()
			time.Sleep(10 * time.Second)
			m.aborts(t)
		}, 0, Aborted, "aborted by kabs", "pre-check"},
		{"it is aborted during a check", func(t *testing.T, _ *network, m *member) {
			time.Sleep(1500 * time.Millisecond)
			m.aborts(t)
		}, 0, Aborted, "aborted by kabs", "pre-check peer app02 stopped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 3)
				defer n.down()
				one, began := n.all[0], time.Now()
				id := one.start("k3s")
				c.set(t, n, one)
				one.Wait()
				if took := time.Since(began); took < c.took || took > c.took+20*time.Second {
					t.Errorf("it took %s", took)
				}
				one.ended(id, c.as, c.why, c.steps)
				if _, ok := one.Current(); ok {
					t.Error("it is still running")
				}
				one.has("")
			})
		})
	}
}

func (m *member) aborts(t *testing.T) {
	t.Helper()
	id, ok := m.Current()
	if !ok {
		t.Fatal("nothing is running")
	}
	if err := m.Abort(t.Context(), id, "kabs"); err != nil {
		t.Error(err)
	}
}

// The shared checks belong to the closing check, and are tried again with it.
func TestGroupSharedAfterwards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["shared"] = []int{0, 1}
		id := one.start("k3s")
		one.Wait()
		const before = "pre-check peer app02 shared drain patch patch uncordon post-check "
		one.ended(id, Succeeded, "", before+"shared=1 post-check shared")

		one.cmds.exits["shared"] = []int{0, 10, 10}
		steps := one.cmds.steps() + " " + before + "shared=10 post-check shared=10"
		id = one.start("k3s")
		one.Wait()
		one.ended(id, Blocked, "step post-check, try 2 in 34s: the shared check, command 11, /shared: exit code 10, and it passes only with 0", steps)
		one.has("for k3s #2")
		other := two.start("patch")
		two.Wait()
		two.ended(other, Deferred, "step patch needs the lease, and app01.example.com has it since ", "pre-check pre-check")

		// It is still blocked when the agent is back, and unblocking it runs both.
		one.down()
		one.up()
		one.cmds.set(func(f *fakeCommands) { f.exits["shared"] = []int{1} })
		unblock, err := one.Unblock("root", here)
		if err != nil {
			t.Fatal(err)
		}
		one.Wait()
		one.ended(unblock, Succeeded, "", steps+" post-check shared=1 post-check shared")
		one.has("")
		other = two.start("patch")
		two.Wait()
		if r := two.read(other); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}

// Between the checks and the reboot a peer may have gone. Then only the reboot is skipped.
func TestGroupReboot(t *testing.T) {
	const before = "pre-check pre-check peer app02 shared patch=10 "
	for _, c := range []struct {
		name  string
		away  time.Duration
		set   func(*network)
		as    Result
		why   string
		steps string
		warns string
	}{
		{name: "it goes on", away: time.Minute, as: Succeeded, steps: before + "peer app02 post-check shared"},
		{name: "the peer has gone", set: func(n *network) { n.all[0].cmds.exits["peer app02"] = []int{0, 1} }, as: RebootPending,
			why: "a reboot is still needed: step patch asked for it; not rebooted: the peer check of app02.example.com did not pass: command 06, /peer app02.example.com: " +
				"exit code 1", steps: before + "peer app02=1 post-check shared"},
		{name: "nobody answers", away: time.Minute, set: func(n *network) { n.cut = "app01.example.com" }, as: Succeeded, steps: before + "peer app02 post-check shared",
			warns: "nobody knows whether the machine still has the lease: " + noConnection},
		{name: "it was away for long, and they answer", away: time.Hour, as: Succeeded, steps: before + "peer app02 post-check shared",
			warns: "the machine was away for 1h, and reboot_limit.boot_timeout is 15m"},
		{name: "it was away for long, and nobody answers", away: time.Hour, set: func(n *network) { n.cut = "app02.example.com" }, as: Blocked,
			why: "the machine was away for longer than reboot_limit.boot_timeout, 15m, or its clock is behind. So it may have been restored from a backup of " +
				"when it had the lease: app02.example.com did not answer. Nobody gets the lease until every member answers",
			steps: before + "peer app02", warns: "the machine was away for 1h, and reboot_limit.boot_timeout is 15m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cmds.exits["patch"] = []int{10}
				if c.away == 0 {
					c.set(n)
					id := one.start("patch")
					one.Wait()
					one.ended(id, c.as, c.why, c.steps)
					if one.cmds.reboots > 0 {
						t.Error("it rebooted")
					}
					return
				}
				id := one.rebooting("patch")
				if c.set != nil {
					n.set(c.set)
				}
				one.boots(c.away)
				one.Wait()
				one.ended(id, c.as, c.why, c.steps)
				if w := one.read(id).Steps[2].Warning; w != c.warns {
					t.Errorf("warning %q", w)
				}
				if c.as != Blocked {
					one.has("")
				}
			})
		})
	}
}

// keep copies what a machine's agent has on its disk, and gives what restores it.
func (m *member) keep() (restore func()) {
	m.t.Helper()
	synctest.Wait() // until nobody writes
	kept, commands := m.t.TempDir(), 0
	m.cmds.set(func(f *fakeCommands) { commands = len(f.all) })
	if err := os.CopyFS(kept, os.DirFS(m.dir)); err != nil {
		m.t.Fatal(err)
	}
	return func() {
		m.cmds.set(func(f *fakeCommands) { f.all = f.all[:commands] })
		if err := os.RemoveAll(m.dir); err != nil {
			m.t.Fatal(err)
		}
		if err := os.CopyFS(m.dir, os.DirFS(kept)); err != nil {
			m.t.Fatal(err)
		}
	}
}

// The member that has the lease is switched off in the middle of its run. The other says whose lease it waits for, and
// does not advise to take that one out of the group, which would let it go down too.
func TestGroupHolderSwitchedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		two.rebooting("reboot")
		two.down()
		id := one.start("k3s")
		one.Wait()
		r := one.read(id)
		why := r.reason()
		if r.Result != Deferred || !strings.HasPrefix(why, "step drain needs the lease, and app02.example.com did not answer; this machine noted that "+
			"app02.example.com has the lease since ") || !strings.Contains(why, ", for reboot #1, asked for by root, and has not heard that it is over. "+
			"Nobody gets the lease until every member answers. One that has the lease may be down in the middle of its run: bring it back, and see "+
			"with upkeep-agent status on it whether its run goes on or it is blocked. Only if it will never come back, run on this machine and on every "+
			"other member that is left: sudo upkeep-agent lease forget app02.example.com, and then take it out of the group's members") {
			t.Errorf("%s: %s", r.Result, why)
		}
	})
}

// A machine is restored from a backup of when it had the lease, and another one has it by now.
func TestGroupRestoredWithTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id := one.rebooting("reboot")
		restore := one.keep()
		one.boots(time.Minute)
		one.Wait()
		one.ended(id, Succeeded, "", "pre-check peer app02 shared post-check shared")

		two.cmds.takes = time.Hour
		two.start("k3s")
		time.Sleep(4*time.Hour + time.Minute) // it drains
		two.has("for k3s #1")
		one.down()
		restore()
		one.boot = "a third"
		one.up()
		one.Wait()
		one.ended(id, Blocked, "another member has the lease now, and this machine had it before it booted or its group changed: app02.example.com has it since ",
			"pre-check peer app02 shared")
		one.has("again for reboot #1")
		_, err := one.Take("root", here)
		refuses(t, err, "this machine had the lease for reboot #1, and is not sure of it since it booted, its group changed or it lost its files. Do not take it down "+
			"before sudo upkeep-agent lease says that it has it. Now: app02.example.com has it since ")
		two.Wait()
		one.unblocks(t)
		one.has("")
	})
}

// The same, but the server is gone, and the machine was back so soon that it goes on without an answer. That is what
// docs/architecture.md says not to do. It starts nothing more once it hears that another one has the lease.
func TestGroupHearsItLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		id := one.rebooting("reboot")
		restore := one.keep()
		one.boots(time.Minute)
		one.Wait()
		two.cmds.takes = time.Hour
		two.start("k3s")
		time.Sleep(4*time.Hour + time.Minute) // it drains

		one.down()
		restore()
		one.boot = "a third"
		n.set(func(n *network) { n.cut = one.name })
		one.cmds.takes = time.Hour
		r := one.read(id)
		r.Began = time.Now().Add(-5 * time.Minute) // as if all that had taken no longer
		if err := durable.WriteJSON(one.runFile(id), r); err != nil {
			t.Fatal(err)
		}
		one.up()
		time.Sleep(2 * time.Minute) // its post-check runs
		n.set(func(n *network) { n.cut = "" })
		one.Wait()
		one.ended(id, Blocked, "another member has the lease now, and this machine had it before it booted or its group changed: app02.example.com has it since ",
			"pre-check peer app02 shared post-check")
		two.Wait()
	})
}

// The machine goes down by itself while the checks run: it may be a backup of that moment, and have had the lease since.
func TestGroupDownDuringTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		id := one.start("k3s")
		time.Sleep(1500 * time.Millisecond)
		one.boots(time.Minute)
		one.Wait()
		one.ended(id, Blocked, "the machine rebooted, and not because the agent rebooted it", "pre-check peer app02")
		time.Sleep(time.Second)
		one.has("for k3s #1")
		one.unblocks(t)
		one.has("")
	})
}

// The agent restarts during a check: it waits for that one, and then runs them all again.
func TestGroupRestartDuringTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.cmds.takes = time.Minute
		one.cmds.starts = func(c *fakeCommand) {
			if all := one.cmds.all; len(all) > 1 && all[len(all)-2].ends.After(time.Now()) {
				t.Error("two commands run at once")
			}
		}
		id := one.start("k3s")
		time.Sleep(90 * time.Second)
		one.down()
		one.up()
		time.Sleep(time.Second)
		if _, err := one.Start("backup", "root", false, here); err == nil {
			t.Error("another job was started")
		}
		one.Wait()
		one.ended(id, Succeeded, "", "pre-check peer app02 peer app02 shared drain patch patch uncordon post-check shared")
	})
}

// Somebody deletes files of an agent that is stopped. Whatever is left says that the machine may be down.
func TestGroupFilesDeleted(t *testing.T) {
	for _, c := range []struct {
		name  string
		after time.Duration // the start of the run
		files []string
		why   string // of the block, or nothing if the run goes on
	}{
		{"lease.json, during the run", 4500 * time.Millisecond, []string{"lease.json"}, ""},
		{"all but lease.json, during the run", 4500 * time.Millisecond, []string{"agent.json", "runs"}, "the machine has the lease for it, and there is no such run"},
		{"lease.json, once it is blocked", time.Hour, []string{"lease.json"}, "step post-check, try 2"},
		{"all but lease.json, once it is blocked", time.Hour, []string{"agent.json", "runs"}, "the machine has the lease for it, and there is no such run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one, two := n.all[0], n.all[1]
				one.cmds.exits["post-check"] = []int{1, 1}
				one.start("k3s")
				time.Sleep(c.after)
				one.down()
				for _, f := range c.files {
					if err := os.RemoveAll(filepath.Join(one.dir, f)); err != nil {
						t.Fatal(err)
					}
				}
				one.up()
				time.Sleep(time.Second)
				one.has("for k3s #1")
				if c.why != "" {
					_, err := one.Start("k3s", "root", false, here)
					refuses(t, err, "The reason is k3s #1, "+c.why)
				}
				id := two.start("k3s")
				two.Wait()
				two.ended(id, Deferred, "step drain needs the lease, and app01.example.com has it since ", "pre-check")
				one.Wait()
				// A run that was lost never got to the failures of its post-check, which are not the unblock's.
				one.cmds.set(func(f *fakeCommands) { clear(f.exits) })
				one.unblocks(t)
				one.has("")
			})
		})
	}
}

// A run has ended, and the agent's lease.json is from before that.
func TestGroupLeaseOfAnEndedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.start("k3s")
		time.Sleep(4500 * time.Millisecond)
		file := filepath.Join(one.dir, "lease.json")
		old, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		one.Wait()
		one.has("")
		one.down()
		if err := os.WriteFile(file, old, 0o600); err != nil {
			t.Fatal(err)
		}
		one.up()
		one.has("")
	})
}

func (m *member) unblocks(t *testing.T) {
	t.Helper()
	id, err := m.Unblock("root", here)
	if err != nil {
		t.Fatal(err)
	}
	m.Wait()
	if r := m.read(id); r.Result != Succeeded {
		t.Errorf("%s: %s", r.Result, r.reason())
	}
}

// A machine is restored, or rebuilt, while it has the lease: only the others know of it.
func TestGroupForgot(t *testing.T) {
	for _, c := range []struct {
		name    string
		rebuilt bool
		job     string // what it runs before it hears of that
		end     string
		unblock string // the name of the run that unblocks it: never that of the run that had the lease
	}{
		{"restored", false, "", "", "k3s #2"},
		{"rebuilt", true, "backup", "succeeded", "k3s #2"},
		// It has the same number, and so the same name, as the run that had the lease: it has not heard of that one yet.
		{"rebuilt, and runs the same job", true, "k3s", "deferred: step drain needs the lease, and the agent is blocked by k3s #1, the machine had the lease for it, ", "k3s #2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 3)
				defer n.down()
				one, two := n.all[0], n.all[1]
				restore := one.keep()
				if c.rebuilt {
					restore = func() { _ = os.RemoveAll(one.dir) }
				}
				one.start("k3s")
				time.Sleep(6500 * time.Millisecond) // it patches
				one.has("for k3s #1")
				one.down()
				restore()
				one.boot = "another"
				one.up()
				if c.job != "" {
					one.cmds.set(func(f *fakeCommands) { f.all = nil })
					id := one.start(c.job)
					one.Wait()
					if r := one.read(id); !strings.HasPrefix(string(r.Result)+": "+r.reason(), c.end) {
						t.Errorf("%s: %s", r.Result, r.reason())
					}
				}
				time.Sleep(6 * time.Minute)
				one.has("for k3s #1")
				_, err := one.Start("k3s", "root", false, here)
				refuses(t, err, "it is blocked since ")
				refuses(t, err, "k3s #1, the machine had the lease for it, or may have had it, and does not know how that ended")
				other := two.start("k3s")
				two.Wait()
				two.ended(other, Deferred, "step drain needs the lease, and app01.example.com has it since ", "pre-check")
				id, err := one.Unblock("root", here)
				if err != nil {
					t.Fatal(err)
				}
				one.Wait()
				if r := one.read(id); r.Result != Succeeded || id.Title() != c.unblock {
					t.Errorf("%s: %s: %s", id.Title(), r.Result, r.reason())
				}
				// The status shows the unblock with the run it unblocked, or by itself if that one is not there. A run
				// that has the same name stands in for it.
				s, err := one.Status()
				if err != nil {
					t.Fatal(err)
				}
				l := s.Jobs[slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "k3s" })]
				if c.job == "k3s" && (l.Unblocked == nil || *l.Unblocked != id) ||
					c.job != "k3s" && (l.Run == nil || *l.Run != id || l.Result != Succeeded || l.Why !=
						"it unblocked the agent, which k3s #1 had blocked. This machine has no record of that run: it was restored or rebuilt since") {
					t.Errorf("the status: %+v", l)
				}
				one.has("")
				other = two.start("k3s")
				two.Wait()
				if r := two.read(other); r.Result != Succeeded {
					t.Errorf("%s: %s", r.Result, r.reason())
				}
			})
		})
	}
}

// TestRandomGroup has three agents run jobs while everything goes wrong: the server loses, delays, doubles and repeats their
// messages, scripts fail, agents restart, machines go down, and one of them is restored from a backup. No two are ever down at
// the same time, and once all is calm and somebody has looked at each, every one of them gets the lease again.
func TestRandomGroup(t *testing.T) {
	seeds := uint64(300)
	if testing.Short() {
		seeds = 50
	}
	results := map[Result]int{}
	for seed := range seeds {
		synctest.Test(t, func(t *testing.T) { randomGroup(t, seed, results) })
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	}
	t.Log(results)
	for _, want := range []Result{Succeeded, Deferred, Failed, Aborted, Blocked} {
		if results[want] < int(seeds)/10 {
			t.Errorf("only %d runs %s", results[want], want)
		}
	}
}

func randomGroup(t *testing.T, seed uint64, results map[Result]int) {
	rnd := rand.New(rand.NewPCG(seed, 5))
	one := func(in int) bool { return rnd.IntN(in) == 0 }
	upTo := func(d time.Duration) time.Duration { return time.Duration(rnd.Int64N(int64(d))) }
	n := newGroup(t, 3)
	var (
		mu    sync.Mutex // guards the rest, and carrier
		down  = map[string]bool{}
		story []string
	)
	carrier := rand.New(rand.NewPCG(seed, 6))
	tell := func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		story = append(story, time.Now().Format("04:05.000 ")+fmt.Sprintf(format, a...))
	}
	goesDown := func(m *member) { // with mu
		down[m.name] = true
		for other, isDown := range down {
			if isDown && other != m.name {
				t.Errorf("%s and %s are down", m.name, other)
			}
		}
	}
	// byHand is root, who takes the lease, works on the machine, and gives it back some time later.
	byHand := func(m *member) {
		if l := m.Member().View().Mine; l != nil && l.ByHand() {
			_, err := m.Release("root", here)
			tell("%s: root gives the lease back: %v", m.name[:5], err)
			if err == nil { // root has finished; if a job blocked the agent, only its closing check says that the machine is well
				mu.Lock()
				down[m.name] = false
				mu.Unlock()
			}
			return
		}
		id, err := m.Take("root", here)
		tell("%s: root takes the lease: %v", m.name[:5], err)
		if err != nil {
			return
		}
		for range 180 { // for ever, if the disk is full
			if _, ok := m.Current(); !ok {
				break
			}
			time.Sleep(time.Second)
		}
		if m.read(id).Result == Succeeded && m.Member().View().Held {
			tell("%s: root works on it", m.name[:5])
			mu.Lock()
			defer mu.Unlock()
			goesDown(m)
		}
	}
	for _, m := range n.all {
		m.cmds.starts = func(c *fakeCommand) {
			mu.Lock()
			defer mu.Unlock()
			what, isDown := "reboots", true
			if c != nil && c.Run.Job == lease.JobByHand {
				what, isDown = fmt.Sprintf("%s: %s=%d", c.Run, c.name, c.exit.Code), false
			} else if c != nil {
				j := m.cfg.Jobs[c.Run.Job]
				from, to := j.LeaseSteps()
				at := slices.IndexFunc(j.Steps, func(s *agentconfig.Step) bool { return s.Name == c.Step })
				if last := m.cmds.all[:len(m.cmds.all)-1]; len(last) > 0 && last[len(last)-1].ends.After(time.Now()) {
					t.Errorf("%s runs two commands at once", m.name)
				}
				what, isDown = fmt.Sprintf("%s: %s=%d", c.Run, c.name, c.exit.Code), at >= from && at < to-1 && c.name == c.Step
				if at == to-1 && c.name == "shared" && c.exit.Code == 0 {
					down[m.name] = false
				}
			}
			story = append(story, time.Now().Format("04:05.000 ")+m.name[:5]+" "+what)
			if isDown {
				goesDown(m)
			}
		}
	}
	n.how = func(msg lease.Message) (arrives []time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		for range []int{0, 1, 1, 1, 1, 2}[carrier.IntN(6)] {
			late := time.Duration(carrier.Int64N(int64(200 * time.Millisecond)))
			if carrier.IntN(10) == 0 {
				late *= 1000
			}
			arrives = append(arrives, late)
		}
		return arrives
	}
	jobs := []string{"patch", "k3s", "pg", "move", "quiet", "reboot", "backup"}
	var restore func()
	var restored bool
	var kept string
	for range 90 {
		m := n.all[rnd.IntN(len(n.all))]
		switch what := rnd.IntN(20); {
		case m.cmds.askedToReboot():
			away := upTo(5 * time.Minute)
			if one(4) {
				away += upTo(time.Hour)
			}
			tell("%s was away for %s", m.name[:5], away)
			m.boots(away)
		case what < 8:
			if one(3) {
				step := []string{"pre-check", "drain", "patch", "failover", "silence", "peer app01", "shared", "post-check"}[rnd.IntN(8)]
				m.cmds.set(func(f *fakeCommands) {
					for range 1 + rnd.IntN(3) {
						f.exits[step] = append(f.exits[step], []int{0, 1, 10, 11, 12, timedOut, killed}[rnd.IntN(7)])
					}
				})
			}
			_, err := m.Start(jobs[rnd.IntN(len(jobs))], "root", false, here)
			if err == nil && one(10) {
				time.Sleep(upTo(10 * time.Second))
				if id, ok := m.Current(); ok {
					tell("%s is aborted: %v", m.name[:5], m.Abort(t.Context(), id, "kabs"))
				}
			}
		case what < 10:
			tell("%s: its agent restarts", m.name[:5])
			m.down()
			time.Sleep(upTo(time.Minute))
			m.up()
		case what == 10 && one(2):
			tell("%s: goes down", m.name[:5])
			m.boots(upTo(5 * time.Minute))
		case what == 11 && restore == nil:
			// Not at a reboot: nothing tells a machine that is restored to that moment soon after from one that has booted.
			if id, ok := m.Current(); ok {
				if r := m.read(id); r.Running && r.atReboot() {
					continue
				}
			}
			tell("%s: is backed up", m.name[:5])
			restore, kept = m.keep(), m.name
		case what == 12 && restore != nil && !restored:
			i := slices.IndexFunc(n.all, func(m *member) bool { return m.name == kept })
			m = n.all[i]
			tell("%s: is restored", m.name[:5])
			m.down()
			restore()
			restored = true
			time.Sleep(upTo(time.Minute))
			m.boot += "+"
			m.cmds.set(func(f *fakeCommands) { f.reboots = 0 })
			m.up()
		case what == 18:
			byHand(m)
		case what == 13:
			id, err := m.Unblock("root", here)
			tell("%s: unblock: %v %v", m.name[:5], id, err)
		case what == 16:
			file := []string{"lease.json", "agent.json"}[rnd.IntN(2)]
			if id, ok := m.Current(); ok && one(3) {
				file = "runs/" + id.String() + "/run.json"
			}
			tell("%s: %s cannot be written", m.name[:5], file)
			synctest.Wait() // until nobody writes
			m.fills(file)
		case what == 17:
			m.room()
		case what == 14:
			n.set(func(n *network) {
				n.cut = ""
				if one(2) {
					n.cut = m.name
				}
			})
		case what == 15: // somebody repeats an old message
			n.set(func(n *network) {
				for range min(len(n.sent), 10) {
					n.deliverLater(n.sent[rnd.IntN(len(n.sent))])
				}
			})
		default:
			time.Sleep(upTo([]time.Duration{time.Second, 10 * time.Second, 5 * time.Minute}[rnd.IntN(3)]))
		}
	}
	tell("calm")
	n.set(func(n *network) { n.how, n.cut = atOnce, "" })
	for _, m := range n.all {
		m.room()
	}
	for range 6 { // each may hear of several leases that it has forgotten
		for _, m := range n.all {
			m.cmds.set(func(f *fakeCommands) { clear(f.exits) })
			m.settles()
			for m.settles(); ; m.settles() {
				if _, err := m.Unblock("root", here); err != nil {
					break
				}
			}
			if l := m.Member().View().Mine; l != nil && l.ByHand() {
				byHand(m)
				m.settles()
			}
		}
		time.Sleep(10 * time.Minute)
	}
	for _, m := range n.all {
		id := m.start("k3s")
		m.settles()
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("%s does not get the lease: %s: %s", m.name, r.Result, r.reason())
		}
	}
	n.down()
	for _, m := range n.all {
		for _, v := range m.events {
			if v.Result != "" {
				results[v.Result]++
			}
		}
	}
	if t.Failed() {
		for _, m := range n.all {
			t.Logf("%s:\n%s", m.name, m.told())
		}
		t.Log(strings.Join(story, "\n"))
	}
}

// askedToReboot says whether the agent has asked for a reboot that has not happened yet.
func (f *fakeCommands) askedToReboot() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := f.reboots > 0
	f.reboots = 0
	return asked
}

// settles waits until a machine is idle, and reboots it whenever its agent asks for that.
func (m *member) settles() {
	for {
		if m.cmds.askedToReboot() {
			m.boots(time.Minute)
		}
		if _, ok := m.Current(); !ok {
			return
		}
		time.Sleep(time.Second)
	}
}

func (n *network) deliverLater(msg lease.Message) {
	time.AfterFunc(time.Millisecond, func() { n.deliver(msg) })
}

// deletes deletes one of the agent's files.
func (m *member) deletes(file string) {
	if err := os.RemoveAll(filepath.Join(m.dir, file)); err != nil {
		m.t.Fatal(err)
	}
}
