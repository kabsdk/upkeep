package jobs

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

const limited = `  limited:
    remote_limit: {min_interval: 16h}
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  at-night:
    remote_limit: {window: "22:00-06:00"}
    steps:
      - {name: dump, lease: false, run: [/dump]}
  ours:
    remote: false
    steps:
      - {name: restore, lease: false, run: [/restore]}
`

// The config says when the Upkeep server may start a job. Root may at any time.
func TestStartRemote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the clock begins at midnight UTC
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.up()
		defer func() { m.down() }()
		remote := func(job string) runner.RunID {
			t.Helper()
			id, err := m.StartRemote(job, "the schedule nightly", here)
			if err != nil {
				t.Fatal(err)
			}
			m.Wait()
			return id
		}
		no := func(job, why string) {
			t.Helper()
			_, err := m.StartRemote(job, "the schedule nightly", here)
			refuses(t, err, why)
		}

		no("ours", "the config has remote: false for ours, so only root on this machine can start it: sudo upkeep-agent run ours")
		m.start("ours")
		m.Wait()

		remote("at-night")
		time.Sleep(6 * time.Hour)
		no("at-night", "the config does not let the Upkeep server start at-night now: it is 06:00 by this machine's clock, and remote_limit.window is 22:00-06:00. "+
			"Root on this machine can: sudo upkeep-agent run at-night")
		m.start("at-night")
		m.Wait()
		time.Sleep(16 * time.Hour)
		remote("at-night")

		// A run that said not now does not count, and neither does one that never ran a command.
		for _, says := range []string{"A run counts once it has started a command, also if it was aborted or has failed,",
			"Only a run of a job with the lease that ended as Deferred or Nothing to do before its first step with it does not count"} {
			if !strings.Contains(theSpec(t), says) {
				t.Errorf("the spec does not say %q", says)
			}
		}
		m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{12} })
		if r := m.read(remote("limited")); r.Result != Deferred {
			t.Errorf("%s", r.Result)
		}
		if _, err := m.StartRemote("limited", "the schedule nightly", func() bool { return false }); err != nil {
			t.Error(err)
		}
		m.Wait()
		began := time.Now()
		id := remote("limited")
		no("limited", id.Title()+" began at "+began.UTC().Format(time.DateTime)+" UTC, and remote_limit.min_interval is 16h, so not before "+
			began.UTC().Add(16*time.Hour).Format(time.DateTime)+" UTC by this machine's clock")
		time.Sleep(15 * time.Hour)
		no("limited", "remote_limit.min_interval is 16h")

		// It counts whoever started the job, also after a restart, and after runs that said not now.
		m.start("limited")
		m.Wait()
		m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{12} })
		m.start("limited")
		m.Wait()
		m.down()
		m.up()
		time.Sleep(2 * time.Hour)
		no("limited", "limited #4 began at")
		time.Sleep(14 * time.Hour)
		id = remote("limited")

		// What cannot be read may have changed the machine a moment ago.
		time.Sleep(48 * time.Hour)
		if err := os.WriteFile(m.runFile(id), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		no("limited", "the agent cannot tell when the job ran last")
		m.start("limited")
	})
}

