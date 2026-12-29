package jobs

import (
	"context"
	"errors"
	"log/slog"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// These tests run whole jobs with the real command runner and systemd, as root, on a machine made for them:
// test/systemd/run.sh runs them in a container. Anywhere else they are skipped.

const systemdJobs = `
version: 1
agent_name: app01.example.com
upkeep_server: {name: upkeep01.example.com}
jobs:
  patch:
    steps:
      - {name: pre-check, lease: false, run: [/usr/libexec/upkeep-test/step, look]}
      - {name: drain, lease: true, run: [/usr/libexec/upkeep-test/step, drain]}
      - {name: patch, lease: true, run: [[/usr/libexec/upkeep-test/patch, patch], [/usr/libexec/upkeep-test/step, clean]]}
      - {name: uncordon, lease: true, run: [/usr/libexec/upkeep-test/step, uncordon], retry: {every: 1s, for: 1m}}
      - {name: post-check, lease: true, run: [/usr/libexec/upkeep-test/step, healthy], retry: {every: 1s, for: 1m, stable: 1s}}
`

// The program writes down what it was asked, and the first time it does what /run/upkeep-test/NAME says.
const stepProgram = `#!/bin/bash
echo "$UPKEEP_RUN $UPKEEP_STEP $1" >>/run/upkeep-test/ran
echo "$1.done=1" >>"$UPKEEP_FACTS"
if [ -e "/run/upkeep-test/$1" ]; then . "/run/upkeep-test/$1"; fi
`

type onMachine struct {
	*Engine
	kill context.CancelFunc
}

func up(t *testing.T) onMachine { return upWith(t, systemdJobs, noServer{}) }

func upWith(t *testing.T, config string, w lease.Wire) onMachine {
	t.Helper()
	r := agentconfig.CheckData([]byte(config), agentconfig.Machine)
	if !r.OK() {
		t.Fatal(r.Problems)
	}
	ctx, kill := context.WithCancel(context.Background())
	e, err := Open(ctx, r.Config, runner.New(agentconfig.RunsDir, "/usr/bin/upkeep-agent"), slog.New(slog.NewTextHandler(t.Output(), nil)),
		new(seen), w)
	if err != nil {
		t.Fatal(err)
	}
	return onMachine{e, kill}
}

func (m onMachine) down() { m.kill(); m.Close() }

// ownDisk gives the agent a disk of its own for the test, as somebody may. It is small, and one of the tests fills it.
func ownDisk(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(agentconfig.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := osexec.Command("mount", "-t", "tmpfs", "-o", "size=1m,mode=0700", "tmpfs", agentconfig.StateDir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := osexec.Command("umount", agentconfig.StateDir).CombinedOutput(); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	})
}

// neighbour is the other member of the group, and the server between them.
type neighbour struct {
	other *lease.Member
	on    sync.WaitGroup // the messages on their way
	mu    sync.Mutex
	agent *lease.Member // of the machine that is tested; nil while it is not there
}

func (n *neighbour) Down() string { return "" }

func (n *neighbour) Send(m lease.Message) {
	n.on.Go(func() {
		n.mu.Lock()
		agent := n.agent
		n.mu.Unlock()
		switch {
		case m.To == "app02.example.com":
			n.other.Receive(m)
		case agent != nil:
			agent.Receive(m)
		}
	})
}

func (n *neighbour) knows(m *lease.Member) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.agent = m
}

