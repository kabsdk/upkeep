package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// folders is how many runs of a job the machine has kept.
func (m *machine) folders(job string) int {
	m.t.Helper()
	runs, err := m.numbers()
	if err != nil {
		m.t.Fatal(err)
	}
	return len(runs[job])
}

// asks has the Upkeep server ask for a job so many times, each with the next number, and says how many became a run.
func (m *machine) asks(seq *uint64, job string, times int) (started int) {
	m.t.Helper()
	for range times {
		*seq++
		if a := m.Requested(*seq, m.boot, job, "the schedule nightly"); a.Refused == "" {
			started++
		}
		m.Wait()
	}
	return started
}

// A run that never started a command is a run too: it has a folder, lease messages and a place in the server's database. In
// a group, a job whose first step needs the lease ends so at once when another member says no, which the server can bring
// about, so these must have a limit as well.
func TestStartsWithoutACommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		if _, err := two.Take("root", here); err != nil { // root works on app02 all the while, with the lease
			t.Fatal(err)
		}
		two.Wait()
		two.has("to work on it by hand")
		began, seq := time.Now(), uint64(0)
		started := one.asks(&seq, "move", 50)
		if len(one.cmds.all) != 0 {
			t.Fatalf("it ran %s", one.cmds.steps())
		}
		if took := time.Since(began); started > agentconfig.StartsAnHour {
			t.Errorf("the server started %d runs in %s that ran nothing, and the machine keeps %d folders of them", started, took.Round(time.Second), one.folders("move"))
		}
	})
}

// The steps before the lease run no more than ten times an hour for the Upkeep server, whatever the runs end as, also for
// a job with a min_interval. Each of these is Deferred, because no answer of another member arrives: the server passes
// those on, so it can bring that about. A schedule can still try again the same night.
func TestStartsThatAreDeferred(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2, limited)
		defer n.down()
		n.set(func(n *network) { n.how = func(lease.Message) []time.Duration { return nil } })
		one := n.all[0]
		began, seq := time.Now(), uint64(0)
		started := one.asks(&seq, "limited", 30)
		checks := 0
		for _, c := range one.cmds.all {
			if c.name == "pre-check" {
				checks++
			}
		}
		if took := time.Since(began); took > time.Hour {
			t.Fatalf("it took %s", took)
		}
		if started < 2 {
			t.Errorf("only %d started: a schedule must be able to try again the same night", started)
		}
		if started > agentconfig.StartsAnHour || checks > agentconfig.StartsAnHour {
			t.Errorf("the server started %d runs within the hour, and pre-check ran %d times", started, checks)
		}
	})
}

// A job without the lease has the limit too, for itself: its runs fill the disk like any other's. What the server starts of
// one job takes nothing from another, and nothing from the jobs that need the lease.
func TestStartsWithoutTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, `  harmless:
    steps:
      - {name: look, lease: false, run: [/look]}
  other:
    steps:
      - {name: look, lease: false, run: [/look]}
`)
		m.up()
		defer m.down()
		seq := uint64(0)
		if started := m.asks(&seq, "harmless", 200); started != agentconfig.StartsAnHour || m.folders("harmless") != agentconfig.StartsAnHour {
			t.Errorf("the server started harmless %d times within the hour, and the machine keeps %d folders", started, m.folders("harmless"))
		}
		seq++
		a := m.Requested(seq, m.boot, "harmless", "kabs")
		if want := "harmless is not started: the Upkeep server started it 10 times in the last hour"; !strings.Contains(a.Refused, want) || !strings.Contains(a.Refused, "Root on this machine can: sudo upkeep-agent run harmless") {
			t.Errorf("refused with %q, want %q", a.Refused, want)
		}
		m.Wait()
		for _, job := range []string{"other", "patch"} {
			if started := m.asks(&seq, job, 1); started != 1 {
				t.Errorf("%s is not started after ten runs of another job", job)
			}
		}
		// Root is never bound, and what root starts takes nothing from the server: a timer on the machine may run it every minute.
		for range 20 {
			m.start("other")
			m.Wait()
		}
		if started := m.asks(&seq, "other", 1); started != 1 {
			t.Error("root's runs of a job count for the server's limit")
		}
		time.Sleep(time.Hour)
		if started := m.asks(&seq, "harmless", 1); started != 1 {
			t.Error("harmless is not started an hour later")
		}
	})
}

