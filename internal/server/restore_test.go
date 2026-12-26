package server

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
)

// A database that lost its content is not a new one: a server that goes on without a word lets in whom somebody quarantined.
func TestEmptiedDatabaseIsNotANewOne(t *testing.T) {
	dir := t.TempDir()
	quarantinedStore(t, dir).Close()
	if err := os.Truncate(filepath.Join(dir, DBFile), 0); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		return // refused, as it should be
	}
	defer st.Close()
	held, err := st.Held()
	t.Errorf("a database of 0 bytes was opened as a new one; quarantined now: %d agents, %v", len(held), err)
}

// A restore that stopped between its last two renames leaves upkeep.db.old and upkeep.db.new, and no upkeep.db.
func halfARestore(t *testing.T) (dir string, copied []byte) {
	dir = t.TempDir()
	st := quarantinedStore(t, dir)
	st.Close()
	copied = copyMade(t, dir)
	path := filepath.Join(dir, DBFile)
	if err := errors.Join(os.Rename(path, path+".old"), os.WriteFile(path+".new", copied, 0o600)); err != nil {
		t.Fatal(err)
	}
	return dir, copied
}

func TestServerAfterHalfARestore(t *testing.T) {
	dir, _ := halfARestore(t)
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		return // refused, as it should be
	}
	defer st.Close()
	held, err := st.Held()
	t.Errorf("the server starts with an empty database beside upkeep.db.old; quarantined now: %d agents, %v", len(held), err)
}

func TestRestoreAgainAfterHalfARestore(t *testing.T) {
	dir, copied := halfARestore(t)
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, DBFile+".old")); err != nil {
		t.Errorf("what was there before the first try is gone: %v (kept: %v)", err, did.Kept)
	}
}

// What a restore ends has to be said, if it can be: the database that it replaces knows it.
func TestRestoreKeepsAQuarantine(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	st.Close()
	quarantinedStore(t, dir).Close() // quarantined after the copy
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	if st, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if held, _ := st.Held(); held["b.example.com"].Quarantined == nil && !strings.Contains(strings.Join(did.Said, " "), "b.example.com") {
		t.Errorf("b.example.com is not quarantined any more, and the restore says only %q", did.Said)
	}
}

// The server's database was lost with everything beside it, so the server made a new one when it started. That one knows of no quarantine, and
// the restore says that nobody does.
func TestRestoreOverANewDatabase(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	f := newFleet()
	synctest.Test(t, func(t *testing.T) {
		w := newSched(t, f, st)
		w.put("admin", nightly())
		w.stop()
		synctest.Wait()
	})
	copied := copyMade(t, dir)
	st.Close()
	says := func(dir string) bool {
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(strings.Join(did.Said, " "), "is not known, as the database that was here is older than the copy, or was a new one. If a machine was quarantined")
	}
	if says(dir) {
		t.Error("the database that the copy was made of is said to be a new one")
	}
	fresh := t.TempDir()
	if st, err = OpenStore(filepath.Join(fresh, DBFile)); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if !says(fresh) {
		t.Error("the restore does not say that nobody knows who was quarantined")
	}
}

// After a restore, nothing starts before somebody could look at what was paused since the copy.
func TestRestoredScheduleWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		db, err := OpenStore(filepath.Join(dir, DBFile))
		if err != nil {
			t.Fatal(err)
		}
		f := newFleet()
		w := newSched(t, f, db)
		w.put("admin", nightly()) // 02:00-03:00
		time.Sleep(time.Hour)
		copied := copyMade(t, dir) // 01:00
		if err := w.s.pause("night", true, 0, "kabs", "do not touch it"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(90 * time.Minute) // 02:30
		synctest.Wait()
		if len(f.asked) != 0 {
			t.Fatalf("a paused schedule asked %v", f.asked)
		}
		w.stop()
		synctest.Wait()
		db.Close()
		if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
			t.Fatal(err)
		}
		if db, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		w = newSched(t, f, db)
		time.Sleep(time.Second)
		synctest.Wait()
		if len(f.asked) != 0 {
			t.Errorf("within a second of the start: %v", f.asked)
		}
		w.stop()
		synctest.Wait()
	})
}

// What holds an agent back, and cannot be understood, does not let it in.
func TestHeldThatIsntUnderstood(t *testing.T) {
	for _, held := range []string{`{}`, `null`, `{"quarantine":{"at":1,"by":"kabs","reason":"its key is out"}}`} {
		dir := t.TempDir()
		st := quarantinedStore(t, dir)
		if _, err := st.db.Exec(`UPDATE agent_held SET held = ?`, held); err != nil {
			t.Fatal(err)
		}
		all, err := st.Held()
		if err == nil && all["b.example.com"].Quarantined == nil {
			t.Errorf("%s: read without an error, and the agent is not quarantined", held)
		}
		st.Close()
	}
}

