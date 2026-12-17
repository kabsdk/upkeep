package jobs

import (
	"context"
	"errors"
	"log/slog"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/runner"
)

// These tests run whole jobs with the real command runner and systemd, as root, on a machine made for them:
// test/systemd/run.sh runs them in a container. Anywhere else they are skipped.

const systemdJobs = `
version: 1
agent_name: app01.example.com
upkeep_server: {name: patch01.example.com}
jobs:
  patch:
    steps:
      - {name: pre-check, run: [/usr/libexec/upkeep-test/step, look]}
      - {name: drain, lease: true, undo: uncordon, run: [/usr/libexec/upkeep-test/step, drain]}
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

func up(t *testing.T) onMachine {
	t.Helper()
	r := agentconfig.CheckData([]byte(systemdJobs), agentconfig.Machine)
	if !r.OK() {
		t.Fatal(r.Problems)
	}
	ctx, kill := context.WithCancel(context.Background())
	e, err := Open(ctx, r.Config, runner.New(agentconfig.RunsDir, "/usr/bin/upkeep-agent"), slog.New(slog.NewTextHandler(t.Output(), nil)),
		new(seen), noServer{})
	if err != nil {
		t.Fatal(err)
	}
	return onMachine{e, kill}
}

func (m onMachine) down() { m.kill(); m.Close() }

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
	if err := os.MkdirAll(agentconfig.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A disk of its own, as somebody may give it. It is small, and one of the tests fills it.
	if out, err := osexec.Command("mount", "-t", "tmpfs", "-o", "size=1m,mode=0700", "tmpfs", agentconfig.StateDir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	defer func() {
		if out, err := osexec.Command("umount", agentconfig.StateDir).CombinedOutput(); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	}()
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
	}{
		{"all is well", nil, nil, all, Succeeded, ""},
		{"a reboot is needed", map[string]string{"patch": "exit 10"}, nil, all, RebootPending, ""},
		{"not now", map[string]string{"drain": "exit 12"}, nil, "look drain uncordon healthy healthy", Deferred, "exit code 12"},
		{"the patch is gone", map[string]string{"drain": "mv /usr/libexec/upkeep-test/patch /usr/libexec/upkeep-test/gone", "uncordon": "mv /usr/libexec/upkeep-test/gone /usr/libexec/upkeep-test/patch"},
			nil, "look drain uncordon healthy healthy", Failed, "step patch: command 03, /usr/libexec/upkeep-test/patch patch: couldn't be started: /usr/libexec/upkeep-test/patch doesn't exist; the step has changed nothing"},
		{"tries", map[string]string{"healthy": "rm /run/upkeep-test/healthy; exit 1"}, nil, all + " healthy", Succeeded, ""},
		{"abort", map[string]string{"look": "trap 'exit 0' TERM; sleep 60 & wait"}, func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			waitFor(t, "look")
			if err := m.Abort(t.Context(), id, "root"); err != nil {
				t.Error(err)
			}
			return m
		}, "look", Aborted, "aborted by root"},
		{"the agent restarts", map[string]string{"patch": "sleep 3; exit 10"}, func(t *testing.T, m onMachine, _ runner.RunID) onMachine {
			waitFor(t, "patch")
			m.down()
			return up(t)
		}, all, RebootPending, ""},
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
		}, all + " healthy", Succeeded, ""},
		// The last one: after it, the agent takes no more of these jobs.
		{"systemctl stops a command", map[string]string{"patch": "trap 'exit 0' TERM; sleep 60 & wait"}, func(t *testing.T, m onMachine, id runner.RunID) onMachine {
			waitFor(t, "patch")
			if out, err := osexec.Command("systemctl", "stop", "upkeep-"+id.String()+"-03").CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, out)
			}
			return m
		}, "look drain patch", Blocked, "step patch: command 03, /usr/libexec/upkeep-test/patch patch: stopped before it was done"},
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
			var r Run
			if err := durable.ReadJSON(filepath.Join(agentconfig.RunsDir, id.String(), "run.json"), &r); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile("/run/upkeep-test/ran")
			var ran []string
			for line := range strings.Lines(string(b)) {
				f := strings.Fields(line)
				if f[0] != id.String() {
					t.Errorf("UPKEEP_RUN is %s in %s", f[0], id)
				}
				ran = append(ran, f[2])
			}
			if r.Result != tc.want || !strings.Contains(r.reason(), tc.why) || strings.Join(ran, " ") != tc.ran {
				t.Errorf("%s: %s: ran %s\nwant %s: %s: %s", r.Result, r.reason(), ran, tc.want, tc.why, tc.ran)
			}
			if r.Facts.Before["look.done"].Value != "1" || r.Facts.Dropped != "" {
				t.Errorf("facts: %+v", r.Facts)
			}
		})
	}
}
