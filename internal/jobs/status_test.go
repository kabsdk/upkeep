package jobs

import (
	"os"
	"slices"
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
		if s := status(); s.Running != nil || s.Blocked != nil || len(s.Jobs) != len(m.cfg.Jobs) || slices.ContainsFunc(s.Jobs, func(l LastRun) bool { return l.Run != nil }) {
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

		// The one after that blocks the agent. A run that only unblocks it isn't the job's last one.
		id = m.start("patch")
		m.Wait()
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = []int{1, 1, 1, 1} })
		m.unblock()
		m.Wait()
		if s, l := status(), last("patch"); s.Blocked == nil || s.Blocked.Run != id || *l.Run != id || l.Result != Blocked || l.Unblocked != nil {
			t.Errorf("blocked: %+v, %+v", s.Blocked, l)
		}
		by := m.unblock()
		m.Wait()
		if s, l := status(), last("patch"); s.Blocked != nil || *l.Run != id || l.Result != Blocked || l.Unblocked == nil || *l.Unblocked != by {
			t.Errorf("unblocked: %+v, %+v", s.Blocked, l)
		}

		// A folder that isn't a run's, and a run that can't be read.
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
