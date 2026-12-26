package server

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// A copy is of one moment, also while the server writes, and what it has is there again after a restore. What was there
// before is kept.
func TestBackupAndRestore(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	add := func(run string, at int64) {
		t.Helper()
		if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{event(at, "started", ""), event(at+1, "ended", "succeeded")}, ""); err != nil {
			t.Error(err)
		}
	}
	add("patch-1", 1000)
	stop := make(chan struct{})
	var writing sync.WaitGroup
	writing.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				add(fmt.Sprintf("check-%d", i+1), int64(2000+i))
			}
		}
	})
	var copied bytes.Buffer
	what, err := Backup(dir, &copied)
	close(stop)
	writing.Wait()
	if err != nil || !strings.Contains(what, "runs of 1 agents, and revision 0 of the schedules; the last run began ") {
		t.Fatalf("Backup: %q, %v", what, err)
	}
	add("patch-2", 9_000_000)
	if left, _ := filepath.Glob(filepath.Join(dir, "backup-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	if _, err := Restore(dir, bytes.NewReader(copied.Bytes())); !errors.Is(err, ErrServerRuns) {
		t.Fatalf("a restore while the server runs: %v", err)
	}
	if _, found, err := st.Run("a.example.com", "patch-2"); err != nil || !found {
		t.Errorf("the server after a restore that was refused: %v, %v", found, err)
	}
	st.Close()
	for i, bad := range []string{"", "not a database at all, but long enough to be one", string(copied.Bytes()[:copied.Len()/2])} {
		if _, err := Restore(dir, strings.NewReader(bad)); err == nil {
			t.Errorf("copy %d, which is not one, was restored", i)
		}
	}
	// The server was killed: its log is still beside the database, and must not be written into the restored one.
	for _, f := range []string{DBFile + "-wal", DBFile + "-shm"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("what a killed server left"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	did, err := Restore(dir, bytes.NewReader(copied.Bytes()))
	if err != nil || !strings.HasPrefix(did.Kept, filepath.Join(dir, DBFile+".old-20")) || len(did.Earlier) != 0 {
		t.Fatalf("Restore: %+v, %v", did, err)
	}
	first := did.Kept
	fi, err := os.Stat(filepath.Join(dir, DBFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the database: %v, %v", fi, err)
	}
	for name, want := range map[string]bool{DBFile: false, filepath.Base(first): true} { // whether it has patch-2
		st, err := OpenStore(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(name, err)
		}
		if _, found, err := st.Run("a.example.com", "patch-1"); err != nil || !found {
			t.Errorf("%s: patch-1: %v, %v", name, found, err)
		}
		if _, found, err := st.Run("a.example.com", "patch-2"); err != nil || found != want {
			t.Errorf("%s: patch-2: %v, %v", name, found, err)
		}
		st.Close()
	}

	// One that is broken is replaced too, and kept; and one that is not there is made.
	if err := os.WriteFile(filepath.Join(dir, DBFile), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if did, err = Restore(dir, bytes.NewReader(copied.Bytes())); err != nil || did.Kept == first || len(did.Earlier) != 1 || did.Earlier[0] != first {
		t.Errorf("in place of a broken one: %+v, %v", did, err)
	}
	if b, err := os.ReadFile(did.Kept); err != nil || string(b) != "broken" {
		t.Errorf("the broken one: %q, %v", b, err)
	}
	empty := t.TempDir()
	if did, err := Restore(empty, bytes.NewReader(copied.Bytes())); err != nil || did.Kept != "" {
		t.Errorf("on a new server: %v, %v", did.Kept, err)
	}
	if _, err := Backup(t.TempDir(), &copied); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a backup of nothing: %v", err)
	}
}
