package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Pauses with an end, a start that is skipped, and a run at a time that a person chose. The clock of these tests starts at midnight UTC on
// Saturday 1 January 2000.

func clockOn(t *testing.T, s string) int64 {
	t.Helper()
	at, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		t.Fatal(err)
	}
	return at.UnixMilli()
}

func (w *schedWorld) sleepTo(s string) {
	w.t.Helper()
	time.Sleep(time.UnixMilli(clockOn(w.t, s)).Sub(w.s.now()))
	synctest.Wait()
}

// said is what the feed has of the schedules, the latest first, each with who and why.
func (w *schedWorld) said() string {
	w.t.Helper()
	entries, err := w.st.Entries(w.t.Context(), EntryQuery{Limit: 100})
	if err != nil {
		w.t.Fatal(err)
	}
	var all []string
	for _, e := range entries {
		all = append(all, strings.TrimSpace(fmt.Sprintf("%s %s %s: %s", time.UnixMilli(e.At).UTC().Format("15:04"), e.By, e.Text, e.Reason)))
	}
	return strings.Join(all, "\n")
}

// is checks how many runs a schedule has had and when it is next, "" for never.
func (w *schedWorld) is(name string, runs int64, next string) ScheduleStatus {
	w.t.Helper()
	synctest.Wait()
	st, got := w.status(name), ""
	if st.Next != 0 {
		got = time.UnixMilli(st.Next).UTC().Format("2006-01-02 15:04")
	}
	if st.Runs != runs || got != next {
		w.t.Errorf("at %s %s has %d runs and is next at %s, not %d and %s", w.s.when(w.s.now().UnixMilli()), name, st.Runs, got, runs, next)
	}
	return st
}

func backupIn(window string) Schedule {
	return Schedule{Name: "n", Job: "backup", Targets: []string{"c.example.com"}, Window: window}
}

// fails is a failure of the schedule's job on c, in the agent's run, which has no name if the agent did not answer.
func (w *schedWorld) fails(name, run string) {
	w.t.Helper()
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	sc, err := w.s.schedule(name)
	w.must(err)
	w.s.block(&SchedRun{Schedule: name, N: 1, Settings: sc}, Failure{Agent: "c.example.com", Run: run, Why: "x"})
}

func (w *schedWorld) restart() {
	w.t.Helper()
	w.stop()
	synctest.Wait()
	*w = *newSched(w.t, w.f, w.st)
	synctest.Wait()
}

func (f *fakeFleet) holds(held map[string]Held) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = held
}

// must is for what has to go well.
func (w *schedWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// A pause ends by itself at its end, and the schedule goes on with its first start from then on: a start at the end itself is made, and one
// from before it is not, though its window is still open.
func TestPauseWithAnEnd(t *testing.T) {
	for _, x := range []struct{ until, next string }{
		{"2000-01-01 02:00", "2000-01-01 02:00"}, {"2000-01-01 02:01", "2000-01-02 02:00"}, {"2000-01-01 02:30", "2000-01-02 02:00"}, {"2000-01-03 09:00", "2000-01-04 02:00"},
	} {
		for _, down := range []bool{false, true} { // whether the server is down when the pause ends and when the start would be
			t.Run(fmt.Sprintf("%s, down %t", x.until, down), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f, st := newFleet(), NewMemoryStore()
					w := newSched(t, f, st)
					w.put("kabs", backupIn("02:00-04:00"))
					if err := w.s.pause("n", true, clockOn(t, x.until), "ann", "new disks"); err != nil {
						t.Fatal(err)
					}
					if st := w.is("n", 0, x.next); st.Paused == nil || st.Paused.Until != clockOn(t, x.until) {
						t.Errorf("paused: %+v", st.Paused)
					}
					before, _ := time.Parse("2006-01-02 15:04", x.next)
					if down {
						w.sleepTo("2000-01-01 01:00")
						w.stop()
						time.Sleep(time.Until(time.UnixMilli(clockOn(t, x.until)).Add(10 * time.Minute)))
						w = newSched(t, f, st)
						synctest.Wait()
					}
					if time.Now().Before(before) {
						w.sleepTo(before.Add(-time.Second).Format("2006-01-02 15:04"))
						w.is("n", 0, x.next)
						time.Sleep(time.Until(before))
					}
					if st := w.is("n", 1, before.AddDate(0, 0, 1).Format("2006-01-02 15:04")); st.Paused != nil {
						t.Error("it is still paused")
					}
					if want := x.until[11:] + " ann had paused the schedule until now: new disks"; !strings.Contains(w.said(), want) {
						t.Errorf("the feed does not say %q:\n%s", want, w.said())
					}
					if want := "00:00 ann paused the schedule until " + x.until + ": new disks"; !strings.Contains(w.said(), want) {
						t.Errorf("the feed does not say %q:\n%s", want, w.said())
					}
				})
			})
		}
	}
}

// The end of a pause is said once. If the clock goes back to before it, the pause is there again, as nothing may start before its end. A block
// stays when a pause ends.
func TestPauseEndsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("05:00-06:00"))
		w.fails("n", "backup-7")
		w.f.holds(map[string]Held{"a.example.com": {Paused: &Pause{Until: clockOn(t, "2000-01-01 03:10") + 10_000}}})
		time.Sleep(10 * time.Second) // so that the server does not look at the clock just then anyway
		if err := w.s.pause("n", true, clockOn(t, "2000-01-01 03:00"), "ann", "new disks"); err != nil {
			t.Fatal(err)
		}
		w.sleepTo("2000-01-01 03:00")
		if st := w.status("n"); st.Paused != nil || st.Blocked == nil {
			t.Errorf("paused %v, blocked %v", st.Paused, st.Blocked)
		}
		w.sleepTo("2000-01-01 03:10")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if w.f.heldOf("a.example.com").Paused != nil {
			t.Error("nobody said that the agent's pause has ended")
		}
		skew.Store(-int64(2 * time.Hour))
		time.Sleep(time.Minute)
		synctest.Wait()
		if st := w.status("n"); st.Paused == nil {
			t.Error("before its end by the clock it is not paused")
		}
		w.stop()
		if w = newClockSched(t, w.f, w.st, w.s.now(), new(atomic.Int64)); w.status("n").Paused == nil {
			t.Error("nor after a restart")
		}
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		said := w.said() // before the clock went back, and when it was over again
		if n, again := strings.Count(said, "had paused the schedule until now"), strings.Count(said, "the Upkeep server's clock went back, and it is paused again until 2000-01-01 03:00, as ann had it"); n != 2 || again != 1 || w.status("n").Paused != nil {
			t.Errorf("its end is said %d times, and %d times that it holds again, paused %+v\n%s", n, again, w.status("n").Paused, said)
		}
	})
}

// Two who press Skip at once skip one start. It can be undone until its time, and is not made up, also not when the clock goes back.
func TestSkip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		f := newFleet()
		w := newClockSched(t, f, NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("02:00-04:00"))
		first, second := clockOn(t, "2000-01-01 02:00"), clockOn(t, "2000-01-02 02:00")
		no := func(err error, why string) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), why) {
				t.Errorf("%v, not %q", err, why)
			}
		}
		no(w.s.skip("n", second, "ann", "x"), "its next start is on 2000-01-01 02:00, and not on 2000-01-02 02:00")
		no(w.s.skip("n", clockOn(t, "1999-12-31 02:00"), "ann", "x"), "has passed")
		no(w.s.unskip("n", first, "ann", "x"), "it does not skip its start on 2000-01-01 02:00")
		no(w.s.skip("m", first, "ann", "x"), errNoSchedule.Error())
		if err := w.s.skip("n", first, "ann", "a release"); err != nil {
			t.Fatal(err)
		}
		no(w.s.skip("n", first, "bob", "a release"), "ann had it skip its start on 2000-01-01 02:00 already: a release")
		no(w.s.skip("n", second, "bob", "a release"), "It skips one at a time")
		no(w.s.unskip("n", second, "bob", "x"), "it does not skip its start on 2000-01-02 02:00")
		if st := w.is("n", 0, "2000-01-02 02:00"); st.Skipped == nil || st.Skipped.Start != first {
			t.Errorf("skipped %+v", st.Skipped)
		}
		if err := w.s.unskip("n", first, "bob", "it was called off"); err != nil {
			t.Fatal(err)
		}
		w.is("n", 0, "2000-01-01 02:00")
		if err := w.s.skip("n", first, "ann", "a release"); err != nil {
			t.Fatal(err)
		}
		w.sleepTo("2000-01-01 02:30")
		w.is("n", 0, "2000-01-02 02:00")
		no(w.s.unskip("n", first, "ann", "x"), "has passed")
		if w.logs.expect(t, "schedule n did not start at 2000-01-01 02:00: ann had it skip that"); strings.Contains(w.said(), "did not start") {
			t.Errorf("an alert for what was asked for:\n%s", w.said())
		}
		w.stop() // it does not make it when it starts again either, though the window is still open
		w = newClockSched(t, f, w.st, w.s.now(), &skew)
		if w.is("n", 0, "2000-01-02 02:00"); strings.Contains(w.logs.String(), "had it skip that") {
			t.Error("it says once more that it skipped it")
		}
		skew.Store(-int64(time.Hour)) // half past one again
		time.Sleep(time.Hour)
		w.is("n", 0, "2000-01-02 02:00")
		skew.Store(0)
		w.sleepTo("2000-01-02 02:00")
		if st := w.is("n", 1, "2000-01-03 02:00"); st.Skipped != nil {
			t.Error("it still shows the start that it skipped")
		}
	})
}

