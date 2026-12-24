package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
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

// A pause ends by itself at its end, and the schedule goes on with its first start from then on: a start at the end itself is made, and one
// from before it isn't, though its window is still open.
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
						time.Sleep(time.UnixMilli(clockOn(t, x.until)).Add(10 * time.Minute).Sub(time.Now()))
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
						t.Errorf("the feed doesn't say %q:\n%s", want, w.said())
					}
					if want := "00:00 ann paused the schedule until " + x.until + ": new disks"; !strings.Contains(w.said(), want) {
						t.Errorf("the feed doesn't say %q:\n%s", want, w.said())
					}
				})
			})
		}
	}
}

// Once a pause has ended, it stays so when the clock goes back, and a block stays when a pause ends.
func TestPauseEndsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("05:00-06:00"))
		w.s.state("n").Blocked = &Block{At: 1, Failed: []Failure{{Agent: "c.example.com", Why: "x"}}}
		w.f.held = map[string]Held{"a.example.com": {Paused: &Pause{Until: clockOn(t, "2000-01-01 03:10") + 10_000}}}
		time.Sleep(10 * time.Second) // so that the server doesn't look at the clock just then anyway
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
		if w.f.held["a.example.com"].Paused != nil {
			t.Error("the agent's pause hasn't ended")
		}
		skew.Store(-int64(2 * time.Hour))
		time.Sleep(time.Minute)
		synctest.Wait()
		if st := w.status("n"); st.Paused != nil {
			t.Error("it is paused again")
		}
		w.stop()
		if w = newClockSched(t, w.f, w.st, w.s.now(), new(atomic.Int64)); w.status("n").Paused != nil {
			t.Error("it is paused again after a restart")
		}
	})
}

// Two who press Skip at once skip one start. It can be undone until its time, and isn't made up, also not when the clock goes back.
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
		no(w.s.unskip("n", first, "ann", "x"), "it doesn't skip its start on 2000-01-01 02:00")
		no(w.s.skip("m", first, "ann", "x"), errNoSchedule.Error())
		if err := w.s.skip("n", first, "ann", "a release"); err != nil {
			t.Fatal(err)
		}
		no(w.s.skip("n", first, "bob", "a release"), "ann had it skip its start on 2000-01-01 02:00 already: a release")
		no(w.s.skip("n", second, "bob", "a release"), "It skips one at a time")
		no(w.s.unskip("n", second, "bob", "x"), "it doesn't skip its start on 2000-01-02 02:00")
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
		if w.logs.expect(t, "schedule n didn't start at 2000-01-01 02:00: ann had it skip that"); strings.Contains(w.said(), "didn't start") {
			t.Errorf("an alert for what was asked for:\n%s", w.said())
		}
		w.stop() // it doesn't make it when it starts again either, though the window is still open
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
			t.Error("it still shows the start that was skipped before its last run")
		}
		if _, states, _, err := w.st.LoadSchedules(); err != nil || states["n"].Skipped != nil { // an older server doesn't start with it
			t.Errorf("it is still in the database: %v", err)
		}
	})
}

