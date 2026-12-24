package server

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// freeze changes the freezes alone.
func (w *schedWorld) freeze(freezes ...Freeze) (what []string) {
	w.t.Helper()
	doc, _ := w.s.status()
	_, what, problems, err := w.s.put(doc.Revision, doc.Schedules, append([]Freeze{}, freezes...), "ann", "a test")
	if err != nil || len(problems) > 0 {
		w.t.Fatalf("put: %v %v", err, problems)
	}
	synctest.Wait()
	return what
}

// No schedule starts anything from the first moment of a freeze to its last, and that is no missed start. Then each goes on by itself, also
// after a freeze that is longer than its week, and what was held back isn't made up, whatever the server does in between.
func TestFreeze(t *testing.T) {
	for _, down := range []string{"no", "at its end", "at its start", "all of it", "in the last window"} {
		t.Run("down: "+down, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSched(t, newFleet(), NewMemoryStore())
				w.put("kabs", backupIn("23:00-02:00"), Schedule{Name: "w", Job: "patch", Targets: []string{"a.example.com"}, At: "00:00", Days: []string{"mon", "thu"}})
				if what := w.freeze(Freeze{"2000-01-03", "2000-01-12", "Christmas"}); !slices.Equal(what, []string{"froze 2000-01-03 to 2000-01-12: Christmas"}) {
					t.Errorf("%q", what)
				}
				if st := w.is("n", 0, "2000-01-01 23:00"); st.Frozen != nil {
					t.Errorf("%+v", st.Frozen)
				}
				if st := w.is("w", 0, "2000-01-13 00:00"); st.Frozen == nil || st.Frozen.Reason != "Christmas" { // on Monday the 3rd it is held back
					t.Errorf("%+v", st.Frozen)
				}
				stops := func(from, to string) {
					w.sleepTo(from)
					w.stop()
					w.sleepTo(to)
					*w = *newSched(t, w.f, w.st)
				}
				w.sleepTo("2000-01-01 23:01")
				w.f.end(t, "c.example.com", "backup-1", "succeeded")
				w.sleepTo("2000-01-02 23:01")
				w.f.end(t, "c.example.com", "backup-2", "succeeded")
				w.is("n", 2, "2000-01-13 23:00")
				switch down {
				case "at its start":
					stops("2000-01-02 23:30", "2000-01-03 23:30")
				case "all of it":
					stops("2000-01-02 23:30", "2000-01-12 23:59")
				}
				w.sleepTo("2000-01-12 23:59")
				if st := w.is("n", 2, "2000-01-13 23:00"); st.Missed != nil {
					t.Errorf("missed: %+v", st.Missed)
				}
				switch down {
				case "at its end":
					stops("2000-01-12 23:59", "2000-01-13 00:00")
				case "in the last window":
					w.sleepTo("2000-01-13 00:30")
					w.restart()
				}
				w.sleepTo("2000-01-13 01:00")
				w.is("n", 2, "2000-01-13 23:00")
				w.is("w", 1, "2000-01-17 00:00")
				if doc, _ := w.s.status(); len(doc.Freezes) != 0 || doc.Freezes == nil || doc.Revision != 2 {
					t.Errorf("after it: %+v", doc)
				}
				if _, what, _, err := w.s.put(2, []Schedule{backupIn("22:00-02:00")}, nil, "kabs", "x"); err != nil || len(what) != 3 || what[2] != "unfroze 2000-01-03 to 2000-01-12, as that is over: Christmas" {
					t.Errorf("%q, %v", what, err)
				}
				if doc, _, _, _ := w.st.LoadSchedules(); len(doc.Freezes) != 0 {
					t.Errorf("kept after the next change: %+v", doc.Freezes)
				}
				if said := w.said(); strings.Contains(said, "didn't start") {
					t.Error(said)
				}
			})
		})
	}
}