// What a schedule cannot skip, and what becomes of a skipped start when the schedule changes.
func TestSkipAndTheRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-04:00"))
		first := clockOn(t, "2000-01-01 02:00")
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(w.s.pause("n", true, 0, "ann", "x"))
		if err := w.s.skip("n", first, "ann", "x"); err == nil || !strings.Contains(err.Error(), "it is paused") {
			t.Error(err)
		}
		must(w.s.pause("n", false, 0, "ann", "x"))
		must(w.s.pause("n", true, clockOn(t, "2000-01-02 12:00"), "ann", "x")) // its next one is after the end
		w.f.holds(map[string]Held{"c.example.com": {Paused: &Pause{Action: Action{By: "ann"}, Until: clockOn(t, "2000-01-01 02:30")}}})
		if got := w.s.try([]Schedule{backupIn("02:00-04:00")}, nil, "n"); len(got.Warnings) != 1 || got.Warnings[0] != "c.example.com is paused, by ann, and is skipped until 2000-01-01 02:30" ||
			got.Next[0] != clockOn(t, "2000-01-03 02:00") {
			t.Errorf("%q, next %d", got.Warnings, got.Next)
		}
		w.f.holds(nil)
		must(w.s.skip("n", clockOn(t, "2000-01-03 02:00"), "ann", "x"))
		w.is("n", 0, "2000-01-04 02:00")
		must(w.s.pause("n", false, 0, "ann", "x"))
		w.is("n", 0, "2000-01-01 02:00") // and the one on the third is still skipped
		must(w.s.unskip("n", clockOn(t, "2000-01-03 02:00"), "ann", "x"))
		must(w.s.skip("n", first, "ann", "x"))
		more := backupIn("02:00-04:00")
		more.Days = []string{"sat"}
		w.put("kabs", more)
		w.is("n", 0, "2000-01-08 02:00") // it still has that start
		if got := w.s.try([]Schedule{backupIn("03:00-04:00")}, nil, "n"); len(got.Warnings) != 1 || got.Warnings[0] != "ann had it skip the start on 2000-01-01 02:00, which it does not have any more, so it skips none" ||
			got.Next[0] != clockOn(t, "2000-01-01 03:00") {
			t.Errorf("%q, next %d", got.Warnings, got.Next)
		}
		if got := w.s.try([]Schedule{more}, nil, "n"); len(got.Warnings) != 0 || got.Next[0] != clockOn(t, "2000-01-08 02:00") {
			t.Errorf("%q, next %d", got.Warnings, got.Next)
		}
		w.put("kabs", backupIn("03:00-04:00"))
		if st := w.is("n", 0, "2000-01-01 03:00"); st.Skipped != nil {
			t.Errorf("skipped %+v", st.Skipped)
		}
	})
}

// A run at a time that a person chose is made once then, by who asked and why, whatever the schedule's own time is.
func TestRunAtAChosenTime(t *testing.T) {
	at, late := "2000-01-01 23:00", 23*time.Hour
	for name, x := range map[string]struct {
		before, after func(w *schedWorld) error // before and after somebody asks for it
		despite       Despite
		why           string // why it is not made
	}{
		"nothing in the way":             {},
		"paused before":                  {before: func(w *schedWorld) error { return w.s.pause("n", true, 0, "ann", "x") }, despite: Despite{aPause}},
		"paused before, until before it": {before: func(w *schedWorld) error { return w.s.pause("n", true, clockOn(w.t, "2000-01-01 22:00"), "ann", "x") }},
		"the schedule has other times": {after: func(w *schedWorld) error {
			sc := backupIn("02:00-05:00")
			sc.Days = []string{"mon", "tue"}
			w.put("kabs", sc)
			return nil
		}},
		"the server restarted": {after: func(w *schedWorld) error {
			w.stop()
			time.Sleep(time.Hour)
			*w = *newSched(w.t, w.f, w.st)
			return nil
		}},
		"paused after, until before it": {after: func(w *schedWorld) error { return w.s.pause("n", true, clockOn(w.t, "2000-01-01 22:00"), "bob", "x") }},
		"paused after":                  {after: func(w *schedWorld) error { return w.s.pause("n", true, 0, "bob", "x") }, why: "the schedule was paused after ann had asked for it"},
		"blocked after":                 {after: func(w *schedWorld) error { w.fails("n", "backup-7"); return nil }, why: "the schedule was blocked after ann had asked for it"},
		"a run goes on":                 {after: func(w *schedWorld) error { time.Sleep(time.Hour); _, err := w.s.runNow("n", "bob", "x"); return err }, why: "schedule n #1 still went on"},
		"the Upkeep server was down": {after: func(w *schedWorld) error {
			w.stop()
			time.Sleep(late)
			*w = *newSched(w.t, w.f, w.st)
			return nil
		}, why: "the Upkeep server was down or busy then, or its clock was set forward"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSched(t, newFleet(), NewMemoryStore())
				sc := backupIn("02:00-04:00")
				sc.Days = []string{"mon"}
				w.put("kabs", sc)
				if x.before != nil {
					if err := x.before(w); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Minute)
				if err := w.s.plan("n", clockOn(t, at), "ann", "the new disks are in", x.despite...); err != nil {
					t.Fatal(err)
				}
				if err := w.s.plan("n", clockOn(t, "2000-01-01 22:00"), "bob", "x"); err == nil || !strings.Contains(err.Error(), "ann asked for a run of it on 2000-01-01 23:00 already: the new disks are in") {
					t.Error(err)
				}
				time.Sleep(time.Minute)
				if x.after != nil {
					if err := x.after(w); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				runs := w.status("n").Runs
				if off := w.status("n").OnceOff; strings.HasPrefix(x.why, "the schedule was") != (off != "") || !strings.Contains(x.why, off) {
					t.Errorf("before it, it is off as %q, and then %q", off, x.why)
				}
				if time.Now().UnixMilli() < clockOn(t, at) {
					w.sleepTo("2000-01-01 22:59")
					if st := w.status("n"); st.Runs != runs || st.Once == nil {
						t.Errorf("a minute before: %d runs, %+v", st.Runs, st.Once)
					}
					w.sleepTo(at)
				}
				st := w.status("n")
				if st.Once != nil {
					t.Error("it is still to come")
				}
				if x.why != "" {
					if st.Runs != runs || st.Missed == nil || st.Missed.Why != x.why || st.Missed.By != "ann" || !strings.Contains(w.said(), "23:00  did not make the run that ann had asked for: "+x.why) {
						t.Errorf("%d runs, missed %+v:\n%s", st.Runs, st.Missed, w.said())
					}
					all, err := w.st.Entries(t.Context(), EntryQuery{Kinds: []string{actAlert}, Limit: 10})
					all = slices.DeleteFunc(all, func(e Entry) bool { return strings.HasPrefix(e.Text, "blocked: ") })
					if err != nil || len(all) != 1 || all[0].At != clockOn(t, at) {
						t.Errorf("alerts: %+v, %v", all, err)
					}
					return
				}
				r := w.expect("n", runs+1, "c running")
				if st.Missed != nil {
					t.Errorf("it was made and missed: %+v", st.Missed)
				}
				if r.By != "ann" || r.Reason != "the new disks are in" || r.Asked != clockOn(t, "2000-01-01 00:01") || r.Until != 0 {
					t.Errorf("%+v", r)
				}
				if got := w.f.asked[len(w.f.asked)-1]; got != "c.example.com backup: schedule n, asked for by ann: schedule n #1: the new disks are in" {
					t.Error(got)
				}
				if want := "23:00 ann had asked for this run at this time: the new disks are in"; !strings.Contains(w.said(), want) {
					t.Errorf("the feed does not say %q:\n%s", want, w.said())
				}
				time.Sleep(time.Hour)
				if w.is("n", runs+1, "2000-01-03 02:00"); x.before != nil && name == "paused before" && w.status("n").Paused == nil {
					t.Error("it is not paused any more")
				}
			})
		})
	}
}

