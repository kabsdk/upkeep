package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// The schedules' part of the store (decision 44): every revision of the document, with who made it, when and why; each
// schedule's pause, block and run count; its runs; and what each agent last said of its config.

// keptRuns is how many runs of a schedule the store keeps: the older ones go as a new one ends.
const keptRuns = 1000

const scheduleSchema = `
CREATE TABLE IF NOT EXISTS schedule_changes (
	revision INTEGER PRIMARY KEY,
	at       INTEGER NOT NULL,
	by       TEXT NOT NULL,
	reason   TEXT NOT NULL,
	what     TEXT NOT NULL, -- JSON: a line for each change
	doc      TEXT NOT NULL  -- JSON: the schedules as this revision has them
);
CREATE TABLE IF NOT EXISTS schedule_states (name TEXT PRIMARY KEY, state TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS schedule_runs (
	schedule TEXT NOT NULL,
	n        INTEGER NOT NULL,
	ended    INTEGER NOT NULL DEFAULT 0,
	run      TEXT NOT NULL, -- JSON
	PRIMARY KEY (schedule, n)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS agent_configs (agent TEXT PRIMARY KEY, config TEXT NOT NULL) WITHOUT ROWID;
`

// LoadSchedules reads the latest document, each schedule's state, and the runs that had not ended.
func (st *SQLStore) LoadSchedules() (Document, map[string]*schedState, []*SchedRun, error) {
	doc := Document{Schedules: []Schedule{}}
	var data string
	err := st.db.QueryRow(`SELECT revision, doc FROM schedule_changes ORDER BY revision DESC LIMIT 1`).Scan(&doc.Revision, &data)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return doc, nil, nil, err
	default:
		into := any(&doc.Schedules)
		var both keptDocument
		if strings.HasPrefix(data, "{") {
			into = &both
		}
		if err := strictly(data, into); err != nil {
			return doc, nil, nil, fmt.Errorf("the schedules of revision %d: %w", doc.Revision, err)
		}
		if into == any(&both) {
			if doc.Schedules, doc.Freezes = both.Schedules, both.Freezes; doc.Schedules == nil {
				return doc, nil, nil, fmt.Errorf("the schedules of revision %d are not there", doc.Revision)
			}
		}
	}
	for i, f := range doc.Freezes {
		if wrong := f.form(); wrong != "" {
			return doc, nil, nil, fmt.Errorf("freeze %d of revision %d: %s", i+1, doc.Revision, wrong)
		}
	}
	for _, sc := range doc.Schedules { // a change was checked when it was made, and the file may be damaged or changed since
		if wrong := sc.form(1, nil); len(wrong) > 0 {
			return doc, nil, nil, fmt.Errorf("schedule %s of revision %d: %s", short(sc.Name), doc.Revision, wrong[0])
		}
	}
	states, err := st.states()
	if err != nil {
		return doc, nil, nil, err
	}
	going, err := st.schedRuns(`SELECT run FROM schedule_runs WHERE ended = 0 ORDER BY schedule, n`)
	return doc, states, going, err
}

// states is what the store has of each schedule: its pause, its block and its run count.
func (st *SQLStore) states() (map[string]*schedState, error) {
	rows, err := st.db.Query(`SELECT name, state FROM schedule_states`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]*schedState{}
	for rows.Next() {
		var name, data string
		s := &schedState{}
		if err := rows.Scan(&name, &data); err != nil {
			return nil, err
		}
		if err := strictly(data, s); err != nil {
			return nil, fmt.Errorf("the state of schedule %s: %w", short(name), err)
		}
		states[name] = s
	}
	return states, rows.Err()
}

