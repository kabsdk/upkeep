package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// A machine that was rebuilt, or restored from a backup, may give a new run the name that an older one has: its agent counts
// from what is on its disk. When a run began tells them apart (decision 52). The older one keeps all that the server has of
// it, under a name of its own: patch-1.1, and the next patch-1.2.

const bornSchema = `
CREATE TABLE IF NOT EXISTS born (
	agent TEXT NOT NULL,
	run   TEXT NOT NULL,
	at    INTEGER NOT NULL, -- when it began, as the agent said: runs.started may be the server's time
	seen  INTEGER NOT NULL, -- when the server first heard of it, by its own clock
	PRIMARY KEY (agent, run)
) WITHOUT ROWID;
`

// runTables are those that have an agent's run in their key, or name it. job_passed does too, and outlives its run: what that made old stays old.
var runTables = []string{"runs", "msgs", "facts", "job_facts", "leases", "born", "asked"}

// aside is the name of the n-th run that another took the name of.
func aside(run string, n int) string { return fmt.Sprintf("%s.%d", run, n) }

// Born notes that an agent's run began at at, by the agent's clock, and that the server hears it now. If the server has a run of
// that name that began at another time, it is another run: it gets a name of its own, which Born returns. Of an answer to a
// request that is not sure: the first message of the run that it names may have come before it, with a later time.
func (st *SQLStore) Born(agent, run string, at, now int64, sure, may bool) (old string, err error) {
	tx, err := st.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var was int64
	var has bool
	// The server had runs before it noted when they were born. Then only the time that it shows is known.
	if err := tx.QueryRow(`SELECT coalesce((SELECT at FROM born WHERE agent = ?1 AND run = ?2), (SELECT started FROM runs WHERE agent = ?1 AND run = ?2), 0),
		EXISTS (SELECT 1 FROM runs WHERE agent = ?1 AND run = ?2)`, agent, run).Scan(&was, &has); err != nil {
		return "", err
	}
	if was == at || has && !sure && was > at {
		return "", nil
	}
	if has {
		if !may {
			return "", errAsides
		}
		if old, err = setAside(tx, agent, run, now); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(`INSERT INTO born (agent, run, at, seen) VALUES (?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET at = excluded.at, seen = excluded.seen`, agent, run, at, now); err != nil {
		return "", err
	}
	return old, tx.Commit()
}

// Restored says whether messages that an agent sends again are not those that the server has: a machine that was restored from
// a backup in the middle of a run goes on from there in another way. Then what the server has gets another name, which Restored
// returns, and the server has nothing of this run, so that the agent sends all of it. Only what the messages say is compared:
// the server may have changed their times (see tidy).
func (st *SQLStore) Restored(agent, run string, first uint64, msgs []*upkeepv1.RunMsg, now int64, may bool) (old string, err error) {
	tx, err := st.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if other, err := differ(tx, agent, run, first, msgs); err != nil || !other {
		return "", err
	}
	if !may {
		return "", errAsides
	}
	if old, err = setAside(tx, agent, run, now+1); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO born (agent, run, at, seen) SELECT agent, ?, at, seen FROM born WHERE agent = ? AND run = ?`, run, agent, old); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO asked (agent, run, by, at) SELECT agent, ?, by, at FROM asked WHERE agent = ? AND run = ?`, run, agent, old); err != nil {
		return "", err
	}
	return old, tx.Commit()
}

// asideOf is a run that the store has under a turn's run's name, or under one that it got when another took that.
type asideOf struct {
	run, result string
	at, seen    int64 // when it began by the agent's clock, and when the server first heard of it by its own; 0 if it is not known
}

// followed picks a turn's run out of those. Which one it is, says when it began. If the name's run began later than the agent
// said, it is the turn's all the same if the server first heard of it after it had asked: its first messages were lost. Else it is
// an older one, of before the machine was rebuilt with a clock that is behind, and the turn's own has not sent anything yet.
func followed(t Turn, all []asideOf) (Turn, string) {
	var is *asideOf
	for i := range all {
		r := &all[i]
		switch named := r.run == t.Run; {
		case named && (t.Born == 0 || r.at == 0 || r.at == t.Born):
			return t, r.result
		case !named && t.Born != 0 && r.at == t.Born, named && r.at > t.Born && r.seen >= t.Started && is == nil:
			is = r
		}
	}
	if is == nil {
		return t, ""
	}
	t.Run = is.run
	return t, is.result
}