// The run at a chosen time can be taken back, by the time that it is for, and goes with its schedule.
func TestTakeBackAChosenRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-04:00"), Schedule{Name: "m", Job: "backup", Targets: []string{"d.example.com"}, At: "12:00"})
		at := clockOn(t, "2000-01-01 01:00")
		for _, name := range []string{"n", "m"} {
			if err := w.s.plan(name, at, "ann", "x"); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.s.unplan("n", at+60_000, "bob", "x"); err == nil || !strings.Contains(err.Error(), "nobody asked for a run of it on 2000-01-01 01:01") {
			t.Error(err)
		}
		if err := w.s.unplan("n", at, "bob", "not today"); err != nil {
			t.Fatal(err)
		}
		w.put("kabs", backupIn("02:00-04:00"))
		w.put("kabs", backupIn("02:00-04:00"), Schedule{Name: "m", Job: "backup", Targets: []string{"d.example.com"}, At: "12:00"})
		w.sleepTo("2000-01-01 01:30")
		w.is("n", 0, "2000-01-01 02:00")
		w.is("m", 0, "2000-01-01 12:00")
	})
}

// A time that a person gives is by the server's clock. One that this clock does not have is refused, and of two the later is meant.
func TestTimeThatAPersonGives(t *testing.T) {
	for _, x := range []struct{ zone, now, text, want string }{
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-30 08:00", "2026-12-30T08:00:00Z"},
		{"Europe/Copenhagen", "2026-12-24T10:00:00Z", "2026-12-30 08:00", "2026-12-30T07:00:00Z"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-07-01 08:00", "2026-07-01T06:00:00Z"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-03-29 02:30", "the Upkeep server's clock has no 2026-03-29 02:30, as it goes forward then"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-03-29 03:00", "2026-03-29T01:00:00Z"},
		{"Europe/Copenhagen", "2026-10-01T10:00:00Z", "2026-10-25 02:30", "2026-10-25T01:30:00Z"},
		{"Australia/Lord_Howe", "2026-03-01T10:00:00Z", "2026-04-05 01:45", "2026-04-04T15:15:00Z"}, // by half an hour
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-24 10:00", "2026-12-24 10:00 has passed, by the Upkeep server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2062-12-24 10:00", "2062-12-24 10:00 is more than a year from now"},
		{"UTC", "2026-12-24T10:00:00Z", "tomorrow", "tomorrow is not a time such as 2026-12-25 10:00, by the Upkeep server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-30 8:00", "2026-12-30 8:00 is not a time such as 2026-12-25 10:00, by the Upkeep server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2026-02-30 10:00", "2026-02-30 10:00 is not a time such as 2026-12-25 10:00, by the Upkeep server's clock, UTC"},
	} {
		now, err := time.Parse(time.RFC3339, x.now)
		if err != nil {
			t.Fatal(err)
		}
		s := &scheduler{now: func() time.Time { return now }, loc: zoneFor(t, x.zone), zone: x.zone}
		got, err := s.ahead(x.text)
		is := time.UnixMilli(got).UTC().Format(time.RFC3339)
		if err != nil {
			is = err.Error()
		}
		if is != x.want {
			t.Errorf("%s in %s: %s, not %s", x.text, x.zone, is, x.want)
		}
	}
}

// The same on the API, for a schedule and for an agent: what it answers, what the answers of others say then, and what comes under Coming up.
func TestPauseSkipAndRunOnTheAPI(t *testing.T) {
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com", "b.example.com") // a Friday
	pp.begins()
	pp.scheduled(Schedule{Name: "n", Job: "patch", Targets: []string{"a.example.com", "b.example.com"}, At: "02:00"}, Schedule{Name: "m", Job: "patch", Targets: []string{"a.example.com"}, At: "02:30"})
	pp.srv.sched.mu.Lock()
	pp.srv.sched.zone = "UTC"
	for _, sc := range pp.srv.sched.doc.Schedules {
		pp.srv.sched.next[sc.Name] = pp.srv.sched.after(sc, pp.clock())
	}
	pp.srv.sched.mu.Unlock()
	ms := func(s string) int64 { return clockOn(t, s) }
	post := func(path, body string, code int, says string) {
		t.Helper()
		req, _ := http.NewRequest("POST", pp.base+"/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer op-token-of-at-least-32-characters")
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if b, _ := io.ReadAll(resp.Body); resp.StatusCode != code || !strings.Contains(string(b), says) {
			t.Errorf("%s %s: %d %s, not %d %s", path, body, resp.StatusCode, b, code, says)
		}
	}
	coming := func(want ...string) {
		t.Helper()
		var said []string
		for _, c := range answerOf[ComingAnswer](pp, "/schedules/coming").Starts {
			if len(said) == len(want) {
				break
			}
			s := fmt.Sprintf("%s %s", c.Schedule, time.UnixMilli(c.At).UTC().Format("Mon 15:04"))
			for _, x := range []string{c.Off, c.By} {
				if x != "" {
					s += ", " + x
				}
			}
			for _, o := range c.Overlaps {
				s += ", with " + o.Schedule + " of " + time.UnixMilli(o.At).UTC().Format("15:04")
			}
			said = append(said, s)
		}
		if got := strings.Join(said, "\n"); got != strings.Join(want, "\n") {
			t.Errorf("coming:\n%s\nnot\n%s", got, strings.Join(want, "\n"))
		}
	}
	next := func(agent string) (all string) {
		for _, n := range pp.srv.sched.nextRuns()[agent] {
			all += n.Schedule + " " + pick(n.At == 0, n.Off, time.UnixMilli(n.At).UTC().Format("Mon 15:04")) + "; "
		}
		return all
	}

	post("/schedules/n/pause", `{"reason":"x","until":"2027-01-15 01:40"}`, 400, "until: 2027-01-15 01:40 has passed, by the Upkeep server's clock, UTC")
	post("/schedules/n/pause", `{"reason":"x","untill":"2027-01-17 02:00"}`, 400, `the body is not {\"reason\": \"...\", \"until\": \"2026-12-30 08:00\"}, where until may be left out`)
	post("/schedules/n/pause", `{"until":"2027-01-17 02:00"}`, 400, "reason")
	post("/schedules/n/pause", `{"reason":"x","until":"2027-01-16 09:00"}`, 200, `"paused":true`)
	post("/schedules/n/pause", `{"reason":"x"}`, 409, "ci paused it already, on 2027-01-15 01:40 until 2027-01-16 09:00: x; resume it first to change that")
	coming("n Fri 02:00, paused", "m Fri 02:30", "n Sat 02:00, paused", "m Sat 02:30", "n Sun 02:00")
	if got := next("a.example.com"); got != "m Fri 02:30; n Sun 02:00; " {
		t.Error(got)
	}
	post("/schedules/n/resume", `{"reason":"x","until":"2027-01-16 09:00"}`, 400, "the body is not")
	post("/schedules/n/resume", `{"reason":"x"}`, 200, `"paused":false`)

	post("/schedules/n/skip", `{"reason":"x"}`, 400, "start is needed")
	post("/schedules/n/skip", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-16 02:00")), 409, "its next start is on 2027-01-15 02:00")
	post("/schedules/n/skip", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 02:00")), 200, `"start":`)
	coming("n Fri 02:00, skipped", "m Fri 02:30", "n Sat 02:00")
	if got := next("b.example.com"); got != "n Sat 02:00; " {
		t.Error(got)
	}

	first := func(from, want string) {
		t.Helper()
		if got := answerOf[FirstAnswer](pp, "/schedules/n/first?from="+url.QueryEscape(from)); got.From != ms(from) || got.First != ms(want) || got.TimeZone == "" {
			t.Errorf("from %s: %+v", from, got)
		}
	}
	first("2027-01-15 01:59", "2027-01-16 02:00") // the one at two is skipped
	first("2027-01-16 02:00", "2027-01-16 02:00")
	first("2027-01-16 02:01", "2027-01-17 02:00")
	if resp, body := pp.get("GET", "/api/v1/schedules/n/first?from=2027-01-15", viewerToken); resp.StatusCode != 400 || !strings.Contains(body, "from: 2027-01-15 is not a time such as") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if resp, body := pp.get("GET", "/api/v1/schedules/none/first?from=2027-01-16+02:00", viewerToken); resp.StatusCode != 404 {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	post("/schedules/n/run", `{"reason":"x","at":"2027-01-15 1:55"}`, 400, "at: 2027-01-15 1:55 is not a time such as 2027-01-16 01:40")
	post("/schedules/n/run", `{"reason":"x","at":"2027-01-15 23:00"}`, 202, fmt.Sprintf(`{"start":%d}`, ms("2027-01-15 23:00")))
	post("/schedules/m/run", `{"reason":"x","at":"2027-01-16 02:00"}`, 202, `"start"`)
	coming("n Fri 02:00, skipped", "m Fri 02:30", "n Fri 23:00, ci", "n Sat 02:00", "m Sat 02:00, ci, with n of 02:00", "m Sat 02:30, with n of 02:00, with m of 02:00")
	if got := next("b.example.com"); got != "n Fri 23:00; " {
		t.Error(got)
	}
	pp.wait(time.Minute)
	post("/schedules/n/pause", `{"reason":"x"}`, 200, "") // so it is not made either
	coming("n Fri 02:00, paused", "m Fri 02:30", "n Fri 23:00, paused, ci")
	if st := answerOf[SchedulesAnswer](pp, "/schedules").Status[0]; st.Once == nil || st.OnceOff != "paused" {
		t.Errorf("%+v, off %q", st.Once, st.OnceOff)
	}
	if got := next("b.example.com"); got != "n paused; " {
		t.Error(got)
	}
	post("/schedules/n/resume", `{"reason":"x"}`, 200, "")
	post("/schedules/n/run/undo", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 22:00")), 409, "nobody asked for a run of it on 2027-01-15 22:00, or somebody undid that")
	post("/schedules/n/run/undo", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 23:00")), 200, "")
	post("/schedules/n/skip/undo", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 02:00")), 200, "")
	coming("n Fri 02:00", "m Fri 02:30, with n of 02:00", "n Sat 02:00", "m Sat 02:00, ci, with n of 02:00")

	post("/agents/b.example.com/quarantine", `{"reason":"x","until":"2027-01-16 09:00"}`, 403, "needs an admin")
	post("/agents/b.example.com/pause", `{"reason":"new disks","until":"2027-01-14 09:00"}`, 400, "has passed")
	post("/agents/b.example.com/pause", `{"reason":"new disks","until":"2027-01-16 02:00"}`, 200, `"paused":true`)
	post("/agents/b.example.com/pause", `{"reason":"x"}`, 409, "ci paused it already, on 2027-01-15 01:41 until 2027-01-16 02:00: new disks; resume it first to change that")
	if got := next("b.example.com"); got != "n Sat 02:00; " {
		t.Error(got)
	}
	agent := func() AgentInfo {
		return answerOf[struct{ Agents []AgentInfo }](pp, "/agents").Agents[1]
	}
	if a := agent(); a.Paused == nil || a.Paused.Until != ms("2027-01-16 02:00") {
		t.Errorf("%+v", a.Paused)
	}
	if next := pp.srv.endPauses(pp.clock()); next.UnixMilli() != ms("2027-01-16 02:00") {
		t.Errorf("the next pause ends at %s", next)
	}
	pp.srv.held["b.example.com"] = Held{Paused: pp.srv.held["b.example.com"].Paused, Quarantined: &Action{By: "root"}}
	pp.wait(24*time.Hour + 20*time.Minute)
	post("/agents/b.example.com/resume", `{"reason":"x"}`, 409, "it is not paused")
	if a := agent(); a.Paused != nil { // though nobody has written it down yet
		t.Errorf("after its end: %+v", a.Paused)
	}
	pp.srv.endPauses(pp.clock())
	pp.srv.endPauses(pp.clock())
	if held, _ := pp.srv.store.Held(); !held["b.example.com"].EndSaid || held["b.example.com"].Quarantined == nil {
		t.Errorf("kept: %+v", held)
	}
	pp.wait(-2 * time.Hour)
	if a := agent(); a.Paused == nil || a.Quarantined == nil { // it is before its end again
		t.Errorf("with the clock set back: %+v, %+v", a.Paused, a.Quarantined)
	}
	for range 2 {
		if next := pp.srv.endPauses(pp.clock()); next.UnixMilli() != ms("2027-01-16 02:00") {
			t.Errorf("it ends once more at %s", next)
		}
	}
	again, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actAlert}, Agent: "b.example.com", Limit: 10})
	if held, _ := pp.srv.store.Held(); len(again) != 1 || again[0].Text != "the Upkeep server's clock went back, and it is paused again until 2027-01-16 02:00, as ci had it" || held["b.example.com"].EndSaid {
		t.Errorf("%+v, %+v", again, held)
	}
	all, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Agent: "b.example.com", Limit: 10})
	if len(all) != 2 || all[0].Text != "had paused the agent until now" || all[0].By != "ci" || all[0].Reason != "new disks" || all[0].At != ms("2027-01-16 02:00") || all[1].Text != "paused the agent until 2027-01-16 02:00" {
		t.Errorf("the feed: %+v", all)
	}
}

// A quarantine has no end, whoever asks.
func TestQuarantineHasNoEnd(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "root", Role: "admin", SHA256: hexSum("admin-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	pp.begins()
	req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/quarantine", strings.NewReader(`{"reason":"x","until":"2998-01-01 00:00"}`))
	req.Header.Set("Authorization", "Bearer admin-token-of-at-least-32-characters")
	resp, err := pp.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 400 || len(pp.srv.held) != 0 || !strings.Contains(string(b), `unknown field \"until\"`) {
		t.Errorf("%d %s, held %v", resp.StatusCode, b, pp.srv.held)
	}
}

// An agent whose pause ends during a schedule's run has its turn then, and before that it is skipped.
func TestAgentsPauseEndsInARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		until := clockOn(t, "2000-01-01 02:30")
		f.held = map[string]Held{"c.example.com": {Paused: &Pause{Action: Action{By: "ann"}, Until: until}}, "b.example.com": {Paused: &Pause{Action: Action{By: "ann"}, Until: until}}}
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "n", Job: "backup", Targets: []string{"c.example.com", "a.example.com", "b.example.com"}, At: "02:00"})
		time.Sleep(2 * time.Hour)
		w.expect("n", 1, "c skipped, a running, b waiting")
		if n := w.s.nextRuns()["b.example.com"]; len(n) != 1 || n[0].Waits != 1 || n[0].Off != "" { // it may still have its turn
			t.Errorf("%+v", n)
		}
		time.Sleep(time.Hour)
		f.end(t, "a.example.com", "backup-1", "succeeded")
		w.expect("n", 1, "c skipped, a succeeded, b running")
	})
}

