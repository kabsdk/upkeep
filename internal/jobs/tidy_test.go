package jobs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/runner"
)

// What is over the limit is cut once, when the run has ended, wherever the agent restarts. The run keeps the limit that
// it started with: what was cut meanwhile follows from that.
func TestTrim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg.Runs.MaxOutput = agentconfig.Size{Bytes: 64 << 10}
		m.cmds.over = 3 << 20
		m.up()
		id := m.start("patch")
		time.Sleep(2500 * time.Millisecond)
		m.down()
		m.cfg.Runs.MaxOutput = agentconfig.Size{Bytes: 1 << 30}
		m.up()
		time.Sleep(500 * time.Millisecond)
		if len(m.cmds.trims) > 0 {
			t.Errorf("before its end: %q", m.cmds.trims)
		}
		// The run has ended, and the new files are there. That cannot be noted before the agent restarts.
		time.Sleep(900 * time.Millisecond)
		room := m.full(m.runFile(id))
		m.cmds.set(func(f *fakeCommands) { f.trims = nil })
		time.Sleep(time.Minute)
		m.down()
		room()
		m.up()
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || r.MaxOutput != 64<<10 || r.Cut != 3<<20 {
			t.Errorf("%s: %s; at most %d, %d cut", r.Result, r.Why, r.MaxOutput, r.Cut)
		}
		if got := m.cmds.trims; len(got) == 0 || got[len(got)-1] != "patch-1 in place" || slices.Index(got, "patch-1 in place") != len(got)-1 ||
			slices.ContainsFunc(got[:len(got)-1], func(s string) bool { return s != "trim patch-1 to 65536" }) {
			t.Errorf("%q", got)
		}
		if slices.ContainsFunc(m.cmds.limits, func(n int64) bool { return n != 64<<10 }) {
			t.Errorf("the commands were followed with %d", m.cmds.limits)
		}
		const want = "patch-1: its commands wrote more than runs.max_output, 64KB, so 3MB was cut out of the middle\npatch-1: succeeded after "
		if got := m.told(); strings.Count(got, want) != 1 {
			t.Errorf("got\n%s", got)
		}

		// The new files are noted, and not yet in place when the agent goes down.
		m.cmds.set(func(f *fakeCommands) { f.trims = nil })
		agent := m.agent
		agent.Current = &current{RunID: id}
		if err := durable.WriteJSON(m.agentFile(), agent); err != nil {
			t.Fatal(err)
		}
		m.up()
		m.Wait()
		defer m.down()
		if got := m.cmds.trims; !slices.Equal(got, []string{"patch-1 in place"}) {
			t.Errorf("%q", got)
		}
	})
}

// Also when the agent cannot read the run, and only waits for its last command to end.
func TestTrimUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.over = 3 << 20
		m.up()
		id := m.start("patch")
		time.Sleep(500 * time.Millisecond)
		m.down()
		if err := os.WriteFile(m.runFile(id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer m.down()
		m.Wait()
		if got := m.cmds.trims; !slices.Equal(got, []string{"trim patch-1 to 5242880", "patch-1 in place"}) || slices.Contains(m.cmds.limits, 0) {
			t.Errorf("%q, followed with %d", got, m.cmds.limits)
		}
		const want = "patch-1: its commands wrote more than runs.max_output, 5MB, so 3MB was cut out of the middle\npatch-1: blocked: "
		if got := m.told(); strings.Count(got, want) != 1 {
			t.Errorf("got\n%s", got)
		}
	})
}

// That the output cannot be cut is no reason for a run not to end.
func TestTrimFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.over = -1
		m.up()
		defer m.down()
		id := m.start("patch")
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || r.Cut != 0 {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
		if got := m.told(); !strings.Contains(got, "patch-1: its output could not be cut, and may have zeros where the middle was: no space left on device\n") ||
			strings.Contains(got, "cut out of the middle") || len(m.cmds.trims) != 1 {
			t.Errorf("got\n%s%q", got, m.cmds.trims)
		}
	})
}

func TestOldRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		var log bytes.Buffer
		m.logs = &log
		m.cfg.Runs.Keep = agentconfig.Duration{Duration: 10 * 24 * time.Hour}
		m.up()
		for range 3 {
			m.start("backup")
			m.Wait()
		}
		for range 2 {
			m.start("k3s")
			m.Wait()
			m.start("pg")
			m.Wait()
		}
		// patch #2 blocks the agent, and #3 and #4 do not unblock it. k3s #2 cannot be read,
		// so nobody knows whether #1 is the last that counts.
		m.start("patch")
		m.Wait()
		m.cmds.set(func(f *fakeCommands) {
			f.exits["patch"], f.exits["post-check"] = []int{1}, []int{1, 1, 1, 1, 1, 1, 1, 1}
		})
		m.start("patch")
		m.Wait()
		for range 2 {
			m.unblock()
			m.Wait()
		}
		if err := os.WriteFile(m.runFile(runner.RunID{Job: "k3s", Number: 2}), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		runs := m.cmds.spool
		outside := filepath.Join(m.dir, "outside")
		for _, dir := range []string{outside, runs + "/lost+found", runs + "/removed-1", runs + "/removed-2", runs + "/patch-1-copy"} {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.Symlink(outside, runs+"/backup-0"), os.WriteFile(runs+"/pg-0", nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		there := func() string {
			t.Helper()
			var names []string
			entries, err := os.ReadDir(runs)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				names = append(names, e.Name())
			}
			return strings.Join(names, " ")
		}
		// The files' times are the machine's, and not this test's.
		changed := func(ago time.Duration, names ...string) {
			t.Helper()
			for _, name := range names {
				if err := os.Chtimes(filepath.Join(runs, name), time.Time{}, time.Now().Add(-ago)); err != nil {
					t.Fatal(err)
				}
			}
		}
		all := there()
		const keep = 10 * 24 * time.Hour
		changed(keep-2*time.Hour, strings.Fields(all)...)
		id := m.start("backup")
		changed(2*keep, id.String())
		m.deleteOld(t.Context(), time.Now())
		if got := there(); got != strings.Replace(all, "backup-3", "backup-3 backup-4", 1) {
			t.Errorf("too early: %s", got)
		}
		m.Wait()

		changed(2*keep, "backup-4")
		time.Sleep(4 * time.Hour) // nobody has to do anything for it
		synctest.Wait()
		const want = "backup-0 backup-4 k3s-1 k3s-2 lost+found patch-1-copy patch-2 patch-3 patch-4 pg-0 pg-2 removed-2"
		if got := there(); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		if got := log.String(); strings.Count(got, `msg="deleted, as it is older than runs.keep, 10d" run=`) != 6 || !strings.Contains(got, " run=patch-1 job=patch\n") {
			t.Errorf("the log says %s", got)
		}
		if s, err := m.Status(); err != nil || *s.Jobs[slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "patch" })].Run != s.Blocked[0].Run {
			t.Errorf("%+v, %v", s, err)
		}
		// Once it is unblocked and has patched again, they are not needed any more. The agent does it when it starts, too.
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
		m.unblock()
		m.Wait()
		m.start("patch")
		m.Wait()
		m.down()
		changed(2*keep, "patch-2", "patch-3", "patch-4", "patch-5", "patch-6")
		m.up()
		synctest.Wait()
		defer m.down()
		if got := there(); got != "backup-0 backup-4 k3s-1 k3s-2 lost+found patch-1-copy patch-6 pg-0 pg-2 removed-2" {
			t.Errorf("after that: %s", got)
		}
		if id := m.start("patch"); id.Number != 7 {
			t.Errorf("the next one is %s", id)
		}
		m.Wait()
	})
}

// A job's last run is not always the one that matters: somebody has taken the lease out of the job that blocked the agent,
// and it has run since. And a folder that somebody has made by hand may have a higher number than the run that is going on.
func TestNeededRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		m.down()
		m.cfg.Jobs["patch"] = m.cfg.Jobs["backup"]
		m.up()
		defer m.down()
		m.start("patch")
		m.Wait()
		going := m.start("backup")
		synctest.Wait() // else it may write into the folder after Chtimes
		byHand := runner.RunID{Job: "backup", Number: 9}
		if err := os.Mkdir(m.cmds.Dir(byHand), 0o700); err != nil {
			t.Fatal(err)
		}
		runs, err := filepath.Glob(m.cmds.spool + "/*")
		if err != nil || len(runs) != 4 {
			t.Fatalf("%q, %v", runs, err)
		}
		for _, dir := range runs {
			if err := os.Chtimes(dir, time.Time{}, time.Now().Add(-2*m.cfg.Runs.Keep.Duration)); err != nil {
				t.Fatal(err)
			}
		}
		if old, err := m.old(time.Now()); err != nil || len(old) > 0 {
			t.Errorf("it would delete %v while %s blocks the agent and %s is going on, %v", old, m.agent.blocked().Run, going, err)
		}
		m.Wait()
	})
}