// The peer and shared checks, with real commands.
func TestSystemdGroup(t *testing.T) {
	if os.Getenv("UPKEEP_SYSTEMD_TEST") != "jobs" {
		t.Skip("needs UPKEEP_SYSTEMD_TEST=jobs: see test/systemd/run.sh")
	}
	const config = systemdJobs + `
group:
  name: app
  members: [app01.example.com, app02.example.com]
  peer_check: [[/usr/libexec/upkeep-test/check, peer, "{peer}"]]
  shared_check: [[/usr/libexec/upkeep-test/check, shared]]
`
	const check = `#!/bin/bash
echo "$UPKEEP_RUN $UPKEEP_STEP $1:$2:$UPKEEP_PEER" >>/run/upkeep-test/ran
if [ "$1" = peer ]; then trap 'exit 0' TERM; sleep 3 & wait; fi
`
	ownDisk(t)
	if err := errors.Join(os.MkdirAll("/usr/libexec/upkeep-test", 0o755),
		os.WriteFile("/usr/libexec/upkeep-test/step", []byte(stepProgram), 0o755), os.WriteFile("/usr/libexec/upkeep-test/patch", []byte(stepProgram), 0o755),
		os.WriteFile("/usr/libexec/upkeep-test/check", []byte(check), 0o755)); err != nil {
		t.Fatal(err)
	}
	const peer, shared = "peer:app02.example.com:app02.example.com", "shared::"
	dir, n := t.TempDir(), new(neighbour)
	t.Cleanup(func() { n.knows(nil); n.on.Wait() }) // else it still writes in dir while that is deleted
	g, err := agentconfig.Parse([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	n.other, err = lease.Join(filepath.Join(dir, "lease.json"), "app02.example.com", "1", lease.Group{Members: g.Group.Members, Block: g.GroupHash()}, n,
		slog.New(slog.DiscardHandler), func(lease.Lease, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	start := func(t *testing.T) onMachine {
		m := upWith(t, config, n)
		n.knows(m.Member())
		return m
	}
	const job = " drain patch clean uncordon healthy " + shared + " healthy " + shared
	for _, c := range []struct {
		name  string
		while func(t *testing.T, m onMachine, id runner.RunID) onMachine // while the first peer check runs
		want  Result
		ran   string
	}{
		{"all is well", func(_ *testing.T, m onMachine, _ runner.RunID) onMachine { return m }, Succeeded, "look " + peer + " " + shared + job},
		{"the agent restarts", func(t *testing.T, m onMachine, _ runner.RunID) onMachine {
			n.knows(nil)
			m.down()
			return start(t)
		}, Succeeded, "look " + peer + " " + peer + " " + shared + job},
		{"abort", func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			if err := m.Abort(t.Context(), id, "root"); err != nil {
				t.Error(err)
			}
			return m
		}, Aborted, "look " + peer},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := errors.Join(os.RemoveAll("/run/upkeep-test"), os.MkdirAll("/run/upkeep-test", 0o755)); err != nil {
				t.Fatal(err)
			}
			m := start(t)
			began := time.Now()
			id, err := m.Start("patch", "root", false, here)
			if err != nil {
				t.Fatal(err)
			}
			for b := []byte(nil); !strings.Contains(string(b), "peer:"); time.Sleep(50 * time.Millisecond) {
				if b, _ = os.ReadFile("/run/upkeep-test/ran"); time.Since(began) > 30*time.Second {
					t.Fatalf("no peer check in 30 seconds; ran %s", b)
				}
			}
			m = c.while(t, m, id)
			m.Wait()
			v := m.Member().View()
			n.knows(nil)
			m.down()
			var r Run
			if err := durable.ReadJSON(filepath.Join(agentconfig.RunsDir, id.String(), "run.json"), &r); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile("/run/upkeep-test/ran")
			var ran []string
			for line := range strings.Lines(string(b)) {
				ran = append(ran, strings.Fields(line)[2])
			}
			if r.Result != c.want || strings.Join(ran, " ") != c.ran || v.Mine != nil {
				t.Errorf("%s: %s: ran %s\nwant %s: %s; the lease: %+v", r.Result, r.reason(), ran, c.want, c.ran, v.Mine)
			}
			if c.want == Aborted && time.Since(began) > 3*time.Second {
				t.Errorf("the check was not stopped: it took %s", time.Since(began))
			}
		})
	}
}

func TestSystemdJobs(t *testing.T) {
	if os.Getenv("UPKEEP_SYSTEMD_TEST") != "jobs" {
		t.Skip("needs UPKEEP_SYSTEMD_TEST=jobs: see test/systemd/run.sh")
	}
	if err := os.MkdirAll("/usr/libexec/upkeep-test", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"step", "patch"} {
		if err := os.WriteFile("/usr/libexec/upkeep-test/"+name, []byte(stepProgram), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ownDisk(t)
	const all = "look drain patch clean uncordon healthy healthy"
	waitFor := func(t *testing.T, step string) {
		t.Helper()
		for range 200 {
			if b, _ := os.ReadFile("/run/upkeep-test/ran"); strings.HasSuffix(string(b), " "+step+"\n") {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s never ran", step)
	}
	for _, tc := range []struct {
		name  string
		does  map[string]string // what a program does besides
		while func(t *testing.T, m onMachine, id runner.RunID) onMachine
		ran   string
		want  Result
		why   string
		then  string // what runs once root has repaired the machine and resumed the job that blocked it
	}{
		{"all is well", nil, nil, all, Succeeded, "", ""},
		{"a reboot is needed", map[string]string{"patch": "exit 10"}, nil, all, RebootPending, "", ""},
		{"not now", map[string]string{"look": "exit 12"}, nil, "look", Deferred, "exit code 12", ""},
		{"not now, with the lease", map[string]string{"drain": "exit 12"}, nil, "look drain", Blocked, "exit code 12", "drain patch clean uncordon healthy healthy"},
		{"the patch is gone", map[string]string{"drain": "mv /usr/libexec/upkeep-test/patch /usr/libexec/upkeep-test/gone"}, nil, "look drain", Blocked,
			"step patch: command 03, /usr/libexec/upkeep-test/patch patch: could not be started: /usr/libexec/upkeep-test/patch does not exist", "patch clean uncordon healthy healthy"},
		{"tries", map[string]string{"healthy": "rm /run/upkeep-test/healthy; exit 1"}, nil, all + " healthy", Succeeded, "", ""},
		{"abort", map[string]string{"look": "trap 'exit 0' TERM; sleep 60 & wait"}, func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			waitFor(t, "look")
			if err := m.Abort(t.Context(), id, "root"); err != nil {
				t.Error(err)
			}
			return m
		}, "look", Aborted, "aborted by root", ""},
		{"the agent restarts", map[string]string{"patch": "sleep 3; exit 10"}, func(t *testing.T, m onMachine, _ runner.RunID) onMachine {
			waitFor(t, "patch")
			m.down()
			return up(t)
		}, all, RebootPending, "", ""},
		{"the disk is full for a while", map[string]string{"healthy": "rm /run/upkeep-test/healthy; exit 1"}, func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			for r := (Run{}); r.WaitUntil.IsZero(); time.Sleep(10 * time.Millisecond) { // for the second try of healthy, a second later
				_ = durable.ReadJSON(filepath.Join(agentconfig.RunsDir, id.String(), "run.json"), &r)
			}
			const filler = agentconfig.StateDir + "/filler"
			if out, err := osexec.Command("dd", "if=/dev/zero", "of="+filler, "bs=4k").CombinedOutput(); err == nil || !strings.Contains(string(out), "No space left") {
				t.Errorf("%v: %s", err, out)
			}
			time.Sleep(3 * time.Second)
			if b, _ := os.ReadFile("/run/upkeep-test/ran"); strings.Count(string(b), "healthy") != 1 {
				t.Errorf("ran %s", b)
			}
			if err := os.Remove(filler); err != nil {
				t.Error(err)
			}
			return m
		}, all + " healthy", Succeeded, "", ""},
		{"systemctl stops a command", map[string]string{"patch": "trap 'exit 0' TERM; sleep 60 & wait"}, func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			waitFor(t, "patch")
			if out, err := osexec.Command("systemctl", "stop", "upkeep-"+id.String()+"-03").CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, out)
			}
			return m
		}, "look drain patch", Blocked, "step patch: command 03, /usr/libexec/upkeep-test/patch patch: stopped before it was done", "patch clean uncordon healthy healthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := errors.Join(os.RemoveAll("/run/upkeep-test"), os.MkdirAll("/run/upkeep-test", 0o755)); err != nil {
				t.Fatal(err)
			}
			for name, does := range tc.does {
				if err := os.WriteFile("/run/upkeep-test/"+name, []byte(does), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m := up(t)
			id, err := m.Start("patch", "root", false, here)
			if err != nil {
				t.Fatal(err)
			}
			if tc.while != nil {
				m = tc.while(t, m, id)
			}
			m.Wait()
			m.down()
			ended := func(id runner.RunID, as Result, why, steps string) {
				t.Helper()
				var r Run
				if err := durable.ReadJSON(filepath.Join(agentconfig.RunsDir, id.String(), "run.json"), &r); err != nil {
					t.Fatal(err)
				}
				b, _ := os.ReadFile("/run/upkeep-test/ran")
				var ran []string
				for line := range strings.Lines(string(b)) {
					if f := strings.Fields(line); f[0] == id.String() {
						ran = append(ran, f[2])
					}
				}
				if r.Result != as || !strings.Contains(r.reason(), why) || strings.Join(ran, " ") != steps {
					t.Errorf("%s: %s: ran %s\nwant %s: %s: %s", r.Result, r.reason(), ran, as, why, steps)
				}
				if first, _, _ := strings.Cut(steps, " "); !strings.Contains(factsText(r.Facts), first+".done=1") || r.Facts.Dropped != "" {
					t.Errorf("facts: %+v", r.Facts)
				}
			}
			ended(id, tc.want, tc.why, tc.ran)
			if tc.want != Blocked {
				return
			}
			for name := range tc.does {
				if err := os.Remove("/run/upkeep-test/" + name); err != nil {
					t.Fatal(err)
				}
			}
			_ = os.Rename("/usr/libexec/upkeep-test/gone", "/usr/libexec/upkeep-test/patch")
			m = up(t)
			id, err = m.Resume("root", "", false, here)
			if err != nil {
				t.Fatal(err)
			}
			m.Wait()
			m.down()
			ended(id, Succeeded, "", tc.then)
		})
	}
}