// A restore keeps a person's pause and not its end, or schedules would start before anybody has looked, and drops a run that somebody asked for.
func TestRestoreStartsNothingByAnEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		db, err := OpenStore(filepath.Join(dir, DBFile))
		if err != nil {
			t.Fatal(err)
		}
		f := newFleet()
		w := newSched(t, f, db)
		w.put("kabs", backupIn("02:00-04:00"), Schedule{Name: "m", Job: "backup", Targets: []string{"d.example.com"}, At: "12:00"})
		if err := w.s.pause("n", true, clockOn(t, "2000-01-02 01:00"), "ann", "new disks"); err != nil {
			t.Fatal(err)
		}
		if err := w.s.plan("m", clockOn(t, "2000-01-02 01:00"), "bob", "a test"); err != nil {
			t.Fatal(err)
		}
		if err := w.s.skip("m", clockOn(t, "2000-01-01 12:00"), "bob", "a test"); err != nil {
			t.Fatal(err)
		}
		copied := copyMade(t, dir)
		w.must(w.s.unplan("m", clockOn(t, "2000-01-02 01:00"), "eve", "x"))
		w.must(w.s.unskip("m", clockOn(t, "2000-01-01 12:00"), "eve", "x"))
		w.must(w.s.plan("m", clockOn(t, "2000-01-02 03:00"), "eve", "x")) // the copy lacks what comes from here on
		w.must(w.s.skip("n", clockOn(t, "2000-01-02 02:00"), "eve", "x"))
		w.stop()
		synctest.Wait()
		db.Close()
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"Schedule n was paused until " + onClock(clockOn(t, "2000-01-02 01:00")) + ". Now it stays paused until somebody resumes it.",
			"bob had asked for a run of schedule m on " + onClock(clockOn(t, "2000-01-02 01:00")) + ". It is not made: ask for it again if it is still to come.",
			"eve had asked for a run of schedule m on " + onClock(clockOn(t, "2000-01-02 03:00")) + ". It is not made: ask for it again if it is still to come.",
			"Schedule n still skips its start on " + onClock(clockOn(t, "2000-01-02 02:00")) + ", as eve had it do.",
			"Schedule m still skips its start on " + onClock(clockOn(t, "2000-01-01 12:00")) + ", as bob had it do. The database that was here did not have it skip that one any more: undo it, if that is right."} {
			if !strings.Contains(strings.Join(did.Said, "\n"), want) {
				t.Errorf("the restore does not say %q:\n%s", want, strings.Join(did.Said, "\n"))
			}
		}
		if db, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		w = newSched(t, f, db)
		if n, m := w.s.state("n").Skipped, w.s.state("m").Skipped; n == nil || n.By != "eve" || m == nil || m.By != "bob" {
			t.Errorf("skipped: %+v, %+v", n, m)
		}
		if o := w.s.state("m").Once; o != nil {
			t.Errorf("a run is still asked for: %+v", o)
		}
		time.Sleep(72 * time.Hour)
		synctest.Wait()
		if st := w.status("n"); len(f.asked) != 0 || st.Paused == nil || st.Paused.By != "ann" || st.Paused.Until != 0 || w.status("m").Once != nil {
			t.Errorf("asked %v, n is paused %+v", f.asked, st.Paused)
		}
		w.stop()
		synctest.Wait()
	})
}

