package server

import (
	"cmp"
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

// Entry is one thing that happened.
type Entry struct {
	At       int64  `json:"at"` // Unix milliseconds
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	By       string `json:"by,omitempty"` // who did it, or asked for the run
	Reason   string `json:"reason,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Run      string `json:"run,omitempty"`    // the agent's run, such as patch-15
	Result   string `json:"result,omitempty"` // how the run ended; none while it goes on
	Schedule string `json:"schedule,omitempty"`
	N        int64  `json:"n,omitempty"` // the schedule's run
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
	for _, kind := range actKinds {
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
func (s *Server) noteConnection(agent, text string) {
	s.mu.Lock()
	c := s.noted[agent]
	if now := s.now(); c.since.IsZero() || now.Sub(c.since) >= time.Hour {
		c = noted{since: now}
	}
	c.n++
	s.noted[agent] = c
	s.mu.Unlock()
	switch {
	case c.n < connectionsNoted:
		s.note(Entry{Kind: actConnection, Text: text, Agent: agent})
	case c.n == connectionsNoted:
		s.note(Entry{Kind: actConnection, Text: "its connection comes and goes: for an hour, only the server's log has the rest", Agent: agent})
	}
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
				Result: r.Result})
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
