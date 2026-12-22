package server

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/link"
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

// Lock takes the data directory for this process alone, until it is closed or the process ends: for the server while it runs, and
// for a restore from its start to its end. It leaves no file.
func Lock(dir string) (io.Closer, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w: another Upkeep server, or a restore that goes on. The server starts once that has ended", dir, errLocked)
		}
		return nil, fmt.Errorf("%s can't be locked: %w", dir, err)
	}
	return d, nil
}

var errLocked = errors.New("something else uses it")

// Restored is what a restore did.
type Restored struct {
	Has       string   // what is in the copy
	Kept      bool     // what was there before is upkeep.db.old now, or still is
	Schedules int      // how many the copy has, all of them paused
	Said      []string // what it did to the copy, and what nobody can know any more: a sentence each
}

// Restore puts the copy that it reads from r in the database's place, and keeps what was there as upkeep.db.old. The server
// mustn't run. In the copy it pauses every schedule and carries over what people had decided in the database that it replaces, so
// that the server does nothing by itself before somebody has looked.
//
// upkeep.db is there at every moment: the old one gets its second name first, and then the copy takes the first one in one step.
// So a restore that stops anywhere leaves a database that the server can start with.
func Restore(dir string, r io.Reader) (did Restored, err error) {
	mine, err := Lock(dir)
	if errors.Is(err, errLocked) {
		return did, ErrServerRuns
	} else if err != nil {
		return did, err
	}
	defer mine.Close()
	path := filepath.Join(dir, DBFile)
	fresh := path + ".new"
	clear := func() error { return remove(fresh, fresh+"-wal", fresh+"-shm") }
	if err := clear(); err != nil { // of a restore that was killed: SQLite would read its log into this copy
		return did, err
	}
	f, err := os.OpenFile(fresh, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return did, err
	}
	defer clear()
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return did, err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return did, err
	}
	if did.Has, err = look(fresh, "integrity_check"); err != nil {
		return did, err
	}

	fi, err := os.Stat(path) // before unused, which may write a first page into an empty one
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return did, err
	}
	there := err == nil && fi.Size() > 0 // else there is nothing to keep, and upkeep.db.old stays what it was
	var was decided
	unknown := "there was no database here"
	if there {
		if err := unused(path); err != nil {
			return did, err
		}
		unknown = ""
		if was, err = readDecided(path); err != nil {
			unknown = "the database that was here can't be read (" + asText(err.Error()) + ")"
		}
	}
	if err := settle(fresh, &did, was, unknown, time.Now()); err != nil {
		return did, fmt.Errorf("the copy can't be used: %w", err)
	}

	// Its write-ahead log first: a log that is left beside another database would be written into it.
	if !there {
		err = remove(path+"-wal", path+"-shm")
	} else if err = second(path, path+".old"); err != nil {
		err = fmt.Errorf("what is there can't be kept: %w", err)
	}
	if err != nil {
		return did, err
	}
	if _, err := os.Stat(path + ".old"); err == nil {
		did.Kept = true
	}
	if err := os.Rename(fresh, path); err != nil {
		return did, err
	}
	d, err := os.Open(dir)
	if err != nil {
		return did, err
	}
	return did, errors.Join(d.Sync(), d.Close())
}

// second gives the database at path the name old as well, in place of what has that name, and its log goes along.
func second(path, old string) error {
	for _, part := range []string{"-wal", "-shm"} {
		err := os.Rename(path+part, old+part)
		if errors.Is(err, fs.ErrNotExist) {
			err = remove(old + part) // an earlier one's
		}
		if err != nil {
			return err
		}
	}
	// By a third name, so that the earlier one is there until this one is.
	if err := remove(old + ".new"); err != nil {
		return err
	}
	if err := os.Link(path, old+".new"); err != nil {
		return err
	}
	// If both names are one file already, as after a restore that stopped here, a rename does nothing, and leaves the third name.
	return errors.Join(os.Rename(old+".new", old), remove(old+".new"))
}