// A start that somebody had the schedule not make is not made later either, whatever comes after it: a server that restarts in its window makes
// only one that nobody has dealt with.
func TestNotMadeAfterARestart(t *testing.T) {
	for name, do := range map[string]func(w *schedWorld){
		"skipped, and then the next one": func(w *schedWorld) {
			w.must(w.s.skip("n", clockOn(w.t, "2000-01-01 02:00"), "ann", "x"))
			w.sleepTo("2000-01-01 02:10")
			w.must(w.s.skip("n", clockOn(w.t, "2000-01-02 02:00"), "ann", "x"))
		},
		"paused, and then a chosen run is missed": func(w *schedWorld) {
			w.must(w.s.pause("n", true, clockOn(w.t, "2000-01-01 02:30"), "ann", "x"))
			w.sleepTo("2000-01-01 02:40")
			w.must(w.s.plan("n", clockOn(w.t, "2000-01-01 02:50"), "ann", "x"))
			w.must(w.s.pause("n", true, 0, "bob", "x"))
			w.sleepTo("2000-01-01 02:55")
			w.must(w.s.pause("n", false, 0, "bob", "x"))
		},
		"blocked, and then a chosen run is missed": func(w *schedWorld) {
			w.must(w.s.plan("n", clockOn(w.t, "2000-01-01 02:50"), "ann", "x"))
			w.fails("n", "backup-7")
			w.sleepTo("2000-01-01 02:40")
			w.must(w.s.pause("n", true, 0, "bob", "x"))
			w.sleepTo("2000-01-01 02:55")
			w.must(w.s.pause("n", false, 0, "bob", "x"))
			w.must(w.s.resumeAnyway("n", "bob", "x"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSched(t, newFleet(), NewMemoryStore())
				w.put("kabs", backupIn("02:00-05:00"))
				do(w)
				w.sleepTo("2000-01-01 03:00")
				w.restart()
				if st := w.status("n"); st.Runs != 0 || len(w.f.asked) != 0 {
					t.Errorf("%d runs, asked %v", st.Runs, w.f.asked)
				}
			})
		})
	}
}

// What a person kept from being made is no missed start and alerts nobody, also when the clock jumps over it; what the server was down for is
// one, also right after a pause has ended.
func TestWhatCountsAsMissed(t *testing.T) {
	alerts := func(w *schedWorld) (all []string) {
		entries, err := w.st.Entries(w.t.Context(), EntryQuery{Kinds: []string{actAlert}, Limit: 10})
		w.must(err)
		for _, e := range entries {
			all = append(all, w.s.when(e.At)+" "+e.Text)
		}
		return all
	}
	for name, x := range map[string]struct {
		do     func(w *schedWorld, skew *atomic.Int64)
		missed string
		alerts []string
	}{
		"paused": {do: func(w *schedWorld, _ *atomic.Int64) {
			w.must(w.s.pause("n", true, clockOn(w.t, "2000-01-01 06:00"), "ann", "x"))
			w.sleepTo("2000-01-01 07:00")
		}},
		"skipped, while it is blocked": {do: func(w *schedWorld, _ *atomic.Int64) {
			w.must(w.s.skip("n", clockOn(w.t, "2000-01-01 02:00"), "ann", "x"))
			w.fails("n", "backup-7")
			w.sleepTo("2000-01-01 07:00")
		}, alerts: []string{"2000-01-01 00:00 blocked: x"}},
		"skipped, and the clock jumps over it and the next": {do: func(w *schedWorld, skew *atomic.Int64) {
			w.must(w.s.skip("n", clockOn(w.t, "2000-01-01 02:00"), "ann", "x"))
			skew.Store(int64(30 * time.Hour))
			time.Sleep(time.Minute)
		}, missed: "2000-01-02 02:00", alerts: []string{"2000-01-02 02:00 did not start: the Upkeep server was down or busy then, or its clock was set forward"}},
		"down over a pause's end and the start after it": {do: func(w *schedWorld, _ *atomic.Int64) {
			w.must(w.s.pause("n", true, clockOn(w.t, "2000-01-01 01:00"), "ann", "x"))
			w.stop()
			w.sleepTo("2000-01-01 07:00")
			*w = *newSched(w.t, w.f, w.st)
		}, missed: "2000-01-01 02:00", alerts: []string{"2000-01-01 02:00 did not start: the Upkeep server was down or busy then, or its clock was set forward"}},
		"blocked": {do: func(w *schedWorld, _ *atomic.Int64) {
			w.fails("n", "backup-7")
			w.sleepTo("2000-01-01 07:00")
		}, missed: "2000-01-01 02:00", alerts: []string{"2000-01-01 00:00 blocked: x"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var skew atomic.Int64
				w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
				w.put("kabs", backupIn("02:00-04:00"))
				do := x.do
				do(w, &skew)
				synctest.Wait()
				missed := ""
				if m := w.status("n").Missed; m != nil {
					missed = w.s.when(m.Start)
				}
				if got := alerts(w); missed != x.missed || !slices.Equal(got, x.alerts) {
					t.Errorf("missed %s, not %s; alerts %q, not %q", missed, x.missed, got, x.alerts)
				}
			})
		})
	}
}

// noRoom cannot write a run down while full is set.
type noRoom struct {
	Store
	full  atomic.Bool
	tried atomic.Int64
}

func (f *noRoom) BeginRun(st *schedState, r *SchedRun) error {
	if f.full.Load() {
		f.tried.Add(1)
		return errors.New("the disk is full")
	}
	return f.Store.BeginRun(st, r)
}

// A chosen run that cannot be written down is tried again for a minute, now and then, and the journal says it once. If the disk has room by
// then it is made, and else the alert says why not.
func TestChosenRunOnAFullDisk(t *testing.T) {
	for _, room := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			f := &noRoom{Store: NewMemoryStore()}
			w := newSched(t, newFleet(), f)
			w.put("kabs", backupIn("02:00-04:00"))
			w.must(w.s.plan("n", clockOn(t, "2000-01-01 01:00"), "ann", "x"))
			w.sleepTo("2000-01-01 00:59")
			f.full.Store(true)
			time.Sleep(90 * time.Second) // half a minute after its time
			synctest.Wait()
			if n := strings.Count(w.logs.String(), "schedule n does not start yet: its run cannot be written down: the disk is full"); f.tried.Load() < 3 || f.tried.Load() > 4 || n != 1 || w.status("n").Once == nil {
				t.Errorf("tried %d times, said %d times", f.tried.Load(), n)
			}
			f.full.Store(!room)
			time.Sleep(time.Minute)
			synctest.Wait()
			if st := w.status("n"); room && (st.Runs != 1 || st.Missed != nil) || !room && (st.Runs != 0 || st.Missed == nil || st.Missed.Why != "its run cannot be written down: the disk is full") || st.Once != nil {
				t.Errorf("room %t: %+v, missed %+v", room, st, st.Missed)
			}
		})
	}
}

// What came after somebody asked for a run stops it, also a failure on one more agent, and a pause with the clock set back in between. What
// was there when they asked does not.
func TestWhatStopsAChosenRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("20:00-21:00"))
		w.sleepTo("2000-01-01 10:00")
		w.must(w.s.pause("n", true, 0, "bob", "x"))
		w.must(w.s.plan("n", clockOn(t, "2000-01-01 11:00"), "ann", "x", aPause))
		off := func(want string) {
			t.Helper()
			if got := w.status("n").OnceOff; got != want {
				t.Errorf("off as %q, not %q", got, want)
			}
		}
		off("")
		w.must(w.s.pause("n", false, 0, "bob", "x"))
		off("")
		skew.Store(-int64(10 * time.Minute))
		w.must(w.s.pause("n", true, 0, "bob", "x"))
		off("paused")
		w.must(w.s.pause("n", false, 0, "bob", "x"))
		off("")
		w.fails("n", "backup-7")
		off("blocked")
		w.fails("n", "backup-8") // on the agent that had failed before
		off("blocked")
		w.must(w.s.resumeAnyway("n", "bob", "x"))
		off("")
		w.fails("n", "")
		off("blocked")
		w.must(w.s.unplan("n", clockOn(t, "2000-01-01 11:00"), "ann", "x"))
		w.must(w.s.resumeAnyway("n", "bob", "x"))
		w.must(w.s.plan("n", clockOn(t, "2000-01-01 11:00"), "ann", "x"))
		off("")
		w.fails("n", "") // the same again: it did not answer
		off("blocked")
		if st, err := json.Marshal(w.status("n").Once); err != nil || strings.Contains(string(st), "failed") {
			t.Errorf("%s, %v", st, err)
		}
	})
}

