package server

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// What a schedule does on the night of "A job has failed". TestGuideFailedNight in internal/jobs has what app01 does.
func TestGuideFailedNight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet() // of its group lb, a is app01 and b is app02
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "app", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"})
		blocked := func(is bool) {
			t.Helper()
			if w.status("app").Blocked != nil != is {
				t.Errorf("the schedule is blocked: %t", !is)
			}
		}
		time.Sleep(2 * time.Hour)
		w.expect("app", 1, "a running, b waiting")
		f.end(t, "a.example.com", "patch-1", "blocked")
		w.expect("app", 1, "a blocked, b skipped")
		blocked(true)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if n := w.status("app").Runs; n != 1 || len(f.running()) > 0 || f.began("b.example.com") > 0 {
			t.Errorf("a blocked schedule started: %d runs", n)
		}
		guidetest.Says(t, "recover", "Now the lease is free, and so is the schedule. app02 gets the updates at the schedule's next time.")
		w.s.succeeded("a.example.com", "patch", "patch-2") // by upkeep-agent resume
		blocked(false)
		time.Sleep(21 * time.Hour)
		if synctest.Wait(); len(f.running()) > 0 || f.began("b.example.com") > 0 {
			t.Error("the schedule starts something before the next night")
		}
		time.Sleep(3 * time.Hour)
		w.expect("app", 2, "a running, b waiting")
		f.end(t, "a.example.com", "patch-2", "nothing to do") // the fleet did not count the resumed one
		w.expect("app", 2, "a nothing to do, b running")
	})
}

// What a schedule does after each result of its job, in the guide's table of the results.
func TestGuideResults(t *testing.T) {
	const failed = "Starts no more agents in that run. If the run did not change the machine, as after a failed pre-check, the next run tries again. " +
		"If it did, or the job has no step with the lease, the schedule is blocked. A schedule that is set to continue goes on with the next agent, and is not blocked"
	does := map[string]string{ // what the next agent does then
		"Goes on with the next agent": "b running",
		"Goes on with the next agent, and does not ask this one again in the same run": "b running",
		"As after Deferred": "b running",
		failed:              "b skipped", // here it changed the machine
		"Starts no more agents and is blocked, unless it is set to continue if an agent fails": "b skipped",
		"As after Blocked": "b skipped",
	}
	n := 0
	for _, row := range guidetest.Table(t, "states")[1:] {
		next, ok := does[row[3]]
		if !ok {
			t.Errorf("%s: nobody plays %q", row[0], row[3])
		}
		if (row[0] == "Failed") != (row[3] == failed) {
			t.Errorf("%s: %q", row[0], row[3])
		}
		for _, name := range strings.Split(strings.Replace(row[0], "Succeeded, reboot", "Reboot", 1), ", ") {
			n++
			synctest.Test(t, func(t *testing.T) {
				result, f := strings.ToLower(name), newFleet()
				if result == "refused" {
					f.refuse["a.example.com"] = "not now"
				}
				w := newSched(t, f, NewMemoryStore())
				w.put("kabs", Schedule{Name: "app", Job: "patch", Targets: []string{"group:lb"}, At: "01:00"})
				w.sleepTo("2000-01-01 01:10")
				if result != "refused" {
					f.end(t, "a.example.com", "patch-1", result)
				}
				w.expect("app", 1, "a "+result+", "+next)
				if blocked := w.status("app").Blocked != nil; blocked != (next == "b skipped") {
					t.Errorf("after %s the schedule is blocked: %t", result, blocked)
				}
			})
		}
	}
	if n != 9 {
		t.Errorf("%d results are played", n)
	}
	// The other cases of Failed. c's patch has no step with the lease, so its agent says of every run that it changed nothing.
	no := false
	for _, c := range []struct {
		what    string
		sc      Schedule
		first   string
		want    string
		blocked bool
	}{
		{"before a step with the lease did anything", Schedule{Targets: []string{"group:lb"}}, "a", "a failed, b skipped", false},
		{"the job has no such step", Schedule{Targets: []string{"c.example.com", "b.example.com"}}, "c", "c failed, b skipped", true},
		{"set to continue", Schedule{Targets: []string{"group:lb"}, StopOnFailure: &no}, "a", "a failed, b running", false},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newFleet()
			w := newSched(t, f, NewMemoryStore())
			c.sc.Name, c.sc.Job, c.sc.At = "app", "patch", "01:00"
			w.put("kabs", c.sc)
			w.sleepTo("2000-01-01 01:10")
			f.endIdle(t, c.first+".example.com", "patch-1", "failed")
			w.expect("app", 1, c.want)
			if blocked := w.status("app").Blocked != nil; blocked != c.blocked {
				t.Errorf("%s: the schedule is blocked: %t", c.what, blocked)
			}
			if c.sc.StopOnFailure != nil {
				return
			}
			w.sleepTo("2000-01-02 01:10")
			if runs := w.status("app").Runs; (runs == 2) == c.blocked {
				t.Errorf("%s: %d runs after the next night", c.what, runs)
			}
		})
	}
}