// A freeze that begins ends a run that goes on as its window would, whether it was there before or somebody adds it now: an agent that runs
// finishes, and no other starts. A person's run isn't cut.
func TestFreezeInARun(t *testing.T) {
	for _, x := range []string{"at midnight", "added now", "without a window", "by a person"} {
		t.Run(x, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSched(t, newFleet(), NewMemoryStore())
				sc := Schedule{Name: "n", Job: "backup", Targets: []string{"c.example.com", "a.example.com"}, Window: "23:00-02:00"}
				if x == "without a window" {
					sc.Window, sc.At = "", "23:00"
				}
				w.put("kabs", sc)
				freeze := Freeze{"2000-01-02", "2000-01-02", "the move"}
				if x == "at midnight" {
					w.freeze(freeze)
				}
				if x == "by a person" {
					w.sleepTo("2000-01-01 22:50")
					if _, err := w.s.runNow("n", "ann", "now"); err != nil {
						t.Fatal(err)
					}
				} else {
					w.sleepTo("2000-01-01 23:00")
				}
				w.expect("n", 1, "c running, a waiting")
				w.sleepTo("2000-01-01 23:59")
				w.expect("n", 1, "c running, a waiting")
				w.sleepTo("2000-01-02 00:10")
				if x != "at midnight" {
					w.expect("n", 1, "c running, a waiting")
					w.freeze(freeze)
				}
				want := "c running, a skipped"
				if x == "by a person" {
					want = "c running, a waiting"
				}
				w.expect("n", 1, want)
				w.f.end(t, "c.example.com", "backup-1", "succeeded")
				if x == "by a person" {
					w.expect("n", 1, "c succeeded, a running")
					return
				}
				r := w.expect("n", 1, "c succeeded, a skipped")
				if r.Result != "incomplete" || r.Agents[1].Note != "a freeze began, on 2000-01-02: the move" {
					t.Errorf("%+v", r)
				}
				if st := w.is("n", 1, "2000-01-03 23:00"); st.Blocked != nil {
					t.Errorf("%+v", st.Blocked)
				}
			})
		})
	}
}

// The agent is asked at the last moment, and a freeze that began while the server got to it counts.
func TestFreezeWhileAsking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("23:00-02:00"))
		w.s.mu.Lock()
		g := w.s.newGoing(&SchedRun{Schedule: "n", N: 1, Settings: backupIn("23:00-02:00"), Agents: []Turn{{Agent: "c.example.com", State: turnAsking}}})
		w.s.frozen = spansOf([]Freeze{{"2000-01-01", "2000-01-01", "x"}}, time.UTC)
		w.s.mu.Unlock()
		w.s.ask(g, 0, "c.example.com")
		if e := <-g.ended; e.state != turnWaiting || len(w.f.running()) != 0 {
			t.Errorf("%+v, %v", e, w.f.running())
		}
	})
}

// A start in the last minute before a freeze that the server gets to only in it isn't made, also without a window.
func TestFreezeRightAfterAStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		sc := backupIn("")
		sc.At = "23:59"
		w.put("kabs", sc)
		w.freeze(Freeze{"2000-01-02", "2000-01-03", "x"})
		w.sleepTo("2000-01-01 23:58")
		w.stop()
		time.Sleep(2 * time.Minute) // to the second: a little later it is too late for it anyway
		w = newSched(t, w.f, w.st)
		if st := w.is("n", 0, "2000-01-04 23:59"); st.Missed == nil || st.Missed.Start != clockOn(t, "2000-01-01 23:59") {
			t.Errorf("%+v", st.Missed)
		}
	})
}

// A start from before a freeze that the server sees only in it isn't made late, and is a missed one.
func TestFreezeAfterAStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("23:00-02:00"))
		w.freeze(Freeze{"2000-01-02", "2000-01-03", "x"})
		w.sleepTo("2000-01-01 22:00")
		w.stop()
		w.sleepTo("2000-01-02 00:30")
		w = newSched(t, w.f, w.st)
		if st := w.is("n", 0, "2000-01-04 23:00"); st.Missed == nil || st.Missed.Start != clockOn(t, "2000-01-01 23:00") || st.Missed.Why != "the server was down or busy then, or its clock was set forward" {
			t.Errorf("%+v", st.Missed)
		}
	})
}