// What the agent says of when the server may start a job again is what its answer to a request says.
func TestAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited+`  look:
    steps:
      - {name: look, lease: false, run: [/look]}
  mine:
    remote: false
    remote_limit: {min_interval: 16h}
    steps:
      - {name: look, lease: false, run: [/look]}
`)
		m.up()
		defer func() { m.down() }()
		is := func(when string, want ...Again) {
			t.Helper()
			for range 2 { // the second time it goes by what it has read
				if got := m.State().Again; !slices.EqualFunc(got, want, func(a, b Again) bool { return a.Job == b.Job && a.Run == b.Run && a.From.Equal(b.From) }) {
					t.Errorf("%s: %+v, not %+v", when, got, want)
				}
			}
		}
		is("no run yet", Again{Job: "limited"})

		began := time.Now()
		id := m.start("limited")
		m.Wait()
		first := Again{"limited", began.Add(16 * time.Hour), id}
		is("after a run", first)
		_, err := m.StartRemote("limited", "ann", here)
		refuses(t, err, "so not before "+first.From.UTC().Format(time.DateTime))

		m.cmds.set(func(f *fakeCommands) { f.exits["pre-check"] = []int{11} })
		m.start("limited")
		m.Wait()
		is("one that had nothing to do", first)
		m.down()
		m.up()
		is("after a restart", first)
		time.Sleep(20 * time.Hour)
		is("once it may", first)

		// The ten starts of the hour hold up each job that needs the lease, and one that does not has its own.
		var starts []time.Time
		for range 10 {
			starts = append(starts, time.Now())
			if _, err := m.StartRemote("look", "ann", here); err != nil {
				t.Fatal(err)
			}
			m.Wait()
			time.Sleep(time.Minute)
		}
		look := Again{Job: "look", From: starts[0].Add(time.Hour)}
		is("ten starts", first, look)
		for range 10 {
			if _, err := m.StartRemote("patch", "ann", here); err != nil {
				t.Fatal(err)
			}
			m.Wait()
		}
		got := m.State().Again
		if len(got) != 9 || got[1].Job != "limited" || got[1].Run != (runner.RunID{}) || !got[1].From.After(first.From) || got[2].Job != "look" || !got[2].From.Equal(look.From) {
			t.Errorf("ten starts of a job that needs the lease: %+v", got)
		}
		time.Sleep(time.Hour)
		is("an hour later", first)

		// One of which the agent cannot tell when it ran is not there, which says so.
		if err := os.WriteFile(m.runFile(id), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.down()
		m.up()
		is("unreadable")
	})
}

// A run whose files are gone counts, as it may have changed the machine.
func TestAgainGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.up()
		defer func() { m.down() }()
		began := time.Now()
		id := m.start("limited")
		m.Wait()
		m.down()
		if err := os.RemoveAll(m.commands.Dir(id)); err != nil {
			t.Fatal(err)
		}
		m.up()
		if got := m.State().Again; len(got) != 1 || got[0].Run != id || !got[0].From.Equal(began.Add(16*time.Hour)) {
			t.Errorf("%+v", got)
		}
		_, err := m.StartRemote("limited", "ann", here)
		refuses(t, err, "limited #1 began at "+began.UTC().Format(time.DateTime)+" UTC, and what the agent kept of it in ")
	})
}

// A run that was aborted or failed before the lease counts too, or the server could repeat the steps before it without
// end. And whoever the server names as having asked, the run says that the server named them.
func TestRunsThatCount(t *testing.T) {
	for name, tc := range map[string]struct {
		exits  []int // of pre-check
		abort  bool
		counts bool
	}{
		"aborted before the lease":       {nil, true, true},
		"failed before the lease":        {[]int{1}, false, true},
		"nothing to do before the lease": {[]int{11}, false, false},
		"not now, before the lease":      {[]int{12}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cfg = testConfig(t, limited)
				m.cmds.exits["pre-check"] = tc.exits
				m.up()
				defer m.down()
				id, err := m.StartRemote("limited", "root", here)
				if err != nil {
					t.Fatal(err)
				}
				if tc.abort {
					time.Sleep(500 * time.Millisecond)
					if err := m.Abort(t.Context(), id, "root"); err != nil {
						t.Fatal(err)
					}
				}
				m.Wait()
				if r := m.read(id); r.Steps[1].Commands != 0 || r.By != "the Upkeep server, for root" {
					t.Errorf("%+v", r)
				}
				_, err = m.StartRemote("limited", "root", here)
				if tc.counts {
					refuses(t, err, id.Title()+" began at")
				} else if err != nil {
					t.Error(err)
				}
				m.Wait()
			})
		})
	}
}