// A change after which the schedule has no start any more at the time that somebody had it skip says so, before and after it is made, and in Activity
// with both names. A schedule that is removed takes its skip along.
func TestAChangeDropsASkip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-04:00"))
		skip := func() { t.Helper(); w.must(w.s.skip("n", clockOn(t, "2000-01-01 02:00"), "ann", "x")) }
		skip()
		want := []string{"changed n: window 02:00-04:00 → 03:00-04:00", "changed n: skips no start any more, as it has none on 2000-01-01 02:00 now, which ann had it skip"}
		if got := w.s.try([]Schedule{backupIn("03:00-04:00")}, nil, "").What; !slices.Equal(got, want) {
			t.Errorf("%q", got)
		}
		doc, _ := w.s.status()
		if _, what, _, err := w.s.put(doc.Revision, []Schedule{backupIn("03:00-04:00")}, nil, "bob", "x"); err != nil || !slices.Equal(what, want) {
			t.Errorf("%q, %v", what, err)
		}
		w.is("n", 0, "2000-01-01 03:00")
		w.put("bob", backupIn("02:00-04:00"))
		w.is("n", 0, "2000-01-01 02:00")
		skip()
		w.put("bob", backupIn("02:00-05:00")) // it still has that start
		w.is("n", 0, "2000-01-02 02:00")
		w.put("bob")
		w.put("bob", backupIn("02:00-04:00"))
		w.is("n", 0, "2000-01-01 02:00")
	})
}

// A pause that ends leaves the skip of a start that is still to come, and one that has passed is not shown any more.
func TestSkipAfterAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-04:00"))
		w.must(w.s.skip("n", clockOn(t, "2000-01-01 02:00"), "ann", "x"))
		w.must(w.s.pause("n", true, clockOn(t, "2000-01-01 01:00"), "ann", "x"))
		w.sleepTo("2000-01-01 01:30")
		if st := w.is("n", 0, "2000-01-02 02:00"); st.Paused != nil || st.Skipped == nil {
			t.Errorf("%+v, %+v", st.Paused, st.Skipped)
		}
		w.sleepTo("2000-01-01 12:00")
		if st := w.status("n"); st.Skipped != nil {
			t.Errorf("%+v", st.Skipped)
		}
	})
}

// Of a start of the schedule's own and a run that a person asked for at the same time, the first is made, and Coming up says so of the other. It has
// chosen runs of its days alone.
func TestComingChosenRuns(t *testing.T) {
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com")
	pp.begins()
	pp.scheduled(Schedule{Name: "n", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00"}, Schedule{Name: "m", Job: "patch", Targets: []string{"a.example.com"}, At: "12:00"})
	pp.srv.sched.mu.Lock()
	for _, sc := range pp.srv.sched.doc.Schedules {
		pp.srv.sched.next[sc.Name] = pp.srv.sched.after(sc, pp.clock())
	}
	pp.srv.sched.mu.Unlock()
	for name, at := range map[string]string{"n": "2027-01-15 02:00", "m": "2027-01-22 01:41"} {
		if err := pp.srv.sched.plan(name, clockOn(t, at), "ann", "x"); err != nil {
			t.Fatal(err)
		}
	}
	all := answerOf[ComingAnswer](pp, "/schedules/coming").Starts
	if len(all) != 15 || all[0].By != "" || len(all[0].Overlaps) != 0 || all[1].By != "ann" || all[1].At != all[0].At || len(all[1].Overlaps) != 1 || all[1].Overlaps[0].Schedule != "n" {
		t.Errorf("%d: %+v", len(all), all[:2])
	}
}

// A clock that is ahead for a moment brings no pause to an end for good: what would start before its end by the right clock does not.
func TestPauseAndAClockThatWasAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("02:00-04:00"))
		w.must(w.s.pause("n", true, clockOn(t, "2000-01-01 12:00"), "ann", "new disks"))
		skew.Store(int64(12 * time.Hour))
		time.Sleep(time.Minute)
		synctest.Wait()
		if st := w.status("n"); st.Paused != nil {
			t.Errorf("by its clock it is over: %+v", st.Paused)
		}
		skew.Store(0)
		time.Sleep(time.Minute)
		if st := w.is("n", 0, "2000-01-02 02:00"); st.Paused == nil || st.Paused.By != "ann" {
			t.Errorf("paused: %+v", st.Paused)
		}
		w.sleepTo("2000-01-02 01:00")
		w.is("n", 0, "2000-01-02 02:00")
		w.sleepTo("2000-01-02 02:00")
		w.is("n", 1, "2000-01-03 02:00")
	})
}

// Nor does a start that is made while the clock is ahead, or a start that somebody had it skip. And after that, the server still knows which starts
// it has made and which not.
func TestStartWhileTheClockIsAhead(t *testing.T) {
	for _, skipped := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var skew atomic.Int64
			f, st := newFleet(), NewMemoryStore()
			w := newClockSched(t, f, st, time.Now().UTC(), &skew)
			w.put("kabs", backupIn("02:00-04:00"))
			if skipped {
				w.sleepTo("2000-01-01 02:20")
				f.end(t, "c.example.com", "backup-1", "succeeded")
				w.must(w.s.skip("n", clockOn(t, "2000-01-02 02:00"), "ann", "x"))
			} else {
				w.must(w.s.pause("n", true, clockOn(t, "2000-01-03 12:00"), "ann", "new disks"))
			}
			runs := w.status("n").Runs
			w.sleepTo("2000-01-01 02:30")
			skew.Store(int64(4 * 24 * time.Hour))
			time.Sleep(time.Minute)
			synctest.Wait()
			if got := w.status("n").Runs; got != runs+1 {
				t.Fatalf("%d runs: by its clock the start of the 5th has come", got)
			}
			f.end(t, "c.example.com", fmt.Sprintf("backup-%d", runs+1), "succeeded")
			skew.Store(0)
			w.sleepTo("2000-01-02 02:10")
			if got := w.status("n"); got.Runs != runs+1 || !skipped && got.Paused == nil {
				t.Errorf("skipped %t: %d runs, paused %+v", skipped, got.Runs, got.Paused)
			}
			if skipped { // the next one can be skipped, and one that the server does not make is known
				w.must(w.s.skip("n", clockOn(t, "2000-01-03 02:00"), "ann", "x"))
				if w.status("n").Skipped == nil {
					t.Error("the skip is not shown, so nobody can undo it")
				}
				w.must(w.s.unskip("n", clockOn(t, "2000-01-03 02:00"), "ann", "x"))
				w.stop()
				w.sleepTo("2000-01-03 06:46")
				w = newClockSched(t, f, st, w.s.now(), new(atomic.Int64))
				synctest.Wait()
				if m := w.status("n").Missed; m == nil || m.Start != clockOn(t, "2000-01-03 02:00") {
					t.Errorf("missed: %+v", m)
				}
			}
		})
	}
}

// A change after today's start is for tomorrow, also if the server starts again with a clock that is a little behind.
func TestRestartWithAClockThatIsBehind(t *testing.T) {
	for _, behind := range []time.Duration{10 * time.Second, 30 * time.Minute, time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			f, st := newFleet(), NewMemoryStore()
			w := newSched(t, f, st)
			w.put("kabs", backupIn("20:00-21:00"))
			w.sleepTo("2000-01-01 10:00")
			w.put("kabs", backupIn("08:00-16:00"))
			w.stop()
			w = newClockSched(t, f, st, time.Now().UTC().Add(-behind), new(atomic.Int64))
			time.Sleep(2 * time.Hour)
			synctest.Wait()
			w.is("n", 0, "2000-01-02 08:00")
		})
	}
}

// After the clock was weeks ahead for a moment, the server still makes the starts of a day on which it starts again, and says which it missed.
func TestStartsAfterAClockThatWasAhead(t *testing.T) {
	for _, x := range []struct {
		back   string
		runs   int64
		missed string
	}{{"2000-01-02 02:06", 1, ""}, {"2000-01-02 06:46", 0, "2000-01-02 02:00"}} {
		synctest.Test(t, func(t *testing.T) {
			var skew atomic.Int64
			f, st := newFleet(), NewMemoryStore()
			w := newClockSched(t, f, st, time.Now().UTC(), &skew)
			w.put("kabs", backupIn("02:00-04:00"))
			w.must(w.s.pause("n", true, clockOn(t, "2000-01-01 12:00"), "ann", "x"))
			skew.Store(int64(40 * 24 * time.Hour))
			time.Sleep(time.Minute)
			skew.Store(0)
			time.Sleep(time.Minute)
			w.sleepTo("2000-01-01 13:00")
			w.must(w.st.SaveState("n", &schedState{Since: clockOn(t, "2000-02-10 02:00")})) // also if it stopped before it had seen that
			w.stop()
			w.sleepTo(x.back)
			w = newClockSched(t, f, st, w.s.now(), new(atomic.Int64))
			synctest.Wait()
			got, missed := w.status("n"), ""
			if got.Missed != nil {
				missed = w.s.when(got.Missed.Start)
			}
			if got.Runs != x.runs || missed != x.missed {
				t.Errorf("back at %s: %d runs, missed %q", x.back, got.Runs, missed)
			}
		})
	}
}