// What the guide says of the two kinds of start. TestFreezeInARun has a freeze that ends either, and TestGuideAfterTheLease a failure.
func TestGuideTimes(t *testing.T) {
	says := guidetest.List(t, "schedules")
	for _, p := range []string{
		"An exact time, such as every night at 01:00. The schedule goes on until every agent has had its turn, however late that gets, even into the day. Only a failure, a freeze, a restart of the Upkeep server or a person ends it sooner.",
		"A time window, such as 01:00 to 05:00. The schedule starts when the window opens. After it has closed, no other agent starts, but a job that already runs goes on to its end. A machine can have windows of its own, which count too.",
	} {
		if !slices.Contains(says, p) {
			t.Errorf("the guide does not say %q", p)
		}
	}
	guidetest.Says(t, "schedules", "If the Upkeep server is down for more than a minute after an exact time, that start is missed. With a window the schedule still starts, if the server is back before the window closes.")
	for _, at := range []Schedule{{At: "01:00"}, {Window: "01:00-05:00"}} {
		at.Name, at.Job, at.Targets = "app", "patch", []string{"group:lb"}
		synctest.Test(t, func(t *testing.T) { // the server is down from midnight to half past one, and restarts at two
			f, st := newFleet(), NewMemoryStore()
			w := newSched(t, f, st)
			w.put("kabs", at)
			w.stop()
			w.sleepTo("2000-01-01 01:30")
			w = newSched(t, f, st)
			if synctest.Wait(); at.Window == "" {
				if s := w.status("app"); s.Missed == nil || s.Runs != 0 {
					t.Errorf("the start was not missed: %+v", s)
				}
				if _, err := w.s.runNow("app", "ann", "now"); err != nil {
					t.Fatal(err)
				}
			}
			w.expect("app", 1, "a running, b waiting")
			w.stop()
			w.sleepTo("2000-01-01 02:00")
			w = newSched(t, f, st)
			w.expect("app", 1, "a running, b skipped")
		})
		synctest.Test(t, func(t *testing.T) {
			f := newFleet()
			w := newSched(t, f, NewMemoryStore())
			w.put("kabs", at)
			w.sleepTo("2000-01-01 01:00")
			w.expect("app", 1, "a running, b waiting")
			w.sleepTo("2000-01-01 05:01")
			next := "b waiting"
			if at.Window != "" {
				next = "b skipped"
			}
			w.expect("app", 1, "a running, "+next)
			w.sleepTo("2000-01-01 13:00")
			f.end(t, "a.example.com", "patch-1", "succeeded")
			if at.Window == "" {
				next = "b running"
			}
			w.expect("app", 1, "a succeeded, "+next)
		})
	}
}

// The guide's job with its check after the last step with the lease: the agent is not blocked when that fails, and the schedule is.
func TestGuideAfterTheLease(t *testing.T) {
	guidetest.Says(t, "closing-check", "If it fails, so does the run, and its schedule is blocked, unless the run had changed nothing.")
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "app", Job: "patch", Targets: []string{"group:lb"}, At: "01:00"})
		w.sleepTo("2000-01-01 01:10")
		w.expect("app", 1, "a running, b waiting")
		f.end(t, "a.example.com", "patch-1", "failed")
		w.expect("app", 1, "a failed, b skipped")
		if w.status("app").Blocked == nil {
			t.Error("the schedule is not blocked")
		}
	})
}
