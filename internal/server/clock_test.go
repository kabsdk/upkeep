package server

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// The schedules when the server's clock is set, or when the server gets to an agent late.

const clockA = "a.example.com"

const clockB = "b.example.com"

func newClockSched(t *testing.T, f *fakeFleet, st Store, base time.Time, skew *atomic.Int64) *schedWorld {
	t.Helper()
	origin := time.Now()
	now := func() time.Time { return base.Add(time.Since(origin) + time.Duration(skew.Load())) }
	w := &schedWorld{t: t, f: f, st: st, logs: &logs{}}
	w.s = newScheduler(f, st, slog.New(slog.NewTextHandler(w.logs, nil)), now, base.Location())
	ctx, cancel := context.WithCancel(t.Context())
	w.stop = cancel
	t.Cleanup(cancel)
	if err := w.s.start(ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func zoneFor(t *testing.T, z string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(z)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func atNight() Schedule {
	return Schedule{Name: "night", Job: "backup", Targets: []string{clockA}, Window: "02:00-03:00"}
}

// A two-second stall checking the connection. Inspect the actual Server.Ask queue.
type slowFleet struct{ *Server }

func (s slowFleet) connected(agent string) bool {
	time.Sleep(2 * time.Second)
	return s.Server.connected(agent)
}

func TestClockBackAndRestart(t *testing.T) {
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 365 * 24 * time.Hour} {
		t.Run(d.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st, f := NewMemoryStore(), newFleet()
				w := newSched(t, f, st)
				sc := atNight()
				w.put("admin", sc)
				time.Sleep(2 * time.Hour)
				w.expect(sc.Name, 1, "a running")
				f.end(t, clockA, "backup-1", "succeeded")
				w.stop()
				synctest.Wait()
				// The one-hour correction simply lets the wall clock advance. For larger corrections,
				// skip intermediate dates and let the loop wake up at the previously served hour.
				back := time.Now().UTC().Add(-d)
				var skew atomic.Int64
				w2 := newClockSched(t, f, st, back, &skew)
				synctest.Wait()
				skew.Store(int64(d - time.Hour))
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := w2.status(sc.Name); got.Runs != 1 {
					t.Errorf("same 02:00 after rollback and restart: %d schedule runs, requests=%v", got.Runs, f.asked)
				}
			})
		})
	}
}

// The clock is set back while a run goes on, to before its window. Nobody starts until the window opens again. If that is more than a day
// away, the clock was wrong before, and the run ends.
func TestClockBackWithinRun(t *testing.T) {
	for _, back := range []time.Duration{time.Hour, 48 * time.Hour} {
		t.Run(back.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var skew atomic.Int64
				w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
				sc := atNight()
				sc.Targets = append(sc.Targets, clockB)
				w.put("admin", sc)
				time.Sleep(2 * time.Hour)
				w.expect(sc.Name, 1, "a running, b waiting")
				time.Sleep(time.Minute)
				skew.Store(-int64(back))
				w.f.end(t, clockA, "backup-1", "succeeded")
				if back > 24*time.Hour {
					if r := w.expect(sc.Name, 1, "a succeeded, b skipped"); r.Result != "incomplete" || r.Agents[1].Note != "the server's clock was set back to before the schedule's window" {
						t.Errorf("%s: %+v", r.Result, r.Agents[1])
					}
					return
				}
				time.Sleep(58 * time.Minute)
				synctest.Wait()
				w.expect(sc.Name, 1, "a succeeded, b waiting")
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				w.expect(sc.Name, 1, "a succeeded, b running")
				w.f.end(t, clockB, "backup-1", "succeeded")
				if st := w.status(sc.Name); st.Runs != 1 || time.UnixMilli(st.Next).Sub(w.s.now()) < 12*time.Hour {
					t.Errorf("runs %d, next %s", st.Runs, time.UnixMilli(st.Next).UTC())
				}
			})
		})
	}
}

func TestClockAheadAndCorrected(t *testing.T) {
	for _, d := range []time.Duration{24 * time.Hour, 365 * 24 * time.Hour} {
		t.Run(d.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var skew atomic.Int64
				w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
				sc := atNight()
				w.put("admin", sc)
				synctest.Wait()
				skew.Store(int64(d))
				time.Sleep(2 * time.Hour)
				synctest.Wait()
				w.f.end(t, clockA, "backup-1", "succeeded")
				skew.Store(0)
				time.Sleep(25 * time.Hour)
				synctest.Wait()
				st := w.status(sc.Name)
				if time.UnixMilli(st.Next).Sub(w.s.now()) > 24*time.Hour {
					t.Errorf("after correction, now %s: runs=%d, next=%s, last missed=%v", w.s.now(), st.Runs, time.UnixMilli(st.Next).UTC(), st.Missed)
				}
			})
		})
	}
}

func TestClockForwardBeforeWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var skew atomic.Int64
		w := newClockSched(t, newFleet(), NewMemoryStore(), time.Now().UTC(), &skew)
		sc := atNight()
		sc.Window = "01:10-01:20"
		w.put("admin", sc)
		synctest.Wait()
		time.Sleep(time.Minute)
		skew.Store(int64(time.Hour)) // 01:01, nine minutes before the window
		time.Sleep(time.Hour)
		synctest.Wait()
		got := w.status(sc.Name)
		if got.Runs != 1 {
			t.Errorf("server up for entire %s: runs=%d missed=%v", sc.Window, got.Runs, got.Missed)
		}
	})
}

func TestRequestAfterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := NewMemoryStore()
		w := newSched(t, newFleet(), st)
		sc := atNight()
		w.put("admin", sc)
		w.stop()
		synctest.Wait()
		time.Sleep(3*time.Hour - time.Second)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		sess := &session{name: clockA, ctx: ctx, out: make(chan *upkeepv1.ServerMsg, 1)}
		srv := &Server{store: st, now: time.Now, log: slog.New(slog.DiscardHandler), agents: map[string]bool{clockA: true}, sessions: map[string]*session{clockA: sess}, lost: map[string]unanswered{}, asked: map[string]asked{}, statuses: map[string]*agentStatus{}}
		s := newScheduler(slowFleet{srv}, st, srv.log, time.Now, time.UTC)
		if err := s.start(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(sess.out) > 0 {
			t.Fatal("the test did not delay the send")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case msg := <-sess.out:
			t.Errorf("window %s: %s enqueued at %s", sc.Window, msg.GetRequest().GetJob(), time.Now().UTC())
		default:
		}
	})
}

// The wait between two agents also goes for two members of one group when more than one agent may run at once. Others needn't wait for it.
func TestWaitInOneGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		sc := atNight()
		sc.Targets, sc.AtOnce, sc.Wait, sc.Window = []string{"group:lb"}, 2, "10m", "02:00-04:00"
		w.put("admin", sc)
		time.Sleep(2 * time.Hour)
		w.expect(sc.Name, 1, "a running, b waiting")
		w.f.end(t, clockA, "backup-1", "succeeded")
		time.Sleep(10*time.Minute - time.Second)
		synctest.Wait()
		w.expect(sc.Name, 1, "a succeeded, b waiting")
		time.Sleep(time.Second)
		synctest.Wait()
		w.expect(sc.Name, 1, "a succeeded, b running")
	})
}

func TestNextRunOfAnEditedSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, newFleet(), NewMemoryStore())
		sc := atNight()
		sc.Job, sc.Targets = "patch", []string{"group:lb"}
		w.put("admin", sc)
		time.Sleep(2 * time.Hour)
		w.expect(sc.Name, 1, "a running, b waiting")
		sc.Job = "backup"
		w.put("admin", sc)
		advertised := w.s.nextRuns()[clockB]
		w.f.end(t, clockA, "patch-1", "succeeded")
		r := w.expect(sc.Name, 1, "a succeeded, b running")
		if len(advertised) == 0 || advertised[0].Waits != 1 || advertised[0].Job != "patch" || !advertised[0].Lease {
			t.Errorf("before turn %+v, actually started %s", advertised, r.Agents[1].Run)
		}
	})
}

func TestWarningOverClockChange(t *testing.T) {
	k := lab()
	loc := zoneFor(t, "Europe/Copenhagen")
	cfg := k.configs[clockA]
	cfg.TimeZone = loc.String()
	cfg.job("backup").RemoteWindow = "00:00-03:30"
	sc := atNight()
	sc.Window = "01:00-04:00"
	now := time.Date(2027, 3, 28, 0, 0, 0, 0, loc)
	turn := time.Date(2027, 3, 28, 3, 45, 0, 0, loc)
	why := (agentconfig.RemoteLimit{Window: cfg.job("backup").RemoteWindow}).WhyNot(turn)
	if why == "" {
		t.Fatal("test expected refusal")
	}
	if got := k.warnings([]Schedule{sc}, loc, loc.String(), now); len(got) == 0 {
		t.Errorf("no warning for %s, agent says %s", sc.Window, why)
	}
}
