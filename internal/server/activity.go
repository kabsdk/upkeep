package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The feed of what happened (decision 49): the runs and the changes of the schedules, which the store has anyway, and what
// it keeps for the feed alone: what people asked for, schedules' runs and blocks, and the agents' connections. It is to
// look at. The audit log is the server's journal, which has every action too, and the server decides nothing by the feed.

// The kinds of entries, which the feed can be asked for.
const (
	actPerson     = "person"
	actRun        = "run"
	actConnection = "connection"
	actAlert      = "alert"
)

var actKinds = []string{actPerson, actRun, actConnection, actAlert}

// actStart is an agent's connection in the first startFor of the server, as all of them connect then. Only the agent's own
// feed has it: the feed of all has one entry for all of them.
const (
	actStart = "start"
	startFor = 2 * time.Minute
)

// Entry is one thing that happened.
type Entry struct {
	At       int64  `json:"at"` // Unix milliseconds
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	By       string `json:"by,omitempty"` // who did it, or asked for the run
	Reason   string `json:"reason,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Run      string `json:"run,omitempty"`     // the agent's run, such as patch-15
	Result   string `json:"result,omitempty"`  // how the run ended; none while it goes on. Or refused, if the agent did not start it
	Summary  string `json:"summary,omitempty"` // what the run's scripts say of it
	Schedule string `json:"schedule,omitempty"`
	N        int64  `json:"n,omitempty"` // the schedule's run
	// For an agent that connected again, how long it was away, in milliseconds.
	Away int64 `json:"away,omitempty"`

	id int64 // its number in the store
}

func (e Entry) place() place { return place{at: e.At, of: inEntries, id: e.id} }

// How many entries the feed gives at once. Of all the agents together, it has at most feedOfOne runs and feedOfOne connections of one agent a day,
// so that one does not hide the others'.
const (
	feedLimit = 200
	feedOfOne = 50
)

// The store keeps the entries for as long as the runs, but of each kind at most so many of one agent, and of those that are of none, such as the
// schedules' runs: an agent whose connection comes and goes pushes out only its own.
const (
	keptOfAgent = 5000
	keptOfNone  = 100_000
)

const activitySchema = `
CREATE TABLE IF NOT EXISTS activity (
	id    INTEGER PRIMARY KEY,
	at    INTEGER NOT NULL,
	kind  TEXT NOT NULL,
	agent TEXT NOT NULL,
	entry TEXT NOT NULL -- JSON
);
CREATE TABLE IF NOT EXISTS activity_dropped (
	kind  TEXT NOT NULL,
	agent TEXT NOT NULL,
	at    INTEGER NOT NULL, -- of the latest that the store dropped, as it had more than it keeps
	PRIMARY KEY (kind, agent)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS activity_kinds ON activity (kind, at, id);
CREATE INDEX IF NOT EXISTS activity_of ON activity (agent, kind, at, id);
CREATE INDEX IF NOT EXISTS activity_at ON activity (at, id, kind, agent);
CREATE INDEX IF NOT EXISTS runs_over ON runs (coalesce(nullif(ended, 0), started) DESC, agent, run);
CREATE INDEX IF NOT EXISTS runs_started ON runs (started);
CREATE INDEX IF NOT EXISTS runs_bad_over ON runs (` + runEnd + ` DESC, agent, run) WHERE ` + notPassed + `;
CREATE INDEX IF NOT EXISTS runs_bad_started ON runs (started DESC, agent, run) WHERE ` + notPassed + `;
CREATE INDEX IF NOT EXISTS runs_latest ON runs (agent, started DESC, run);
CREATE INDEX IF NOT EXISTS runs_of_job ON runs (agent, rtrim(run, '0123456789.'), started DESC, run);
CREATE INDEX IF NOT EXISTS msgs_events ON msgs (agent, run, n) WHERE command = 0;
`

// SaveEntry keeps an entry of the feed, and drops the oldest of its kind and agent if those are too many.
func (st *SQLStore) SaveEntry(e Entry) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveEntry(tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

func saveEntry(tx *sql.Tx, e Entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO activity (at, kind, agent, entry) VALUES (?, ?, ?, ?)`, e.At, e.Kind, e.Agent, string(data))
	if err != nil {
		return err
	}
	if e.Kind == actRun { // of a schedule: without its entry, nothing would say of these runs that they passed
		n, _ := res.LastInsertId()
		if _, err := tx.Exec(runsUnder(` AND e.id = ?`), n); err != nil {
			return err
		}
	}
	most := keptOfAgent
	if e.Agent == "" {
		most = keptOfNone
	}
	var at, id int64
	switch err := tx.QueryRow(`SELECT at, id FROM activity WHERE agent = ? AND kind = ? ORDER BY at DESC, id DESC LIMIT 1 OFFSET ?`, e.Agent, e.Kind, most).Scan(&at, &id); err {
	case sql.ErrNoRows:
		return nil
	case nil:
	default:
		return err
	}
	if _, err := tx.Exec(`DELETE FROM activity WHERE agent = ? AND kind = ? AND (at, id) <= (?, ?)`, e.Agent, e.Kind, at, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO activity_dropped (kind, agent, at) VALUES (?, ?, ?) ON CONFLICT (kind, agent) DO UPDATE SET at = max(at, excluded.at)`, e.Kind, e.Agent, at); err != nil {
		return err
	}
	return nil
}

// ForgetEntries deletes those from before a time, but not by a clock that is years ahead, as Old.
func (st *SQLStore) ForgetEntries(before int64) error {
	for _, table := range []string{"activity", "activity_dropped"} { // of what is newer, all is there again
		if _, err := st.db.Exec(`DELETE FROM `+table+` WHERE at < ? AND at < (SELECT max(started) FROM runs) - ?`, before, keepRuns.Milliseconds()); err != nil {
			return err
		}
	}
	return nil
}

func (st *SQLStore) Entries(ctx context.Context, q EntryQuery) ([]Entry, error) {
	p := q.After.in(inEntries)
	where, args := `(at, id) < (?, ?)`, []any{p.at, p.id}
	and := func(what string, more ...any) { where, args = where+" AND "+what, append(args, more...) }
	if len(q.Kinds) > 0 {
		and(`kind IN (`+marks(len(q.Kinds))+`)`, anys(q.Kinds)...)
	}
	if q.Agent != "" {
		and(`agent = ?`, q.Agent)
	}
	if len(q.Results) > 0 {
		is, more := endedAs(`json_extract(entry, '$.result')`, q.Results)
		and(is, more...)
	}
	rows, err := st.look.QueryContext(ctx, `SELECT id, entry FROM activity WHERE `+where+` ORDER BY at DESC, id DESC LIMIT ?`, append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Entry
	for rows.Next() {
		var data string
		var e Entry
		if err := rows.Scan(&e.id, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return nil, err
		}
		all = append(all, e)
	}
	return all, rows.Err()
}

// droppedNoted notes what the server of 0.1.0 dropped from this database: it kept the last 10,000 of each kind, and has an index of its own.
func droppedNoted(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var was bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'activity_kind')`).Scan(&was); err != nil || !was {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO activity_dropped (kind, agent, at) SELECT kind, '', min(at) FROM activity GROUP BY kind HAVING count(*) >= 10000
		ON CONFLICT (kind, agent) DO UPDATE SET at = max(at, excluded.at)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP INDEX activity_kind`); err != nil {
		return err
	}
	return tx.Commit()
}

// refusalsHaveResult gives the entries about what an agent refused their result, which 0.1.0 did not note.
func refusalsHaveResult(db *sql.DB) error {
	_, err := db.Exec(`UPDATE activity SET entry = json_set(entry, '$.result', 'refused') WHERE kind = 'person' AND json_extract(entry, '$.result') IS NULL
		AND json_extract(entry, '$.text') LIKE 'asked for %, which the agent refused: %'`)
	return err
}

func (st *SQLStore) LastEntry() (e Entry, err error) {
	var data string
	switch err := st.look.QueryRow(`SELECT id, entry FROM activity ORDER BY id DESC LIMIT 1`).Scan(&e.id, &data); err {
	case nil:
		return e, json.Unmarshal([]byte(data), &e)
	case sql.ErrNoRows:
		return e, nil
	default:
		return e, err
	}
}

func (st *SQLStore) Dropped(agent string, kinds []string) (all []Dropped, err error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	rows, err := st.look.Query(`SELECT iif(kind = '`+actStart+`', '`+actConnection+`', kind) AS of, agent, max(at) FROM activity_dropped WHERE kind IN (`+marks(len(kinds))+`) AND agent IN (?, iif(? = '', agent, ''))
		GROUP BY of, agent ORDER BY max(at) DESC, of, agent LIMIT ?`, append(anys(kinds), agent, agent, droppedSaid)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d Dropped
		if err := rows.Scan(&d.Kind, &d.Agent, &d.At); err != nil {
			return nil, err
		}
		all = append(all, d)
	}
	return all, rows.Err()
}

func (m *memorySchedules) SaveEntry(e Entry) error {
	m.smu.Lock()
	defer m.smu.Unlock()
	e.id = int64(len(m.entries) + 1)
	m.entries = append(m.entries, e)
	return nil
}

func (m *memorySchedules) Entries(_ context.Context, q EntryQuery) ([]Entry, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	var all []Entry
	for _, e := range m.entries {
		if (len(q.Kinds) == 0 || slices.Contains(q.Kinds, e.Kind)) && (q.Agent == "" || e.Agent == q.Agent) &&
			(len(q.Results) == 0 || isResult(q.Results, e.Result)) && order(q.After.in(inEntries), e.place()) < 0 {
			all = append(all, e)
		}
	}
	slices.SortFunc(all, func(a, b Entry) int { return order(a.place(), b.place()) })
	return all[:min(q.Limit, len(all))], nil
}

func (m *memorySchedules) LastEntry() (e Entry, err error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	if n := len(m.entries); n > 0 {
		e = m.entries[n-1]
	}
	return e, nil
}

func (m *memorySchedules) Dropped(string, []string) ([]Dropped, error) { return nil, nil } // it drops none

func (m *memorySchedules) ForgetEntries(int64) error { return nil }

// note keeps an entry for the feed. The journal has it already, so when the disk does not take it, the server says that and
// goes on.
func (s *Server) note(e Entry) {
	if e.At == 0 {
		e.At = s.now().UnixMilli()
	}
	if err := s.store.SaveEntry(e); err != nil {
		s.log.Warn("cannot keep what happened for the page Activity: "+err.Error(), "kind", e.Kind, "what", e.Text)
	}
}

// Of an agent's connection, the feed has at most connectionsNoted entries an hour: each is two writes to the disk, and an
// agent whose connection comes and goes would push out everybody else's.
const connectionsNoted = 20

// noted counts an agent's entries since an hour began.
type noted struct {
	since time.Time
	n     int
}

// noteConnection keeps what became of an agent's connection, unless it has had enough of those for now.
func (s *Server) noteConnection(e Entry) {
	s.mu.Lock()
	c := s.noted[e.Agent]
	if now := s.now(); c.since.IsZero() || now.Sub(c.since) >= time.Hour {
		c = noted{since: now}
	}
	c.n++
	s.noted[e.Agent] = c
	s.mu.Unlock()
	e.Kind = cmp.Or(e.Kind, actConnection)
	switch {
	case c.n < connectionsNoted:
		s.note(e)
	case c.n == connectionsNoted:
		s.note(Entry{Kind: actConnection, Text: "its connection comes and goes: for an hour, only the Upkeep server's log has the rest", Agent: e.Agent})
	}
}

// noteCame keeps that an agent has connected: with all the others after the server's start, or again after it was away.
func (s *Server) noteCame(agent, bootID, version string) {
	now := s.now()
	s.mu.Lock()
	left, again := s.gone[agent]
	again = again && !left.newer
	delete(s.gone, agent) // or the next time would be counted from this one
	was := s.boots[agent]
	s.boots[agent] = bootID
	_, came := s.came[agent]
	if !came {
		s.came[agent] = now
	}
	s.mu.Unlock()
	e := Entry{Agent: agent, Text: "connected, version " + short(version)}
	switch {
	case !again && !came && now.Sub(s.started) < startFor:
		e.Kind = actStart
	case again:
		away := now.Sub(left.at)
		e.Away = max(away.Milliseconds(), 1)
		e.Text = fmt.Sprintf("reconnected after %s, version %s", away.Round(time.Second), short(version))
		if was != bootID {
			e.Text = fmt.Sprintf("back after a reboot, away for %s", away.Round(time.Second))
		}
	case came && was != bootID: // its power was cut, or its network, and the server had not noticed
		e.Text = "back after a reboot, before the Upkeep server knew that it was away"
	case came:
		e.Text = "connected again, before the Upkeep server knew that it was away, version " + short(version)
	}
	s.noteConnection(e)
}

// noteStart keeps how many of the agents connected after the server's start, once all have or startFor is over.
func (s *Server) noteStart(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for len(s.list.Load().expected()) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if e, ok := s.allCame(); ok {
			s.note(e)
			return
		}
	}
}

// allCame is the feed's entry for how the agents connected after the server's start, or false while it is too soon to say, or if nobody is expected.
func (s *Server) allCame() (Entry, bool) {
	var last time.Time
	var not []string
	agents := s.list.Load().expected()
	s.mu.Lock()
	for _, a := range agents {
		if at, ok := s.came[a]; !ok {
			not = append(not, a)
		} else if at.After(last) {
			last = at
		}
	}
	s.mu.Unlock()
	n := len(agents)
	if n == 0 { // the last one has just lost its key or its line
		return Entry{}, false
	}
	e := Entry{Kind: actConnection, Text: fmt.Sprintf("all %d agents connected within %s of the Upkeep server's start", n, last.Sub(s.started).Round(time.Second))}
	if len(not) == 0 {
		return e, true
	}
	e.Text = fmt.Sprintf("%d of %d agents connected within %s of the Upkeep server's start, and not %s", n-len(not), n, startFor, strings.Join(not[:min(3, len(not))], ", "))
	if len(not) > 3 {
		e.Text += fmt.Sprintf(" and %d more", len(not)-3)
	}
	return e, s.now().Sub(s.started) >= startFor
}

// aShortWhile is how long an agent may be away for the feed to have one entry for it, and not two: an agent that restarts is.
const aShortWhile = time.Minute

// plainEnd is the end of a connection as any restart of the agent makes it. One with a reason goes on after a colon.
const plainEnd = "disconnected"

// settled says of an entry whether to leave out that an agent went, as it was back within aShortWhile and nothing says why it went.
// back is what the entries before it said, from the latest on. The agent's own feed has each of them.
func settled(back map[string]bool, e Entry) bool {
	if e.Agent == "" || e.Kind != actConnection {
		return false
	}
	drop := back[e.Agent] && e.Text == plainEnd
	back[e.Agent] = e.Away > 0 && e.Away < aShortWhile.Milliseconds()
	return drop
}

// entriesFrom is the entries of a query as a source.
func (s *Server) entriesFrom(ctx context.Context, q EntryQuery) source {
	return source{inEntries, func(after place) func(int) ([]item, error) {
		back, q := map[string]bool{}, q
		q.After = after
		if q.Agent == "" && after.at < math.MaxInt64 { // from a little before it, for settled
			q.After = place{at: after.at + aShortWhile.Milliseconds(), of: inEntries, id: math.MaxInt64}
		}
		return func(n int) (some []item, err error) {
			for q.Limit = max(n, 50); len(some) < n; {
				all, err := s.store.Entries(ctx, q)
				if err != nil {
					return nil, err
				}
				for _, e := range all {
					q.After = e.place()
					if e.Kind == actStart {
						e.Kind = actConnection
					}
					if drop := q.Agent == "" && settled(back, e); !drop && order(after, e.place()) < 0 {
						some = append(some, item{place: e.place(), Entry: e})
					}
				}
				if len(all) < q.Limit {
					break
				}
			}
			return some, nil
		}
	}}
}

// changesFrom is the changes of the schedules as a source.
func (s *Server) changesFrom(ctx context.Context) source {
	return source{inChanges, func(after place) func(int) ([]item, error) {
		return func(n int) (some []item, err error) {
			changes, err := s.store.Changes(ctx, after, n)
			for _, c := range changes {
				after = c.place()
				some = append(some, item{place: after, Entry: Entry{At: c.At, Kind: actPerson, By: c.By, Reason: c.Reason, Text: strings.Join(c.What, "; ")}})
			}
			return some, err
		}
	}}
}

// Dropped says that the store has no entry of a kind any more that is as old as At or older: of an agent, or of none.
type Dropped struct {
	Kind  string `json:"kind"`
	Agent string `json:"agent,omitempty"`
	At    int64  `json:"at"` // Unix milliseconds
}

// droppedSaid is of how many the feed says that, the latest first.
const droppedSaid = 20

// apiActivity gives the feed, the latest first: all of it, or one ?kind=, what ended with one ?result=, and of one ?agent=. The runs that passed in a
// schedule's run stand for themselves only until that has ended, or it would hide all else each night: its own entry says how many passed.
// With an agent or a result they are all there, as the schedule's run may not be then.
func (s *Server) apiActivity(w http.ResponseWriter, r *http.Request, _ caller) {
	kind, agent := r.URL.Query().Get("kind"), r.URL.Query().Get("agent")
	switch {
	case kind != "" && !slices.Contains(actKinds, kind):
		fail(w, http.StatusBadRequest, "kind is one of "+strings.Join(actKinds, ", ")+", or left out for all")
		return
	case agent != "" && !s.list.Load().has(agent):
		fail(w, http.StatusNotFound, fmt.Sprintf("%s is not in the Upkeep server's list of machines", short(agent)))
		return
	}
	after, only, ok := paged(w, r.URL.Query())
	if !ok {
		return
	}
	kinds := actKinds
	if kind != "" {
		kinds = []string{kind}
	}
	if agent != "" && slices.Contains(kinds, actConnection) {
		kinds = append(slices.Clone(kinds), actStart)
	}
	if len(only) > 0 { // these have none
		kinds = slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k == actConnection || k == actStart || k == actAlert })
	}
	var from []source
	if len(kinds) > 0 {
		from = append(from, s.entriesFrom(r.Context(), EntryQuery{Kinds: kinds, Agent: agent, Results: only}))
	}
	if kind == "" || kind == actRun {
		from = append(from, s.runsFrom(r.Context(), RunQuery{Agent: agent, Results: only, ByEnd: true, Apart: agent == "" && len(only) == 0}))
	}
	if agent == "" && len(only) == 0 && (kind == "" || kind == actPerson) {
		from = append(from, s.changesFrom(r.Context()))
	}
	of := feedOfOne
	if agent != "" {
		of = math.MaxInt
	}
	l, err := gather(from, after, feedLimit, of)
	var runs []RunInfo
	for _, it := range l.Items {
		if it.of == inRuns {
			runs = append(runs, it.Run)
		}
	}
	if err == nil {
		err = s.store.Detail(runs)
	}
	var dropped []Dropped
	if err == nil {
		dropped, err = s.store.Dropped(agent, kinds)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "the activity cannot be read: "+err.Error())
		return
	}
	all := []Entry{}
	for _, it := range l.Items {
		if it.of == inRuns {
			r := runs[0]
			runs = runs[1:]
			it.Entry = Entry{At: it.at, Kind: actRun, Text: r.Text, By: r.By, Agent: r.Agent, Run: r.Run, Result: r.Result, Summary: r.Summary}
		}
		all = append(all, it.Entry)
	}
	reply(w, http.StatusOK, ActivityAnswer{s.zone, all, l.More, l.LeftOut, dropped})
}