// A blocked agent says that it is blocked, and not that root can start the job.
func TestBlockedBeforeTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.cmds.exits["patch"] = []int{1}
		m.up()
		defer m.down()
		m.start("limited")
		m.Wait()
		_, err := m.StartRemote("limited", "the schedule nightly", here)
		refuses(t, err, "it is blocked since")
	})
}

// A run that goes on with a blocked one is a run of the job like any other: min_interval counts from it.
func TestResumeCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.cmds.exits["patch"] = []int{1}
		m.up()
		defer m.down()
		m.start("limited")
		m.Wait()
		time.Sleep(20 * time.Hour)
		m.goOn("")
		m.Wait()
		_, err := m.StartRemote("limited", "the schedule nightly", here)
		refuses(t, err, "min_interval")
		time.Sleep(20 * time.Hour)
		if _, err := m.StartRemote("limited", "the schedule nightly", here); err != nil {
			t.Error(err)
		}
		m.Wait()
	})
}

// The window is in the machine's time zone, as it is now.
func TestRemoteWindowZone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // midnight UTC is 05:30 in India
		m := newMachine(t)
		m.cfg, m.zone = testConfig(t, limited), "/usr/share/zoneinfo/Asia/Kolkata"
		if _, err := os.Stat(m.zone); err != nil {
			t.Skip(err)
		}
		m.up()
		defer m.down()
		time.Sleep(time.Hour)
		_, err := m.StartRemote("at-night", "kabs", here)
		refuses(t, err, "it is 06:30 by this machine's clock")
	})
}

// The server can start no more than ten runs an hour of the jobs that need the lease, of all of them together and also of
// one with a min_interval. Each other job has ten of its own. Root can, and what root starts is not counted.
func TestTenAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited+`  harmless:
    steps:
      - {name: look, lease: false, run: [/look]}
  by-day:
    remote_limit: {window: "00:00-23:59"}
    steps:
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`)
		m.up()
		defer func() { m.down() }()
		remote := func(job string) error {
			_, err := m.StartRemote(job, "the schedule nightly", here)
			m.Wait()
			return err
		}
		m.start("patch") // root's
		m.Wait()
		first := time.Now()
		for i := range 10 {
			job := []string{"patch", "by-day"}[i%2]
			if err := remote(job); err != nil {
				t.Fatalf("run %d: %v", i+1, err)
			}
			time.Sleep(time.Minute)
		}
		for _, job := range []string{"patch", "by-day", "limited"} {
			refuses(t, remote(job), job+" is not started: the Upkeep server started 10 runs of the jobs that need the lease in the last hour, and the agent takes no more than "+
				"10 an hour from it, so not before "+first.Add(time.Hour).UTC().Format(time.DateTime)+" UTC by this machine's clock. No setting changes that. "+
				"If nobody meant to start that many, the server's journal says who asked. Root on this machine can: sudo upkeep-agent run "+job)
		}
		if err := remote("harmless"); err != nil {
			t.Error(err)
		}
		m.down() // the count is on the disk
		m.up()
		m.start("patch")
		m.Wait()
		refuses(t, remote("patch"), "the Upkeep server started 10 runs of the jobs that need the lease in the last hour")
		time.Sleep(time.Hour)
		if err := errors.Join(remote("patch"), remote("limited")); err != nil {
			t.Error(err)
		}
	})
}

// A run that cannot be read does not keep the server from the other jobs any more: the count is not read from the runs.
func TestTenAnHourUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited+`  by-day:
    remote_limit: {window: "00:00-23:59"}
    steps:
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`)
		m.up()
		defer func() { m.down() }()
		start := func() error {
			_, err := m.StartRemote("by-day", "the schedule nightly", here)
			m.Wait()
			return err
		}
		if err := start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.runFile(runner.RunID{Job: "by-day", Number: 1}), []byte(`{"half`), 0o600); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < 10; i++ {
			if err := start(); err != nil {
				t.Fatalf("run %d: %v", i+1, err)
			}
		}
		refuses(t, start(), "the Upkeep server started 10 runs of the jobs that need the lease in the last hour")
	})
}
