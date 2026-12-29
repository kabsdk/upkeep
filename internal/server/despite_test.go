package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	upkeepv1 "github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/guidetest"
)

// A person's run of a schedule passes a pause and a freeze only if the request names each, and a block never. What it passes stands in Activity.
func TestDespite(t *testing.T) {
	guidetest.Says(t, "despite", "you have to say that you mean it.", "are refused then, and say what to add: --despite-pause, --despite-freeze or both. Activity shows who did this.",
		"Nobody can start a run of a blocked schedule. First end the block.")
	const paused, frozen = "it is paused, by ann on 2000-01-01 00:00 until 2000-01-01 12:00: a disk", "there is a freeze on 2000-01-01: the move"
	for _, x := range []struct {
		name            string
		pause, freeze   bool
		tomorrow        bool   // is frozen
		at              string // or now
		despite         Despite
		missing         Despite
		error, activity string
	}{
		{name: "nothing in the way", activity: "ran the schedule now"},
		{name: "a name for nothing", despite: Despite{aFreeze, aPause}, activity: "ran the schedule now"},
		{name: "tomorrow's freeze, unsaid", tomorrow: true, activity: "ran the schedule now"},
		{name: "tomorrow's freeze", tomorrow: true, despite: Despite{aFreeze}, activity: "ran the schedule now, despite the freeze on 2000-01-02"},
		{name: "a run before the freeze", tomorrow: true, at: "2000-01-01 23:59", despite: Despite{aFreeze}, activity: "asked for a run of the schedule on 2000-01-01 23:59, despite the freeze on 2000-01-02"},
		{name: "a pause", pause: true, missing: Despite{aPause}, error: paused},
		{name: "a freeze", freeze: true, missing: Despite{aFreeze}, error: frozen},
		{name: "both", pause: true, freeze: true, missing: Despite{aPause, aFreeze}, error: paused + "; " + frozen},
		{name: "both, one named", pause: true, freeze: true, despite: Despite{aPause}, missing: Despite{aFreeze}, error: frozen},
		{name: "the other one named", pause: true, freeze: true, despite: Despite{aFreeze}, missing: Despite{aPause}, error: paused},
		{name: "both, both named", pause: true, freeze: true, despite: Despite{aPause, aFreeze}, activity: "ran the schedule now, despite the pause by ann and the freeze on 2000-01-01"},
		{name: "later, in the pause", pause: true, at: "2000-01-01 11:59", missing: Despite{aPause}, error: paused},
		{name: "later, after the pause", pause: true, at: "2000-01-01 12:00", activity: "asked for a run of the schedule on 2000-01-01 12:00"},
		{name: "later, in the freeze", freeze: true, at: "2000-01-01 23:59", missing: Despite{aFreeze}, error: frozen},
		{name: "later, after the freeze", freeze: true, at: "2000-01-02 00:00", activity: "asked for a run of the schedule on 2000-01-02 00:00"},
		{name: "later, despite both", pause: true, freeze: true, at: "2000-01-01 11:00", despite: Despite{aPause, aFreeze},
			activity: "asked for a run of the schedule on 2000-01-01 11:00, despite the pause by ann and the freeze on 2000-01-01"},
	} {
		t.Run(x.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSched(t, newFleet(), NewMemoryStore())
				w.put("kabs", backupIn("23:00-23:30"))
				if x.freeze {
					w.freeze(Freeze{"2000-01-01", "2000-01-01", "the move"})
				}
				if x.tomorrow {
					w.freeze(Freeze{"2000-01-02", "2000-01-02", "the move"})
				}
				if x.pause {
					w.must(w.s.pause("n", true, clockOn(t, "2000-01-01 12:00"), "ann", "a disk"))
				}
				ask := func(d Despite) error {
					if x.at != "" {
						return w.s.plan("n", clockOn(t, x.at), "bob", "a hole", d...)
					}
					_, err := w.s.runNow("n", "bob", "a hole", d...)
					return err
				}
				before := w.said()
				err := ask(x.despite)
				var way inTheWay
				if errors.As(err, &way) != (x.missing != nil) || !slices.Equal(way.what, x.missing) || err != nil && err.Error() != x.error {
					t.Fatalf("%v, missing %v", err, way.what)
				}
				if x.missing != nil {
					if st := w.status("n"); st.Runs != 0 || st.Once != nil || w.said() != before {
						t.Errorf("it is refused, and has done something: %+v\n%s", st, w.said())
					}
					return
				}
				if !strings.Contains(w.said(), "bob "+x.activity+": a hole") {
					t.Errorf("Activity does not say %q:\n%s", x.activity, w.said())
				}
				_, passed, _ := strings.Cut(x.activity, ", despite ")
				w.logs.expect(t, "bob"+pick(x.at == "", "", " asked for a run of the schedule on "+x.at)+pick(passed == "", "", ", despite "+passed))
				w.s.mu.Lock()
				once := w.s.state("n").Once
				w.s.mu.Unlock()
				is := once != nil && once.Frozen || once == nil && w.run("n", 1).Frozen
				if named := x.despite.has(aFreeze) && (x.freeze || x.tomorrow); is != named {
					t.Errorf("no freeze ends it: %t", is)
				}
			})
		})
	}
}