// The schedules in a database are checked before they are used: by the restore, or at the latest by the server's start.
func TestSchedulesThatArentGood(t *testing.T) {
	stops := true
	for _, c := range []struct {
		what string
		sc   Schedule
	}{
		{"a time that is not one", Schedule{Name: "night", Job: "backup", Targets: []string{"a.example.com"}, At: "x2:00", AtOnce: 1, StopOnFailure: &stops}},
		{"a window cut short", Schedule{Name: "night", Job: "backup", Targets: []string{"a.example.com"}, Window: "02:0", AtOnce: 1, StopOnFailure: &stops}},
	} {
		t.Run(c.what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				db, err := OpenStore(filepath.Join(dir, DBFile))
				if err != nil {
					t.Fatal(err)
				}
				if err := db.SaveDocument(Document{Revision: 1, Schedules: []Schedule{c.sc}}, Change{Revision: 1, At: 1, By: "kabs", Reason: "a test", What: []string{"x"}}, nil); err != nil {
					t.Fatal(err)
				}
				copied := copyMade(t, dir)
				db.Close()
				if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
					return // refused, as it should be
				}
				if db, err = OpenStore(filepath.Join(dir, DBFile)); err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("restored, and then the server panics: %v", p)
					}
				}()
				f := newFleet()
				s := newSched(t, f, db)
				time.Sleep(25 * time.Hour)
				synctest.Wait()
				if len(f.asked) != 0 {
					st := s.status("night")
					t.Errorf("restored, and at %q the server asked %v, at %s", c.sc.At, f.asked, time.UnixMilli(st.LastStart).UTC().Format("15:04"))
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// A block stays when the runs that tell which one was first cannot be read.
func TestBlockWhenRunsCantBeRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for run, at := range map[string]int64{"backup-1": 1, "backup-2": 5} {
			if _, err := db.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{event(at, "started", "")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		w := newSched(t, newFleet(), db)
		w.put("admin", nightly())
		w.s.mu.Lock()
		w.s.state("night").Blocked = &Block{At: 5, Run: 1, Failed: []Failure{{Agent: "a.example.com", Run: "backup-2", Why: "backup-2 failed"}}}
		w.s.mu.Unlock()
		w.s.succeeded("a.example.com", "backup", "backup-1") // an older run: it clears nothing
		if w.status("night").Blocked == nil {
			t.Fatal("an older run ended the block")
		}
		if _, err := db.db.Exec(`ALTER TABLE runs RENAME TO runs_gone`); err != nil { // stands for a table that cannot be read
			t.Fatal(err)
		}
		w.s.succeeded("a.example.com", "backup", "backup-1")
		if w.status("night").Blocked == nil {
			t.Error("the same run ended the block once the runs could not be read")
		}
		w.stop()
		synctest.Wait()
	})
}

