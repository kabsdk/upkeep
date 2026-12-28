package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/machines"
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
		return nil, fmt.Errorf("%s cannot be locked: %w", dir, err)
	}
	return d, nil
}

var errLocked = errors.New("something else uses it")

// Restored is what a restore did.
type Restored struct {
	Has       string   // what is in the copy
	Kept      string   // the file that has what was there before, or "" if there was nothing
	Earlier   []string // what earlier restores kept, the oldest first
	Schedules int      // how many the copy has, all of them paused
	Said      []string // what it did to the copy, and what nobody can know any more: a sentence each
}

// Restore puts the copy that it reads from r in the database's place, and keeps what was there under a name of its own. The server
// must not run. In the copy it pauses every schedule and carries over what people had decided in the database that it replaces, so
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
	there := err == nil && fi.Size() > 0 // else there is nothing to keep
	now := time.Now()
	was := decided{unknown: "there was no database here"}
	if there {
		if err := unused(path); err != nil {
			return did, err
		}
		was = readDecided(path, now)
	}
	if err := settle(fresh, &did, was, now); err != nil {
		return did, fmt.Errorf("the copy cannot be used: %w", err)
	}

	if did.Earlier, err = keptBeside(path); err != nil {
		return did, err
	}
	if !there {
		err = remove(path+"-wal", path+"-shm")
	} else if did.Kept, err = keep(path, did.Earlier, now); err != nil {
		err = fmt.Errorf("what is there cannot be kept: %w", err)
	}
	if err != nil {
		return did, err
	}
	did.Earlier = slices.DeleteFunc(did.Earlier, func(f string) bool { return f == did.Kept })
	if err := syncDir(dir); err != nil { // its second name is on the disk before another takes the first
		return did, err
	}
	if err := os.Rename(fresh, path); err != nil {
		return did, err
	}
	return did, syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// keptBeside are the databases that restores kept beside the one at path, the oldest first.
func keptBeside(path string) (all []string, err error) {
	files, err := os.ReadDir(filepath.Dir(path)) // by name, and so by time
	for _, f := range files {
		if n := f.Name(); strings.HasPrefix(n, filepath.Base(path)+".old") && !strings.HasSuffix(n, "-wal") && !strings.HasSuffix(n, "-shm") {
			all = append(all, filepath.Join(filepath.Dir(path), n))
		}
	}
	return all, err
}