// What the server dealt with while its clock was ahead does not count for the days until then once that is right again.
func TestSinceComesBackWithTheClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("02:00-04:00"))
		w.must(w.s.pause("n", true, 0, "ann", "x"))
		skew.Store(int64(40 * 24 * time.Hour))
		time.Sleep(time.Minute)
		skew.Store(0)
		time.Sleep(time.Minute)
		synctest.Wait()
		w.s.mu.Lock()
		defer w.s.mu.Unlock()
		if since := w.s.state("n").Since; since > w.s.now().UnixMilli() || since == 0 {
			t.Errorf("since %s", w.s.when(since))
		}
	})
}

// cutOff is a server that stops as soon as a change of the schedules is on the disk: it writes no state by itself after that.
type cutOff struct {
	Store
	on bool
}

func (c *cutOff) SaveState(name string, s *schedState) error {
	if c.on {
		return errors.New("the server stopped")
	}
	return c.Store.SaveState(name, s)
}

// What a change of the schedules does to a pause, a block, a skip or a chosen run is on the disk with it, or not at all: else a server that stops
// right after it would run another job than ann had asked for.
func TestAChangeIsWrittenWithWhatItDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := OpenStore(filepath.Join(t.TempDir(), "upkeep.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		c := &cutOff{Store: db}
		w := newSched(t, newFleet(), c)
		gone := backupIn("02:00-04:00")
		gone.Name = "gone"
		w.put("kabs", backupIn("02:00-04:00"), gone)
		w.must(w.s.plan("n", clockOn(t, "2000-01-01 10:00"), "ann", "one more backup"))
		w.must(w.s.skip("n", clockOn(t, "2000-01-01 02:00"), "ann", "x"))
		w.must(w.s.pause("gone", true, 0, "ann", "x"))
		other := backupIn("03:00-05:00")
		other.Job = "patch"
		c.on = true
		w.put("bob", other)
		doc, states, _, err := db.LoadSchedules()
		if err != nil || len(doc.Schedules) != 1 || doc.Schedules[0].Job != "patch" {
			t.Fatalf("%+v, %v", doc, err)
		}
		if n := states["n"]; n.Once != nil || n.Skipped != nil || n.Since == 0 || states["gone"].Paused != nil {
			t.Errorf("%+v, %+v", n, states["gone"])
		}
		c.on = false
		w.must(w.s.plan("n", clockOn(t, "2000-01-01 10:00"), "ann", "one more backup"))
		if _, err := db.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON schedule_states BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := w.s.put(doc.Revision, []Schedule{backupIn("03:00-05:00")}, nil, "bob", "x"); err == nil || !strings.Contains(err.Error(), "so nothing changed: ") {
			t.Errorf("%v", err)
		}
		is, _ := w.s.status()
		if doc, _, _, err := db.LoadSchedules(); err != nil || doc.Schedules[0].Job != "patch" || is.Schedules[0].Job != "patch" || w.status("n").Once == nil {
			t.Errorf("%+v, %+v, %v", doc, is, err)
		}
	})
}

// A run that somebody asked for is of the job as it was then: with another job it is not made, nor when the schedule is removed, and the change says
// so. With other agents it is, and whoever makes that change is told.
func TestAChangeAndAChosenRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-04:00"))
		at := clockOn(t, "2000-01-01 10:00")
		w.must(w.s.plan("n", at, "ann", "one more backup"))
		other, elsewhere := backupIn("02:00-04:00"), backupIn("02:00-04:00")
		other.Job = "patch"
		elsewhere.Targets = []string{"d.example.com"}
		for _, x := range []struct {
			to      []Schedule
			warns   string
			what    string
			remains bool
		}{
			{[]Schedule{elsewhere}, "ann asked for a run on 2000-01-01 10:00: that runs on these agents then too", "", true},
			{[]Schedule{backupIn("03:00-05:00")}, "", "", true},
			{[]Schedule{other}, "ann asked for a run on 2000-01-01 10:00, of the job as it was: that is not made then", "changed n: does not make the run on 2000-01-01 10:00, which ann had asked for, as its job is another one now", false},
			{nil, "", "removed n: does not make the run on 2000-01-01 10:00, which ann had asked for", false},
		} {
			w.put("kabs", backupIn("02:00-04:00"))
			if w.status("n").Once == nil {
				w.must(w.s.plan("n", at, "ann", "one more backup"))
			}
			warns := ""
			for _, s := range w.s.try(x.to, nil, "n").Warnings {
				if strings.Contains(s, "asked for a run") {
					warns += s
				}
			}
			doc, _ := w.s.status()
			_, what, _, err := w.s.put(doc.Revision, x.to, nil, "bob", "x")
			w.must(err)
			said := slices.DeleteFunc(slices.Clone(what), func(s string) bool { return !strings.Contains(s, "make the run") })
			if warns != x.warns || strings.Join(said, "; ") != x.what {
				t.Errorf("%+v: warns %q, what %q", x.to, warns, what)
			}
			if is := w.s.state("n").Once != nil; is != x.remains {
				t.Errorf("%+v: the run is still to come: %t", x.to, is)
			}
		}
	})
}