// remove removes files that may not be there.
func remove(files ...string) error {
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// RestoredBy stands in place of a person's name where a restore paused a schedule. Its entry in the feed has putBack as its text.
const (
	RestoredBy = "upkeep-server restore"
	putBack    = "put back a copy of the database"
)

// decided is what people decided, as the database has it that a restore replaces.
type decided struct {
	held   map[string]Held
	states map[string]*schedState
}

// readDecided reads it after unused, and before the file is moved. An older server's database may have none of it.
func readDecided(path string) (d decided, err error) {
	db, err := open(path, url.Values{"_pragma": {"busy_timeout(2000)"}, "mode": {"rw"}})
	if err != nil {
		return d, err
	}
	defer db.Close()
	st := &SQLStore{db: db}
	var held, states int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM sqlite_master WHERE name = 'agent_held'),
		(SELECT count(*) FROM sqlite_master WHERE name = 'schedule_states')`).Scan(&held, &states); err != nil {
		return d, err
	}
	if held > 0 {
		if d.held, err = st.Held(); err != nil {
			return decided{}, err
		}
	}
	if states > 0 {
		if d.states, err = st.states(); err != nil {
			return decided{}, err
		}
	}
	return d, nil
}

// wasBlocked is how the reason of a restore's pause ends if the database that it replaced had the schedule blocked. The block itself
// isn't carried over: it names a run of the schedule that the copy doesn't have.
const wasBlocked = " In the database that this one replaced, it was blocked by the failure on "

// blockedOn says on which agents a schedule's job had failed, as one database has it: by its block, or by an earlier restore's pause.
func (st *schedState) blockedOn() string {
	switch {
	case st == nil:
	case st.Blocked != nil:
		var on []string
		for _, f := range st.Blocked.Failed {
			on = append(on, f.Agent)
		}
		return strings.Join(on, ", ")
	case st.Paused != nil && st.Paused.By == RestoredBy:
		_, on, _ := strings.Cut(st.Paused.Reason, wasBlocked)
		return strings.TrimSuffix(on, ".")
	}
	return ""
}

// settle makes the copy at fresh one that the server can start with before anybody has looked (decision 53). Every schedule is
// paused: by the person who had paused it in the database that is replaced or in the copy, or else by the restore. Whoever was
// quarantined or paused in the database that is replaced is so in the copy too, and nothing that holds somebody back is taken out.
// unknown is why that database says nothing, or "".
func settle(fresh string, did *Restored, was decided, unknown string, now time.Time) (err error) {
	st, err := OpenStore(fresh) // makes the tables that an older copy lacks, as the server's start would
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close(), logged(fresh)) }()
	doc, states, _, err := st.LoadSchedules()
	if err != nil {
		return err
	}
	has, err := st.Held()
	if err != nil {
		return err
	}

	did.Schedules = len(doc.Schedules)
	var blocks []string
	for _, sc := range doc.Schedules {
		s, before := states[sc.Name], was.states[sc.Name]
		if s == nil {
			s = &schedState{}
		}
		on := ""
		if s.Blocked == nil {
			on = cmpOr(before.blockedOn(), s.blockedOn())
		}
		if on != "" {
			blocks = append(blocks, fmt.Sprintf("Schedule %s was blocked by the failure on %s: see that it is repaired before you resume it.", sc.Name, on))
		}
		if p := before.byPerson(); p != nil {
			s.Paused = p
		} else if s.byPerson() == nil {
			why := "the database was put back from a copy: " + did.Has + ". See what was paused, quarantined or changed after the copy was made, " +
				"and then resume this schedule."
			if on != "" {
				why += wasBlocked + on + "."
			}
			s.Paused = &Action{At: now.UnixMilli(), By: RestoredBy, Reason: cut(why, link.MaxReason)}
		}
		if err := st.SaveState(sc.Name, s); err != nil {
			return err
		}
	}

	var still []string
	for _, a := range slices.Sorted(maps.Keys(was.held)) {
		h, o := has[a], was.held[a]
		if o.Quarantined != nil && h.Quarantined == nil {
			h.Quarantined = o.Quarantined
			still = append(still, a+" is still quarantined")
		}
		if o.Paused != nil && h.Paused == nil {
			h.Paused = o.Paused
			still = append(still, a+" is still paused")
		}
		if h != has[a] {
			if err := st.SaveHeld(a, h); err != nil {
				return err
			}
			has[a] = h
		}
	}
	var out, paused []string
	for _, a := range slices.Sorted(maps.Keys(has)) {
		if has[a].Quarantined != nil {
			out = append(out, a)
		}
		if has[a].Paused != nil {
			paused = append(paused, a)
		}
	}

	if did.Schedules == 0 {
		did.Said = append(did.Said, "The copy has no schedules.")
	} else {
		did.Said = append(did.Said, fmt.Sprintf("Every schedule is paused, %d in all: none starts a run by itself until somebody resumes it.", did.Schedules))
	}
	switch {
	case unknown != "":
		did.Said = append(did.Said, "Who was quarantined or paused after the copy was made isn't known, as "+unknown+". If a machine was quarantined "+
			"because somebody else may have its keys, revoke its certificates and give the server the new CRL before you start it.")
	case len(still) > 0:
		did.Said = append(did.Said, "As in the database that was here, "+strings.Join(still, ", ")+".")
	}
	did.Said = append(did.Said, "Agents that are quarantined now: "+cmpOr(strings.Join(out, ", "), "none")+". Paused: "+
		cmpOr(strings.Join(paused, ", "), "none")+".")
	did.Said = append(did.Said, blocks...)
	return st.SaveEntry(Entry{At: now.UnixMilli(), Kind: actPerson, By: RestoredBy, Text: putBack,
		Reason: cut("it has "+did.Has+". "+strings.Join(did.Said, " "), 4*link.MaxReason)})
}

// byPerson is a person's pause of a schedule: an earlier restore's tells of another copy.
func (st *schedState) byPerson() *Action {
	if st == nil || st.Paused == nil || st.Paused.By == RestoredBy {
		return nil
	}
	return st.Paused
}

// logged has a closed database on the disk, and is an error if its log is still beside it: under its next name it would lack that.
func logged(path string) error {
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(err, errors.New(path+"-wal is still there"))
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// cut is s in at most n bytes, with dots where some is missing.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clip(s, n-3) + "..."
}

// unused says whether somebody else has the database open, and writes its log into it if not. One that is too broken to be opened
// nobody has open. If the log can't be written into it, as on a full disk, what would be kept lacks the latest changes.
func unused(path string) error {
	db, err := open(path, url.Values{"_pragma": {"busy_timeout(2000)", "locking_mode(EXCLUSIVE)"}})
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`BEGIN IMMEDIATE; COMMIT; PRAGMA wal_checkpoint(TRUNCATE)`)
	if err == nil {
		return nil
	}
	if e := (*sqlite.Error)(nil); errors.As(err, &e) {
		switch e.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return ErrServerRuns
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return nil
		}
	}
	return fmt.Errorf("the server's last changes can't be written into %s, so it can't be kept whole: %w. Put that right, or move the file and "+
		"%[1]s-wal somewhere else", path, err)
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
		return "", fmt.Errorf("the copy is broken: %s", asText(strings.ReplaceAll(said, "\n", "; ")))
	}
	var size int64
	if err := db.QueryRow(`SELECT page_count * page_size FROM pragma_page_count, pragma_page_size`).Scan(&size); err != nil {
		return "", err
	}
	if fi, err := os.Stat(path); err != nil {
		return "", err
	} else if fi.Size() < size { // SQLite reads the end of a last page that isn't there as zeros
		return "", fmt.Errorf("the copy is cut short: it has %d bytes of %d", fi.Size(), size)
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&format); err != nil {
		return "", fmt.Errorf("it isn't a copy of the Upkeep server's database: %w", err)
	}
	if format != dbFormat {
		return "", fmt.Errorf("it is from another version of the Upkeep server: its format is %s, and this one knows only %s. Install the version that made it, or a newer one, and restore it then", short(format), dbFormat)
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