// Follow finds a turn's run, whatever it is called by now.
func (st *SQLStore) Follow(t Turn) (Turn, string, error) { return follow(st.db, t) }

func follow(db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, t Turn) (Turn, string, error) {
	// One that the server knows of and has no message of yet, or none any more, goes on too.
	rows, err := db.Query(`SELECT r.run, r.result, coalesce(b.at, 0), coalesce(b.seen, 0) FROM runs AS r LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run
		WHERE r.agent = ?1 AND (r.run = ?2 OR r.run > ?2 || '.' AND r.run < ?2 || '/')
		UNION ALL SELECT run, '', at, seen FROM born WHERE agent = ?1 AND run = ?2 AND NOT EXISTS (SELECT 1 FROM runs WHERE agent = ?1 AND run = ?2)`, t.Agent, t.Run)
	if err != nil {
		return t, "", err
	}
	defer rows.Close()
	var all []asideOf
	for rows.Next() {
		var r asideOf
		if err := rows.Scan(&r.run, &r.result, &r.at, &r.seen); err != nil {
			return t, "", err
		}
		all = append(all, r)
	}
	now, result := followed(t, all)
	return now, result, rows.Err()
}

// BornAt is when a run began, by the agent's clock.
func (st *SQLStore) BornAt(agent, run string) (at int64, err error) {
	err = st.db.QueryRow(`SELECT coalesce((SELECT at FROM born WHERE agent = ? AND run = ?), 0)`, agent, run).Scan(&at)
	return at, err
}

// setAside gives what the server has of a run a name of its own, as another run has taken its name. What names it from before the
// server heard of that, by the server's clock, goes with it: the feed, and the schedules' runs that have ended.
func setAside(tx *sql.Tx, agent, run string, since int64) (string, error) {
	var n int
	if err := tx.QueryRow(`SELECT coalesce(max(CAST(substr(run, length(?2) + 2) AS INTEGER)), 0) FROM runs
		WHERE agent = ?1 AND run > ?2 || '.' AND run < ?2 || '/'`, agent, run).Scan(&n); err != nil {
		return "", err
	}
	old := aside(run, n+1)
	for _, table := range append([]string{"job_passed"}, runTables...) {
		if _, err := tx.Exec(`UPDATE `+table+` SET run = ? WHERE agent = ? AND run = ?`, old, agent, run); err != nil {
			return "", err
		}
	}
	// One that never ended does not any more: the machine has forgotten it.
	if _, err := tx.Exec(`INSERT INTO msgs (agent, run, n, at, text, bad, result) SELECT agent, run, n + 1,
		coalesce((SELECT max(at) FROM msgs WHERE agent = ?1 AND run = ?2), started), ?3, 1, ?4 FROM runs WHERE agent = ?1 AND run = ?2 AND result = ''`,
		agent, old, "its end never came: the machine was rebuilt or restored from a backup, and began another "+run, resultForgotten); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE runs SET n = n + 1, result = ?3, ended = (SELECT max(at) FROM msgs WHERE agent = ?1 AND run = ?2)
		WHERE agent = ?1 AND run = ?2 AND result = ''`, agent, old, resultForgotten); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE activity SET entry = json_set(entry, '$.run', ?) WHERE agent = ? AND at < ? AND json_extract(entry, '$.run') = ?`,
		old, agent, since, run); err != nil {
		return "", err
	}
	rows, err := tx.Query(`SELECT run FROM schedule_runs WHERE ended != 0 AND ended < ? AND instr(run, ?) > 0`, since, `"run":"`+run+`"`)
	if err != nil {
		return "", err
	}
	runs, err := schedRunsOf(rows)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		for i := range r.Agents {
			if t := &r.Agents[i]; t.Agent == agent && t.Run == run {
				t.Run = old
			}
		}
		data, err := json.Marshal(r)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(`UPDATE schedule_runs SET run = ? WHERE schedule = ? AND n = ?`, string(data), r.Schedule, r.N); err != nil {
			return "", err
		}
	}
	return old, nil
}

// resultForgotten is the result of a run that had not ended when another took its name.
const resultForgotten = "lost"

