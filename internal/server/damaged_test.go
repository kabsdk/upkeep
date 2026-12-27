package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// quarantinedStore is a database in dir in which b.example.com is quarantined.
func quarantinedStore(t *testing.T, dir string) *SQLStore {
	t.Helper()
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("b.example.com", Held{Quarantined: &Action{At: 1, By: "kabs", Reason: "its key is out"}}); err != nil {
		t.Fatal(err)
	}
	return st
}

func copyMade(t *testing.T, dir string) []byte {
	t.Helper()
	var b bytes.Buffer
	if _, err := Backup(dir, &b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A restore is refused while the server has the database open, also when the file is damaged, which is when somebody restores.
func TestDamagedDatabaseInUse(t *testing.T) {
	dir := t.TempDir()
	st := quarantinedStore(t, dir)
	defer st.Close()
	copied := copyMade(t, dir)
	f, err := os.OpenFile(filepath.Join(dir, DBFile), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(make([]byte, 100), 0); err != nil { // its header
		t.Fatal(err)
	}
	f.Close()
	_, err = Restore(dir, bytes.NewReader(copied))
	if errors.Is(err, ErrServerRuns) {
		return
	}
	n, aerr := st.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(1, "started", ""), event(2, "failed", "failed")}, "")
	t.Errorf("restored under a server that runs: %v; that server still acknowledges %d messages: %v", err, n, aerr)
	now, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer now.Close()
	if _, found, _ := now.Run("a.example.com", "patch-1"); !found {
		t.Error("and the restored database does not have them")
	}
}

// Damage in the tables that say who is held back and what runs when is an error, and not an empty answer.
func TestDamagedPages(t *testing.T) {
	for _, table := range []string{"agent_held", "schedule_changes", "schedule_states", "schedule_runs", "agent_configs", "meta"} {
		dir := t.TempDir()
		st := quarantinedStore(t, dir)
		var page, size int64
		if err := errors.Join(st.db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = ?`, table).Scan(&page), st.db.QueryRow(`PRAGMA page_size`).Scan(&size)); err != nil {
			t.Fatal(err)
		}
		st.Close()
		f, err := os.OpenFile(filepath.Join(dir, DBFile), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteAt(make([]byte, size), (page-1)*size)
		f.Close()
		if st, err = OpenStore(filepath.Join(dir, DBFile)); err == nil {
			_, err1 := st.Held()
			_, _, _, err2 := st.LoadSchedules()
			_, err3 := st.Configs()
			err = errors.Join(err1, err2, err3)
			st.Close()
		}
		if err == nil {
			t.Errorf("%s: its page is gone, and nothing says so", table)
		}
	}
}

// A copy that is cut off at the end of a page, or has a page of nothing in it, is not restored, and what was there stays.
func TestBadCopies(t *testing.T) {
	dir := t.TempDir()
	quarantinedStore(t, dir).Close()
	good := copyMade(t, dir)
	before, _ := os.ReadFile(filepath.Join(dir, DBFile))
	const size = 4096
	for n := 0; n < len(good); n += size {
		if _, err := Restore(dir, bytes.NewReader(good[:n])); err == nil {
			t.Errorf("a copy cut at %d was restored", n)
		}
		bad := slices.Clone(good)
		clear(bad[n:min(n+size, len(bad))])
		if _, err := Restore(dir, bytes.NewReader(bad)); err == nil {
			t.Errorf("a copy with page %d empty was restored", n/size+1)
		}
	}
	if _, err := Restore(dir, io.MultiReader(bytes.NewReader(good), iotest.ErrReader(errors.New("the disk is full")))); err == nil {
		t.Error("a copy that could not be read to its end was restored")
	}
	after, _ := os.ReadFile(filepath.Join(dir, DBFile))
	if !bytes.Equal(before, after) {
		t.Error("the database changed")
	}
	if all, _ := os.ReadDir(dir); len(all) != 1 {
		t.Errorf("left behind: %v", all)
	}
}

// A copy has nothing that lets somebody in: no session, no code and no token.
func TestCopyHasNoSignIns(t *testing.T) {
	dir := t.TempDir()
	st := quarantinedStore(t, dir)
	defer st.Close()
	rows, err := st.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		all = append(all, n)
	}
	slices.Sort(all)
	// asked has whom the server asked for a run, and people whose each name is, with the provider's ID of them, which opens nothing.
	want := []string{"activity", "activity_dropped", "agent_configs", "agent_held", "agent_keys", "asked", "born", "configs", "facts", "job_facts", "job_passed", "leases", "meta", "msgs", "people", "runs", "schedule_changes", "schedule_runs", "schedule_states"}
	if !slices.Equal(all, want) {
		got, _ := json.Marshal(all)
		t.Errorf("the database has %s: is any of them for signing in?", got)
	}
}