// A start that somebody had the schedule skip is still skipped when the server's time zone changes: the one at that time by its clock.
func TestSkipInAnotherZone(t *testing.T) {
	for _, x := range []struct {
		zone, window, next, alert string
	}{
		{"Europe/Copenhagen", "05:00-06:00", "2000-01-02 05:00", ""},
		{"America/New_York", "05:00-06:00", "2000-01-02 05:00", ""},
		{"UTC", "05:00-06:00", "2000-01-02 05:00", ""},
	} {
		t.Run(x.zone, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, st := newFleet(), NewMemoryStore()
				w := newSched(t, f, st)
				w.put("kabs", backupIn(x.window))
				w.must(w.s.skip("n", clockOn(t, "2000-01-01 05:00"), "ann", "a release"))
				w.stop()
				w = newClockSched(t, f, st, time.Now().In(zoneFor(t, x.zone)), new(atomic.Int64))
				synctest.Wait()
				for _, day := range []string{"before", "after"} {
					if got := w.status("n"); w.s.when(got.Next) != x.next || got.Runs != 0 {
						t.Errorf("%s it: %d runs, next %s", day, got.Runs, w.s.when(got.Next))
					}
					time.Sleep(24*time.Hour - time.Duration(time.Now().In(w.s.loc).Hour())*time.Hour)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // a night in which the clocks go forward there
		f, st := newFleet(), NewMemoryStore()
		time.Sleep(time.Until(time.Date(2000, 3, 25, 12, 0, 0, 0, time.UTC)))
		w := newSched(t, f, st)
		sc := backupIn("")
		sc.At = "02:30"
		w.put("kabs", sc)
		w.must(w.s.skip("n", clockOn(t, "2000-03-26 02:30"), "ann", "a release"))
		w.stop()
		w = newClockSched(t, f, st, time.Now().In(zoneFor(t, "Europe/Copenhagen")), new(atomic.Int64))
		synctest.Wait()
		if got := w.is("n", 0, "2000-03-27 00:30"); got.Skipped == nil || w.s.when(got.Skipped.Start) != "2000-03-26 03:00" { // half past two there
			t.Errorf("%+v", got.Skipped)
		}
		w.stop() // and back
		w = newClockSched(t, f, st, time.Now().UTC(), new(atomic.Int64))
		if got := w.is("n", 0, "2000-03-27 02:30"); got.Skipped == nil || w.s.when(got.Skipped.Start) != "2000-03-26 02:30" {
			t.Errorf("%+v", got.Skipped)
		}
		w.sleepTo("2000-03-26 12:00") // it has skipped that one: a later start of the same day, by new times, is made
		w.put("kabs", backupIn("14:15-15:00"))
		w.stop()
		w = newClockSched(t, f, st, time.Now().In(zoneFor(t, "Europe/Copenhagen")), new(atomic.Int64))
		w.is("n", 0, "2000-03-26 12:15") // a quarter past two there
	})
	synctest.Test(t, func(t *testing.T) { // the clocks go forward from 23:00 to midnight there, so that Saturday has none of its starts
		f, st := newFleet(), NewMemoryStore()
		time.Sleep(time.Until(time.Date(2027, 3, 27, 12, 0, 0, 0, time.UTC)))
		w := newSched(t, f, st)
		sc := backupIn("")
		sc.At = "23:30"
		w.put("kabs", sc)
		w.must(w.s.skip("n", clockOn(t, "2027-03-27 23:30"), "ann", "a release"))
		w.stop()
		w = newClockSched(t, f, st, time.Now().In(zoneFor(t, "America/Nuuk")), new(atomic.Int64))
		if got := w.is("n", 0, "2027-03-29 00:30"); got.Skipped == nil || w.s.when(got.Skipped.Start) != "2027-03-28 00:00" {
			t.Errorf("%+v", got.Skipped)
		}
		if _, states, _, err := st.LoadSchedules(); err != nil || states["n"].Skipped.Clock != "2027-03-28 00:00" {
			t.Errorf("%v, stored: %+v", err, states["n"].Skipped)
		}
	})
}

// A time in a request that is there and says nothing is not one that was left out: a script's variable may be empty. Nor is what follows the
// request left unread.
func TestEmptyTimesAreRefused(t *testing.T) {
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com")
	pp.begins()
	pp.scheduled(Schedule{Name: "n", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00"})
	for path, field := range map[string]string{"/schedules/n/run": "at", "/schedules/n/pause": "until", "/agents/a.example.com/pause": "until"} {
		for body, says := range map[string]string{
			`{"reason":"x","%s":""}`: "a time in it is empty",
			`{"reason":"x"}` + strings.Repeat(" ", 8<<10) + `{"%s":"2027-01-15 23:00"}`: "there is more after it",
			`{"reason":"x","%s":null}`:                         "a time in it is empty",
			`{"reason":"x"} {"%s":"2027-01-15 23:00"}`:         "there is more after it",
			`{"reason":"x","%s":"2027-01-15 23:00"}{}`:         "there is more after it",
			`{"reason":"x","%s":{"day":"2027-01-15 23:00"}}`:   "cannot unmarshal",
			`{"reason":"x","%s":"2027-01-15 23:00","more":""}`: "unknown field",
		} {
			body = fmt.Sprintf(body, field)
			if status, said := pp.ask("POST", "/api/v1"+path, body, bearer("op-token-of-at-least-32-characters")); status != 400 || !strings.Contains(said, says) {
				t.Errorf("%s %s: %d %s", path, body, status, said)
			}
		}
	}
	pp.srv.sched.mu.Lock()
	defer pp.srv.sched.mu.Unlock()
	if st := pp.srv.sched.state("n"); st.Runs != 0 || st.Paused != nil || st.Once != nil || len(pp.srv.held) != 0 {
		t.Errorf("%+v, held %v", st, pp.srv.held)
	}
}

// The time that a person means, before an agent's pause is given it as its end.
func TestTimeOnTheAPI(t *testing.T) {
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com")
	pp.srv.sched.zone = "UTC"
	if got := answerOf[TimeAnswer](pp, "/time?at=2027-01-16+08:00"); got.At != clockOn(t, "2027-01-16 08:00") || got.TimeZone == "" {
		t.Errorf("%+v", got)
	}
	if resp, body := pp.get("GET", "/api/v1/time?at=2027-01-14+08:00", viewerToken); resp.StatusCode != 400 || !strings.Contains(body, "at: 2027-01-14 08:00 has passed") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

// A restore keeps a schedule's pause by a person who still relies on it, and a skip of either database. Of two skips it keeps the one that was asked
// for last, and names the other.
func TestRestoreOfPausesAndSkips(t *testing.T) { synctest.Test(t, restoreOfPausesAndSkips) }

func restoreOfPausesAndSkips(t *testing.T) {
	in := func(d time.Duration) int64 { return time.Now().Add(d * time.Hour).UnixMilli() }
	// The schedule of the copy started nine hours ago, and starts each day at that time, but not on the fifth after the next one.
	first := time.Now().Add(15 * time.Hour)
	sc := backupIn("")
	sc.At = first.Format("15:04")
	for d := range 6 {
		sc.Days = append(sc.Days, weekdays[first.AddDate(0, 0, d-1).Weekday()])
	}
	skip := func(by string, asked, start time.Duration) *Skip {
		at := first.Add(start * time.Hour)
		return &Skip{Planned{Action: Action{At: in(asked), By: by, Reason: "x"}, Start: at.UnixMilli()}, at.Format("2006-01-02 15:04")}
	}
	early, late, passed := skip("ann", -9, 24), skip("bob", -3, 72), skip("eve", -9, -24)
	// These are by times that the schedule had only after the copy was made.
	night, before, after, over := skip("bob", -3, 24+3), skip("bob", -3, 13), skip("bob", -3, 24+13), skip("bob", -3, 96+11)
	never, soon := skip("bob", -3, 5*24), skip("bob", -3, -14)
	const gone, other, moved, none = "did not have it skip that one any more", "It does not skip the one on ", "By the copy that one is on ", "so that skip is gone"
	for _, x := range []struct {
		copied, here *Skip
		older        bool // the database that was here is older than the copy
		by, says     string
	}{
		{early, nil, false, "ann", gone}, {early, passed, false, "ann", gone}, {early, nil, true, "ann", ""}, {early, early, false, "ann", ""}, {nil, late, false, "bob", ""},
		{early, late, false, "bob", other + onClock(early.Start) + ", as ann had it do"}, {late, early, true, "bob", other + onClock(early.Start) + ", as ann had it do"},
		{passed, nil, false, "", ""},
		{nil, night, false, "bob", moved + onClock(early.Start)}, {early, night, false, "bob", moved + onClock(early.Start)}, {late, night, false, "bob", other + onClock(late.Start)},
		{nil, before, false, "bob", moved + onClock(early.Start)}, {nil, after, false, "bob", moved + onClock(first.Add(48*time.Hour).UnixMilli())},
		{nil, over, false, "bob", moved + onClock(first.Add(96*time.Hour).UnixMilli())}, {nil, never, false, "", none}, {early, never, false, "ann", none}, {nil, soon, false, "", none},
	} {
		made := func(revision int64, st schedState) (string, []byte) {
			dir := t.TempDir()
			db, err := OpenStore(filepath.Join(dir, DBFile))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.SaveDocument(Document{Revision: revision, Schedules: []Schedule{sc}}, Change{Revision: revision}, map[string]*schedState{"n": &st}); err != nil {
				t.Fatal(err)
			}
			return dir, copyMade(t, dir)
		}
		// Its end was said, as the clock was ahead for a moment: it holds all the same.
		dir, _ := made(map[bool]int64{true: 1, false: 2}[x.older], schedState{Skipped: x.here, EndSaid: true, Paused: &Pause{Action: Action{By: "ann", Reason: "new disks"}, Until: in(48)}})
		_, copied := made(2, schedState{Skipped: x.copied})
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(err)
		}
		db, err := OpenStore(filepath.Join(dir, DBFile))
		if err != nil {
			t.Fatal(err)
		}
		states, err := db.states()
		if err = errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		st, by, said := states["n"], "", strings.Join(did.Said, "\n")
		if st.Skipped != nil {
			by = st.Skipped.By
		}
		if by != x.by || !strings.Contains(said, x.says) || x.says == "" && (strings.Contains(said, gone) || strings.Contains(said, other)) || strings.Contains(said, "still skips") != (by != "") || (x.says != none && !strings.HasPrefix(x.says, moved)) && strings.Contains(said, "By the copy ") && x.here != night {
			t.Errorf("of %+v and %+v it keeps %q, and says\n%s", x.copied, x.here, by, said)
		}
		if st.Paused == nil || st.Paused.Reason != "new disks" || st.Paused.Until != 0 || st.EndSaid {
			t.Errorf("paused: %+v", st.Paused)
		}
	}
}

// Of an agent's pause in the copy and one in the database that was here, a restore keeps the one that holds for longer.
func TestRestoreKeepsTheLongerPause(t *testing.T) {
	soon, later := &Pause{Action: Action{By: "ann", Reason: "x"}, Until: time.Now().Add(24 * time.Hour).UnixMilli()}, &Pause{Action: Action{By: "bob", Reason: "x"}, Until: time.Now().Add(48 * time.Hour).UnixMilli()}
	open, over := &Pause{Action: Action{By: "eve", Reason: "x"}}, &Pause{Action: Action{By: "old", Reason: "x"}, Until: 1000}
	for _, x := range []struct{ copied, here, want *Pause }{
		{soon, open, open}, {soon, later, later}, {later, soon, later}, {open, later, open}, {nil, soon, soon}, {soon, nil, soon}, {soon, over, soon}, {over, soon, soon}, {nil, over, nil},
	} {
		dir := t.TempDir()
		db, err := OpenStore(filepath.Join(dir, DBFile))
		if err != nil {
			t.Fatal(err)
		}
		if x.copied != nil {
			err = db.SaveHeld("a.example.com", Held{Paused: x.copied, EndSaid: x.copied == over})
		}
		copied := copyMade(t, dir)
		if err = errors.Join(err, db.SaveHeld("a.example.com", Held{Paused: x.here, EndSaid: x.here == over}), db.Close()); err != nil {
			t.Fatal(err)
		}
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(err)
		}
		if db, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
			t.Fatal(err)
		}
		held, err := db.Held()
		if err = errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		got, says := held["a.example.com"].Paused.at(time.Now()), "Paused: none."
		if x.want != nil {
			says = "Paused: a.example.com."
			if x.want.Until != 0 {
				says = "Paused: a.example.com until " + onClock(x.want.Until) + "."
			}
		}
		if (got == nil) != (x.want == nil) || got != nil && *got != *x.want || !strings.Contains(strings.Join(did.Said, "\n"), says) {
			t.Errorf("of %+v and %+v it keeps %+v, and says\n%s", x.copied, x.here, got, strings.Join(did.Said, "\n"))
		}
	}
}