// The last run that counts for min_interval stays, also if later ones that do not count have come after it: the clock was a year ahead
// when the agent looked for old runs, and is right again.
func TestOldRunsAfterAWrongClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.up()
		defer m.down()
		first := m.start("limited")
		m.Wait()
		original := m.read(first)
		if !original.counts() {
			t.Fatal("first run must count")
		}
		m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{12} })
		second := m.start("limited")
		m.Wait()
		if m.read(second).Result != Deferred {
			t.Fatal("want a deferral")
		}
		// File modification times come from Linux, outside the synctest clock.
		if err := os.Chtimes(m.cmds.Dir(first), time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := m.StartRemote("limited", "schedule night", here); err == nil || !strings.Contains(err.Error(), "min_interval") {
			t.Fatalf("before cleanup: %v", err)
		}
		m.deleteOld(t.Context(), time.Now().Add(365*24*time.Hour))
		if id, err := m.StartRemote("limited", "schedule night", here); err == nil {
			m.Wait()
			t.Errorf("after clock correction: %s accepted %s after %s with min_interval=16h", id, m.read(id).Started.Sub(original.Started), first)
		} else if !strings.Contains(err.Error(), "min_interval") {
			t.Fatal(err)
		}
	})
}

// Somebody kept copies of a run beside the runs. They are not runs: they do not block the agent when agent.json is gone, and do not
// keep the server from starting the job.
func TestCopiesAreNoRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		m.cmds.exits["patch"] = []int{1}
		m.start("patch")
		m.Wait()
		id, err := m.Unblock("root", here)
		if err != nil {
			t.Fatal(err)
		}
		m.Wait()
		if r := m.read(id); r.Result != Succeeded {
			t.Fatalf("not unblocked: %s: %s", r.Result, r.reason())
		}
		m.start("backup")
		m.Wait()
		m.down()
		for _, x := range [][2]string{{"patch-1", "keep-patch-1"}, {"backup-1", "backup-9"}} {
			if err := os.CopyFS(filepath.Join(m.cmds.spool, x[1]), os.DirFS(filepath.Join(m.cmds.spool, x[0]))); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(m.dir, "agent.json")); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer m.down()
		if b := m.agent.blocked(); b != nil {
			t.Errorf("a copy blocks the agent: %+v", b)
		}
		if r, err := m.lastChange("backup"); err != nil || r == nil || r.ID.Number != 1 {
			t.Errorf("the last run of backup that counts: %+v, %v", r, err)
		}
	})
}

// Only a run's own folder is deleted. Somebody may have put notes there, or a copy of a run after a bad night.
func TestCleanUpLeavesOtherFolders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		for range 2 {
			m.start("backup")
			m.Wait()
		}
		runs := m.cmds.spool
		var names []string
		for _, n := range []string{"notes-1", "notes-2"} {
			if err := errors.Join(os.Mkdir(filepath.Join(runs, n), 0o700), os.WriteFile(filepath.Join(runs, n, "what-we-saw.txt"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			names = append(names, filepath.Join(n, "what-we-saw.txt"))
		}
		for _, n := range []string{"keep-backup-1", "keep-backup-2"} {
			if err := os.CopyFS(filepath.Join(runs, n), os.DirFS(filepath.Join(runs, "backup-1"))); err != nil {
				t.Fatal(err)
			}
			names = append(names, filepath.Join(n, "run.json"))
		}
		old := time.Now().Add(-2 * m.cfg.Runs.Keep.Duration)
		for _, n := range append(names, "backup-1/x") {
			if err := os.Chtimes(filepath.Join(runs, filepath.Dir(n)), old, old); err != nil {
				t.Fatal(err)
			}
		}
		m.deleteOld(t.Context(), time.Now())
		for _, n := range names {
			if _, err := os.Stat(filepath.Join(runs, n)); err != nil {
				t.Errorf("no run's own folder, and it was deleted: %v", err)
			}
		}
		if _, err := os.Stat(filepath.Join(runs, "backup-1")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the old run is still there: %v", err)
		}
	})
}
