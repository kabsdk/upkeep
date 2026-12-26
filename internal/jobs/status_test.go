package jobs

import (
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

func TestStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["patch"] = []int{0, 1}
		m.up()
		defer m.down()
		status := func() Status {
			t.Helper()
			s, err := m.Status()
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		last := func(job string) LastRun {
			t.Helper()
			all := status().Jobs
			return all[slices.IndexFunc(all, func(l LastRun) bool { return l.Job == job })]
		}
		if s := status(); s.Running != nil || len(s.Blocked) > 0 || len(s.Jobs) != len(m.cfg.Jobs) || slices.ContainsFunc(s.Jobs, func(l LastRun) bool { return l.Run != nil }) {
			t.Errorf("a new machine: %+v", s)
		}

		id := m.start("patch")
		began := time.Now()
		time.Sleep(2500 * time.Millisecond) // under patch
		if r := status().Running; r == nil || r.Run != id || r.By != "root" || !r.Since.Equal(began) || r.Step != "patch" || !r.StepSince.Equal(began.Add(2*time.Second)) {
			t.Errorf("under patch: %+v", r)
		}
		m.Wait()
		if l := last("patch"); *l.Run != id || l.Result != Succeeded || !l.Ended.Equal(began.Add(4*time.Second)) {
			t.Errorf("after it: %+v", l)
		}

		// The one after that blocks the agent. So does one that goes on with it and fails, and the next one frees it.
		id = m.start("patch")
		m.Wait()
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 1, 1, 1} })
		if s := status(); len(s.Blocked) != 1 || s.Blocked[0].Run != id || s.Blocked[0].Step != "patch" {
			t.Errorf("blocked: %+v", s.Blocked)
		}
		id = m.goOn("")
		m.Wait()
		if s, l := status(), last("patch"); len(s.Blocked) != 1 || s.Blocked[0].Run != id || s.Blocked[0].Step != "post-check" || *l.Run != id || l.Result != Blocked {
			t.Errorf("blocked: %+v, %+v", s.Blocked, l)
		}
		id = m.goOn("")
		m.Wait()
		if s, l := status(), last("patch"); len(s.Blocked) > 0 || *l.Run != id || l.Result != Succeeded {
			t.Errorf("resumed: %+v, %+v", s.Blocked, l)
		}

		// A folder that is not a run's, and a run that cannot be read.
		if err := os.Mkdir(m.cmds.Dir(runner.RunID{Job: "patch", Number: 99}), 0o700); err != nil {
			t.Fatal(err)
		}
		if l := last("patch"); *l.Run != id {
			t.Errorf("with another folder: %+v", l)
		}
		if err := os.WriteFile(m.runFile(id), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if l := last("patch"); *l.Run != id || l.Result != "" || l.Why == "" {
			t.Errorf("unreadable: %+v", l)
		}
	})
}

// Between the tries of a step that has to stay well, whoever asks hears how far it is, and not that the last one failed.
func TestStatusOfSteady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, steady)
		m.cmds.exits["post-check"] = []int{1}
		m.up()
		defer m.down()
		running := func() Running {
			t.Helper()
			s, err := m.Status()
			if err != nil || s.Running == nil {
				t.Fatal(s, err)
			}
			return *s.Running
		}
		m.start("steady")
		time.Sleep(25 * time.Second) // the checks before the drain take 12 seconds, the next three steps 3, and the first try 1
		if r := running(); r.Step != "post-check" || r.Try != 1 || r.Failed == "" || r.Passed != 0 || r.NextTry.IsZero() {
			t.Errorf("after a try that failed: %+v", r)
		}
		time.Sleep(30 * time.Second)
		if r := running(); r.Step != "post-check" || r.Try != 2 || r.Failed != "" || r.Passed != 1 || r.Passes != 3 || r.NextTry.IsZero() {
			t.Errorf("after one that passed: %+v", r)
		}
		m.Wait()
		for _, want := range []string{"step post-check: command 06, /post-check: exit code 1; the next try is in 30s\n", "step post-check passed 1 of 3 times in a row; the next try is in 30s\n",
			"step post-check passed 2 of 3 times in a row; the next try is in 30s\n", "step post-check passed in 1m34s\n"} {
			if n := strings.Count(m.told(), want); n != 1 {
				t.Errorf("%d times %q in\n%s", n, want, m.told())
			}
		}
	})
}

