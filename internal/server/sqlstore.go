package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	_ "modernc.org/sqlite" // pure Go: the program stays static (decision 42)
)

// Where the Upkeep server keeps its data: one SQLite database, which its own user owns (decision 42).
const (
	DataDir = "/var/lib/upkeep-server"
	DBFile  = "upkeep.db"
)

// dbFormat is the database's layout. A server refuses one with another, but for the older one, which it makes into this. In that one no key
// was put out, so a server that knows only that would let those in that are.
const (
	dbFormat    = "2"
	olderFormat = "1"
)

const schema = `
CREATE TABLE IF NOT EXISTS runs (
	agent    TEXT NOT NULL,
	run      TEXT NOT NULL,
	n        INTEGER NOT NULL,           -- its messages that are stored, from 1
	started  INTEGER NOT NULL,           -- Unix milliseconds of its first message
	ended    INTEGER NOT NULL DEFAULT 0,
	result   TEXT NOT NULL DEFAULT '',
	unblocks INTEGER, -- once it has ended, whether it only unblocked an agent of version 0.1.0; an older server leaves it and the next out
	changed  INTEGER, -- and whether it may have changed the machine: see hasChanged
	unchanged INTEGER, -- 1 if its agent said so with its end: changed is 0 also for an end that does not say; a server up to 0.2.0 leaves it out
	config   TEXT,    -- the hash of the agent's config when it began, or NULL if the agent did not say it
	schedule TEXT,    -- the schedule's run that it was a turn of, once that has ended
	turn_of  INTEGER, -- and its number
	under    INTEGER, -- 1 if it passed there, and the feed has that one's entry
	PRIMARY KEY (agent, run)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS msgs (
	agent   TEXT NOT NULL,
	run     TEXT NOT NULL,
	n       INTEGER NOT NULL,
	at      INTEGER NOT NULL,
	command INTEGER NOT NULL DEFAULT 0, -- a line of output from this command, or 0 for an event
	step    TEXT NOT NULL DEFAULT '',
	text    TEXT NOT NULL,
	bad     INTEGER NOT NULL DEFAULT 0,
	result  TEXT NOT NULL DEFAULT '',
	by      TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (agent, run, n)
) WITHOUT ROWID;
`

// SQLStore keeps the runs and their messages in a SQLite database.
type SQLStore struct {
	db   *sql.DB
	look *sql.DB // only to read, for what may take a while: it holds up nobody who writes
	Made bool    // OpenStore made it: there was no database, and nothing that one leaves
}

// OpenStore opens the database at path. It makes one only where none has been: an empty file, or none beside what a database leaves,
// is one that was lost, and the server does not go on as a new one, which knows of nobody who is quarantined (decision 53).
func OpenStore(path string) (*SQLStore, error) {
	made, err := none(path)
	if err != nil {
		return nil, err
	}
	// FULL: what the server acknowledges is on the disk, and the agent may forget it (decision 42).
	q := url.Values{"_pragma": {"journal_mode(WAL)", "synchronous(FULL)", "busy_timeout(5000)"}, "mode": {"rw"}}
	if made {
		q.Set("mode", "rwc")
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; the server's reads are short
	st := &SQLStore{db: db, Made: made}
	if err := st.init(); err != nil {
		db.Close()
		return nil, fmt.Errorf("the database %s: %w. If it is broken, put a copy back: sudo upkeep-server restore FILE", path, err)
	}
	q = url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "busy_timeout(5000)"}}
	if st.look, err = sql.Open("sqlite", "file:"+path+"?"+q.Encode()); err != nil {
		db.Close()
		return nil, err
	}
	st.look.SetMaxOpenConns(3*finders + 4) // so that searches in the output, and what reads runs of all agents, leave some for the pages
	return st, nil
}