// What is said of a database, on root's terminal and in the log, has no control characters from it.
func TestWhatADatabaseSays(t *testing.T) {
	dir := t.TempDir()
	st := quarantinedStore(t, dir)
	if _, err := st.db.Exec(`UPDATE meta SET value = char(27) || '[1mbold' WHERE key = 'format'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	_, berr := Backup(dir, &bytes.Buffer{})
	_, oerr := OpenStore(filepath.Join(dir, DBFile))
	for what, err := range map[string]error{"backup": berr, "the server's start": oerr} {
		if err == nil {
			t.Fatalf("%s took another format", what)
		}
		if strings.ContainsFunc(err.Error(), func(r rune) bool { return unicode.IsControl(r) }) {
			t.Errorf("%s says a control character of the database's: %q", what, err)
		}
	}
}

// A copy that lacks its last bytes is cut short, whatever was in them: the file's own header says how long it is.
func TestCopyWithoutItsLastBytes(t *testing.T) {
	dir := t.TempDir()
	quarantinedStore(t, dir).Close()
	good := copyMade(t, dir)
	for _, cut := range []int{1, 1000} {
		if _, err := Restore(t.TempDir(), bytes.NewReader(good[:len(good)-cut])); err == nil {
			t.Errorf("a copy without its last %d bytes was restored", cut)
		}
	}
}

// planDir is a data directory whose database has b.example.com quarantined, and a copy of it from before that.
func restoreDir(t *testing.T) (dir, path string, copied []byte) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	copied = copyMade(t, dir)
	st.Close()
	quarantinedStore(t, dir).Close()
	return dir, path, copied
}

func quarantined(t *testing.T, path string) bool {
	t.Helper()
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	held, err := st.Held()
	if err != nil {
		t.Fatal(err)
	}
	return held["b.example.com"].Quarantined != nil
}

// The server makes a database only where none has been. Whatever a database leaves behind says that one was there.
func TestNewDatabaseOnlyWhereNoneWas(t *testing.T) {
	for _, left := range []string{DBFile + ".old", DBFile + ".new", DBFile + "-wal", DBFile + "-shm", DBFile + ".old-wal", "backup-123.tmp"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, left), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := OpenStore(filepath.Join(dir, DBFile))
		if err == nil {
			st.Close()
			t.Errorf("beside %s, the server made a new database", left)
		} else if !strings.Contains(err.Error(), left) || !strings.Contains(err.Error(), "restore") {
			t.Errorf("beside %s: %v", left, err)
		}
		if _, err := os.Stat(filepath.Join(dir, left)); err != nil {
			t.Errorf("%s is gone: %v", left, err)
		}
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0o700); err != nil { // a file system of its own
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil || !st.Made {
		t.Fatalf("a first start: %v", err)
	}
	st.Close()
	if st, err = OpenStore(filepath.Join(dir, DBFile)); err != nil || st.Made {
		t.Fatalf("a second start: %v", err)
	}
	st.Close()
}

// A restore that stopped after it gave the old database its second name: both names are one file. The server starts with
// what it had, and the restore can be run again.
func TestRestoreStoppedAfterTheLink(t *testing.T) {
	dir, path, copied := restoreDir(t)
	old := path + ".old-20261222-153000"
	if err := os.Link(path, old); err != nil {
		t.Fatal(err)
	}
	if !quarantined(t, path) {
		t.Fatal("the server does not start with what it had")
	}
	if did, err := Restore(dir, bytes.NewReader(copied)); err != nil || did.Kept != old {
		t.Fatalf("Restore: %v, %v", did.Kept, err)
	}
	if !quarantined(t, old) {
		t.Error("what was kept is not what was there")
	}
	if all, _ := filepath.Glob(path + "*"); len(all) != 2 {
		t.Errorf("left behind: %v", all)
	}
}

// What was kept of the database before stays when there is nothing to keep in its place: no database, or one of 0 bytes.
func TestRestoreKeepsWhatWasKept(t *testing.T) {
	for _, state := range []string{"gone", "empty"} {
		dir, path, copied := restoreDir(t)
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if state == "empty" {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path+"-wal", []byte("what a killed server left"), 0o600); err != nil {
			t.Fatal(err)
		}
		if did, err := Restore(dir, bytes.NewReader(copied)); err != nil || did.Kept != "" || len(did.Earlier) != 1 || did.Earlier[0] != path+".old" {
			t.Fatalf("%s: Restore: %+v, %v", state, did, err)
		}
		if !quarantined(t, path+".old") {
			t.Errorf("%s: upkeep.db.old is not what was there before", state)
		}
		if all, _ := filepath.Glob(path + "*"); len(all) != 2 {
			t.Errorf("%s: left behind: %v", state, all)
		}
	}
}

// After a restore nothing starts by itself, whatever the copy and the database that it replaces say; who was held
// back stays so when the old database can be read, and the restore says when it cannot.
func TestRestoreSettlesTheCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	change := Change{Revision: 1, At: 1, By: "kabs", Reason: "a test", What: []string{"x"}}
	stops := true
	doc := Document{Revision: 1, Schedules: []Schedule{
		{Name: "night", Job: "backup", Targets: []string{"a.example.com"}, Window: "02:00-03:00", AtOnce: 1, StopOnFailure: &stops},
		{Name: "week", Job: "patch", Targets: []string{"a.example.com"}, At: "04:00", AtOnce: 1, StopOnFailure: &stops},
		{Name: "month", Job: "patch", Targets: []string{"c.example.com"}, At: "05:00", AtOnce: 1, StopOnFailure: &stops},
	}}
	if err := st.SaveDocument(doc, change, nil); err != nil {
		t.Fatal(err)
	}
	ours := &Pause{Action: Action{At: 5, By: "anna", Reason: "in the copy already"}}
	if err := st.SaveState("month", &schedState{Paused: ours, Runs: 7}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("c.example.com", Held{Paused: &Pause{Action: Action{At: 6, By: "anna", Reason: "its disk"}}}); err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	// After the copy: one schedule is paused, one agent quarantined, and another agent's pause ended.
	if err := st.SaveState("night", &schedState{Paused: &Pause{Action: Action{At: 9, By: "kabs", Reason: "do not touch it"}},
		Blocked: &Block{At: 8, Run: 3, Failed: []Failure{{Agent: "a.example.com", Run: "backup-3", Why: "exit code 1"}}}, Runs: 3}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveState("week", &schedState{Blocked: &Block{At: 8, Run: 2, Failed: []Failure{{Agent: "a.example.com", Run: "patch-3", Why: "exit code 1"},
		{Agent: "b.example.com", Why: "lost"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("b.example.com", Held{Quarantined: &Action{At: 9, By: "kabs", Reason: "its key is out"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("c.example.com", Held{}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	check := func(what string, wantB bool) {
		t.Helper()
		st, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_, states, _, err := st.LoadSchedules()
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range doc.Schedules {
			if s := states[sc.Name]; s == nil || s.Paused == nil {
				t.Errorf("%s: schedule %s is not paused", what, sc.Name)
			}
		}
		if s := states["month"]; s == nil || s.Paused == nil || *s.Paused != *ours || s.Runs != 7 {
			t.Errorf("%s: the pause that the copy had: %+v", what, s)
		}
		held, err := st.Held()
		if err != nil {
			t.Fatal(err)
		}
		if (held["b.example.com"].Quarantined != nil) != wantB {
			t.Errorf("%s: b quarantined: %v, want %v", what, !wantB, wantB)
		}
		if held["c.example.com"].Paused == nil {
			t.Errorf("%s: the copy's own pause of c is gone", what)
		}
		if feed, _ := st.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 1}); len(feed) != 1 || feed[0].By != RestoredBy {
			t.Errorf("%s: the feed: %+v", what, feed)
		}
		if left, _ := filepath.Glob(path + ".new*"); len(left) != 0 {
			t.Errorf("%s: left behind: %v", what, left)
		}
	}

	// The old database can be read: its quarantine and its pause of a schedule stay, with who and why.
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	what := strings.Join(did.Said, "\n")
	check("the old one can be read", true)
	if !strings.Contains(what, "b.example.com is still quarantined") || !strings.Contains(what, "Every schedule is paused, 3 in all") {
		t.Errorf("the restore says %q", what)
	}
	st, _ = OpenStore(path)
	_, states, _, _ := st.LoadSchedules()
	if p := states["night"].Paused; p == nil || p.By != "kabs" || p.Reason != "do not touch it" {
		t.Errorf("the pause of night that a person made after the copy: %+v", p)
	}
	const failed = "it was blocked by the failure on a.example.com, b.example.com."
	if p := states["week"].Paused; p == nil || p.By != RestoredBy || !strings.HasSuffix(p.Reason, failed) {
		t.Errorf("week: %+v", p)
	}
	st.Close()
	for _, says := range []string{"Schedule night was blocked by the failure on a.example.com:", "Schedule week was blocked by the failure on a.example.com, b.example.com:"} {
		if !strings.Contains(what, says) {
			t.Errorf("the restore says %q, and not %q", what, says)
		}
	}
	// Another restore: the pause tells of this one's copy, and still of the block.
	if did, err = Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	st, _ = OpenStore(path)
	_, states, _, _ = st.LoadSchedules()
	if p := states["week"].Paused; p == nil || strings.Count(p.Reason, "the database was put back") != 1 || !strings.HasSuffix(p.Reason, failed) {
		t.Errorf("week, after a second restore: %+v", p)
	}
	st.Close()

	// The old database is gone, or cannot be read: every schedule is paused all the same, and the restore says what it cannot know.
	for _, state := range []string{"gone", "broken"} {
		os.Remove(path)
		os.Remove(path + ".old")
		if state == "broken" {
			if err := os.WriteFile(path, []byte("this was a database once"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(state, err)
		}
		what := strings.Join(did.Said, "\n")
		check(state, false)
		if !strings.Contains(what, "is not known") || !strings.Contains(what, "Every schedule is paused, 3 in all") {
			t.Errorf("%s: the restore says %q", state, what)
		}
	}

	// Putting the old one back is a restore like any other.
	if did, err = Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(did.Kept)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(dir, bytes.NewReader(old)); err != nil {
		t.Fatal(err)
	}
	check("the old one put back", false)
}

// A restore that was killed while it wrote into its copy leaves that copy's log. The next restore's copy must not get it:
// SQLite reads a log into whatever database lies beside it.
func TestRestoreAfterOneThatWasKilled(t *testing.T) {
	dir, path, copied := restoreDir(t)
	elsewhere := t.TempDir()
	other, err := OpenStore(filepath.Join(elsewhere, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := other.SaveHeld("z.example.com", Held{Quarantined: &Action{At: 1, By: "x", Reason: "in another copy's log"}}); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"-wal", "-shm"} {
		data, err := os.ReadFile(filepath.Join(elsewhere, DBFile+part))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".new"+part, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other.Close()
	if err := os.WriteFile(path+".new", copied, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if held, err := st.Held(); err != nil || held["z.example.com"].Quarantined != nil {
		t.Errorf("the restored database has what was in another copy's log: %v, %v", held, err)
	}
	if left, _ := filepath.Glob(path + ".new*"); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// The server's journal is the audit log. Its first start after a restore says that a copy was put back, and the second does not.
func TestRestoreReachesTheJournal(t *testing.T) {
	dir, path, copied := restoreDir(t)
	if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for i, want := range []bool{true, false} {
		w := newWorld(t, "a.example.com")
		w.store = st
		w.start()
		for n := 0; n <= i; { // until this one has noted its own start
			time.Sleep(10 * time.Millisecond)
			feed, _ := st.Entries(t.Context(), EntryQuery{Kinds: []string{actConnection}, Limit: 10})
			n = len(feed)
		}
		if said := strings.Contains(w.logs.String(), "the first start since "+RestoredBy+" "+putBack); said != want {
			t.Errorf("start %d: the log says that a copy was put back: %v, want %v\n%s", i+1, said, want, w.logs.String())
		}
	}
}

// A restore is in the feed and in the log, and who was quarantined in the database that it replaced still is.
func TestRestoreIsRecorded(t *testing.T) {
	dir, path, copied := restoreDir(t)
	if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, "b.example.com")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	w.store = st
	t.Cleanup(func() { st.Close() })
	w.start()
	w.expectLog("the first start since " + RestoredBy)
	if held, _ := st.Held(); held["b.example.com"].Quarantined == nil {
		t.Errorf("held: %+v", held)
	}
	feed, _ := st.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 100})
	if len(feed) != 1 || feed[0].By != RestoredBy || feed[0].Text != putBack || !strings.Contains(feed[0].Reason, "b.example.com is still quarantined") {
		t.Errorf("the feed: %+v", feed)
	}
}

// The data directory is one process's: a server's while it runs, or a restore's from its start to its end.
func TestLock(t *testing.T) {
	dir, _, copied := restoreDir(t)
	mine, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(dir); !errors.Is(err, errLocked) {
		t.Errorf("a second server: %v", err)
	}
	if _, err := Restore(dir, bytes.NewReader(copied)); !errors.Is(err, ErrServerRuns) {
		t.Errorf("a restore while the server runs: %v", err)
	}
	mine.Close()
	during := &lockedWhileRead{Reader: bytes.NewReader(copied), dir: dir}
	if _, err := Restore(dir, during); err != nil || !errors.Is(during.err, errLocked) {
		t.Errorf("a server during a restore: %v, and the restore: %v", during.err, err)
	}
	if again, err := Lock(dir); err != nil {
		t.Errorf("after the restore: %v", err)
	} else {
		again.Close()
	}
}

// lockedWhileRead tries to lock dir when it is read.
type lockedWhileRead struct {
	*bytes.Reader
	dir string
	err error
}

func (l *lockedWhileRead) Read(p []byte) (int, error) {
	if mine, err := Lock(l.dir); err != nil {
		l.err = err
	} else {
		mine.Close()
	}
	return l.Reader.Read(p)
}

func (l *lockedWhileRead) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, struct{ io.Reader }{l})
}

// What the server wrote last has to be in the file that is kept. If it cannot be, nothing is restored.
func TestRestoreKeepsAllOrNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into any file")
	}
	dir, path, copied := restoreDir(t)
	if err := os.Chmod(path, 0o400); err != nil { // stands for a disk that takes nothing more
		t.Fatal(err)
	}
	if _, err := Restore(dir, bytes.NewReader(copied)); err == nil || !strings.Contains(err.Error(), "cannot be written into "+path) {
		t.Errorf("Restore: %v", err)
	}
	if all, _ := os.ReadDir(dir); len(all) != 1 {
		t.Errorf("left behind: %v", all)
	}
	os.Chmod(path, 0o600)
	if !quarantined(t, path) {
		t.Error("the database changed")
	}
}

// A schedule that people made is still good when its agents have left the server's list, or its group's members do not agree.
func TestSchedulesStayGood(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	in := []Schedule{{Name: "night", Job: "backup", Targets: []string{"gone.example.com", "group:lb"}, Days: []string{"mon"}, Window: "23:00-01:00", Wait: "10m"}}
	if err := st.SaveDocument(Document{Revision: 1, Schedules: in}, Change{Revision: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if doc, _, _, err := st.LoadSchedules(); err != nil || len(doc.Schedules) != 1 {
		t.Errorf("%+v, %v", doc, err)
	}
	if err := st.SaveState("night", &schedState{}); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{`null`, `{"runs":1,"pause":{"at":1,"by":"kabs","reason":"its disk"}}`, `{"runs":1}{}`} {
		if _, err := st.db.Exec(`UPDATE schedule_states SET state = ?`, state); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := st.LoadSchedules(); err == nil || !strings.Contains(err.Error(), "the state of schedule night") {
			t.Errorf("the state %s: %v", state, err)
		}
	}
}

// Each database that a restore replaces keeps a name of its own: with the wrong copy first and then the right one, what the server
// had is still there. So it is when the one that is put back is cut off before its end.
func TestRestoreReplacesNothingKept(t *testing.T) {
	dir, path, copied := restoreDir(t)
	var kept []string
	for range 3 {
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil || did.Kept == "" || slices.Contains(kept, did.Kept) || !slices.Equal(did.Earlier, kept) {
			t.Fatalf("%+v, %v; kept before: %v", did, err, kept)
		}
		kept = append(kept, did.Kept)
		os.Remove(path)
		quarantinedStoreAt(t, path, "c.example.com") // another one in its place
	}
	if !quarantined(t, kept[0]) {
		t.Error("what the server had is gone")
	}
	f, err := os.Open(kept[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := Restore(dir, io.MultiReader(io.LimitReader(f, 5000), iotest.ErrReader(errors.New("killed")))); err == nil || !quarantined(t, kept[0]) {
		t.Errorf("a restore of it that ended early: %v", err)
	}
}

func quarantinedStoreAt(t *testing.T, path, agent string) {
	t.Helper()
	moved := map[string]string{}
	left, _ := filepath.Glob(path + ".*")
	for _, f := range left { // else it is a database that was lost
		moved[f] = filepath.Join(t.TempDir(), filepath.Base(f))
		if err := os.Rename(f, moved[f]); err != nil {
			t.Fatal(err)
		}
	}
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.SaveHeld(agent, Held{Quarantined: &Action{At: 1, By: "kabs", Reason: "a test"}}), st.Close()); err != nil {
		t.Fatal(err)
	}
	for f, to := range moved {
		if err := os.Rename(to, f); err != nil {
			t.Fatal(err)
		}
	}
}

// One row that cannot be understood costs no other one: whoever was quarantined still is, and so is the agent whose row says nothing that
// this version knows. Whose each name was is carried over too, unless the copy has it as somebody else's.
func TestRestoreReadsEachRow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := Document{Revision: 1, Schedules: []Schedule{{Name: "night", Job: "backup", Targets: []string{"a.example.com"}, At: "02:00"},
		{Name: "week", Job: "backup", Targets: []string{"a.example.com"}, At: "03:00"}}}
	if err := st.SaveDocument(doc, Change{Revision: 1, At: 1, By: "kabs"}, nil); err != nil {
		t.Fatal(err)
	}
	st.Person("anna", "1", true)
	st.Person("bo", "2", true)
	copied := copyMade(t, dir)
	for _, q := range []string{
		`INSERT INTO agent_held (agent, held) VALUES ('a.example.com', '{"quarantine":{"at":1}}'),
			('b.example.com', '{"quarantined":{"at":9,"by":"kabs","reason":"its key is out"}}'), ('c.example.com', '{"paused":{"at":9,"by":"kabs","reason":"its disk"}}')`,
		`INSERT INTO schedule_states (name, state) VALUES ('night', '{"runs":1,"stopped":true}'), ('week', '{"runs":1,"paused":{"at":9,"by":"kabs","reason":"not now"}}')`,
		`UPDATE people SET sub = '3' WHERE name = 'bo'`, `INSERT INTO people (name, sub) VALUES ('cy', '4')`,
	} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(did.Said, "\n")
	for _, says := range []string{"has of a.example.com cannot be understood (json: unknown field", "has of schedule night cannot be understood",
		"b.example.com is still quarantined, c.example.com is still paused.", "quarantined now: a.example.com, b.example.com. Paused: c.example.com."} {
		if !strings.Contains(said, says) {
			t.Errorf("the restore does not say %q: %s", says, said)
		}
	}
	if strings.Contains(said, "is not known") {
		t.Errorf("the restore says %s", said)
	}
	if st, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	held, err := st.Held()
	if a := held["a.example.com"].Quarantined; err != nil || a == nil || a.By != RestoredBy || !strings.Contains(a.Reason, "cannot be understood") {
		t.Errorf("the agent whose row cannot be understood: %+v, %v", a, err)
	}
	if b, c := held["b.example.com"].Quarantined, held["c.example.com"].Paused; b == nil || b.By != "kabs" || c == nil || c.By != "kabs" {
		t.Errorf("held: %+v", held)
	}
	if _, states, _, err := st.LoadSchedules(); err != nil || states["night"].Paused.By != RestoredBy || states["week"].Paused.By != "kabs" {
		t.Errorf("the schedules: %+v, %v", states, err)
	}
	for name, sub := range map[string]string{"anna": "1", "bo": "2", "cy": "4"} {
		if theirs, err := st.Person(name, sub, false); err != nil || !theirs {
			t.Errorf("%s is not %s's: %v", name, sub, err)
		}
		if theirs, _ := st.Person(name, "somebody else", false); theirs {
			t.Errorf("%s is anybody's", name)
		}
	}
}

// A restore keeps the keys of both databases: a key that either has put out stays out, and which one the list has now is by the newer.
func TestRestoreKeepsKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DBFile)
	st := must(OpenStore(path))
	k := func(n byte) keys.Hash { return keys.Hash{n} }
	if err := st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{
		"a.example.com": {{Key: k(1), Since: 1}},                                           // put out after the copy
		"b.example.com": {{Key: k(1), Since: 1, Gone: 2, Out: 3}},                          // let in again after it
		"c.example.com": {{Key: k(1), Since: 1}},                                           // only in the copy
		"d.example.com": {{Key: k(1), Since: 1}},                                           // its row in agent_held cannot be understood
		"e.example.com": {{Key: k(1), Since: 1}, {Key: k(2), Since: 1, Out: 4}},            // the newer database knows another one only
		"h.example.com": {{Key: k(1), Since: 1}},                                           // that one began anew, and says that the key came later
		"i.example.com": {{Key: k(1), Since: 1, Gone: 2, Out: 3}},                          // the list has had another one since
		"j.example.com": {{Key: k(1), Since: 1, Out: 3}},                                   // quarantined when the copy was made
		"k.example.com": {{Key: k(11), Since: 1, Gone: 2, Out: 3}, {Key: k(12), Since: 2}}, // the newer database began anew, with an old list, and nobody else had its keys
		"l.example.com": {{Key: k(1), Since: 1}},                                           // the list has no key for it now
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("j.example.com", Held{Quarantined: &Action{At: 3, By: "kabs", Reason: "x"}, Before: k(1).String()}); err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	if err := st.SaveHeld("j.example.com", Held{}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{
		"a.example.com": {{Key: k(1), Since: 1, Gone: 6, Out: 5}, {Key: k(2), Since: 6}},
		"b.example.com": {{Key: k(1), Since: 7}},
		"f.example.com": {{Key: k(1), Since: 8, Out: 9}}, // not in the copy
		"h.example.com": {{Key: k(1), Since: 7}},
		"i.example.com": {{Key: k(1), Since: 7, Gone: 8}, {Key: k(2), Since: 8}},
		"j.example.com": {{Key: k(1), Since: 7}},
		"k.example.com": {{Key: k(11), Since: 7}},
		"l.example.com": {{Key: k(2), Since: 3, Gone: 4}},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM agent_keys WHERE agent IN ('c.example.com', 'e.example.com')`, `INSERT INTO agent_keys VALUES ('e.example.com', '` + k(3).String() + `', 9, 0, 0)`,
		`DELETE FROM agent_keys WHERE agent = 'k.example.com' AND key = '` + k(12).String() + `' OR agent = 'l.example.com' AND key = '` + k(1).String() + `'`,
		`INSERT INTO agent_keys VALUES ('g.example.com', 'sha256//cut', 1, 0, 9)`, `INSERT INTO agent_held (agent, held) VALUES ('d.example.com', '{"quarantine":{"at":1}}')`} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(did.Said, "\n")
	for _, says := range []string{"By the copy, a key of b.example.com is out, and the database that was here did not say so. The Upkeep server refuses it now: a quarantine put its key, " + k(1).Short() + ", out on ",
		"By the copy, a key of k.example.com is out, and the database that was here did not say so. The Upkeep server refuses it now: the list of machines has an old key for it again, " + k(11).Short() + ", which a quarantine put out on ",
		". Its key is " + k(12).Short() + ", which the list had until ",
		"In the database that was here, a key that g.example.com has had cannot be read: the key's hash has ", "If a quarantine had put it out, that is not known any more: see that no old line is in /etc/upkeep/machines."} {
		if !strings.Contains(said, says) {
			t.Errorf("it does not say %q:\n%s", says, said)
		}
	}
	if n := strings.Count(said, "The Upkeep server refuses it now"); n != 2 {
		t.Errorf("it says %d times that the server refuses a key, and only b's and k's are in the list and not in a quarantine:\n%s", n, said)
	}
	st = must(OpenStore(path))
	defer st.Close()
	got, err := st.Pairs()
	if err != nil {
		t.Fatal(err)
	}
	if x := &got["l.example.com"][0].Gone; *x < 1e12 { // when it was restored
		t.Errorf("%+v", got)
	} else {
		*x = -1
	}
	if want := map[string][]Pair{
		"a.example.com": {{Key: k(1), Since: 1, Gone: 6, Out: 5}, {Key: k(2), Since: 6}},
		"b.example.com": {{Key: k(1), Since: 7, Out: 3}},
		"c.example.com": {{Key: k(1), Since: 1}},
		"d.example.com": {{Key: k(1), Since: 1}},
		"e.example.com": {{Key: k(1), Since: 1, Gone: 9}, {Key: k(2), Since: 1, Gone: 9, Out: 4}, {Key: k(3), Since: 9}},
		"f.example.com": {{Key: k(1), Since: 8, Out: 9}},
		"h.example.com": {{Key: k(1), Since: 1}},
		"i.example.com": {{Key: k(1), Since: 7, Gone: 8, Out: 3}, {Key: k(2), Since: 8}},
		"j.example.com": {{Key: k(1), Since: 1, Out: 3}},
		"k.example.com": {{Key: k(12), Since: 2, Gone: 7}, {Key: k(11), Since: 7, Out: 3}},
		"l.example.com": {{Key: k(1), Since: 1, Gone: -1}, {Key: k(2), Since: 3, Gone: 4}},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
}

// A key that a quarantine put out for good stays out, whichever of the two databases knows of its end.
func TestRestoreOfAnEndedQuarantine(t *testing.T) {
	const a = "a.example.com"
	k1, k2 := keys.Hash{1}, keys.Hash{2}
	q := func(at int64) *Action { return &Action{At: at, By: "kabs", Reason: "somebody broke into it"} }
	ended := map[string][]Pair{a: {{Key: k1, Since: 1, Gone: 6, Out: 5}, {Key: k2, Since: 6}}} // of a quarantine at 5
	held := func(h Held) map[string]Held { return map[string]Held{a: h} }
	for _, c := range []struct {
		name          string
		copy, was     KeyNotes
		breaks        string
		before        string
		quarantinedAt int64
	}{
		{"the newer one began anew, with an old list", KeyNotes{Pairs: ended}, KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 7, Out: 8}}}, Held: held(Held{Quarantined: q(8), Before: k1.String()})},
			"", noKey, 8},
		{"and could not use that at first", KeyNotes{Pairs: ended}, KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 7, Out: 8}}}, Held: held(Held{Quarantined: q(8)})}, "", "", 8},
		{"the copy is the newer one", KeyNotes{Pairs: ended}, KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})}, "", noKey, 5},
		{"and the other does not know the key", KeyNotes{Pairs: ended}, KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5)})}, "", noKey, 5},
		{"and the other has no keys", KeyNotes{Pairs: ended}, KeyNotes{Held: held(Held{Quarantined: q(5), Before: k1.String()})}, "DROP TABLE agent_keys", noKey, 5},
		{"the copy did not know the key yet", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5)})}, KeyNotes{Pairs: ended}, "", noKey, 5},
		{"nobody can say how it ended", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})}, KeyNotes{Pairs: ended},
			"DROP TABLE agent_keys", noKey, 5},
		{"nobody can say whether it ended, but that the key is out", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})}, KeyNotes{Pairs: ended},
			"ALTER TABLE agent_held RENAME COLUMN held TO was", noKey, 5},
		{"the copy came of such a one", KeyNotes{Pairs: ended, Held: held(Held{Quarantined: q(5), Before: noKey})}, KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5)})}, "", noKey, 5},
		{"it knows the key, which an earlier one had put out in the other", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})},
			KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 3}}}, Held: held(Held{Quarantined: q(5)})}, "", noKey, 5},
		{"it knows the key, which this one had put out in the other", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})},
			KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5)})}, "", k1.String(), 5},
		{"and the other's keys are lost", KeyNotes{Pairs: ended, Held: held(Held{Quarantined: q(5), Before: noKey})}, KeyNotes{Held: held(Held{Quarantined: q(5)})}, "DROP TABLE agent_keys", noKey, 5},
		{"its key was let in again", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})},
			KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1}}}}, "", k1.String(), 5},
		{"the other one was lost", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})}, KeyNotes{}, "lost", k1.String(), 5},
		{"both are in the same one", KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})},
			KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Out: 5}}}, Held: held(Held{Quarantined: q(5), Before: k1.String()})}, "", k1.String(), 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, DBFile)
			st := must(OpenStore(path))
			if err := st.SaveKeys(c.copy); err != nil {
				t.Fatal(err)
			}
			data := copyMade(t, dir)
			for _, x := range []string{"DELETE FROM agent_keys", "DELETE FROM agent_held"} {
				must(st.db.Exec(x))
			}
			if err := st.SaveKeys(c.was); err != nil {
				t.Fatal(err)
			}
			if c.breaks != "lost" {
				must(st.db.Exec(c.breaks))
			}
			st.Close()
			if c.breaks == "lost" {
				must(0, os.Remove(path))
			}
			must(Restore(dir, bytes.NewReader(data)))
			st = must(OpenStore(path))
			h, pairs := must(st.Held())[a], must(st.Pairs())[a]
			if h.Quarantined == nil || h.Quarantined.At != c.quarantinedAt || h.Before != c.before {
				t.Errorf("%+v, not from before: %q", h, c.before)
			}
			// The server starts with an old list, and no word lets that key in, unless it is the one from before.
			w := newWorld(t)
			w.store = st
			w.write("machines", []byte("agent "+a+" "+k1.String()+"\n"))
			w.again()
			if code, body := w.ends(a, `{"reason":"x","same_key":true}`); (code == 200) != (c.before == k1.String()) {
				t.Errorf("its end: %d %s; %+v", code, body, pairs)
			}
		})
	}
}

