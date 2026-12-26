package server

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// What a schedule does on the night of the guide's second picture. TestGuideFailedNight in internal/jobs has what app01 does.
func TestGuideFailedNight(t *testing.T) {
	var want, got []string
	for _, l := range guidetest.Picture(t, "failed-night") {
		if l = strings.TrimPrefix(l, "* "); strings.Contains(l, "Upkeep server") || strings.HasPrefix(l, "app02:") {
			want = append(want, l)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		f := newFleet() // of its group lb, a is app01 and b is app02
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "app", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"})
		blocked := func(is bool, says string) {
			t.Helper()
			if w.status("app").Blocked != nil != is {
				t.Errorf("not so: %s", says)
			}
			got = append(got, "Upkeep server: "+says)
		}
		time.Sleep(2 * time.Hour)
		w.expect("app", 1, "a running, b waiting")
		f.end(t, "a.example.com", "patch-1", "blocked")
		got = append(got, "app01 > Upkeep server: patch failed: blocked")
		w.expect("app", 1, "a blocked, b skipped")
		blocked(true, "the schedule is blocked, and skips app02")
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if n := w.status("app").Runs; n != 1 || len(f.running()) > 0 || f.began("b.example.com") > 0 {
			t.Errorf("a blocked schedule started: %d runs", n)
		}
		got = append(got, "app02: stays up, and serves")
		w.s.succeeded("a.example.com", "patch", "patch-2") // by upkeep-agent resume
		got = append(got, "app01 > Upkeep server: patch succeeded")
		blocked(false, "the schedule is free: the next night is a normal one")
		time.Sleep(21 * time.Hour)
		if synctest.Wait(); len(f.running()) > 0 || f.began("b.example.com") > 0 {
			t.Error("the schedule starts something before the next night")
		}
		time.Sleep(3 * time.Hour)
		w.expect("app", 2, "a running, b waiting")
		f.end(t, "a.example.com", "patch-2", "nothing to do") // the fleet did not count the resumed one
		w.expect("app", 2, "a nothing to do, b running")
	})
	guidetest.Same(t, got, want)
}

// What the guide says of the two kinds of start. TestFreezeInARun has a freeze that ends either, and TestGuideAfterTheLease a failure.
func TestGuideTimes(t *testing.T) {
	says := guidetest.List(t, "schedules")
	for _, p := range []string{
		"An exact time, such as every night at 01:00. The schedule goes on until every agent has had its turn, however late that gets, also into the day. Only a failure, a freeze, a restart of the Upkeep server or a person ends it sooner.",
		"A time window, such as 01:00 to 05:00. It starts when the window opens. Once the window has closed, no other agent starts. A job that runs by then goes on to its end.",
	} {
		if !slices.Contains(says, p) {
			t.Errorf("the guide does not say %q", p)
		}
	}
	if p := "If the Upkeep server is down at an exact time, that start is missed. With a window the schedule still starts, if the server is back before the window closes."; !strings.Contains(
		guidetest.Shown(guidetest.Section(t, "schedules")), p) {
		t.Errorf("the guide does not say %q", p)
	}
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
	if p := "Within one schedule, app02 still waits until the whole run on app01 has ended. If post-check fails, the schedule is blocked, and leaves app02 out. " +
		"But that is the schedule's doing, and not the lease's."; !slices.Contains(guidetest.List(t, "closing-check"), p) {
		t.Errorf("the guide does not say %q", p)
	}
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