// none says whether there has never been a database at path, as far as its directory tells, and refuses one that was lost.
func none(path string) (bool, error) {
	const back = "Put a copy back: sudo upkeep-server restore FILE"
	fi, err := os.Stat(path)
	switch {
	case err == nil && fi.Size() > 0:
		return false, nil
	case err == nil:
		return false, fmt.Errorf("the database %s is empty, 0 bytes: what it had is lost, and the Upkeep server does not start as a new one. %s. "+
			"If this server has never run before, delete the file", path, back)
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	all, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	var left []string
	for _, f := range all { // its log, what a restore kept or left, and what a backup that was killed left
		copying, _ := filepath.Match("backup-*.tmp", f.Name())
		if copying || strings.HasPrefix(f.Name(), filepath.Base(path)) {
			left = append(left, f.Name())
		}
	}
	if len(left) == 0 {
		return true, nil
	}
	return false, fmt.Errorf("the database %s is not there, and what one leaves is: %s. So it was lost, and the Upkeep server does not start as a new "+
		"one. %s. One named %s.old-DATE-TIME is what a restore replaced then. For a new, empty database, move those files somewhere else",
		path, strings.Join(left, ", "), back, DBFile)
}

func (st *SQLStore) init() error {
	format := dbFormat
	if _, err := st.db.Exec(`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID`); err != nil {
		return err
	}
	if err := st.db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&format); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	} else if format != dbFormat && format != olderFormat { // before anything in it changes
		return fmt.Errorf("its format is %s, and this Upkeep server knows only %s: it is from another version of the Upkeep server", short(format), dbFormat)
	}
	// Tables that a later version adds are made here too: an older server's database takes them.
	if _, err := st.db.Exec(schema + scheduleSchema + activitySchema + factsSchema + leasesSchema + heldSchema + bornSchema + namesSchema + configsSchema + pairsSchema); err != nil {
		return err
	}
	if err := askedOnce(st.db); err != nil {
		return fmt.Errorf("who asked for each run cannot be noted: %w", err)
	}
	if err := alsoByLooks(st.db); err != nil {
		return fmt.Errorf("the names of those who signed in cannot be compared: %w", err)
	}
	if err := factsByStep(st.db); err != nil {
		return fmt.Errorf("the facts cannot be put by step: %w", err)
	}
	if err := factsPerJob(st.db); err != nil {
		return fmt.Errorf("the facts cannot be put by job: %w", err)
	}
	if err := changesNoted(st.db); err != nil {
		return fmt.Errorf("which runs changed their machine cannot be noted: %w", err)
	}
	if err := turnsNoted(st.db); err != nil {
		return fmt.Errorf("the runs of each schedule's runs cannot be noted: %w", err)
	}
	if err := droppedNoted(st.db); err != nil {
		return fmt.Errorf("what an older server dropped of the activity cannot be noted: %w", err)
	}
	if err := configsNoted(st.db); err != nil {
		return fmt.Errorf("the runs' configs cannot be noted: %w", err)
	}
	if err := passedPerJob(st.db); err != nil {
		return fmt.Errorf("the last run of each job that passed cannot be noted: %w", err)
	}
	if _, err := st.db.Exec(`INSERT INTO meta (key, value) VALUES ('format', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, dbFormat); err != nil {
		return err
	}
	return refusalsHaveResult(st.db)
}

// Close closes the database.
func (st *SQLStore) Close() error { return errors.Join(st.look.Close(), st.db.Close()) }

// Add stores a run's messages from first on, in one transaction, and says up to which number it has all of them. Those
// that it has already are kept as they were; after a gap, nothing is stored. Past maxRunMsgs, it keeps only the run's
// end, and a note in place of the first message that it does not keep. A message that says nothing is counted, and has no row.
func (st *SQLStore) Add(agent, run string, first uint64, msgs []*upkeepv1.RunMsg, config string) (uint64, error) {
	tx, err := st.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var have uint64
	var result string
	err = tx.QueryRow(`SELECT n, result FROM runs WHERE agent = ? AND run = ?`, agent, run).Scan(&have, &result)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if first > have+1 || first-1+uint64(len(msgs)) <= have {
		return have, nil
	}
	if result != "" {
		config = ""
	}
	if have == 0 {
		if _, err := tx.Exec(`INSERT INTO runs (agent, run, n, started) VALUES (?, ?, 0, ?)`, agent, run, msgs[0].GetAtUnixMs()); err != nil {
			return 0, err
		}
	}
	ins, err := tx.Prepare(`INSERT INTO msgs (agent, run, n, at, command, step, text, bad, result, by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	n := have
	var facts newFacts
	var lease newLease
	for _, m := range msgs[have+1-first:] {
		n++
		e, l := m.GetEvent(), m.GetLine()
		if result == "" { // what comes after a run's end is kept, and changes nothing of what the run says
			facts.add(n, m.GetAtUnixMs(), e)
			lease.add(m.GetAtUnixMs(), e.GetLease())
		}
		if saysNothing(m) {
			continue
		}
		if n > maxRunMsgs && !ends(result, e.GetResult()) {
			if n > maxRunMsgs+1 {
				continue
			}
			e, l = &upkeepv1.RunEvent{Text: fmt.Sprintf("the Upkeep server keeps %d messages of a run; of the rest, only its end",
				maxRunMsgs)}, nil
		}
		if _, err := ins.Exec(agent, run, n, m.GetAtUnixMs(), l.GetCommand(), e.GetStep(), e.GetText()+l.GetText(), e.GetBad(),
			e.GetResult(), e.GetBy()); err != nil {
			return 0, err
		}
		if ends(result, e.GetResult()) {
			result = e.GetResult()
			// The first end says the last three: what blocks the agent once the run had ended does not know them.
			if _, err := tx.Exec(`UPDATE runs SET ended = ?, result = ?, unblocks = coalesce(unblocks, ?), changed = coalesce(changed, ?),
				unchanged = coalesce(unchanged, ?) WHERE agent = ? AND run = ?`, m.GetAtUnixMs(), result, e.GetUnblocks() != "", hasChanged(e), saysUnchanged(e),
				agent, run); err != nil {
				return 0, err
			}
			if e.GetUnblocks() == "" && slices.Contains(passes, result) {
				if err := addPassed(tx, agent, run); err != nil {
					return 0, err
				}
			}
		}
	}
	if err := errors.Join(addFacts(tx, agent, run, facts), addLease(tx, agent, run, lease)); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE runs SET n = ?, config = coalesce(config, nullif(?, '')) WHERE agent = ? AND run = ?`, n, config, agent, run); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// ends says whether a message with this result ends a run that has this one so far. A run ends once. Only a machine that does not
// know how its lease ended is blocked for a run that had ended, and that once too.
func ends(was, result string) bool {
	return result != "" && (was == "" || result == "blocked" && was != "blocked")
}

// Unended are the latest runs of an agent that have no end, with how many messages there are of each.
func (st *SQLStore) Unended(agent string, limit int) (map[string]uint64, error) {
	rows, err := st.db.Query(`SELECT run, n FROM runs WHERE agent = ? AND result = '' ORDER BY started DESC LIMIT ?`, agent, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[string]uint64{}
	for rows.Next() {
		var run string
		var n uint64
		if err := rows.Scan(&run, &n); err != nil {
			return nil, err
		}
		open[run] = n
	}
	return open, rows.Err()
}

// JobRuns are the latest runs of an agent's job, or of each of its jobs if job is "", at most each of a job, the latest
// first.
func (st *SQLStore) JobRuns(ctx context.Context, agent, job string, each int) ([]RunInfo, error) {
	sql, args := `SELECT run, started, ended, result FROM (
			SELECT run, started, ended, result, row_number() OVER (PARTITION BY rtrim(run, '0123456789.') ORDER BY started DESC, run) AS i
			FROM runs WHERE agent = ?)
		WHERE i <= ? ORDER BY started DESC, run`, []any{agent, each}
	if job != "" { // by the index runs_of_job, so that it takes as long for an agent with a million runs
		sql, args = `SELECT run, started, ended, result FROM runs WHERE agent = ? AND rtrim(run, '0123456789.') = ? || '-'
			ORDER BY started DESC, run LIMIT ?`, []any{agent, job, each}
	}
	rows, err := st.look.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RunInfo
	for rows.Next() {
		var r RunInfo
		if err := rows.Scan(&r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// LastRuns are the latest run of each of an agent's jobs that ended with one of results, or at all. A run's job is its
// name without the number, and SQLite takes the other columns of a row with max() from the row that has the max.
func (st *SQLStore) LastRuns(agent string, results ...string) ([]RunInfo, error) {
	where, args := "result != ''", []any{agent}
	if len(results) > 0 {
		where = "result IN (?" + strings.Repeat(", ?", len(results)-1) + ")"
		for _, r := range results {
			args = append(args, r)
		}
	}
	rows, err := st.look.Query(`SELECT run, max(started), ended, result FROM runs WHERE agent = ? AND `+where+`
		GROUP BY rtrim(run, '0123456789.')`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RunInfo
	for rows.Next() {
		var r RunInfo
		if err := rows.Scan(&r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// hasChanged says whether a run that ended with e may have changed the machine: as its agent says, or for an older one by how it ended. That one
// says "reboot pending" also of a run that had nothing to do, and then only the text tells.
func hasChanged(e *upkeepv1.RunEvent) bool {
	if e.Changed != nil {
		return e.GetChanged()
	}
	return e.GetUnblocks() == "" && (e.GetResult() == "succeeded" || e.GetResult() == "blocked" ||
		e.GetResult() == "reboot pending" && !strings.Contains(e.GetText(), idled))
}

const idled = "exit code 11 (nothing to do); a reboot is still needed: "

// saysUnchanged says whether an agent said with e, a run's end, that the run did not change the machine. An end that does not say, as of an
// agent that cannot tell, is not one: hasChanged takes it by its result, which is too little to leave a schedule free (decision 92).
func saysUnchanged(e *upkeepv1.RunEvent) bool { return e.Changed != nil && !e.GetChanged() }

// changesNoted notes unblocks and changed for the runs that an older server stored, also between two starts of this one, by what their
// messages say. Their unchanged stays empty: nothing that was kept says whether the agent said so.
func changesNoted(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, column := range []string{"unblocks", "changed", "unchanged"} {
		var there bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('runs') WHERE name = ?)`, column).Scan(&there); err != nil {
			return err
		}
		if !there {
			if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN ` + column + ` INTEGER`); err != nil {
				return err
			}
		}
	}
	const says = `EXISTS (SELECT 1 FROM msgs AS m WHERE m.agent = runs.agent AND m.run = runs.run AND `
	if _, err := tx.Exec(`UPDATE runs SET unblocks = ` + says + `m.n = 1 AND m.text LIKE 'started, to unblock the agent, %') WHERE unblocks IS NULL AND result != ''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE runs SET changed = NOT unblocks AND (result IN ('succeeded', 'blocked') OR result = 'reboot pending' AND NOT `+
		says+`m.result = 'reboot pending' AND instr(m.text, ?1))) WHERE changed IS NULL AND result != ''`, idled); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *SQLStore) LastChange(agent string, jobs []string) (change, idle *RunInfo, err error) {
	args := []any{agent}
	for _, j := range jobs {
		args = append(args, j+"-")
	}
	for _, which := range []string{`changed = 1 OR ` + idles, `changed = 1`} {
		r := &RunInfo{}
		var changed bool
		err := st.look.QueryRow(`SELECT run, started, ended, result, changed FROM runs WHERE agent = ? AND rtrim(run, '0123456789.') IN (`+marks(len(jobs))+`)
			AND (`+which+`) ORDER BY started DESC, run LIMIT 1`, args...).Scan(&r.Run, &r.Started, &r.Ended, &r.Result, &changed)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, idle, nil
		case err != nil:
			return nil, nil, err
		case changed:
			return r, idle, nil
		}
		idle = r
	}
	return nil, idle, nil
}

// idles are the runs that passed and had nothing to change.
const idles = `changed = 0 AND unblocks = 0 AND result IN ('succeeded', 'nothing to do', 'reboot pending')`

func (st *SQLStore) Newest(agent, job string, results ...string) (*RunInfo, error) {
	as := `result != ''`
	if len(results) > 0 {
		as = `result IN (` + marks(len(results)) + `)`
	}
	r := &RunInfo{}
	err := st.look.QueryRow(`SELECT run, started, ended, result FROM runs WHERE agent = ? AND rtrim(run, '0123456789.') = ? AND unblocks IS NOT 1 AND `+as+`
		ORDER BY started DESC, run LIMIT 1`, slices.Concat([]any{agent, job + "-"}, anys(results))...).Scan(&r.Run, &r.Started, &r.Ended, &r.Result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// Run is what the store knows of a run, and whether it has it.
func (st *SQLStore) Run(agent, run string) (RunInfo, bool, error) {
	r := RunInfo{Run: run}
	err := st.db.QueryRow(`SELECT started, ended, result, n, unchanged IS 1 FROM runs WHERE agent = ? AND run = ?`, agent, run).Scan(&r.Started, &r.Ended,
		&r.Result, &r.n, &r.unchanged)
	if errors.Is(err, sql.ErrNoRows) {
		return RunInfo{}, false, nil
	}
	return r, err == nil, err
}

// Messages are at most limit of a run's messages that the store has, from number from on.
func (st *SQLStore) Messages(agent, run string, from uint64, limit int) ([]Numbered, error) {
	rows, err := st.db.Query(`SELECT n, at, command, step, text, bad, result, by FROM msgs WHERE agent = ? AND run = ? AND n >= ?
		ORDER BY n LIMIT ?`, agent, run, from, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Numbered
	for rows.Next() {
		var n uint64
		var at int64
		var command int32
		var step, text, result, by string
		var bad bool
		if err := rows.Scan(&n, &at, &command, &step, &text, &bad, &result, &by); err != nil {
			return nil, err
		}
		m := &upkeepv1.RunMsg{AtUnixMs: at}
		if command > 0 {
			m.Msg = &upkeepv1.RunMsg_Line{Line: &upkeepv1.OutputLine{Command: command, Text: text}}
		} else {
			m.Msg = &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Step: step, Text: text, Bad: bad, Result: result, By: by}}
		}
		all = append(all, Numbered{n, m})
	}
	return all, rows.Err()
}