// The server's disk is an old one, from before the third key, and it has seen an old list with the first one, which is out. Then a copy with all
// three is put back. The second and the third now left in the same look, and the third is the one that belongs in the list.
func TestRestoreOverAnOldDisk(t *testing.T) {
	const a = "a.example.com"
	k1, k2, k3 := keys.Hash{1}, keys.Hash{2}, keys.Hash{3}
	dir := t.TempDir()
	st := must(OpenStore(filepath.Join(dir, DBFile)))
	must(0, st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 1, Gone: 6, Out: 5}, {Key: k2, Since: 6, Gone: 10}, {Key: k3, Since: 10}}}}))
	data := copyMade(t, dir)
	must(st.db.Exec("DELETE FROM agent_keys"))
	must(0, st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{a: {{Key: k1, Since: 12, Out: 5}, {Key: k2, Since: 6, Gone: 12}}}}))
	st.Close()
	must(Restore(dir, bytes.NewReader(data)))
	st = must(OpenStore(filepath.Join(dir, DBFile)))
	defer st.Close()
	pairs := must(st.Pairs())[a]
	if out := putOutOf(a, pairs, nil); len(out) != 1 || out[0].Key != k1 || out[0].Newer == nil || out[0].Newer.Key != k3 {
		t.Errorf("of %+v: %+v", pairs, out)
	}
}

