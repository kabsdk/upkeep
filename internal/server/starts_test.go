package server

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func nightly() Schedule {
	return Schedule{Name: "night", Job: "backup", Targets: []string{"a.example.com"}, Window: "02:00-03:00"}
}

func zoneOf(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// clockSched is a scheduler whose clock starts at base, and that a test sets with skew.
func clockSched(t *testing.T, f *fakeFleet, st Store, base time.Time, skew *atomic.Int64) *schedWorld {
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

// A window that lies wholly in the hour that the clocks jump over is missed, and says so.
func TestWindowInTheGap(t *testing.T) {
	for _, z := range []string{"Europe/Copenhagen", "America/New_York"} {
		t.Run(z, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				day := 28
				if z == "America/New_York" {
					day = 14
				}
				loc := zoneOf(t, z)
				midnight := time.Date(2027, 3, day, 0, 0, 0, 0, loc)
				w := clockSched(t, newFleet(), NewMemoryStore(), midnight, new(atomic.Int64))
				sc := nightly()
				sc.Window = "02:10-02:40"
				w.put("admin", sc)
				time.Sleep(4 * time.Hour)
				synctest.Wait()
				got := w.status(sc.Name)
				if got.Runs != 0 || got.Missed == nil {
					t.Errorf("missing %s: %d run(s), first start %s, missed=%v", sc.Window, got.Runs, time.UnixMilli(got.LastStart).In(loc), got.Missed)
				}
			})
		})
	}
}

// A time in that hour is taken once, right after it.
func TestTimeInTheGap(t *testing.T) {
	for _, z := range []string{"Europe/Copenhagen", "America/New_York"} {
		t.Run(z, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				day := 28
				if z == "America/New_York" {
					day = 14
				}
				loc := zoneOf(t, z)
				w := clockSched(t, newFleet(), NewMemoryStore(), time.Date(2027, 3, day, 0, 0, 0, 0, loc), new(atomic.Int64))
				sc := nightly()
				sc.Window, sc.At = "", "02:30"
				w.put("admin", sc)
				time.Sleep(4 * time.Hour)
				synctest.Wait()
				st := w.status(sc.Name)
				got := time.UnixMilli(st.LastStart).In(loc)
				if st.Runs != 1 || got.Before(time.Date(2027, 3, day, 3, 0, 0, 0, loc)) {
					t.Errorf("missing 02:30: %d run(s), start %s, want once after the gap", st.Runs, got)
				}
			})
		})
	}
}

// A server that comes back days later says which weekly start it missed.
func TestWeeklyMissed(t *testing.T) {
	for _, days := range []int{5, 31, 33} {
		t.Run((time.Duration(days) * 24 * time.Hour).String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st, f := NewMemoryStore(), newFleet()
				w := newSched(t, f, st)
				sc := nightly()
				sc.Days = []string{"sun"}
				w.put("admin", sc)
				w.stop()
				synctest.Wait()
				first := time.Now().UTC().Add(26 * time.Hour) // Sunday 2 Jan 2000, 02:00 UTC
				time.Sleep(time.Duration(days) * 24 * time.Hour)
				w2 := newSched(t, f, st)
				synctest.Wait()
				last := first.Add(time.Duration((days-1)/7) * 7 * 24 * time.Hour)
				got := w2.status(sc.Name)
				if got.Runs != 0 || got.Missed == nil || got.Missed.Start != last.UnixMilli() {
					t.Errorf("restart %s: runs=%d missed=%v, want missed Sunday %s", time.Now().UTC(), got.Runs, got.Missed, last)
				}
			})
		})
	}
}

// fullStore cannot keep a new run for a while.
type fullStore struct {
	Store
	full atomic.Bool
}

func (s *fullStore) BeginRun(st *schedState, r *SchedRun) error {
	if s.full.Load() {
		return errors.New("the disk is full")
	}
	return s.Store.BeginRun(st, r)
}

// No agent is asked for a run that the server could not write down. It tries again until the window closes, and the start is made
// once, also if the server restarts then.
func TestStartIsKeptFirst(t *testing.T) {
	for _, back := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			db, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			st, f := &fullStore{Store: db}, newFleet()
			st.full.Store(true)
			w := newSched(t, f, st)
			sc := nightly()
			w.put("admin", sc)
			time.Sleep(2*time.Hour + 30*time.Minute)
			synctest.Wait()
			if got := w.status(sc.Name); len(f.asked) != 0 || got.Runs != 0 || got.Going != 0 {
				t.Fatalf("%+v, asked %v", got, f.asked)
			}
			if n := strings.Count(w.logs.String(), "schedule night does not start yet: its run cannot be written down: the disk is full"); n != 1 {
				t.Errorf("it said so %d times", n)
			}
			if !back {
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := w.status(sc.Name); got.Missed == nil || got.Missed.Why != "its run cannot be written down: the disk is full" {
					t.Errorf("%+v", got)
				}
				w.stop()
				synctest.Wait()
				return
			}
			st.full.Store(false)
			time.Sleep(lookAgain)
			w.expect(sc.Name, 1, "a running")
			f.end(t, "a.example.com", "backup-1", "succeeded")
			w.stop()
			synctest.Wait()
			w = newSched(t, f, st)
			synctest.Wait()
			if got := w.status(sc.Name); len(f.asked) != 1 || got.Runs != 1 {
				t.Errorf("%+v, asked %v", got, f.asked)
			}
			w.stop()
			synctest.Wait()
		})
	}
}

// A schedule that is changed while its start waits for the disk has only the new start.
func TestChangedWhileItsStartWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, f := &fullStore{Store: NewMemoryStore()}, newFleet()
		st.full.Store(true)
		w := newSched(t, f, st)
		sc := nightly()
		w.put("admin", sc)
		time.Sleep(2*time.Hour + 5*time.Minute)
		sc.Window = "04:00-05:00"
		w.put("admin", sc)
		synctest.Wait()
		w.s.mu.Lock()
		waits := len(w.s.unkept)
		w.s.mu.Unlock()
		st.full.Store(false)
		time.Sleep(time.Hour)
		synctest.Wait()
		if got := w.status(sc.Name); waits != 0 || got.Runs != 0 {
			t.Errorf("%d wait, %+v", waits, got)
		}
		time.Sleep(time.Hour)
		w.expect(sc.Name, 1, "a running")
	})
}