// Whoever removes a freeze has the schedules go on from their next start. What it held back isn't made up, also by a server that restarts
// in the window.
func TestFreezeRemoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-06:00"))
		w.freeze(Freeze{"2000-01-01", "2000-01-09", "x"})
		w.is("n", 0, "2000-01-10 02:00")
		w.sleepTo("2000-01-05 03:00")
		if what := w.freeze(); !slices.Equal(what, []string{"unfroze 2000-01-01 to 2000-01-09: x"}) {
			t.Errorf("%q", what)
		}
		w.is("n", 0, "2000-01-06 02:00")
		w.restart()
		w.is("n", 0, "2000-01-06 02:00")
		w.sleepTo("2000-01-06 02:00")
		w.is("n", 1, "2000-01-07 02:00")
	})
}

// With a pause, a skipped start and an agent's pause, the next start is one that nothing of them all holds back.
func TestFreezeAndTheRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-06:00"))
		w.freeze(Freeze{"2000-01-08", "2000-01-09", "later"}, Freeze{"2000-01-02", "2000-01-04", "sooner"}, Freeze{"2000-01-04", "2000-01-05", "across"})
		if doc, _ := w.s.status(); doc.Freezes[0].Reason != "sooner" || doc.Freezes[2].Reason != "later" {
			t.Errorf("not by their days: %+v", doc.Freezes)
		}
		w.sleepTo("2000-01-01 03:00")
		w.is("n", 1, "2000-01-06 02:00")
		w.f.end(t, "c.example.com", "backup-1", "succeeded")
		if err := w.s.skip("n", clockOn(t, "2000-01-02 02:00"), "ann", "x"); err == nil || !strings.Contains(err.Error(), "its next start is on 2000-01-06 02:00") {
			t.Error(err)
		}
		if err := w.s.skip("n", clockOn(t, "2000-01-06 02:00"), "ann", "x"); err != nil {
			t.Error(err)
		}
		if st := w.is("n", 1, "2000-01-07 02:00"); st.Frozen == nil || st.Frozen.Reason != "sooner" {
			t.Errorf("it goes past %+v", st.Frozen)
		}
		if err := w.s.pause("n", true, clockOn(t, "2000-01-07 03:00"), "ann", "x"); err != nil {
			t.Error(err)
		}
		if st := w.is("n", 1, "2000-01-10 02:00"); st.Frozen == nil || st.Frozen.Reason != "later" { // which comes after the pause
			t.Errorf("it goes past %+v", st.Frozen)
		}
		for from, want := range map[string][3]string{"2000-01-07 03:00": {"2000-01-10 02:00", "later", ""}, "2000-01-05 03:00": {"2000-01-07 02:00", "", "across"}, "2000-01-05 01:00": {"2000-01-07 02:00", "across", "across"}, "2000-01-10 01:00": {"2000-01-10 02:00", "", ""}} {
			reason := func(f *Freeze) string {
				if f == nil {
					return ""
				}
				return f.Reason
			}
			if at, past, in, err := w.s.firstFrom("n", clockOn(t, from)); err != nil || [3]string{w.s.when(at.UnixMilli()), reason(past), reason(in)} != want {
				t.Errorf("from %s: %s, past %+v, in %+v, %v", from, at, past, in, err)
			}
		}
		if err := w.s.pause("n", false, 0, "ann", "x"); err != nil {
			t.Error(err)
		}
		w.f.holds(map[string]Held{"c.example.com": {Paused: &Pause{Until: clockOn(t, "2000-01-08 01:00")}}})
		if n := w.s.nextRuns()["c.example.com"]; len(n) != 1 || n[0].At != clockOn(t, "2000-01-10 02:00") || !n[0].Frozen {
			t.Errorf("%+v", n)
		}
		w.f.holds(map[string]Held{"c.example.com": {Paused: &Pause{Until: clockOn(t, "2000-01-10 01:00")}}}) // after the freeze
		if n := w.s.nextRuns()["c.example.com"]; len(n) != 1 || n[0].At != clockOn(t, "2000-01-10 02:00") || n[0].Frozen {
			t.Errorf("%+v", n)
		}
		if got := w.s.try([]Schedule{backupIn("03:00-06:00")}, []Freeze{{"2000-01-02", "2000-01-12", "x"}}, "n"); !slices.Equal(got.Next, []int64{clockOn(t, "2000-01-13 03:00"),
			clockOn(t, "2000-01-14 03:00"), clockOn(t, "2000-01-15 03:00"), clockOn(t, "2000-01-16 03:00")}) {
			t.Errorf("%+v", got)
		}
	})
}