// The count is the agent's own, in agent.json. It is there after a restart, and when the runs' folders are gone or were
// cleaned up by a clock that was a year ahead. Without agent.json the machine starts anew, as one that was rebuilt.
func TestStartsAreKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer func() { m.down() }()
		seq := uint64(0)
		if started := m.asks(&seq, "reboot", 12); started != agentconfig.StartsAnHour {
			t.Fatalf("%d started", started)
		}
		m.down()
		m.up()
		if started := m.asks(&seq, "reboot", 1); started != 0 {
			t.Error("a restart of the agent forgets the count")
		}
		for n := range uint64(agentconfig.StartsAnHour) { // file times come from Linux, outside the synctest clock
			if err := os.Chtimes(m.cmds.Dir(runner.RunID{Job: "reboot", Number: n + 1}), time.Now(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		m.deleteOld(t.Context(), time.Now().Add(365*24*time.Hour))
		if n := m.folders("reboot"); n > 2 {
			t.Fatalf("the clean-up left %d runs", n)
		}
		if started := m.asks(&seq, "reboot", 1); started != 0 {
			t.Error("the clean-up by a clock that is a year ahead forgets the count")
		}
		m.down()
		if err := os.RemoveAll(m.cmds.spool); err != nil {
			t.Fatal(err)
		}
		m.up()
		if started := m.asks(&seq, "reboot", 1); started != 0 {
			t.Error("without the runs' folders the count is forgotten")
		}
		m.down()
		if err := os.Remove(m.agentFile()); err != nil {
			t.Fatal(err)
		}
		m.up()
		seq = 0 // the agent has forgotten the requests too
		if started := m.asks(&seq, "reboot", 1); started != 1 {
			t.Error("a machine without agent.json does not start anew")
		}
	})
}

// The same request, asked twice because its answer was lost, counts once.
func TestStartsCountARequestOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		for seq := uint64(1); seq <= agentconfig.StartsAnHour; seq++ {
			for range 3 {
				if a := m.Requested(seq, m.boot, "backup", "kabs"); a.Refused != "" {
					t.Fatalf("request %d: %s", seq, a.Refused)
				}
			}
			m.Wait()
		}
		if n := m.folders("backup"); n != agentconfig.StartsAnHour {
			t.Errorf("%d runs", n)
		}
	})
}

// A request that is refused is no start: after ten of them the server may still start the job.
func TestStartsDoNotCountRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the clock begins at midnight UTC
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.up()
		defer m.down()
		time.Sleep(7 * time.Hour)
		seq := uint64(0)
		if started := m.asks(&seq, "at-night", 15); started != 0 {
			t.Fatalf("%d started outside the window", started)
		}
		time.Sleep(16 * time.Hour)
		if started := m.asks(&seq, "at-night", 1); started != 1 {
			t.Error("refused requests count as starts")
		}
	})
}

// While agent.json cannot be written, the server gets no run: the request is not refused for good, and what it leaves on the
// disk is an empty run that never began. That was so before the count, which is in the same write.
func TestStartsWhileTheAgentsFileCannotBeWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		room := m.full(m.agentFile())
		seq := uint64(0)
		for range 30 {
			if a := m.Requested(seq+1, m.boot, "backup", "kabs"); a.Refused == "" || a.Last != seq {
				t.Fatalf("%+v", a)
			}
		}
		if len(m.cmds.all) != 0 {
			t.Errorf("it ran %s", m.cmds.steps())
		}
		t.Logf("%d folders of runs that never began", m.folders("backup"))
		room()
		if started := m.asks(&seq, "backup", 12); started != agentconfig.StartsAnHour {
			t.Errorf("%d started once the disk had room", started)
		}
	})
}