// A run for later that passes a freeze is made in it, and one that may reach the freeze of the next day goes on, also if the schedules change meanwhile.
func TestDespiteFreezeLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		sc := Schedule{Name: "n", Job: "backup", Targets: []string{"c.example.com", "a.example.com"}, At: "03:00", Days: []string{"fri"}}
		w.put("kabs", sc)
		w.freeze(Freeze{"2000-01-02", "2000-01-02", "the move"})
		for i, at := range []string{"2000-01-01 23:50", "2000-01-02 10:00"} {
			w.must(w.s.plan("n", clockOn(t, at), "bob", "a hole", aFreeze))
			sc.Window, sc.At = "03:00-04:00", ""
			sc.Wait = []string{"1m", "2m"}[i]
			w.put("kabs", sc)
			w.sleepTo(at)
			w.expect("n", int64(i+1), "c running, a waiting")
			w.sleepTo(at[:11] + []string{"23:59", "10:10"}[i])
			time.Sleep(10 * time.Minute)
			w.f.end(t, "c.example.com", fmt.Sprintf("backup-%d", i+1), "succeeded")
			time.Sleep(5 * time.Minute)
			w.expect("n", int64(i+1), "c succeeded, a running")
			w.f.end(t, "a.example.com", fmt.Sprintf("backup-%d", i+1), "succeeded")
			w.expect("n", int64(i+1), "c succeeded, a succeeded")
		}
	})
}

// Somebody may pause an agent while the server gets to it, in a schedule's run and for a person's own.
func TestPauseWhileAsking(t *testing.T) {
	for _, h := range []Held{{Paused: &Pause{Action: Action{By: "ann", Reason: "a disk"}}}, {Jobs: JobPauses{"backup": pausedJob("ann", 0)}}} {
		pauseWhileAsking(t, h)
	}
	pp := newPeople(t, "a.example.com")
	pp.scheduled()
	sess := &session{name: "a.example.com", ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 1)}
	sess.asking = newAsking(0)
	pp.srv.mu.Lock()
	pp.srv.sessions["a.example.com"], pp.srv.held, pp.srv.pairs = sess, map[string]Held{}, map[string][]Pair{}
	pp.srv.mu.Unlock()
	sess.asking.turn <- struct{}{} // another request goes on
	said := make(chan string)
	go func() {
		_, body := pp.ask("POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{"reason":"a test"}`, bearer(opToken))
		said <- body
	}()
	time.Sleep(50 * time.Millisecond)
	if code, body := pp.ask("POST", "/api/v1/agents/a.example.com/pause", `{"reason":"a disk"}`, bearer(opToken)); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	<-sess.asking.turn
	if body := <-said; !strings.Contains(body, `"error":"it is paused, by `) || !strings.HasSuffix(strings.TrimSpace(body), `: a disk","despite":["pause"]}`) || len(sess.out) != 0 {
		t.Errorf("%s, and %d requests", body, len(sess.out))
	}
}

func pauseWhileAsking(t *testing.T, h Held) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", backupIn("23:00-02:00"))
		w.s.mu.Lock()
		g := w.s.newGoing(&SchedRun{Schedule: "n", N: 1, By: "bob", Settings: backupIn("23:00-02:00"), Agents: []Turn{{Agent: "c.example.com", State: turnAsking}}})
		w.s.mu.Unlock()
		f.holds(map[string]Held{"c.example.com": h})
		go w.s.ask(g, 0, "c.example.com")
		synctest.Wait() // it follows what it starts for as long as that runs
		if len(g.ended) == 0 {
			t.Fatalf("it runs: %v", f.running())
		}
		if e := <-g.ended; e.state != turnWaiting || len(f.running()) != 0 { // and at its next turn it is skipped
			t.Errorf("%+v, %v", e, f.running())
		}
	})
}
