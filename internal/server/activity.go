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
	Result   string `json:"result,omitempty"`  // how the run ended; none while it goes on. Or refused, if the agent didn't start it
	Summary  string `json:"summary,omitempty"` // what the run's scripts say of it
	Schedule string `json:"schedule,omitempty"`
	N        int64  `json:"n,omitempty"` // the schedule's run
	// For an agent that connected again, how long it was away, in milliseconds.
	Away int64 `json:"away,omitempty"`

	id int64 // its number in the store
}

func (e Entry) place() place { return place{at: e.At, of: inEntries, id: e.id} }

// How many entries the feed gives at once, and how many of each kind the store keeps: an agent whose connection comes and
// goes doesn't push out what people did.
// Of all the agents together, the feed has at most feedOfOne runs and feedOfOne connections of one agent a day, so that one doesn't hide
// the others'.
const (
	feedLimit   = 200
	feedOfOne   = 50
	keptEntries = 10000
)

const activitySchema = `
CREATE TABLE IF NOT EXISTS activity (
	id    INTEGER PRIMARY KEY,
	at    INTEGER NOT NULL,
	kind  TEXT NOT NULL,
	agent TEXT NOT NULL,
	entry TEXT NOT NULL -- JSON
);
CREATE INDEX IF NOT EXISTS activity_kind ON activity (kind, id);
CREATE INDEX IF NOT EXISTS activity_at ON activity (at, id, kind, agent);
CREATE INDEX IF NOT EXISTS runs_over ON runs (coalesce(nullif(ended, 0), started) DESC, agent, run);
CREATE INDEX IF NOT EXISTS runs_started ON runs (started);
CREATE INDEX IF NOT EXISTS runs_latest ON runs (agent, started DESC, run);
CREATE INDEX IF NOT EXISTS runs_of_job ON runs (agent, rtrim(run, '0123456789.'), started DESC, run);
CREATE INDEX IF NOT EXISTS msgs_events ON msgs (agent, run, n) WHERE command = 0;
`

// SaveEntry keeps an entry of the feed, and now and then drops the oldest of each kind past keptEntries.
func (st *SQLStore) SaveEntry(e Entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	res, err := st.db.Exec(`INSERT INTO activity (at, kind, agent, entry) VALUES (?, ?, ?, ?)`, e.At, e.Kind, e.Agent, string(data))
	if err != nil {
		return err
	}
	if id, _ := res.LastInsertId(); id%100 != 0 {
		return nil
	}
	for _, kind := range append([]string{actStart}, actKinds...) {
		if _, err := st.db.Exec(`DELETE FROM activity WHERE kind = ?1 AND id <= (SELECT id FROM activity WHERE kind = ?1 ORDER BY id DESC
			LIMIT 1 OFFSET ?2)`, kind, keptEntries); err != nil {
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

// refusalsHaveResult gives the entries about what an agent refused their result, which 0.1.0 didn't note.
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

func (st *SQLStore) EntriesFrom(kinds ...string) (map[string]int64, error) {
	from := map[string]int64{}
	for _, kind := range kinds {
		var at int64
		switch err := st.look.QueryRow(`SELECT at FROM activity WHERE kind = ? ORDER BY id DESC LIMIT 1 OFFSET ?`, kind, keptEntries-1).Scan(&at); err {
		case nil:
			from[kind] = at
		case sql.ErrNoRows:
		default:
			return nil, err
		}
	}
	return from, nil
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

func (m *memorySchedules) EntriesFrom(...string) (map[string]int64, error) { return nil, nil } // it drops none

// note keeps an entry for the feed. The journal has it already, so when the disk doesn't take it, the server says that and
// goes on.
func (s *Server) note(e Entry) {
	if e.At == 0 {
		e.At = s.now().UnixMilli()
	}
	if err := s.store.SaveEntry(e); err != nil {
		s.log.Warn("can't keep what happened for the page's activity: "+err.Error(), "kind", e.Kind, "what", e.Text)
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
		s.note(Entry{Kind: actConnection, Text: "its connection comes and goes: for an hour, only the server's log has the rest", Agent: e.Agent})
	}
}

// noteCame keeps that an agent has connected: with all the others after the server's start, or again after it was away.
func (s *Server) noteCame(agent, bootID, version string) {
	now := s.now()
	s.mu.Lock()
	went, again := s.gone[agent]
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
		away := now.Sub(went)
		e.Away = max(away.Milliseconds(), 1)
		e.Text = fmt.Sprintf("reconnected after %s, version %s", away.Round(time.Second), short(version))
		if was != bootID {
			e.Text = fmt.Sprintf("back after a reboot, away for %s", away.Round(time.Second))
		}
	case came && was != bootID: // its power was cut, or its network, and the server hadn't noticed
		e.Text = "back after a reboot, before the server knew that it was away"
	case came:
		e.Text = "connected again, before the server knew that it was away, version " + short(version)
	}
	s.noteConnection(e)
}

// noteStart keeps how many of the agents connected after the server's start, once all have or startFor is over.
func (s *Server) noteStart(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for len(s.cfg.Agents) > 0 {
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

// allCame is the feed's entry for how the agents connected after the server's start, or false while it is too soon to say.
func (s *Server) allCame() (Entry, bool) {
	var last time.Time
	var not []string
	s.mu.Lock()
	for _, a := range s.cfg.Agents {
		if at, ok := s.came[a]; !ok {
			not = append(not, a)
		} else if at.After(last) {
			last = at
		}
	}
	s.mu.Unlock()
	n := len(s.cfg.Agents)
	e := Entry{Kind: actConnection, Text: fmt.Sprintf("all %d agents connected within %s of the server's start", n, last.Sub(s.started).Round(time.Second))}
	if len(not) == 0 {
		return e, true
	}
	e.Text = fmt.Sprintf("%d of %d agents connected within %s of the server's start, and not %s", n-len(not), n, startFor, strings.Join(not[:min(3, len(not))], ", "))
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

// apiActivity gives the feed, the latest first: all of it, or one ?kind=, what ended with one ?result=, and of one ?agent=.
func (s *Server) apiActivity(w http.ResponseWriter, r *http.Request, _ caller) {
	kind, agent := r.URL.Query().Get("kind"), r.URL.Query().Get("agent")
	switch {
	case kind != "" && !slices.Contains(actKinds, kind):
		fail(w, http.StatusBadRequest, "kind is one of "+strings.Join(actKinds, ", ")+", or left out for all")
		return
	case agent != "" && !s.agents[agent]:
		fail(w, http.StatusNotFound, fmt.Sprintf("%s isn't in the Upkeep server's list of agents", short(agent)))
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
	from := []source{s.entriesFrom(r.Context(), EntryQuery{Kinds: kinds, Agent: agent, Results: only})}
	if kind == "" || kind == actRun {
		from = append(from, s.runsFrom(r.Context(), RunQuery{Agent: agent, Results: only, ByEnd: true}))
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
	if len(only) > 0 { // these have none
		kinds = slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k == actConnection || k == actStart || k == actAlert })
	}
	var kept map[string]int64
	if err == nil {
		kept, err = s.store.EntriesFrom(kinds...)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "the activity can't be read: "+err.Error())
		return
	}
	if at := kept[actStart]; at > 0 {
		kept[actConnection] = max(kept[actConnection], at)
		delete(kept, actStart)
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
	reply(w, http.StatusOK, ActivityAnswer{s.zone, all, l.More, l.LeftOut, kept})
}