// strictly reads JSON that says who or what is held back, or what runs when. A key that this version does not know may be a newer one's
// that matters, so it is an error, and so is a row that says nothing.
func strictly(data string, v any) error {
	d := json.NewDecoder(strings.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() || strings.TrimSpace(data) == "null" {
		return errors.New("it is not what this version of the Upkeep server writes")
	}
	return nil
}

// keptDocument is how the document is kept while it has a freeze. Without one it is the list of schedules alone, as an older server
// writes it. That one cannot read this, so it does not start, rather than start what is held back (decision 53).
type keptDocument struct {
	Schedules []Schedule `json:"schedules"`
	Freezes   []Freeze   `json:"freezes"`
}

func (d Document) kept() (string, error) {
	var v any = d.Schedules
	if len(d.Freezes) > 0 {
		v = keptDocument{d.Schedules, d.Freezes}
	}
	b, err := json.Marshal(v)
	return string(b), err
}

// SaveDocument keeps a new revision of the document, the change that made it, and what that did to the schedules' states: all or nothing.
func (st *SQLStore) SaveDocument(d Document, c Change, states map[string]*schedState) error {
	doc, err := d.kept()
	if err != nil {
		return err
	}
	what, err := json.Marshal(c.What)
	if err != nil {
		return err
	}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO schedule_changes (revision, at, by, reason, what, doc) VALUES (?, ?, ?, ?, ?, ?)`, d.Revision, c.At,
		c.By, c.Reason, string(what), doc)
	for name, s := range states {
		if err == nil {
			err = saveState(tx, name, s)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Changes are the changes of the document after a place, the latest first, at most limit.
func (st *SQLStore) Changes(ctx context.Context, after place, limit int) ([]Change, error) {
	p := after.in(inChanges)
	rows, err := st.db.QueryContext(ctx, `SELECT revision, at, by, reason, what FROM schedule_changes WHERE (at, revision) < (?, ?)
		ORDER BY at DESC, revision DESC LIMIT ?`, p.at, p.id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []Change{}
	for rows.Next() {
		var c Change
		var what string
		if err := rows.Scan(&c.Revision, &c.At, &c.By, &c.Reason, &what); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(what), &c.What); err != nil {
			return nil, err
		}
		all = append(all, c)
	}
	return all, rows.Err()
}

// SaveState keeps a schedule's state.
func (st *SQLStore) SaveState(name string, s *schedState) error { return saveState(st.db, name, s) }

// execer is the database, or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func saveState(db execer, name string, s *schedState) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO schedule_states (name, state) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET state = excluded.state`,
		name, string(data))
	return err
}

// SaveRun keeps a schedule's run as it is now. Once it has ended, the schedule's oldest runs past keptRuns go.
func (st *SQLStore) SaveRun(r *SchedRun) error { return st.saveRun(nil, r) }

// BeginRun keeps a schedule's new run and the state that counts it, in one transaction: with only one of them, a server that
// stops right then would forget a start, or make it twice.
func (st *SQLStore) BeginRun(s *schedState, r *SchedRun) error { return st.saveRun(s, r) }