// What a schedule can't skip, and what becomes of a skipped start when the schedule changes.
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
		w.f.held = map[string]Held{"c.example.com": {Paused: &Pause{Action: Action{By: "ann"}, Until: clockOn(t, "2000-01-01 02:30")}}}
		if got := w.s.try([]Schedule{backupIn("02:00-04:00")}, "n"); len(got.Warnings) != 1 || got.Warnings[0] != "c.example.com is paused, by ann, and is skipped until 2000-01-01 02:30" ||
			got.Next[0] != clockOn(t, "2000-01-03 02:00") {
			t.Errorf("%q, next %d", got.Warnings, got.Next)
		}
		w.f.held = nil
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
		if got := w.s.try([]Schedule{backupIn("03:00-04:00")}, "n"); len(got.Warnings) != 1 || got.Warnings[0] != "ann had it skip the start on 2000-01-01 02:00, which it doesn't have any more, so it skips none" ||
			got.Next[0] != clockOn(t, "2000-01-01 03:00") {
			t.Errorf("%q, next %d", got.Warnings, got.Next)
		}
		if got := w.s.try([]Schedule{more}, "n"); len(got.Warnings) != 0 || got.Next[0] != clockOn(t, "2000-01-08 02:00") {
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
		why           string                    // why it isn't made
	}{
		"nothing in the way": {},
		"paused before":      {before: func(w *schedWorld) error { return w.s.pause("n", true, 0, "ann", "x") }},
		"blocked before":     {before: func(w *schedWorld) error { w.s.state("n").Blocked = &Block{At: 1}; return nil }},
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
		"paused after":                  {after: func(w *schedWorld) error { return w.s.pause("n", true, 0, "bob", "x") }, why: "it was paused after that"},
		"blocked after":                 {after: func(w *schedWorld) error { w.s.state("n").Blocked = &Block{At: time.Now().UnixMilli()}; return nil }, why: "it was blocked after that"},
		"a run goes on":                 {after: func(w *schedWorld) error { time.Sleep(time.Hour); _, err := w.s.runNow("n", "bob", "x"); return err }, why: "its run #1 still went on"},
		"the server was down": {after: func(w *schedWorld) error {
			w.stop()
			time.Sleep(late)
			*w = *newSched(w.t, w.f, w.st)
			return nil
		}, why: "the server was down or busy then, or its clock was set forward"},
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
				if err := w.s.plan("n", clockOn(t, at), "ann", "the new disks are in"); err != nil {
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
				if off := w.status("n").OnceOff; strings.HasPrefix(x.why, "it was") != (off != "") || !strings.Contains(x.why, off) {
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
					if st.Runs != runs || st.Missed == nil || st.Missed.Why != x.why || !strings.Contains(w.said(), "23:00  didn't start, as ann had asked: "+x.why) {
						t.Errorf("%d runs, missed %+v:\n%s", st.Runs, st.Missed, w.said())
					}
					if all, err := w.st.Entries(t.Context(), EntryQuery{Kinds: []string{actAlert}, Limit: 10}); err != nil || len(all) != 1 || all[0].At != clockOn(t, at) {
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
					t.Errorf("the feed doesn't say %q:\n%s", want, w.said())
				}
				time.Sleep(time.Hour)
				if w.is("n", runs+1, "2000-01-03 02:00"); x.before != nil && name == "paused before" && w.status("n").Paused == nil {
					t.Error("it isn't paused any more")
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

// A time that a person gives is by the server's clock. One that this clock doesn't have is refused, and of two the later is meant.
func TestTimeThatAPersonGives(t *testing.T) {
	for _, x := range []struct{ zone, now, text, want string }{
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-30 08:00", "2026-12-30T08:00:00Z"},
		{"Europe/Copenhagen", "2026-12-24T10:00:00Z", "2026-12-30 08:00", "2026-12-30T07:00:00Z"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-07-01 08:00", "2026-07-01T06:00:00Z"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-03-29 02:30", "the server's clock has no 2026-03-29 02:30, as it goes forward then"},
		{"Europe/Copenhagen", "2026-03-01T10:00:00Z", "2026-03-29 03:00", "2026-03-29T01:00:00Z"},
		{"Europe/Copenhagen", "2026-10-01T10:00:00Z", "2026-10-25 02:30", "2026-10-25T01:30:00Z"},
		{"Australia/Lord_Howe", "2026-03-01T10:00:00Z", "2026-04-05 01:45", "2026-04-04T15:15:00Z"}, // by half an hour
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-24 10:00", "2026-12-24 10:00 has passed, by the server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2062-12-24 10:00", "2062-12-24 10:00 is more than a year from now"},
		{"UTC", "2026-12-24T10:00:00Z", "tomorrow", "tomorrow isn't a time such as 2026-12-25 10:00, by the server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2026-12-30 8:00", "2026-12-30 8:00 isn't a time such as 2026-12-25 10:00, by the server's clock, UTC"},
		{"UTC", "2026-12-24T10:00:00Z", "2026-02-30 10:00", "2026-02-30 10:00 isn't a time such as 2026-12-25 10:00, by the server's clock, UTC"},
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
	pp.srv.held = map[string]Held{}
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

	post("/schedules/n/pause", `{"reason":"x","until":"2027-01-15 01:40"}`, 400, "until: 2027-01-15 01:40 has passed, by the server's clock, UTC")
	post("/schedules/n/pause", `{"reason":"x","untill":"2027-01-17 02:00"}`, 400, `the body isn't {\"reason\": \"...\", \"until\": \"2026-12-30 08:00\"}, where until may be left out`)
	post("/schedules/n/pause", `{"until":"2027-01-17 02:00"}`, 400, "reason")
	post("/schedules/n/pause", `{"reason":"x","until":"2027-01-16 09:00"}`, 200, `"paused":true`)
	post("/schedules/n/pause", `{"reason":"x"}`, 409, "ci paused it already, on 2027-01-15 01:40 until 2027-01-16 09:00: x; resume it first to change that")
	coming("n Fri 02:00, paused", "m Fri 02:30", "n Sat 02:00, paused", "m Sat 02:30", "n Sun 02:00")
	if got := next("a.example.com"); got != "m Fri 02:30; n Sun 02:00; " {
		t.Error(got)
	}
	post("/schedules/n/resume", `{"reason":"x","until":"2027-01-16 09:00"}`, 400, "the body isn't")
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
	if resp, body := pp.get("GET", "/api/v1/schedules/n/first?from=2027-01-15", viewerToken); resp.StatusCode != 400 || !strings.Contains(body, "from: 2027-01-15 isn't a time such as") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if resp, body := pp.get("GET", "/api/v1/schedules/none/first?from=2027-01-16+02:00", viewerToken); resp.StatusCode != 404 {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	post("/schedules/n/run", `{"reason":"x","at":"2027-01-15 1:55"}`, 400, "at: 2027-01-15 1:55 isn't a time such as 2027-01-16 01:40")
	post("/schedules/n/run", `{"reason":"x","at":"2027-01-15 23:00"}`, 202, fmt.Sprintf(`{"start":%d}`, ms("2027-01-15 23:00")))
	post("/schedules/m/run", `{"reason":"x","at":"2027-01-16 02:00"}`, 202, `"start"`)
	coming("n Fri 02:00, skipped", "m Fri 02:30", "n Fri 23:00, ci", "n Sat 02:00", "m Sat 02:00, ci, with n of 02:00", "m Sat 02:30, with n of 02:00, with m of 02:00")
	if got := next("b.example.com"); got != "n Fri 23:00; " {
		t.Error(got)
	}
	pp.wait(time.Minute)
	post("/schedules/n/pause", `{"reason":"x"}`, 200, "") // so it isn't made either
	coming("n Fri 02:00, paused", "m Fri 02:30", "n Fri 23:00, paused, ci")
	if st := answerOf[SchedulesAnswer](pp, "/schedules").Status[0]; st.Once == nil || st.OnceOff != "paused" {
		t.Errorf("%+v, off %q", st.Once, st.OnceOff)
	}
	if got := next("b.example.com"); got != "n paused; " {
		t.Error(got)
	}
	post("/schedules/n/resume", `{"reason":"x"}`, 200, "")
	post("/schedules/n/run/cancel", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 22:00")), 409, "nobody asked for a run of it on 2027-01-15 22:00, or somebody took that back")
	post("/schedules/n/run/cancel", fmt.Sprintf(`{"reason":"x","start":%d}`, ms("2027-01-15 23:00")), 200, "")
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
	pp.srv.held["b.example.com"] = Held{Paused: pp.srv.held["b.example.com"].Paused, Quarantined: &Action{By: "root"}}
	pp.wait(24*time.Hour + 20*time.Minute)
	if a := agent(); a.Paused != nil { // though nobody has written it down yet
		t.Errorf("after its end: %+v", a.Paused)
	}
	pp.srv.endPauses(pp.clock())
	if held, _ := pp.srv.store.Held(); held["b.example.com"].Paused != nil || held["b.example.com"].Quarantined == nil {
		t.Errorf("kept: %+v", held)
	}
	pp.wait(-2 * time.Hour)
	if a := agent(); a.Paused != nil || a.Quarantined == nil {
		t.Errorf("with the clock set back: %+v, %+v", a.Paused, a.Quarantined)
	}
	all, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Agent: "b.example.com", Limit: 10})
	if len(all) != 2 || all[0].Text != "had paused the agent until now" || all[0].By != "ci" || all[0].Reason != "new disks" || all[0].At != ms("2027-01-16 02:00") || all[1].Text != "paused the agent until 2027-01-16 02:00" {
		t.Errorf("the feed: %+v", all)
	}
}

// A quarantine has no end, whoever asks.
func TestQuarantineHasNoEnd(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "root", Role: "admin", SHA256: hexSum("admin-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	pp.srv.held = map[string]Held{}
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
		w.stop()
		synctest.Wait()
		db.Close()
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"Schedule n was paused until " + onClock(clockOn(t, "2000-01-02 01:00")) + ". Now it stays paused until somebody resumes it.",
			"bob had asked for a run of schedule m on " + onClock(clockOn(t, "2000-01-02 01:00")) + ". It isn't made: ask for it again if it is still to come."} {
			if !strings.Contains(strings.Join(did.Said, "\n"), want) {
				t.Errorf("the restore doesn't say %q:\n%s", want, strings.Join(did.Said, "\n"))
			}
		}
		if db, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		w = newSched(t, f, db)
		time.Sleep(72 * time.Hour)
		synctest.Wait()
		if st := w.status("n"); len(f.asked) != 0 || st.Paused == nil || st.Paused.By != "ann" || st.Paused.Until != 0 || w.status("m").Once != nil {
			t.Errorf("asked %v, n is paused %+v", f.asked, st.Paused)
		}
		w.stop()
		synctest.Wait()
	})
}