// A run that has ended, and waits because agent.json cannot be written, has no step that has to pass again.
func TestStatusAfterTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, steady)
		m.up()
		defer m.down()
		m.start("steady")
		time.Sleep(time.Second)
		room := m.full(m.agentFile())
		time.Sleep(time.Hour)
		if s, err := m.Status(); err != nil || s.Running == nil || s.Running.Passed != 0 || s.Running.Passes != 0 {
			t.Errorf("%+v, %v", s.Running, err)
		}
		room()
		m.Wait()
	})
}

// Whoever asks how the run is hears that it fails again and again, or that it stands still.
func TestStatusOfTrouble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["dump"] = []int{1}
		m.up()
		defer m.down()
		running := func() Running {
			t.Helper()
			s, err := m.Status()
			if err != nil || s.Running == nil {
				t.Fatalf("%+v, %v", s, err)
			}
			return *s.Running
		}
		began := time.Now()
		m.start("backup")
		time.Sleep(time.Minute)
		if r := running(); r.Try != 1 || r.Failed != "command 01, /dump: exit code 1" || !r.NextTry.Equal(began.Add(10*time.Minute+time.Second)) || r.Stuck != "" {
			t.Errorf("between two tries: %+v", r)
		}
		m.cmds.set(func(f *fakeCommands) { f.notMade = 1 << 30 })
		time.Sleep(10 * time.Minute)
		if r := running(); r.Try != 2 || r.Failed == "" || !r.NextTry.IsZero() || r.Stuck != "it waits, because a command cannot be started: its files cannot be made: no space left on device" {
			t.Errorf("the command's files: %+v", r)
		}
		m.cmds.set(func(f *fakeCommands) { f.notMade = 1; f.takes = time.Minute })
		time.Sleep(30 * time.Second)
		if r := running(); r.Stuck != "" || r.Try != 2 {
			t.Errorf("there is room again, and the command runs: %+v", r)
		}
		m.Wait()

		m.cmds.set(func(f *fakeCommands) { f.exits["dump"] = []int{1}; f.takes = time.Second })
		id := m.start("backup")
		time.Sleep(time.Minute)
		room := m.full(m.runFile(id))
		m.cmds.set(func(f *fakeCommands) { f.takes = time.Minute })
		time.Sleep(10 * time.Minute)
		if r := running(); !strings.HasPrefix(r.Stuck, "it waits, because where it is cannot be written down: ") {
			t.Errorf("the run's file: %+v", r)
		}
		room()
		time.Sleep(10 * time.Second)
		if r := running(); r.Stuck != "" || r.Try != 2 || r.Failed == "" {
			t.Errorf("there is room again: %+v", r)
		}
		m.Wait()

		m.cmds.set(func(f *fakeCommands) { f.takes = time.Second; f.exits["patch"] = []int{1} })
		blocked := m.start("patch")
		m.Wait()
		m.goOn("")
		time.Sleep(500 * time.Millisecond)
		if r := running(); r.Resumes == nil || *r.Resumes != blocked || r.Step != "patch" || r.Try != 1 || r.Failed != "" {
			t.Errorf("a resumed one: %+v", r)
		}
		m.Wait()
	})
}

// Until its first command, a run's file says that it never began. Nobody is to hear that while it waits for the disk.
func TestStatusBeforeTheFirstCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		var room func()
		id, err := m.Start("patch", "root", false, func() bool {
			room = m.full(m.runFile(runner.RunID{Job: "patch", Number: 1}))
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		s, err := m.Status()
		if err != nil || s.Running == nil || s.Running.Run != id || s.Running.Step != "pre-check" || s.Running.Stuck == "" || m.cmds.steps() != "" {
			t.Errorf("%+v, %v; ran %s", s.Running, err, m.cmds.steps())
		}
		if i := slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Run != nil }); i >= 0 {
			t.Errorf("%+v", s.Jobs[i])
		}
		room()
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || r.Why != "" {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
	})
}