// A clock that is ahead for a moment ends no freeze for good.
func TestFreezeAndAClockThatWasAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		w.put("kabs", backupIn("02:00-04:00"))
		w.freeze(Freeze{"2000-01-01", "2000-01-05", "x"})
		skew.Store(int64(20 * 24 * time.Hour))
		time.Sleep(time.Minute)
		synctest.Wait()
		if doc, _ := w.s.status(); len(doc.Freezes) != 0 {
			t.Errorf("by its clock it is over: %+v", doc.Freezes)
		}
		if doc, _ := w.s.status(); w.s.try([]Schedule{backupIn("03:00-04:00")}, doc.Freezes, "").What[1] != "unfroze 2000-01-01 to 2000-01-05, as that is over: x" {
			t.Error("a change then doesn't say that it drops the freeze")
		}
		skew.Store(0)
		time.Sleep(time.Minute)
		if doc, _ := w.s.status(); len(doc.Freezes) != 1 {
			t.Errorf("%+v", doc.Freezes)
		}
		w.sleepTo("2000-01-03 02:00")
		w.is("n", 0, "2000-01-06 02:00")
		w.sleepTo("2000-01-06 00:00") // over to the second: whoever doesn't know of freezes ends none now
		doc, _ := w.s.status()
		tried := w.s.try(doc.Schedules, nil, "n")
		same, what, problems, err := w.s.put(doc.Revision, doc.Schedules, nil, "kabs", "x")
		if len(what) != 0 || same.Revision != doc.Revision { // that it is over is no change
			t.Errorf("%q", what)
		}
		if len(doc.Freezes) != 0 || err != nil || len(problems)+len(tried.Problems) != 0 {
			t.Errorf("%+v, %q, %q, %v", doc.Freezes, tried.Problems, problems, err)
		}
	})
}

