package server

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Backup and Restore are what upkeep-server backup and restore do with the database in the directory dir (decision 53). They
// run as the user who owns it, never as root: SQLite reads what the server's user wrote.

// leftBehind is how old a copy is that a backup which was killed left in dir.
const leftBehind = time.Hour

// Backup writes a copy of the database to w, as it is at one moment, also while the server runs. It says what is in it.
func Backup(dir string, w io.Writer) (string, error) {
	path := filepath.Join(dir, DBFile)
	if _, err := os.Stat(path); err != nil { // SQLite would make an empty one
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "backup-*.tmp"))
	for _, f := range old {
		if fi, err := os.Lstat(f); err == nil && time.Since(fi.ModTime()) > leftBehind {
			os.Remove(f)
		}
	}
	tmp, err := os.CreateTemp(dir, "backup-*.tmp") // 0600
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	db, err := open(path, url.Values{"_pragma": {"busy_timeout(5000)"}})
	if err != nil {
		return "", err
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, tmp.Name()); err != nil { // reads all of it in one transaction, which holds up nobody
		return "", fmt.Errorf("%s: %w", path, err)
	}
	what, err := look(tmp.Name(), "quick_check")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(w, tmp)
	return what, err
}

// ErrServerRuns is a restore while the server has the database open.
var ErrServerRuns = errors.New("the Upkeep server runs, or something else has its database open. Stop it first: sudo systemctl stop upkeep-server")

// Restore puts the copy that it reads from r in the database's place, and keeps what was there as upkeep.db.old. It says what
// is in the copy, and whether there was something to keep. The server mustn't run.
func Restore(dir string, r io.Reader) (what string, kept bool, err error) {
	path := filepath.Join(dir, DBFile)
	fresh := path + ".new"
	if err := os.Remove(fresh); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	f, err := os.OpenFile(fresh, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", false, err
	}
	defer os.Remove(fresh)
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return "", false, err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return "", false, err
	}
	if what, err = look(fresh, "integrity_check"); err != nil {
		return "", false, err
	}

	if err := unused(path); err != nil {
		return "", false, err
	}
	// Its write-ahead log first: a log that is left beside another database would be written into it.
	for _, part := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(path+part, path+".old"+part); err == nil {
			kept = kept || part == ""
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		} else if err := os.Remove(path + ".old" + part); err != nil && !errors.Is(err, fs.ErrNotExist) { // an earlier one's
			return "", false, err
		}
	}
	if err := os.Rename(fresh, path); err != nil {
		return "", kept, err
	}
	d, err := os.Open(dir)
	if err != nil {
		return "", kept, err
	}
	return what, kept, errors.Join(d.Sync(), d.Close())
}

// unused says whether somebody else has the database open, and writes its log into it if not. One that isn't there, or that is
// too broken to be opened, nobody has open.
func unused(path string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := open(path, url.Values{"_pragma": {"busy_timeout(2000)", "locking_mode(EXCLUSIVE)"}})
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`BEGIN IMMEDIATE; COMMIT; PRAGMA wal_checkpoint(TRUNCATE)`)
	if e := (*sqlite.Error)(nil); errors.As(err, &e) && (e.Code()&0xff == sqlite3.SQLITE_BUSY || e.Code()&0xff == sqlite3.SQLITE_LOCKED) {
		return ErrServerRuns
	}
	return nil
}

func open(path string, q url.Values) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// look checks a copy that nobody writes to, and says what is in it.
func look(path, check string) (string, error) {
	db, err := open(path, url.Values{"mode": {"ro"}, "immutable": {"1"}})
	if err != nil {
		return "", err
	}
	defer db.Close()
	var said, format string
	if err := db.QueryRow(`PRAGMA ` + check).Scan(&said); err != nil {
		return "", fmt.Errorf("it isn't a copy of the Upkeep server's database: %w", err)
	}
	if said != "ok" {
		return "", fmt.Errorf("the copy is broken: %s", strings.ReplaceAll(said, "\n", "; "))
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&format); err != nil {
		return "", fmt.Errorf("it isn't a copy of the Upkeep server's database: %w", err)
	}
	if format != dbFormat {
		return "", fmt.Errorf("it is from another version of the Upkeep server: its format is %s, and this one knows only %s. Install the version that made it, or a newer one, and restore it then", format, dbFormat)
	}
	var runs, agents, revision int64
	var last sql.NullInt64
	if err := db.QueryRow(`SELECT count(*), count(DISTINCT agent), max(started), (SELECT coalesce(max(revision), 0) FROM schedule_changes) FROM runs`).
		Scan(&runs, &agents, &last, &revision); err != nil {
		return "", err
	}
	s := fmt.Sprintf("%d runs of %d agents, and revision %d of the schedules", runs, agents, revision)
	if last.Valid {
		s += "; the last run began " + time.UnixMilli(last.Int64).Format("2006-01-02 15:04:05 MST")
	}
	return s, nil
}
