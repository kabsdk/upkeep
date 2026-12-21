package jobs

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

const limited = `  limited:
    remote_limit: {min_interval: 16h}
    steps:
      - {name: pre-check, run: [/pre-check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  at-night:
    remote_limit: {window: "22:00-06:00"}
    steps:
      - {name: dump, run: [/dump]}
  ours:
    remote: false
    steps:
      - {name: restore, run: [/restore]}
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

		no("ours", "the config has remote: false for ours, so only root on this machine can start it: sudo upkeep run ours")
		m.start("ours")
		m.Wait()

		remote("at-night")
		time.Sleep(6 * time.Hour)
		no("at-night", "the config doesn't let the Upkeep server start at-night now: it is 06:00 by this machine's clock, and remote_limit.window is 22:00-06:00. "+
			"Root on this machine can: sudo upkeep run at-night")
		m.start("at-night")
		m.Wait()
		time.Sleep(16 * time.Hour)
		remote("at-night")

		// A run that said not now doesn't count, and neither does one that never ran a command.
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

		// What can't be read may have changed the machine a moment ago.
		time.Sleep(48 * time.Hour)
		if err := os.WriteFile(m.runFile(id), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		no("limited", "the agent can't tell when the job ran last")
		m.start("limited")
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

// The closing check of a job that blocked the agent isn't a run of the job.
func TestUnblockDoesNotCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.cmds.exits["patch"] = []int{1}
		m.up()
		defer m.down()
		m.start("limited")
		m.Wait()
		time.Sleep(20 * time.Hour)
		m.unblock()
		m.Wait()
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