func (st *SQLStore) saveRun(s *schedState, r *SchedRun) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.Ended != 0 { // a machine that was rebuilt since its turn may have given its run's name to another one
		if r, err = r.followed(func(t Turn) (Turn, string, error) { return follow(tx, t) }); err != nil {
			return err
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if s != nil {
		if err := saveState(tx, r.Schedule, s); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO schedule_runs (schedule, n, ended, run) VALUES (?, ?, ?, ?)
		ON CONFLICT (schedule, n) DO UPDATE SET ended = excluded.ended, run = excluded.run`, r.Schedule, r.N, r.Ended, string(data)); err != nil {
		return err
	}
	if r.Ended != 0 {
		for _, t := range r.Agents {
			if _, err := tx.Exec(`UPDATE runs SET schedule = ?1, turn_of = ?2 WHERE agent = ?3 AND run = ?4 AND `+askedBy("?1"), r.Schedule, r.N, t.Agent, t.Run); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM schedule_runs WHERE schedule = ? AND n <= ? AND ended != 0`, r.Schedule, r.N-keptRuns); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// askedBy is the condition that the server asked for a run for a schedule. A turn's name alone does not say it: another run may have taken that,
// or an agent may have answered with an older one that a person asked for.
func askedBy(schedule string) string {
	return `EXISTS (SELECT 1 FROM asked AS q WHERE q.agent = runs.agent AND q.run = runs.run
		AND q.at = coalesce((SELECT b.at FROM born AS b WHERE b.agent = runs.agent AND b.run = runs.run), runs.started)
		AND substr(q.by, 1, length('schedule ' || ` + schedule + `) + 1) IN ('schedule ' || ` + schedule + `, 'schedule ' || ` + schedule + ` || ','))`
}

// followed is the schedule's run with each turn's run by the name that it has now.
func (r *SchedRun) followed(follow func(Turn) (Turn, string, error)) (*SchedRun, error) {
	now := *r
	now.Agents = slices.Clone(r.Agents)
	for i, t := range now.Agents {
		if t.Run == "" {
			continue
		}
		t, _, err := follow(t)
		if err != nil {
			return nil, err
		}
		now.Agents[i].Run = t.Run
	}
	return &now, nil
}

// runsUnder puts the runs that passed in a schedule's run under its entry in the feed. more is a condition on that entry, e.
func runsUnder(more string) string {
	return `UPDATE runs SET under = 1 FROM (SELECT json_extract(a.value, '$.agent') AS agent, json_extract(a.value, '$.run') AS run, s.schedule
	FROM activity AS e JOIN schedule_runs AS s ON s.schedule = json_extract(e.entry, '$.schedule') AND s.n = json_extract(e.entry, '$.n'), json_each(s.run, '$.agents') AS a
	WHERE e.agent = '' AND e.kind = '` + actRun + `' AND json_extract(a.value, '$.state') IN ` + good + more + `) AS t
	WHERE runs.agent = t.agent AND runs.run = t.run AND ` + askedBy("t.schedule")
}

// turnsNoted gives the runs of an older server's database their place in the schedules' runs, also of one that 0.1.0 has opened since, which has
// an index of its own (droppedNoted).
func turnsNoted(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var there, older bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('runs') WHERE name = 'turn_of'), EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'activity_kind')`).Scan(&there, &older); err != nil {
		return err
	}
	if !there {
		if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN schedule TEXT; ALTER TABLE runs ADD COLUMN turn_of INTEGER; ALTER TABLE runs ADD COLUMN under INTEGER`); err != nil {
			return err
		}
	}
	if !there || older {
		for _, q := range []string{`UPDATE runs SET schedule = t.schedule, turn_of = t.n FROM (SELECT json_extract(a.value, '$.agent') AS agent, json_extract(a.value, '$.run') AS run,
				s.schedule, s.n FROM schedule_runs AS s, json_each(s.run, '$.agents') AS a WHERE s.ended != 0) AS t WHERE runs.agent = t.agent AND runs.run = t.run AND ` + askedBy("t.schedule"),
			runsUnder("")} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS runs_apart ON runs (` + runEnd + ` DESC, agent, run) WHERE ` + apart); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *SQLStore) TurnOf(agent, run string) (*TurnOf, error) {
	var of TurnOf
	err := st.look.QueryRow(`SELECT schedule, turn_of FROM runs WHERE agent = ? AND run = ? AND turn_of IS NOT NULL`, agent, run).Scan(&of.Schedule, &of.N)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &of, err
}

// SchedRuns are a schedule's runs before one of them, or all if before is 0, the latest first, at most limit.
func (st *SQLStore) SchedRuns(name string, before int64, limit int) ([]*SchedRun, error) {
	return st.schedRuns(`SELECT run FROM schedule_runs WHERE schedule = ?1 AND (?2 = 0 OR n < ?2) ORDER BY n DESC LIMIT ?3`, name, before, limit)
}

// SchedRun is one of a schedule's runs, or nil.
func (st *SQLStore) SchedRun(name string, n int64) (*SchedRun, error) {
	return first(st.schedRuns(`SELECT run FROM schedule_runs WHERE schedule = ? AND n = ?`, name, n))
}

// LastSchedRun is the latest of a schedule's runs that has ended, or nil.
func (st *SQLStore) LastSchedRun(name string) (*SchedRun, error) {
	return first(st.schedRuns(`SELECT run FROM schedule_runs WHERE schedule = ? AND ended != 0 ORDER BY n DESC LIMIT 1`, name))
}

func first(runs []*SchedRun, err error) (*SchedRun, error) {
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return runs[0], nil
}

func (st *SQLStore) schedRuns(query string, args ...any) ([]*SchedRun, error) {
	rows, err := st.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return schedRunsOf(rows)
}

// schedRunsOf reads the runs of a query for them, and closes it.
func schedRunsOf(rows *sql.Rows) ([]*SchedRun, error) {
	defer rows.Close()
	all := []*SchedRun{}
	for rows.Next() {
		var data string
		r := &SchedRun{}
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), r); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// SaveConfig keeps what an agent last said of its config; nil forgets it.
func (st *SQLStore) SaveConfig(agent string, c *AgentConfig) error {
	if c == nil {
		_, err := st.db.Exec(`DELETE FROM agent_configs WHERE agent = ?`, agent)
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = st.db.Exec(`INSERT INTO agent_configs (agent, config) VALUES (?, ?) ON CONFLICT (agent) DO UPDATE SET config = excluded.config`,
		agent, string(data))
	return err
}

// Configs are what each agent last said of its config.
func (st *SQLStore) Configs() (map[string]*AgentConfig, error) {
	rows, err := st.db.Query(`SELECT agent, config FROM agent_configs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]*AgentConfig{}
	for rows.Next() {
		var agent, data string
		c := &AgentConfig{}
		if err := rows.Scan(&agent, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), c); err != nil {
			return nil, err
		}
		c.BootTimeout = min(c.BootTimeout, Duration(agentconfig.MaxBootTimeout)) // a server up to 0.2.0 kept what the agent said
		all[agent] = c
	}
	return all, rows.Err()
}