// differ says whether the server has other messages with these numbers. Its own note in place of what it does not keep is not one.
func differ(tx *sql.Tx, agent, run string, first uint64, msgs []*upkeepv1.RunMsg) (bool, error) {
	rows, err := tx.Query(`SELECT n, command, step, text FROM msgs WHERE agent = ? AND run = ? AND n >= ? AND n < ? AND n <= ?`, agent, run, first,
		first+uint64(len(msgs)), maxRunMsgs)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n uint64
		var command int32
		var step, text string
		if err := rows.Scan(&n, &command, &step, &text); err != nil {
			return false, err
		}
		if noteOfNotKept(command, step, text) {
			continue
		}
		e, l := msgs[n-first].GetEvent(), msgs[n-first].GetLine()
		if command != l.GetCommand() || step != e.GetStep() || text != e.GetText()+l.GetText() {
			return true, nil
		}
	}
	return false, rows.Err()
}

// keepRuns is how long the server keeps runs and their output. It picks those that go oldAtOnce at a time, as that reads all of the
// runs, and deletes goneAtOnce in one go, so that nobody waits long for the database.
const (
	keepRuns   = 365 * 24 * time.Hour
	oldAtOnce  = 10_000
	goneAtOnce = 20
)

// Old are the runs that Forget may delete, at most limit: those that the server first heard of before before. Never the last run
// of one of the maxJobs jobs of an agent that ran last, as many as a config has, nor the last that may have changed the machine, nor the last
// success, as the page says when they were, nor one that reported the latest value of a fact of its job, nor any of the year before the newest run: a
// server whose clock is years ahead would delete all of them.
func (st *SQLStore) Old(before int64, limit int) (old [][2]string, err error) {
	rows, err := st.look.Query(`SELECT agent, run FROM (SELECT *, dense_rank() OVER (PARTITION BY agent ORDER BY last DESC, job) AS nth,
			row_number() OVER (PARTITION BY agent, job ORDER BY seen DESC, started DESC, run) AS i,
			row_number() OVER (PARTITION BY agent, job, changed ORDER BY seen DESC, started DESC, run) AS i_changed,
			row_number() OVER (PARTITION BY agent, job, success ORDER BY seen DESC, started DESC, run) AS i_success FROM (
			SELECT r.agent, r.run, r.started, rtrim(r.run, '0123456789.') AS job, coalesce(b.seen, r.started) AS seen,
			r.changed IS 1 AS changed, r.unblocks IS NOT 1 AND r.result IN ('succeeded', 'nothing to do') AS success,
			max(coalesce(b.seen, r.started)) OVER (PARTITION BY r.agent, rtrim(r.run, '0123456789.')) AS last, max(r.started) OVER () AS newest
			FROM runs AS r LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run)) AS r
		WHERE seen < ?1 AND (i > 1 AND NOT (changed AND i_changed = 1) AND NOT (success AND i_success = 1) OR nth > ?4) AND seen < newest - ?2
			AND NOT EXISTS (SELECT 1 FROM job_facts AS f WHERE f.agent = r.agent AND f.run = r.run)
		ORDER BY seen LIMIT ?3`, before, keepRuns.Milliseconds(), limit, maxJobs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			return nil, err
		}
		old = append(old, k)
	}
	return old, rows.Err()
}