// Ten an hour are ten, however many runs come in between that had nothing to do before the lease: those count too, so
// there cannot be a hundred of them to push the others out of sight. This is area 1's TestArea1TenAnHourAfterManyRuns.
func TestStartsAfterManyRunsWithNothingToDo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, `  by-day:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`)
		m.up()
		defer m.down()
		first, seq, leased := time.Now(), uint64(0), 0
		ask := func(code int) {
			m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{code} })
			before := len(m.cmds.all)
			m.asks(&seq, "by-day", 1)
			if len(m.cmds.all) > before+1 { // more than the pre-check: it went on with the lease
				leased++
			}
		}
		for range 3 {
			for range agentconfig.StartsAnHour - 1 {
				ask(0)
			}
			for range 100 {
				ask(11)
			}
		}
		if took := time.Since(first); took >= time.Hour || leased > agentconfig.StartsAnHour || m.folders("by-day") > agentconfig.StartsAnHour {
			t.Errorf("the server started %d runs with the lease, and %d in all, in %s", leased, m.folders("by-day"), took.Round(time.Second))
		}
	})
}

// A time zone that cannot be read refuses what it refused before the count: a job with a remote_limit, which needs the
// machine's local time, and a job that needs the lease. No other job is refused for it.
func TestStartsWhenTheZoneCannotBeRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg, m.zone = testConfig(t, limited), filepath.Join(t.TempDir(), "localtime")
		if err := os.WriteFile(m.zone, []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer func() { m.down() }()
		for _, job := range []string{"patch", "limited", "at-night"} {
			_, err := m.StartRemote(job, "the schedule nightly", here)
			refuses(t, err, "the agent cannot tell the machine's local time: ")
		}
		if _, err := m.StartRemote("backup", "the schedule nightly", here); err != nil {
			t.Errorf("a job without the lease and without a remote_limit: %v", err)
		}
		m.Wait()
	})
}

// If the clock is set back, a start of the future counts as one of now: for an hour, and not until the clock has caught up,
// which could be years.
func TestStartsAfterTheClockWasSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer func() { m.down() }()
		seq := uint64(0)
		if started := m.asks(&seq, "backup", agentconfig.StartsAnHour); started != agentconfig.StartsAnHour {
			t.Fatalf("%d started", started)
		}
		m.down()
		// As if the clock had been a year ahead then: synctest's own clock cannot be set back.
		var a agentState
		if err := durable.ReadJSON(m.agentFile(), &a); err != nil {
			t.Fatal(err)
		}
		for i, at := range a.Starts["backup"] {
			a.Starts["backup"][i] = at.AddDate(1, 0, 0)
		}
		if err := durable.WriteJSON(m.agentFile(), a); err != nil {
			t.Fatal(err)
		}
		m.up()
		if started := m.asks(&seq, "backup", 1); started != 0 {
			t.Error("starts that the clock puts in the future do not count, so each time the clock is set back, the server has ten more")
		}
		time.Sleep(30 * time.Minute)
		m.down() // what it took them for is written down: a restart does not begin the hour again
		m.up()
		time.Sleep(30*time.Minute + time.Second)
		if started := m.asks(&seq, "backup", 1); started != 1 {
			t.Error("an hour later the server is still refused: it would be until the clock has caught up")
		}
	})
}