// keep gives the database at path a second name, upkeep.db.old-DATE-TIME, which no other one has had, and its log goes along: beside
// another database it would be written into that. Nothing that an earlier restore kept is replaced: after two restores, the first
// one's is the only one that has what the server had.
func keep(path string, earlier []string, now time.Time) (old string, err error) {
	is, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	for _, f := range earlier { // a restore that stopped after this had given it the name
		if fi, err := os.Stat(f); err == nil && os.SameFile(fi, is) {
			old = f
		}
	}
	name := path + ".old-" + now.Format("20060102-150405")
	for n := 2; old == ""; n++ {
		switch err := os.Link(path, name); {
		case err == nil:
			old = name
		case errors.Is(err, fs.ErrExist):
			name = fmt.Sprintf("%s.old-%s-%d", path, now.Format("20060102-150405"), n)
		default:
			return "", err
		}
	}
	for _, part := range []string{"-wal", "-shm"} {
		if err := os.Rename(path+part, old+part); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return old, nil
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

// decided is what people decided, and whose their names are, as the database has it that a restore replaces.
type decided struct {
	held      map[string]Held
	changed   int64 // how often the schedules were changed, their revision
	freezes   []Freeze
	noFreezes bool // whether it may have had others
	states    map[string]*schedState
	people    map[string]string // name → the provider's ID of the person
	pairs     map[string][]Pair // the keys that each agent had had
	noPairs   bool              // whether they may have had others
	guessed   map[string]bool   // agents whose row says nothing that this version understands: held has them as quarantined
	unknown   string            // why it does not say who is quarantined or paused, or not of everybody; or ""
	odd       []string          // what else it does not say: a sentence each
}

// freezesIn are the freezes in a revision of the document. With an error there may be others.
func freezesIn(db *sql.DB, revision int64) (freezes []Freeze, err error) {
	var doc string
	if err := db.QueryRow(`SELECT doc FROM schedule_changes WHERE revision = ?`, revision).Scan(&doc); err != nil {
		return nil, err
	}
	if json.Valid([]byte(doc)) && strings.HasPrefix(doc, "[") { // as it is without a freeze
		return nil, nil
	}
	var had keptDocument
	if err := strictly(doc, &had); err != nil {
		return nil, err
	}
	for _, f := range had.Freezes {
		if why := f.form(); why != "" {
			err = errors.New("one of them: " + why)
		} else {
			freezes = append(freezes, f)
		}
	}
	return freezes, err
}

// readDecided reads it after unused, and before the file is moved: each table by itself, and each row, so that one that cannot be read
// costs no other. An older server's database may have none of it.
func readDecided(path string, now time.Time) decided {
	d := decided{held: map[string]Held{}, states: map[string]*schedState{}, people: map[string]string{}, guessed: map[string]bool{}, pairs: map[string][]Pair{}}
	why := func(err error) string { return " (" + asText(err.Error()) + ")" }
	db, err := open(path, url.Values{"_pragma": {"busy_timeout(2000)"}, "mode": {"rw"}})
	if err == nil {
		defer db.Close()
	}
	tables := map[string]bool{}
	if err == nil {
		err = pairs(db, `SELECT name, type FROM sqlite_master`, func(name, _ string) { tables[name] = true })
	}
	if err != nil {
		d.unknown = "the database that was here cannot be read" + why(err)
		return d
	}
	if tables["agent_held"] {
		err := pairs(db, `SELECT agent, held FROM agent_held`, func(agent, data string) {
			h, err := heldFrom(data)
			if err != nil { // it held the agent back somehow
				h.Quarantined = &Action{At: now.UnixMilli(), By: RestoredBy, Reason: cut("what the database that was replaced has of it cannot be "+
					"understood"+why(err)+", and it may have been quarantined there", link.MaxReason)}
				d.guessed[agent], h.Before = true, ""
				d.odd = append(d.odd, fmt.Sprintf("What the database that was here has of %s cannot be understood%s. It may have been quarantined, so it is now: "+
					"see why, and end that if it can be.", asText(agent), why(err)))
			}
			d.held[agent] = h
		})
		if err != nil {
			d.unknown = "the database that was here cannot be read to its end" + why(err)
		}
	}
	var format string
	if tables["meta"] {
		db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&format) // what it cannot say is said below
	}
	d.noPairs = !tables["agent_keys"]
	if d.noPairs && format != olderFormat {
		d.odd = append(d.odd, "Which keys a quarantine had put out is not in the database that was here: see that no old line is in "+machines.Path+".")
	}
	if tables["agent_keys"] {
		err := readPairs(db, func(agent string, p Pair, err error) error {
			if err == nil {
				d.pairs[agent] = append(d.pairs[agent], p)
			} else {
				d.noPairs = true
				d.odd = append(d.odd, "In the database that was here, "+asText(err.Error())+". If a quarantine had put it out, that is not known any more: see that no old line is in "+machines.Path+".")
			}
			return nil
		})
		if err != nil {
			d.noPairs = true
			d.odd = append(d.odd, "Which keys a quarantine had put out in the database that was here cannot be read to its end"+why(err)+": see that no old line is in "+machines.Path+".")
		}
	}
	if tables["schedule_changes"] {
		// Without an answer it is 0, as in a new database.
		err := db.QueryRow(`SELECT coalesce(max(revision), 0) FROM schedule_changes`).Scan(&d.changed)
		if err == nil && d.changed > 0 {
			d.freezes, err = freezesIn(db, d.changed)
		}
		if err != nil {
			d.noFreezes = true
			d.odd = append(d.odd, "Which days were frozen in the database that was here cannot be read"+why(err)+pick(len(d.freezes) > 0, ", or not of all", "")+".")
		}
	}
	if tables["schedule_states"] {
		err := pairs(db, `SELECT name, state FROM schedule_states`, func(name, data string) {
			s := &schedState{}
			if err := strictly(data, s); err != nil {
				d.odd = append(d.odd, fmt.Sprintf("What the database that was here has of schedule %s cannot be understood%s: somebody may have paused it, "+
					"or a failure blocked it.", asText(name), why(err)))
				return
			}
			d.states[name] = s
		})
		if err != nil {
			d.odd = append(d.odd, "Which schedules were paused, or blocked by a failure, in the database that was here cannot be read to its end"+why(err)+".")
		}
	}
	if tables["people"] {
		if err := pairs(db, `SELECT name, sub FROM people`, func(name, sub string) { d.people[name] = sub }); err != nil {
			d.odd = append(d.odd, "Whose each name was in the database that was here cannot be read"+why(err)+
				": a name that somebody first had after the copy was made may become another person's.")
		}
	}
	return d
}

// pairs gives each row of a query for two texts. One that cannot be read is the error, after the rest.
func pairs(db *sql.DB, query string, row func(a, b string)) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a, b string
		if e := rows.Scan(&a, &b); e != nil {
			if err == nil {
				err = e
			}
			continue
		}
		row(a, b)
	}
	return errors.Join(err, rows.Err())
}