// Forget deletes these runs that Old found, with all that the server has of them. Not one that is new: another run may have
// taken the old one's name since.
func (st *SQLStore) Forget(before int64, runs [][2]string) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, k := range runs {
		var old bool
		if err := tx.QueryRow(`SELECT coalesce((SELECT seen FROM born WHERE agent = ?1 AND run = ?2), (SELECT started FROM runs WHERE agent = ?1 AND run = ?2), 0) < ?3`,
			k[0], k[1], before).Scan(&old); err != nil {
			return err
		}
		if !old {
			continue
		}
		for _, table := range runTables {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE agent = ? AND run = ?`, k[0], k[1]); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// forgetDaily deletes old runs an hour after the server's start, and once a day from then on.
func (s *Server) forgetDaily(ctx context.Context) {
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.forget(ctx)
			t.Reset(24 * time.Hour)
		}
	}
}

// forget deletes the runs that are older than keepRuns.
func (s *Server) forget(ctx context.Context) {
	n := 0
	before := s.now().Add(-keepRuns).UnixMilli()
	err := func() error {
		for {
			old, err := s.store.Old(before, oldAtOnce)
			if err != nil {
				return err
			}
			for some := range slices.Chunk(old, goneAtOnce) {
				if ctx.Err() != nil {
					return nil
				}
				if err := s.store.Forget(before, some); err != nil {
					return err
				}
				n += len(some)
			}
			if len(old) < oldAtOnce {
				return errors.Join(s.store.ForgetVersions(before), s.store.ForgetEntries(before))
			}
		}
	}()
	if err != nil {
		s.log.Warn("cannot delete old runs; it tries again tomorrow", "error", err)
	}
	if n > 0 {
		s.log.Info(fmt.Sprintf("deleted %d runs that began more than a year ago", n), "runs", n)
	}
}

func (m *memoryStore) Born(agent, run string, at, now int64, sure, may bool) (old string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{agent, run}
	was := m.when[k]
	msgs := m.runs[k]
	if was == 0 && len(msgs) > 0 {
		was = msgs[0].GetAtUnixMs()
	}
	if len(msgs) > 0 && !sure && was > at {
		return "", nil
	}
	if len(msgs) > 0 && was != at {
		if !may {
			return "", errAsides
		}
		for n := 1; ; n++ {
			if old = aside(run, n); m.runs[[2]string{agent, old}] == nil {
				break
			}
		}
		m.runs[[2]string{agent, old}] = msgs
		delete(m.runs, k)
		m.asked[[2]string{agent, old}] = m.asked[k]
		delete(m.asked, k)
		m.ranWith[[2]string{agent, old}] = m.ranWith[k]
		delete(m.ranWith, k)
		m.turns[[2]string{agent, old}] = m.turns[k]
		delete(m.turns, k)
		m.under[[2]string{agent, old}] = m.under[k]
		delete(m.under, k)
		m.when[[2]string{agent, old}] = was
	}
	if was != at || len(msgs) == 0 {
		m.seen[k] = now
	}
	m.when[k] = at
	return old, nil
}

func (m *memoryStore) Restored(string, string, uint64, []*upkeepv1.RunMsg, int64, bool) (string, error) {
	return "", nil
}

func (m *memoryStore) Follow(t Turn) (Turn, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []asideOf
	for k, msgs := range m.runs {
		if k[0] == t.Agent && (k[1] == t.Run || strings.HasPrefix(k[1], t.Run+".")) && len(msgs) > 0 {
			all = append(all, asideOf{k[1], info(k[1], msgs).Result, m.when[k], m.seen[k]})
		}
	}
	if k := [2]string{t.Agent, t.Run}; len(m.runs[k]) == 0 && m.when[k] != 0 {
		all = append(all, asideOf{run: t.Run, at: m.when[k], seen: m.seen[k]})
	}
	now, result := followed(t, all)
	return now, result, nil
}

func (m *memoryStore) BornAt(agent, run string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.when[[2]string{agent, run}], nil
}

func (m *memoryStore) Old(int64, int) ([][2]string, error) { return nil, nil }

func (m *memoryStore) Forget(int64, [][2]string) error { return nil }

// asidesAnHour is how many runs of an agent the server puts aside in an hour. Each goes through all of the feed, and an agent that
// somebody has broken into can say as often as it likes that it was rebuilt.
const asidesAnHour = 20

// errAsides is for a run that would have to put another aside when that may not be. A run whose name is free is taken all the same: a
// machine that was rebuilt, and has a job every minute, has others too.
var errAsides = errors.New("the Upkeep server has another run of that name, and has put aside as many of this agent's as it does within an hour")

// born notes when an agent's run began, by its first message or, not sure, by an answer that names it.
func (s *Server) born(agent, run string, at int64, sure bool) error {
	return s.putAside(agent, run, func(may bool) (string, error) { return s.store.Born(agent, run, at, s.now().UnixMilli(), sure, may) })
}

// putAside does what may give an older run of that name another one, and says so in the log and the feed.
func (s *Server) putAside(agent, run string, do func(may bool) (old string, err error)) error {
	s.mu.Lock()
	n := s.asides[agent]
	if s.now().Sub(n.since) >= time.Hour {
		n = noted{since: s.now()}
	}
	s.mu.Unlock()
	old, err := do(n.n < asidesAnHour)
	if errors.Is(err, errAsides) {
		return fmt.Errorf("the agent began %d runs within an hour under names that older ones have, so the Upkeep server takes no other one of that kind for a while", n.n)
	}
	if old == "" {
		return err
	}
	n.n++
	s.mu.Lock()
	s.asides[agent] = n
	s.mu.Unlock()
	s.log.Warn(fmt.Sprintf("%s has another %s now: the machine was rebuilt or restored, and counts again. The older run is now %s", agent, run, old),
		"agent", agent, "run", run, "older", old)
	s.noteConnection(Entry{Agent: agent, Run: old, Text: "it was rebuilt or restored, and counts its runs again: the older " + run + " is now " + old})
	return err
}