// A run at a time that a person chose isn't made if somebody freezes that day after they asked, as they didn't know of that, and the change
// says so before and after it is made. Who asks for one in a freeze gets it, whatever happens to the freeze then.
func TestFreezeAndAChosenRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		w.put("kabs", backupIn("02:00-06:00"), Schedule{Name: "m", Job: "backup", Targets: []string{"a.example.com"}, At: "12:00"})
		plan := func(name, at string) {
			t.Helper()
			w.must(w.s.plan(name, clockOn(t, at), "bob", "x"))
		}
		off := func(n, m string) {
			t.Helper()
			if is, its := w.status("n").OnceOff, w.status("m").OnceOff; is != n || its != m {
				t.Errorf("n: %q, m: %q", is, its)
			}
		}
		plan("n", "2000-01-03 20:00")
		plan("m", "2000-01-05 20:00")
		freeze := Freeze{"2000-01-02", "2000-01-04", "x"}
		doc, _ := w.s.status()
		tried := w.s.try(doc.Schedules, []Freeze{freeze}, "").What
		off("", "")
		what := w.freeze(freeze)
		if want := []string{"froze 2000-01-02 to 2000-01-04: x", "changed n: doesn't make the run on 2000-01-03 20:00, which bob had asked for, because of the freeze"}; !slices.Equal(what, want) || !slices.Equal(tried, want) {
			t.Errorf("%q\n%q", what, tried)
		}
		off("frozen", "")
		w.restart()
		off("frozen", "")
		next := func(agent, want string, frozen bool) {
			t.Helper()
			if n := w.s.nextRuns()[agent]; len(n) != 1 || w.s.when(n[0].At) != want || n[0].Frozen != frozen {
				t.Errorf("%s: %+v", agent, n)
			}
		}
		doc, _ = w.s.status()
		tried = w.s.try(doc.Schedules, []Freeze{}, "").What
		if what, want := w.freeze(), []string{"unfroze 2000-01-02 to 2000-01-04: x", "changed n: makes the run on 2000-01-03 20:00 after all, which bob had asked for"}; !slices.Equal(what, want) || !slices.Equal(tried, want) {
			t.Errorf("%q\n%q", what, tried)
		}
		off("", "")
		w.freeze(freeze)
		w.sleepTo("2000-01-01 02:01")
		w.f.end(t, "c.example.com", "backup-1", "succeeded")
		next("c.example.com", "2000-01-05 02:00", true) // and not bob's
		next("a.example.com", "2000-01-01 12:00", false)
		w.sleepTo("2000-01-03 20:01")
		if st := w.is("n", 1, "2000-01-05 02:00"); st.Once != nil || st.Missed == nil || st.Missed.Why != "that day was frozen after bob had asked for it" {
			t.Errorf("%+v, %+v", st.Once, st.Missed)
		}
		plan("n", "2000-01-03 21:00")
		next("c.example.com", "2000-01-03 21:00", false)
		if what := w.freeze(Freeze{"2000-01-02", "2000-01-04", "y"}); !slices.Equal(what, []string{"changed 2000-01-02 to 2000-01-04: x → y"}) {
			t.Errorf("%q", what)
		}
		w.restart()
		off("", "")
		w.sleepTo("2000-01-03 21:00")
		w.is("n", 2, "2000-01-05 02:00")
		if r := w.run("n", 2); r.By != "bob" {
			t.Errorf("%+v", r)
		}
		plan("n", "2000-01-04 20:00") // and of another freeze, once that one is gone, he knows nothing
		w.freeze()
		w.restart()
		if what := w.freeze(Freeze{"2000-01-04", "2000-01-04", "z"}); len(what) != 2 {
			t.Errorf("%q", what)
		}
		off("frozen", "")
	})
}