// What the copy says of a quarantine counts, if the database that is replaced has something about that agent that cannot be understood.
func TestRestoreKeepsWhoQuarantined(t *testing.T) {
	const a = "a.example.com"
	dir := t.TempDir()
	st := must(OpenStore(filepath.Join(dir, DBFile)))
	is := Held{Quarantined: &Action{At: 5, By: "kabs", Reason: "somebody broke into it"}, Before: keys.Hash{1}.String()}
	if err := st.SaveHeld(a, is, Pair{Key: keys.Hash{1}, Since: 1, Out: 5}); err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	if _, err := st.db.Exec(`UPDATE agent_held SET held = '{"quarantine":1}'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	st = must(OpenStore(filepath.Join(dir, DBFile)))
	defer st.Close()
	// Nobody can say whether that quarantine has ended since, so its key cannot come back.
	if held, err := st.Held(); err != nil || held[a].Quarantined == nil || *held[a].Quarantined != *is.Quarantined || held[a].Before != noKey {
		t.Errorf("%+v, %v", held[a], err)
	}
}

// Whoever is quarantined in the database that is replaced has the same key from before in the copy. If that database cannot say all of it, the
// server finds out as it starts, and puts out the key that it finds: it cannot know that it is a new one.
func TestRestoreDuringAQuarantine(t *testing.T) {
	const a = "a.example.com"
	for _, c := range []struct {
		name, breaks string
		knows        bool
		says         string
		stays        bool // nobody can say that its key is the one from before
	}{
		{"whole", ``, true, "", false},
		{"a key that cannot be read", `INSERT INTO agent_keys VALUES ('b.example.com', 'sha256//cut', 1, 0, 9)`, false, "a key that b.example.com has had cannot be read", false},
		{"no keys", `DROP TABLE agent_keys`, false, "Which keys a quarantine had put out is not in the database that was here: see that no old line is in /etc/upkeep/machines.", false},
		{"of 0.1.0", `DROP TABLE agent_keys; UPDATE agent_held SET held = '{"quarantined":{"at":5,"by":"kabs","reason":"x"}}'; UPDATE meta SET value = '1' WHERE key = 'format'`, false, "", false},
		{"what holds it cannot be understood", `UPDATE agent_held SET held = '{"before":"none","quarantine":1}'`, false, "It may have been quarantined, so it is now", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			st := must(OpenStore(filepath.Join(dir, DBFile)))
			w := newWorld(t, a)
			k := w.key(a).Hash()
			was := Pair{Key: k, Since: 1}
			if err := st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{a: {was}}}); err != nil {
				t.Fatal(err)
			}
			copied := copyMade(t, dir)
			was.Out = 5
			if err := st.SaveHeld(a, Held{Quarantined: &Action{At: 5, By: "kabs", Reason: "x"}, Before: k.String()}, was); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec(c.breaks); err != nil {
				t.Fatal(err)
			}
			st.Close()
			did, err := Restore(dir, bytes.NewReader(copied))
			if err != nil {
				t.Fatal(err)
			}
			st = must(OpenStore(filepath.Join(dir, DBFile)))
			defer st.Close()
			if held, _ := st.Held(); held[a].Quarantined == nil || (held[a].Before != "") != c.knows {
				t.Errorf("the copy has %+v", held[a])
			}
			said := strings.Join(did.Said, "\n")
			if odd := strings.Contains(said, "see that no old line is in"); !strings.Contains(said, c.says) || odd != (c.name == "no keys" || strings.HasPrefix(c.name, "a key")) {
				t.Errorf("it says %s", said)
			}
			w.store = st
			w.again()
			no, same := "still has the key that "+a+" had before the quarantine", 200
			if c.stays {
				no, same = "has an old key for "+a, 409
			}
			if code, body := w.ends(a, `{"reason":"x"}`); code != 409 || !strings.Contains(body, no) {
				t.Errorf("its end: %d %s", code, body)
			}
			if code, body := w.ends(a, `{"reason":"x","same_key":true}`); code != same {
				t.Errorf("its end with the same key: %d %s", code, body)
			}
		})
	}
}

// A row that is not two texts costs no row after it, and is an error all the same.
func TestPairsReadsPastARow(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var got []string
	err = pairs(st.db, `VALUES ('a', '1'), (NULL, '2'), ('c', '3')`, func(a, b string) { got = append(got, a+b) })
	if err == nil || strings.Join(got, " ") != "a1 c3" {
		t.Errorf("got %q, %v", got, err)
	}
}

// A table that cannot be read costs no other table.
func TestRestoreReadsEachTable(t *testing.T) {
	for _, table := range []string{"agent_held", "schedule_states", "people", "agent_keys"} {
		dir, path, copied := restoreDir(t)
		st, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		st.Person("anna", "1", true)
		if _, err := st.db.Exec(`ALTER TABLE ` + table + ` RENAME TO gone; CREATE TABLE ` + table + ` (x)`); err != nil {
			t.Fatal(err)
		}
		st.Close()
		did, err := Restore(dir, bytes.NewReader(copied))
		if err != nil {
			t.Fatal(table, err)
		}
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		held, _ := st.Held()
		theirs, _ := st.Person("anna", "2", false)
		st.Close()
		if table == "agent_keys" && !strings.Contains(strings.Join(did.Said, " "), "Which keys a quarantine had put out in the database that was here cannot be read to its end") {
			t.Errorf("it says %q", did.Said)
		}
		if q := held["b.example.com"].Quarantined != nil; q != (table != "agent_held") || theirs != (table == "people") || !strings.Contains(strings.Join(did.Said, " "), "cannot be read") {
			t.Errorf("without %s: quarantined %v, anna is anybody's %v, and it says %q", table, q, theirs, did.Said)
		}
	}
}

// The copy may be from a time when an agent's line had a key by mistake that it got again during a quarantine. The end of that one, as a false
// alarm, still goes by when it came this time.
func TestRestoreKeepsWhatCameInAQuarantine(t *testing.T) {
	dir := t.TempDir()
	st := must(OpenStore(filepath.Join(dir, DBFile)))
	k := func(n byte) keys.Hash { return keys.Hash{n} }
	was := []Pair{{Key: k(1), Since: 1}}
	if err := st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{"a.example.com": was, "b.example.com": was, "c.example.com": {{Key: k(3), Since: 1}}}}); err != nil {
		t.Fatal(err)
	}
	copied := copyMade(t, dir)
	a := []Pair{{Key: k(1), Since: 1, Gone: 3, Out: 5}, {Key: k(2), Since: 3, Out: 5}}
	if err := st.SaveHeld("a.example.com", Held{Quarantined: &Action{At: 5, By: "kabs", Reason: "x"}, Before: k(2).String()}, a...); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKeys(KeyNotes{Pairs: map[string][]Pair{"b.example.com": {{Key: k(1), Since: 7}}, "c.example.com": {{Key: k(3), Since: 4}}}}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Restore(dir, bytes.NewReader(copied)); err != nil {
		t.Fatal(err)
	}
	st = must(OpenStore(filepath.Join(dir, DBFile)))
	defer st.Close()
	got := must(st.Pairs())
	if b := got["b.example.com"]; len(b) != 1 || b[0].Since != 7 {
		t.Errorf("b's key came during a's quarantine: %+v", b)
	}
	if c := got["c.example.com"]; len(c) != 1 || c[0].Since != 1 {
		t.Errorf("c's key was there all along: %+v", c)
	}
}