// memorySchedules is the schedules' part of the memory store, for tests. It keeps copies, as the database does.
type memorySchedules struct {
	smu     sync.Mutex
	docs    []Document
	changes []Change
	states  map[string][]byte
	sruns   map[string][]byte // by schedule and number
	configs map[string][]byte
	entries []Entry
	held    map[string]Held
	pairs   map[string][]Pair
}

func copyOf[T any](v T) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (m *memorySchedules) LoadSchedules() (Document, map[string]*schedState, []*SchedRun, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	doc := Document{Schedules: []Schedule{}}
	if n := len(m.docs); n > 0 {
		json.Unmarshal(copyOf(m.docs[n-1]), &doc)
	}
	states := map[string]*schedState{}
	for name, b := range m.states {
		s := &schedState{}
		json.Unmarshal(b, s)
		states[name] = s
	}
	var going []*SchedRun
	for _, b := range m.sruns {
		r := &SchedRun{}
		json.Unmarshal(b, r)
		if r.Ended == 0 {
			going = append(going, r)
		}
	}
	return doc, states, going, nil
}

func (m *memorySchedules) SaveDocument(d Document, c Change, states map[string]*schedState) error {
	for name, st := range states {
		m.SaveState(name, st)
	}
	m.smu.Lock()
	defer m.smu.Unlock()
	var dc Document
	json.Unmarshal(copyOf(d), &dc)
	m.docs, m.changes = append(m.docs, dc), append(m.changes, c)
	return nil
}

func (m *memorySchedules) Changes(_ context.Context, after place, limit int) ([]Change, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	all := slices.DeleteFunc(append([]Change{}, m.changes...), func(c Change) bool { return order(after.in(inChanges), c.place()) >= 0 })
	slices.SortFunc(all, func(a, b Change) int { return order(a.place(), b.place()) })
	return all[:min(limit, len(all))], nil
}

func (m *memorySchedules) SaveState(name string, s *schedState) error {
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.states == nil {
		m.states = map[string][]byte{}
	}
	m.states[name] = copyOf(s)
	return nil
}

func (m *memorySchedules) BeginRun(s *schedState, r *SchedRun) error {
	return errors.Join(m.SaveState(r.Schedule, s), m.SaveRun(r)) // neither can fail
}

func (m *memorySchedules) SaveRun(r *SchedRun) error {
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.sruns == nil {
		m.sruns = map[string][]byte{}
	}
	m.sruns[string(copyOf([]any{r.Schedule, r.N}))] = copyOf(r)
	return nil
}

func (m *memorySchedules) SchedRuns(name string, before int64, limit int) ([]*SchedRun, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	all := []*SchedRun{}
	for _, b := range m.sruns {
		r := &SchedRun{}
		json.Unmarshal(b, r)
		if r.Schedule == name && (before == 0 || r.N < before) {
			all = append(all, r)
		}
	}
	slices.SortFunc(all, func(a, b *SchedRun) int { return int(b.N - a.N) })
	return all[:min(limit, len(all))], nil
}

func (m *memorySchedules) SchedRun(name string, n int64) (*SchedRun, error) {
	return m.find(name, func(r *SchedRun) bool { return r.N == n })
}

func (m *memorySchedules) LastSchedRun(name string) (*SchedRun, error) {
	return m.find(name, func(r *SchedRun) bool { return r.Ended != 0 })
}

func (m *memorySchedules) find(name string, ok func(*SchedRun) bool) (*SchedRun, error) {
	all, err := m.SchedRuns(name, 0, math.MaxInt)
	if i := slices.IndexFunc(all, ok); i >= 0 {
		return all[i], nil
	}
	return nil, err
}

func (m *memorySchedules) SaveConfig(agent string, c *AgentConfig) error {
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.configs == nil {
		m.configs = map[string][]byte{}
	}
	if c == nil {
		delete(m.configs, agent)
	} else {
		m.configs[agent] = copyOf(c)
	}
	return nil
}

func (m *memorySchedules) Configs() (map[string]*AgentConfig, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	all := map[string]*AgentConfig{}
	for a, b := range m.configs {
		c := &AgentConfig{}
		json.Unmarshal(b, c)
		c.BootTimeout = min(c.BootTimeout, Duration(agentconfig.MaxBootTimeout))
		all[a] = c
	}
	return all, nil
}