// If what the agent kept of a job's last run is gone, agent.json still says that there was one, and when it began. The agent
// cannot tell whether that run counts for min_interval, and takes it that it does: the server waits, and may start the job
// when the interval is over, without anybody's help. This is area 2's TestArea2LastRunMissing.
func TestLastRunGone(t *testing.T) {
	for name, lose := range map[string]func(*machine, runner.RunID) error{
		"only run.json is gone": func(m *machine, id runner.RunID) error { return os.Remove(m.runFile(id)) },
		"its folder is gone":    func(m *machine, id runner.RunID) error { return os.RemoveAll(m.cmds.Dir(id)) },
		"every run is gone":     func(m *machine, _ runner.RunID) error { return os.RemoveAll(m.cmds.spool) },
	} {
		for _, by := range []string{"root", "the server"} {
			t.Run(name+", started by "+by, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := newMachine(t)
					m.cfg = testConfig(t, limited)
					m.up()
					defer func() { m.down() }()
					began := time.Now()
					start := func() (runner.RunID, error) { return m.Start("limited", "root", false, here) }
					if by != "root" {
						start = func() (runner.RunID, error) { return m.StartRemote("limited", "the schedule nightly", here) }
					}
					id, err := start()
					if err != nil {
						t.Fatal(err)
					}
					m.Wait()
					time.Sleep(time.Hour)
					if err := lose(m, id); err != nil {
						t.Fatal(err)
					}
					m.down() // and it knows after a restart too
					m.up()
					_, err = m.StartRemote("limited", "the schedule nightly", here)
					refuses(t, err, "limited #1 began at "+began.UTC().Format(time.DateTime)+" UTC, and what the agent kept of it in "+m.runsDir()+
						" is gone, so it takes it that the run changed the machine: remote_limit.min_interval is 16h, so not before "+
						began.Add(16*time.Hour).UTC().Format(time.DateTime)+" UTC by this machine's clock. Root on this machine can: sudo upkeep-agent run limited")
					time.Sleep(15 * time.Hour)
					if _, err := m.StartRemote("limited", "the schedule nightly", here); err != nil {
						t.Errorf("when the interval is over: %v", err)
					}
					m.Wait()
				})
			})
		}
	}
}

// A run that said "not now" and is still there does not count, as before: a schedule can try again the same night. And an
// agent.json of an older version, which does not say when the last run began, changes nothing.
func TestLastRunGoneNotThese(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.cmds.exits["pre-check"] = []int{12}
		m.up()
		defer func() { m.down() }()
		id, err := m.StartRemote("limited", "the schedule nightly", here)
		if err != nil {
			t.Fatal(err)
		}
		m.Wait()
		if _, err := m.StartRemote("limited", "the schedule nightly", here); err != nil {
			t.Errorf("after a run that said not now: %v", err)
		}
		m.Wait()
		m.down()
		var a agentState
		if err := durable.ReadJSON(m.agentFile(), &a); err != nil {
			t.Fatal(err)
		}
		a.Began = nil
		if err := errors.Join(durable.WriteJSON(m.agentFile(), a), os.RemoveAll(m.cmds.Dir(runner.RunID{Job: "limited", Number: id.Number + 1}))); err != nil {
			t.Fatal(err)
		}
		m.up()
		if _, err := m.StartRemote("limited", "the schedule nightly", here); err != nil {
			t.Errorf("with an older version's agent.json: %v", err)
		}
		m.Wait()
	})
}

// If agent.json is gone, and so is the run.json of a run that has started a command, nobody knows how far that run came:
// the agent is blocked, as for a run.json that it cannot read, and does not take the folder for one that is not a run's. This
// is area 2's TestArea2BothFilesGone.
func TestBothFilesGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("patch")
		time.Sleep(500 * time.Millisecond) // the pre-check runs, without the lease
		m.down()
		if err := errors.Join(os.Remove(m.runFile(id)), os.Remove(m.agentFile())); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer m.down()
		m.Wait() // for its last command
		_, err := m.Start("patch", "root", false, here)
		refuses(t, err, "agent.json is gone, and this run cannot be read: its run.json is gone, and it has started commands")
		m.Wait()
	})
}