// A freeze is whole days that a person can mean, once each, with a reason. What is over is left out, and says so.
func TestCheckFreezes(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	good := Freeze{"2026-12-23", "2027-01-03", "Christmas"}
	for _, x := range []struct {
		in    []Freeze
		wrong string
	}{
		{[]Freeze{good, {"2026-12-23", "2026-12-23", " x "}}, ""},
		{[]Freeze{{"2027-01-01", "2028-01-01", "a year and a day"}}, ""},
		{[]Freeze{{"2027-01-01", "2028-01-02", "x"}}, "freeze 1: it is longer than 366 days"},
		{[]Freeze{good, {"2026-12-23", "2027-01-03", "y"}}, "freeze 2: another freeze has the same days"},
		{[]Freeze{{"2026-12-24", "2026-12-23", "x"}}, "freeze 1: its last day, 2026-12-23, is before its first, 2026-12-24"},
		{[]Freeze{{"", "2027-01-03", "x"}}, `freeze 1: from is "", and has to be its first day, such as 2026-12-23`},
		{[]Freeze{{"2026-12-23", "2027-1-3", "x"}}, `freeze 1: to is "2027-1-3", and has to be its last day, such as 2027-01-03`},
		{[]Freeze{{"2026-12-23", "2027-02-29", "x"}}, `freeze 1: to is "2027-02-29", and has to be its last day, such as 2027-01-03`},
		{[]Freeze{{"2026-12-23", "2027-01-03", " "}}, "freeze 1: it needs a reason, as everybody wonders why nothing starts"},
		{[]Freeze{{"2026-12-23", "2027-01-03", "two\nlines"}}, "freeze 1: its reason: "},
		{make([]Freeze, 30), "there may be more: put these right first"},
		{make([]Freeze, 101), "101 freezes, and the server keeps at most 100"},
		{nil, "the change says nothing of the freezes, and there is one from 2026-12-23 to 2027-01-03 (Christmas): load the page again, or update upkeepctl and get the schedules again. An empty list of freezes ends them"},
	} {
		out, _, problems := checkFreezes(x.in, []Freeze{good}, now, time.UTC)
		if got := strings.Join(problems, "\n"); (x.wrong == "") != (got == "") || !strings.Contains(got, x.wrong) || len(problems) > maxProblems+1 {
			t.Errorf("%+v: %q", x.in, got)
		}
		if x.wrong == "" && len(out) != len(x.in) || x.wrong != "" && out != nil {
			t.Errorf("%+v: %+v", x.in, out)
		}
	}
	if out, _, problems := checkFreezes(nil, []Freeze{}, now, time.UTC); out == nil || len(out) != 0 || problems != nil {
		t.Errorf("without one it may be left out: %v, %v", out, problems)
	}
	out, over, _ := checkFreezes([]Freeze{{"2026-12-20", "2026-12-22", "x"}, good}, nil, now, time.UTC)
	if !slices.Equal(out, []Freeze{good}) || !slices.Equal(over, []string{"the freeze from 2026-12-20 to 2026-12-22 is over, so it is left out"}) {
		t.Errorf("%+v, %q", out, over)
	}
}

// A freeze's days are the server's, also where the clocks change at midnight.
func TestFreezeDays(t *testing.T) {
	for _, x := range []struct{ zone, from, to, want string }{
		{"Europe/Copenhagen", "2026-12-23", "2027-01-03", "2026-12-22T23:00:00Z 2027-01-03T23:00:00Z"},
		{"Europe/Copenhagen", "2027-03-28", "2027-03-28", "2027-03-27T23:00:00Z 2027-03-28T22:00:00Z"},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04", "2018-11-04T03:00:00Z 2018-11-05T02:00:00Z"}, // that day begins at one
	} {
		loc, err := time.LoadLocation(x.zone)
		if err != nil {
			t.Skip(err)
		}
		f := spansOf([]Freeze{{x.from, x.to, "x"}}, loc)
		if got := f[0].from.UTC().Format(time.RFC3339) + " " + f[0].until.UTC().Format(time.RFC3339); got != x.want {
			t.Errorf("%+v: %s", x, got)
		}
		if f.at(f[0].from.Add(-time.Nanosecond)) != nil || f.at(f[0].from) == nil || f.at(f[0].until.Add(-time.Nanosecond)) == nil || f.at(f[0].until) != nil || f.freeze(time.Time{}) != nil {
			t.Errorf("%+v: not from its first moment to its last", x)
		}
	}
}

