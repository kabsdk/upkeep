package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
	Result   string `json:"result,omitempty"`  // how the run ended; none while it goes on
	Summary  string `json:"summary,omitempty"` // what the run's scripts say of it
	Schedule string `json:"schedule,omitempty"`
	N        int64  `json:"n,omitempty"` // the schedule's run
	// For an agent that connected again, how long it was away, in milliseconds.
	Away int64 `json:"away,omitempty"`
}

// How many entries the feed gives at once, and how many of each kind the store keeps: an agent whose connection comes and
// goes doesn't push out what people did.
// Of all the agents together, the feed has only the latest feedOfOne of one agent, so that one doesn't hide the rest.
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
CREATE INDEX IF NOT EXISTS runs_started ON runs (started);
CREATE INDEX IF NOT EXISTS runs_latest ON runs (agent, started DESC, run);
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

// Entries are the feed's entries that the store keeps for it, the latest first, at most limit: of one kind and of one
// agent, or of any if they are empty.
func (st *SQLStore) Entries(kind, agent string, limit int) ([]Entry, error) {
	rows, err := st.db.Query(`SELECT entry FROM activity WHERE (?1 = '' OR kind = ?1) AND (?2 = '' OR agent = ?2) ORDER BY id DESC LIMIT ?3`,
		kind, agent, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Entry
	for rows.Next() {
		var data string
		var e Entry
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return nil, err
		}
		all = append(all, e)
	}
	return all, rows.Err()
}

func (m *memorySchedules) SaveEntry(e Entry) error {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.entries = append(m.entries, e)
	return nil
}

func (m *memorySchedules) Entries(kind, agent string, limit int) ([]Entry, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	var all []Entry
	for _, e := range slices.Backward(m.entries) {
		if (kind == "" || e.Kind == kind) && (agent == "" || e.Agent == agent) && len(all) < limit {
			all = append(all, e)
		}
	}
	return all, nil
}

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

// settled leaves out that an agent went, where it was back within aShortWhile and nothing says why it went. The entries
// are the latest first. The agent's own feed has each of them.
func settled(all []Entry) []Entry {
	back := map[string]bool{}
	return slices.DeleteFunc(all, func(e Entry) bool {
		if e.Agent == "" || e.Kind != actConnection {
			return false
		}
		drop := back[e.Agent] && e.Text == plainEnd
		back[e.Agent] = e.Away > 0 && e.Away < aShortWhile.Milliseconds()
		return drop
	})
}

// apiActivity gives the feed, the latest first: all of it, or one ?kind=, and of one ?agent=.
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
	var all []Entry
	var err error
	for _, k := range actKinds { // each by itself, so that the many of one kind don't leave out another's
		if kind == "" || kind == k {
			var some []Entry
			if some, err = s.store.Entries(k, agent, feedLimit); err != nil {
				break
			}
			all = append(all, some...)
		}
	}
	if err == nil && agent != "" && (kind == "" || kind == actConnection) {
		var some []Entry
		some, err = s.store.Entries(actStart, agent, feedLimit)
		for _, e := range some {
			e.Kind = actConnection
			all = append(all, e)
		}
	}
	if err == nil && (kind == "" || kind == actRun) {
		var runs []RunInfo
		if agent == "" {
			runs, err = s.store.AllRuns(feedLimit)
		} else {
			runs, err = s.runsOf(agent, feedLimit)
		}
		if err == nil {
			err = s.store.Detail(runs)
		}
		for _, r := range runs {
			all = append(all, Entry{At: cmp.Or(r.Ended, r.Started), Kind: actRun, Text: r.Text, By: r.By, Agent: r.Agent, Run: r.Run,
				Result: r.Result, Summary: r.Summary})
		}
	}
	if err == nil && agent == "" && (kind == "" || kind == actPerson) {
		var changes []Change
		changes, err = s.store.Changes(feedLimit)
		for _, c := range changes {
			all = append(all, Entry{At: c.At, Kind: actPerson, By: c.By, Reason: c.Reason, Text: strings.Join(c.What, "; ")})
		}
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "the activity can't be read: "+err.Error())
		return
	}
	slices.SortStableFunc(all, func(a, b Entry) int { return cmp.Compare(b.At, a.At) })
	if agent == "" {
		all = settled(all)
		of := map[string]int{}
		all = slices.DeleteFunc(all, func(e Entry) bool {
			if e.Agent == "" || e.Kind != actRun && e.Kind != actConnection {
				return false
			}
			of[e.Agent]++
			return of[e.Agent] > feedOfOne
		})
	}
	reply(w, http.StatusOK, map[string]any{"time_zone": s.zone, "entries": append([]Entry{}, all[:min(feedLimit, len(all))]...)})
}

// runsOf are an agent's runs, the latest first, at most limit, each with its agent and its job.
func (s *Server) runsOf(agent string, limit int) ([]RunInfo, error) {
	runs, err := s.store.Runs(agent, limit)
	for i := range runs {
		runs[i].Agent, runs[i].Job = agent, jobOf(runs[i].Run)
	}
	return runs, err
}