// keepPeople takes over the names that the database that is replaced knew and the copy does not, as they are newer than it: else they could
// become somebody else's (decision 59). Where the two differ, that database did not come after the copy, such as one that began anew. Then the
// copy's word counts, as its record says those names.
func (st *SQLStore) keepPeople(people map[string]string) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for name, sub := range people {
		if _, err := tx.Exec(`INSERT INTO people (name, sub) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, sub); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// keyIn is whether an agent's pairs have a key that counts, or that is out. key is as Held.Before has it.
func keyIn(pairs []Pair, key string) (in, out bool) {
	i := slices.IndexFunc(pairs, func(p Pair) bool { return p.Key.String() == key })
	return i >= 0 && pairs[i].Out == 0, i >= 0 && pairs[i].Out != 0
}

// keepPairs has the copy know the keys too that the agents had had by the database that is replaced, whose word counts, as it is the newer
// one. But a key that either has put out stays out: again are those of the copy alone, unless the
// agent is quarantined, which says more. A key that both have in the list has been there since the earlier time: the newer one may have begun anew.
func (st *SQLStore) keepPairs(held map[string]Held, has map[string][]Pair, was decided, now int64) (again []string, err error) {
	all, late := map[string][]Pair{}, map[string][]keys.Hash{} // late are those that the server refuses now, and that one did not
	var began []int64                                          // the quarantines that go on: what came during one has to stay as new as it is, see falseAlarm
	for _, h := range was.held {
		if h.Quarantined != nil {
			began = append(began, h.Quarantined.At)
		}
	}
	for _, a := range slices.Sorted(maps.Keys(was.pairs)) {
		is, gone := slices.Clone(has[a]), now
		if i := slices.IndexFunc(was.pairs[a], func(p Pair) bool { return p.Gone == 0 }); i >= 0 {
			gone = was.pairs[a][i].Since // that one took the place of what the copy has
		}
		for i := range is {
			if is[i].Gone == 0 && find(was.pairs[a], is[i].Key) < 0 {
				is[i].Gone = max(gone, is[i].Since)
			}
		}
		for _, p := range was.pairs[a] {
			i := find(is, p.Key)
			if i < 0 {
				is = append(is, p)
				continue
			}
			if out := is[i].Out; p.Out == 0 && out != 0 {
				p.Out = out
				if p.Gone == 0 && held[a].Quarantined == nil && was.held[a].Quarantined == nil {
					late[a] = append(late[a], p.Key)
				}
			} else if q := was.held[a].Quarantined; out != 0 && q != nil && p.Out == q.At {
				p.Out = out // another quarantine than the one that goes on put it out, so it is not the key from before: see knowBefore
			}
			if p.Gone == 0 && is[i].Gone == 0 && !slices.ContainsFunc(began, func(at int64) bool { return is[i].Since <= at && at < p.Since }) {
				p.Since = min(p.Since, is[i].Since)
			}
			is[i] = p
		}
		all[a] = is
	}
	both := maps.Clone(has)
	maps.Copy(both, all)
	for _, o := range outOfAll(both, nil) {
		if slices.Contains(late[o.Agent], o.Key) {
			again = append(again, fmt.Sprintf("By the copy, a key of %s is out, and the database that was here did not say so. The Upkeep server refuses it now: %s.", o.Agent, o.Why(onClock)))
		}
	}
	return again, st.SaveKeys(KeyNotes{Pairs: all})
}

// wasBlocked is how the reason of a restore's pause ends if the database that it replaced had the schedule blocked. The block itself
// is not carried over: it names a run of the schedule that the copy does not have.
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
func settle(fresh string, did *Restored, was decided, now time.Time) (err error) {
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

	if err := st.keepPeople(was.people); err != nil {
		return err
	}
	copied, err := st.Pairs()
	if err != nil {
		return err
	}
	again, err := st.keepPairs(has, copied, was, now.UnixMilli())
	if err != nil {
		return err
	}

	did.Schedules = len(doc.Schedules)
	if was.unknown == "" && was.changed < doc.Revision { // such as one that the server made when its own was lost
		was.unknown = "the database that was here is older than the copy, or was a new one"
	}
	var blocks, ends []string
	for _, sc := range doc.Schedules {
		s, before := states[sc.Name], was.states[sc.Name]
		if s == nil {
			s = &schedState{}
		}
		s.Paused, s.EndSaid = s.Paused.at(now), false
		on := ""
		if s.Blocked == nil {
			on = cmpOr(before.blockedOn(), s.blockedOn())
		}
		if on != "" {
			blocks = append(blocks, fmt.Sprintf("Schedule %s was blocked by the failure on %s: see that it is repaired before you resume it.", sc.Name, on))
		}
		if p := before.byPerson(now); p != nil {
			s.Paused = p
		} else if s.byPerson(now) == nil {
			why := "the database was put back from a copy: " + did.Has + ". See what was paused, quarantined or changed after the copy was made, " +
				"and then resume this schedule."
			if on != "" {
				why += wasBlocked + on + "."
			}
			s.Paused = &Pause{Action: Action{At: now.UnixMilli(), By: RestoredBy, Reason: cut(why, link.MaxReason)}}
		}
		if s.Paused.Until != 0 { // or it would start runs before anybody has looked
			ends = append(ends, fmt.Sprintf("Schedule %s was paused until %s. Now it stays paused until somebody resumes it.", sc.Name, onClock(s.Paused.Until)))
			s.Paused = &Pause{Action: s.Paused.Action}
		}
		asked := []*Chosen{s.Once}
		says := ""
		if s.Skipped != nil && s.Skipped.Start <= now.UnixMilli() {
			s.Skipped = nil
		}
		if before != nil {
			x, own := before.Skipped, s.Skipped
			undone := x == nil || x.Start <= now.UnixMilli()
			if !undone { // its times may have been changed after the copy was made
				had := fmt.Sprintf("%s had schedule %s skip its start on %s. By the copy ", x.By, sc.Name, onClock(x.Start))
				switch is := x.of(sc, time.Local, now); {
				case is == nil || is.Start <= now.UnixMilli():
					x = nil
					ends = append(ends, had+"it has none to come within 12 hours of that, so that skip is gone.")
				case is.Clock != x.Clock: // the server may have another zone than whoever restores, and sees to that when it starts
					x = is
					ends = append(ends, had+"that one is on "+onClock(x.Start)+".")
				}
			}
			switch {
			case undone:
				if own != nil && was.unknown == "" {
					says = " The database that was here did not have it skip that one any more: undo it, if that is right."
				}
			case x == nil:
			case own == nil || own.Start == x.Start:
				s.Skipped = x
			default: // it skips one at a time: the one that somebody asked for last
				if s.Skipped = x; own.At > x.At {
					s.Skipped, own = own, x
				}
				says = fmt.Sprintf(" It does not skip the one on %s, as %s had it do in the other database.", onClock(own.Start), own.By)
			}
			if s.Once == nil || before.Once == nil || before.Once.Start != s.Once.Start {
				asked = append(asked, before.Once)
			}
		}
		if x := s.Skipped; x != nil {
			ends = append(ends, fmt.Sprintf("Schedule %s still skips its start on %s, as %s had it do.%s", sc.Name, onClock(x.Start), x.By, says))
		}
		for _, o := range asked {
			if o != nil {
				ends = append(ends, fmt.Sprintf("%s had asked for a run of schedule %s on %s. It is not made: ask for it again if it is still to come.", o.By, sc.Name, onClock(o.Start)))
			}
		}
		s.Once = nil
		if err := st.SaveState(sc.Name, s); err != nil {
			return err
		}
	}

	var still []string
	for _, a := range slices.Sorted(maps.Keys(union(was.held, has))) {
		h, o := has[a], was.held[a]
		if o.Quarantined != nil && (h.Quarantined == nil || !was.guessed[a]) { // the newer one's word counts
			if h.Quarantined == nil && !was.guessed[a] {
				still = append(still, a+" is still quarantined")
			}
			// The copy knows better if it is the newer one, or if the other began anew: then a quarantine that has ended put that key out.
			over := (h.Quarantined == nil || h.Quarantined.At != o.Quarantined.At) && slices.ContainsFunc(copied[a], func(p Pair) bool { return p.Out == o.Quarantined.At })
			knows := h.Before != "" && h.Quarantined != nil && h.Quarantined.At == o.Quarantined.At // the copy saw it begin, or has it from one that did
			if knows && o.Before == "" {
				if o.Before = h.Before; slices.ContainsFunc(was.pairs[a], func(p Pair) bool {
					return p.Key.String() == o.Before && p.Out != 0 && p.Out != o.Quarantined.At // an earlier one put it out for good
				}) {
					o.Before = noKey
				}
			}
			h.Quarantined, h.Before = o.Quarantined, o.Before
			switch _, out := keyIn(copied[a], h.Before); {
			case over || out && h.Before != has[a].Before:
				h.Before = noKey
			case was.noPairs && !knows:
				h.Before = "" // the server then puts out the key that it finds, too, as it starts
			}
		} else if h.Quarantined != nil {
			// That quarantine has ended since, unless nobody can say so. Its key may be the one from before only if that end let it in.
			if in, out := keyIn(was.pairs[a], h.Before); out || !in && was.unknown == "" {
				h.Before = noKey
			}
		}
		theirs, ours := o.pauses().at(now), h.pauses().at(now)
		for _, job := range slices.Sorted(maps.Keys(theirs)) {
			if p := theirs.of(job); p.outlasts(ours.of(job)) {
				h.Jobs = maps.Clone(h.Jobs) // has[a] has the same one
				h.put(job, JobPause{Pause: *p})
				still = append(still, pick(job == "", a+" is still paused", job+" is still paused on "+a))
			}
		}
		if !reflect.DeepEqual(h, has[a]) {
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
		on := has[a].pauses().at(now)
		for _, job := range slices.Sorted(maps.Keys(on)) {
			which, until := pick(job == "", a, job+" on "+a), on[job].Until
			paused = append(paused, which+pick(until != 0, " until "+onClock(until), ""))
		}
	}

	if did.Schedules == 0 {
		did.Said = append(did.Said, "The copy has no schedules.")
	} else {
		did.Said = append(did.Said, fmt.Sprintf("Every schedule is paused, %d in all: none starts a run by itself until somebody resumes it.", did.Schedules))
	}
	if was.unknown != "" {
		did.Said = append(did.Said, "Who was quarantined or paused after the copy was made, and which days were frozen, is not known, as "+was.unknown+". If a machine was quarantined "+
			"because somebody else may have its key, take its line out of "+machines.Path+" before you start it.")
	}
	if len(still) > 0 {
		did.Said = append(did.Said, "As in the database that was here, "+strings.Join(still, ", ")+".")
	}
	kept, _, _ := checkFreezes(doc.Freezes, nil, now, time.Local)
	had, _, _ := checkFreezes(was.freezes, nil, now, time.Local)
	for _, f := range had {
		if !slices.ContainsFunc(kept, f.sameDays) {
			did.Said = append(did.Said, fmt.Sprintf("The database that was here had a freeze %s (%s), and the copy does not: add it again before you resume a schedule.", f, f.Reason))
		}
	}
	for _, f := range kept {
		if was.unknown == "" && !was.noFreezes && !slices.ContainsFunc(had, f.sameDays) {
			did.Said = append(did.Said, fmt.Sprintf("The copy has a freeze %s (%s), and the database that was here did not: remove it if it is not meant any more, as no schedule starts anything then.", f, f.Reason))
		}
	}
	did.Said = append(append(did.Said, was.odd...), again...)
	did.Said = append(did.Said, "Agents that are quarantined now: "+cmpOr(strings.Join(out, ", "), "none")+". Paused: "+
		cmpOr(strings.Join(paused, ", "), "none")+".")
	did.Said = append(append(did.Said, blocks...), ends...)
	return st.SaveEntry(Entry{At: now.UnixMilli(), Kind: actPerson, By: RestoredBy, Text: putBack,
		Reason: cut("it has "+did.Has+". "+strings.Join(did.Said, " "), 4*link.MaxReason)})
}

// byPerson is a person's pause of a schedule that holds now: an earlier restore's tells of another copy.
func (st *schedState) byPerson(now time.Time) *Pause {
	if st == nil || st.Paused.at(now) == nil || st.Paused.By == RestoredBy {
		return nil
	}
	return st.Paused
}

func onClock(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04 MST") }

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
// nobody has open. If the log cannot be written into it, as on a full disk, what would be kept lacks the latest changes.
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
	return fmt.Errorf("the Upkeep server's last changes cannot be written into %s, so it cannot be kept whole: %w. Put that right, or move the file and "+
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
		return "", fmt.Errorf("it is not a copy of the Upkeep server's database: %w", err)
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
	} else if fi.Size() < size { // SQLite reads the end of a last page that is not there as zeros
		return "", fmt.Errorf("the copy is cut short: it has %d bytes of %d", fi.Size(), size)
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&format); err != nil {
		return "", fmt.Errorf("it is not a copy of the Upkeep server's database: %w", err)
	}
	if format != dbFormat && format != olderFormat {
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