// An older server can't read a document with a freeze, so it doesn't start. Without one it is kept as an older one writes it, also once the
// last freeze is over.
func TestFreezesInTheStore(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	doc := Document{Revision: 1, Schedules: []Schedule{backupIn("02:00-03:00")}, Freezes: []Freeze{{"2026-12-23", "2027-01-03", "Christmas"}}}
	if err := st.SaveDocument(doc, Change{Revision: 1, What: []string{"x"}}, nil); err != nil {
		t.Fatal(err)
	}
	kept := func() (s string) {
		if err := st.db.QueryRow(`SELECT doc FROM schedule_changes`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	var older []Schedule
	if err := strictly(kept(), &older); err == nil {
		t.Errorf("an older server reads %s", kept())
	}
	if got, _, _, err := st.LoadSchedules(); err != nil || !reflect.DeepEqual(got, doc) {
		t.Errorf("%+v, %v", got, err)
	}
	doc.Freezes = []Freeze{}
	if without, err := doc.kept(); err != nil || strictly(without, &older) != nil || len(older) != 1 {
		t.Errorf("an older server can't read %s: %v", without, err)
	}
	for _, bad := range []string{`{}`, `{"schedules":null,"freezes":[]}`, `{"schedules":[],"freezes":[{"from":"x"}]}`, `{"schedules":[],"freezes":[],"more":1}`} {
		if _, err := st.db.Exec(`UPDATE schedule_changes SET doc = ?`, bad); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := st.LoadSchedules(); err == nil || !strings.Contains(err.Error(), "of revision 1") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// Whoever puts back a copy hears of a freeze that it lacks, as nothing else says that schedules aren't to be resumed yet.
func TestRestoreSaysWhichFreezesAreGone(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	day := func(n int) string { return time.Now().AddDate(0, 0, n).Format(time.DateOnly) }
	doc := Document{Revision: 1, Schedules: []Schedule{backupIn("02:00-03:00")}, Freezes: []Freeze{{day(3), day(5), "in both"}}}
	if err := st.SaveDocument(doc, Change{Revision: 1}, nil); err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	doc.Revision, doc.Freezes = 2, append(doc.Freezes, Freeze{day(7), day(9), "the move"}, Freeze{day(-9), day(-7), "over"})
	if err := st.SaveDocument(doc, Change{Revision: 2}, nil); err != nil {
		t.Fatal(err)
	}
	st.Close()
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(did.Said, "\n")
	if want := fmt.Sprintf("The database that was here had a freeze from %s to %s (the move), and the copy hasn't: add it again before you resume a schedule.", day(7), day(9)); !strings.Contains(said, want) || strings.Count(said, "a freeze") != 1 {
		t.Error(said)
	}
}

// The API has the freezes in the document, refuses a change of one that doesn't know of them, and says what a freeze does to each start.
func TestFreezesOnTheAPI(t *testing.T) {
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com")
	pp.scheduled(Schedule{Name: "n", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00"}, Schedule{Name: "m", Job: "patch", Targets: []string{"a.example.com"}, At: "02:30"})
	pp.srv.sched.mu.Lock()
	pp.srv.sched.zone = "UTC"
	for _, sc := range pp.srv.sched.doc.Schedules {
		pp.srv.sched.next[sc.Name] = pp.srv.sched.after(sc, pp.clock())
	}
	pp.srv.sched.mu.Unlock()
	const scs = `"schedules":[{"name":"n","job":"patch","targets":["a.example.com"],"at":"02:00"},{"name":"m","job":"patch","targets":["a.example.com"],"at":"02:30"}]`
	ask := func(method, path, body string, code int, says ...string) {
		t.Helper()
		status, said := pp.ask(method, "/api/v1"+path, body, bearer("op-token-of-at-least-32-characters"))
		for _, s := range says {
			if status != code || !strings.Contains(said, s) {
				t.Errorf("%s %s %s: %d %s, not %d %s", method, path, body, status, said, code, s)
			}
		}
	}
	rev := answerOf[SchedulesAnswer](pp, "/schedules").Revision
	put := func(rest string, code int, says ...string) {
		t.Helper()
		ask("PUT", "/schedules", fmt.Sprintf(`{"revision":%d,"reason":"x",%s%s}`, rev, scs, rest), code, says...)
		rev = answerOf[SchedulesAnswer](pp, "/schedules").Revision
	}
	const three = `,"freezes":[{"from":"2027-01-10","to":"2027-01-14","reason":"past"},{"from":"2027-01-15","to":"2027-01-16","reason":"the move"},{"from":"2027-01-30","to":"2027-01-31","reason":"later"}]`
	ask("POST", "/schedules/check", "{"+scs+three+"}", 200, `"froze 2027-01-15 to 2027-01-16: the move"`, `"the freeze from 2027-01-10 to 2027-01-14 is over, so it is left out"`)
	put(three, 200, `"froze 2027-01-30 to 2027-01-31: later"`, `"the freeze from 2027-01-10 to 2027-01-14 is over, so it is left out"`)
	got := answerOf[SchedulesAnswer](pp, "/schedules")
	if want := []Freeze{{"2027-01-15", "2027-01-16", "the move"}, {"2027-01-30", "2027-01-31", "later"}}; !reflect.DeepEqual(got.Freezes, want) {
		t.Errorf("%+v", got.Freezes)
	}
	if st := got.Status[0]; st.Frozen == nil || st.Frozen.Reason != "the move" || st.Next != clockOn(t, "2027-01-17 02:00") {
		t.Errorf("%+v, %+v", st.Frozen, st)
	}
	put(``, 400, "the change says nothing of the freezes")
	put(`,"freezes":null`, 400, "the change says nothing of the freezes")
	ask("POST", "/schedules/check", "{"+scs+"}", 200, `"problems":["the change says nothing of the freezes`)
	put(three, 200, `"what":[]`)
	put(`,"freezes":{}`, 400, "the freezes aren't a list")
	put(`,"freezes":[{"from":"2027-01-15","to":"2027-01-16","reason":"x","days":1}]`, 400, `unknown field`)
	put(`,"freezes":[`+strings.Repeat(`{},`, 100)+`{}]`, 400, "more than 100 freezes, which is the most that the server keeps")

	pp.srv.sched.mu.Lock()
	pp.srv.sched.state("m").Blocked = &Block{Run: 1, Failed: []Failure{{Agent: "a.example.com", Why: "x"}}}
	pp.srv.sched.mu.Unlock()
	var off []string
	for _, c := range answerOf[ComingAnswer](pp, "/schedules/coming").Starts[:6] {
		off = append(off, c.Schedule+" "+c.Off)
	}
	if !slices.Equal(off, []string{"n frozen", "m frozen", "n frozen", "m frozen", "n ", "m blocked"}) {
		t.Errorf("%q", off)
	}
	pp.srv.sched.mu.Lock()
	pp.srv.sched.state("m").Blocked = nil
	pp.srv.sched.mu.Unlock()
	if n := answerOf[NowAnswer](pp, "/schedules/n/now"); n.Frozen == nil || n.Frozen.Reason != "the move" {
		t.Errorf("%+v", n.Frozen)
	}
	if f := answerOf[FirstAnswer](pp, "/schedules/n/first?from=2027-01-16+01:00"); f.Frozen == nil || f.First != clockOn(t, "2027-01-17 02:00") {
		t.Errorf("%+v", f)
	}
	if f := answerOf[FirstAnswer](pp, "/schedules/n/first?from=2027-01-17+00:00"); f.Frozen != nil {
		t.Errorf("%+v", f)
	}
	ask("POST", "/schedules/n/run", `{"reason":"x"}`, http.StatusCreated, `{"run":1,"frozen":{"from":"2027-01-15",`)
	ask("POST", "/schedules/m/run", `{"reason":"x","at":"2027-01-16 23:00"}`, http.StatusAccepted, `"frozen":{"from":"2027-01-15",`)
	ask("POST", "/schedules/n/run", `{"reason":"x","at":"2027-01-17 00:00"}`, http.StatusAccepted, fmt.Sprintf(`{"start":%d}`, clockOn(t, "2027-01-17 00:00")))
	put(`,"freezes":[]`, 200, "unfroze 2027-01-15 to 2027-01-16: the move")
	if n := answerOf[NowAnswer](pp, "/schedules/n/now"); n.Frozen != nil {
		t.Errorf("%+v", n.Frozen)
	}
	put(``, 200, `"what":[]`)
}
