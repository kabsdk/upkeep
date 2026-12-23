package server

import (
	"cmp"
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// The facts that the steps of runs report (decision 22), as the agents send them: each run's, from before the first step
// that needs the lease and from then on, and of each job on an agent the latest value of every fact (decision 57). The
// server shows them, finds agents by them, and decides nothing by them.

// AgentFact is the latest value of a fact that a job reports on an agent, and the run and the step that reported it. Another
// job there may report one of the same name: each has its own.
type AgentFact struct {
	Job   string `json:"job"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Run   string `json:"run"`
	Step  string `json:"step"`
	At    int64  `json:"at"` // Unix milliseconds
}

// RunFact is a fact of a run: what it was before the first step that needs the lease, and after. A job without such a
// step has only After.
type RunFact struct {
	Key    string     `json:"key"`
	Before *FactValue `json:"before,omitempty"`
	After  *FactValue `json:"after,omitempty"`
}

// FactValue is what a step reported.
type FactValue struct {
	Value string `json:"value"`
	Step  string `json:"step"`
}

// What the server takes of an agent's facts: as many of a run as an agent keeps, and the latest value of so many of all of
// an agent's jobs, which are more than its scripts have.
const (
	maxRunFacts   = 64
	maxAgentFacts = 512
	maxFactValue  = 256 // bytes
)

// summaryKey is the fact that is shown as its run's summary.
const summaryKey = "summary"

var factKey = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

const factsSchema = `
CREATE TABLE IF NOT EXISTS facts (
	agent  TEXT NOT NULL,
	run    TEXT NOT NULL,
	key    TEXT NOT NULL,
	before INTEGER NOT NULL, -- 1 for one from before the first step that needs the lease
	value  TEXT NOT NULL,
	step   TEXT NOT NULL,
	PRIMARY KEY (agent, run, key, before)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS job_facts (
	agent TEXT NOT NULL,
	job   TEXT NOT NULL,
	key   TEXT NOT NULL,
	value TEXT NOT NULL,
	run   TEXT NOT NULL,
	step  TEXT NOT NULL,
	at    INTEGER NOT NULL,
	PRIMARY KEY (agent, job, key)
) WITHOUT ROWID;
`

// factsPerJob fills job_facts in a database of a server that kept the latest facts of an agent, where one job's took the
// place of another's: from the facts of the runs, which it kept too. at is then when the run began.
func factsPerJob(db *sql.DB) error {
	var old bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'latest_facts')`).Scan(&old); err != nil || !old {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// SQLite takes the other columns of a row with max() from the row that has the max. Of one run, what was reported after
	// counts, and not what was before.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO job_facts (agent, job, key, value, run, step, at)
		SELECT agent, job, key, value, run, step, started FROM (
			SELECT f.agent, substr(f.run, 1, length(rtrim(f.run, '0123456789.')) - 1) AS job, f.key, f.value, f.run, f.step, r.started, max(r.started * 2 + 1 - f.before)
			FROM facts AS f JOIN runs AS r ON r.agent = f.agent AND r.run = f.run GROUP BY f.agent, job, f.key)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE latest_facts`); err != nil {
		return err
	}
	return tx.Commit()
}

// tidyFacts drops the facts of an event that an agent wouldn't send.
func tidyFacts(e *upkeepv1.RunEvent) {
	e.Facts = slices.DeleteFunc(e.Facts, func(f *upkeepv1.Fact) bool {
		return f == nil || !factKey.MatchString(f.Key) || shown(f.Value, maxFactValue) != f.Value || strings.Contains(f.Value, "\n")
	})
	e.Facts = e.Facts[:min(len(e.Facts), maxRunFacts*2)] // before and after
}

// newFacts are the facts that a batch of a run's messages reports: of each, the last value from before the lease, the last
// from then on, and the last of all. An agent may send the same fact in every event, and the store writes each once.
type newFacts struct {
	keys []string // in the order in which they came, at most maxRunFacts
	of   map[string]*newFact
}

type newFact struct {
	before, after *FactValue
	last          FactValue
	at            int64
}

func (n *newFacts) add(at int64, e *upkeepv1.RunEvent) {
	for _, f := range e.GetFacts() {
		x := n.of[f.GetKey()]
		if x == nil {
			if len(n.keys) == maxRunFacts {
				continue
			}
			if n.of == nil {
				n.of = map[string]*newFact{}
			}
			x = &newFact{}
			n.keys, n.of[f.GetKey()] = append(n.keys, f.GetKey()), x
		}
		v := FactValue{f.GetValue(), e.GetStep()}
		if x.last, x.at = v, at; f.GetBefore() {
			x.before = &v
		} else {
			x.after = &v
		}
	}
}

// addFacts keeps what a batch of a run's messages reported.
func addFacts(tx *sql.Tx, agent, run string, n newFacts) error {
	if len(n.keys) == 0 {
		return nil
	}
	ins, err := tx.Prepare(`INSERT INTO facts (agent, run, key, before, value, step) SELECT ?1, ?2, ?3, ?4, ?5, ?6
		WHERE EXISTS (SELECT 1 FROM facts WHERE agent = ?1 AND run = ?2 AND key = ?3)
			OR (SELECT count(DISTINCT key) FROM facts WHERE agent = ?1 AND run = ?2) < ?7
		ON CONFLICT DO UPDATE SET value = excluded.value, step = excluded.step`)
	if err != nil {
		return err
	}
	defer ins.Close()
	latest, err := tx.Prepare(`INSERT INTO job_facts (agent, job, key, value, run, step, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET value = excluded.value, run = excluded.run, step = excluded.step, at = excluded.at
		WHERE excluded.at >= at`)
	if err != nil {
		return err
	}
	defer latest.Close()
	now := time.Now().UnixMilli()
	for _, key := range n.keys {
		x := n.of[key]
		for _, s := range []struct {
			before bool
			v      *FactValue
		}{{true, x.before}, {false, x.after}} {
			if s.v == nil {
				continue
			}
			if _, err := ins.Exec(agent, run, key, s.before, s.v.Value, s.v.Step, maxRunFacts); err != nil {
				return err
			}
		}
		at := min(x.at, now) // or a fact of a machine whose clock was ahead would stay the latest
		if _, err := latest.Exec(agent, jobOf(run), key, x.last.Value, run, x.last.Step, at); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`DELETE FROM job_facts WHERE agent = ?1 AND (job, key) IN (SELECT job, key FROM job_facts WHERE agent = ?1
		ORDER BY at DESC, job, key LIMIT -1 OFFSET ?2)`, agent, maxAgentFacts)
	return err
}

// Facts are a run's facts, by their keys.
func (st *SQLStore) Facts(agent, run string) ([]RunFact, error) {
	rows, err := st.db.Query(`SELECT key, before, value, step FROM facts WHERE agent = ? AND run = ? ORDER BY key`, agent, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RunFact
	for rows.Next() {
		var key string
		var before bool
		var v FactValue
		if err := rows.Scan(&key, &before, &v.Value, &v.Step); err != nil {
			return nil, err
		}
		all = withFact(all, key, before, v)
	}
	return all, rows.Err()
}

// withFact adds one value of a fact to all, where the facts are in the order of their keys.
func withFact(all []RunFact, key string, before bool, v FactValue) []RunFact {
	if n := len(all); n == 0 || all[n-1].Key != key {
		all = append(all, RunFact{Key: key})
	}
	f := &all[len(all)-1]
	if before {
		f.Before = &v
	} else {
		f.After = &v
	}
	return all
}

// LatestFacts are the latest values of the facts of each of an agent's jobs, or of every agent's if agent is "", by their
// jobs and keys.
func (st *SQLStore) LatestFacts(agent string) (map[string][]AgentFact, error) {
	rows, err := st.db.Query(`SELECT agent, job, key, value, run, step, at FROM job_facts WHERE ?1 = '' OR agent = ?1 ORDER BY agent, job, key`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string][]AgentFact{}
	for rows.Next() {
		var a string
		var f AgentFact
		if err := rows.Scan(&a, &f.Job, &f.Key, &f.Value, &f.Run, &f.Step, &f.At); err != nil {
			return nil, err
		}
		all[a] = append(all[a], f)
	}
	return all, rows.Err()
}

// summary is what a run's scripts say of it, in the fact of that name: the last one that they reported.
func (st *SQLStore) summary(agent, run string) (string, error) {
	var s string
	err := st.db.QueryRow(`SELECT value FROM facts WHERE agent = ? AND run = ? AND key = ? ORDER BY before LIMIT 1`, agent, run, summaryKey).Scan(&s)
	if err == sql.ErrNoRows {
		err = nil
	}
	return s, err
}

func (m *memoryStore) Facts(agent, run string) ([]RunFact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return factsOf(m.runs[[2]string{agent, run}]), nil
}

// factsOf are the facts that a run's messages report.
func factsOf(msgs []*upkeepv1.RunMsg) []RunFact {
	last := map[string]*RunFact{}
	for i, msg := range msgs {
		if i > 0 && msgs[i-1].GetEvent().GetResult() != "" { // see ends
			break
		}
		for _, f := range msg.GetEvent().GetFacts() {
			x := last[f.GetKey()]
			if x == nil {
				if len(last) == maxRunFacts {
					continue
				}
				x = &RunFact{Key: f.GetKey()}
				last[x.Key] = x
			}
			if v := (&FactValue{f.GetValue(), msg.GetEvent().GetStep()}); f.GetBefore() {
				x.Before = v
			} else {
				x.After = v
			}
		}
	}
	var all []RunFact
	for _, x := range last {
		all = append(all, *x)
	}
	slices.SortFunc(all, func(a, b RunFact) int { return cmp.Compare(a.Key, b.Key) })
	return all
}

func (m *memoryStore) LatestFacts(agent string) (map[string][]AgentFact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := map[[3]string]AgentFact{}
	for k, msgs := range m.runs {
		for _, msg := range msgs {
			for _, f := range msg.GetEvent().GetFacts() {
				id := [3]string{k[0], jobOf(k[1]), f.GetKey()}
				if was, ok := last[id]; (agent == "" || agent == k[0]) && (!ok || msg.GetAtUnixMs() >= was.At) {
					last[id] = AgentFact{id[1], f.GetKey(), f.GetValue(), k[1], msg.GetEvent().GetStep(), msg.GetAtUnixMs()}
				}
			}
		}
	}
	all := map[string][]AgentFact{}
	for k, f := range last {
		all[k[0]] = append(all[k[0]], f)
	}
	for _, facts := range all {
		slices.SortFunc(facts, func(a, b AgentFact) int { return cmp.Or(cmp.Compare(a.Job, b.Job), cmp.Compare(a.Key, b.Key)) })
	}
	return all, nil
}

// apiAgentFacts gives the latest value of each fact of each of an agent's jobs.
func (s *Server) apiAgentFacts(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	facts, err := s.store.LatestFacts(a)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the facts can't be read: "+err.Error())
		return
	}
	reply(w, http.StatusOK, map[string]any{"facts": append([]AgentFact{}, facts[a]...)})
}

// apiFacts gives the latest facts of every agent's jobs, their values only, to find agents by them.
func (s *Server) apiFacts(w http.ResponseWriter, _ *http.Request, _ caller) {
	facts, err := s.store.LatestFacts("")
	if err != nil {
		fail(w, http.StatusInternalServerError, "the facts can't be read: "+err.Error())
		return
	}
	all := map[string]map[string]map[string]string{}
	for a, list := range facts {
		if !s.agents[a] {
			continue
		}
		all[a] = map[string]map[string]string{}
		for _, f := range list {
			if all[a][f.Job] == nil {
				all[a][f.Job] = map[string]string{}
			}
			all[a][f.Job][f.Key] = f.Value
		}
	}
	reply(w, http.StatusOK, map[string]any{"agents": all})
}

// apiRunFacts gives a run's facts, before and after.
func (s *Server) apiRunFacts(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	run := r.PathValue("run")
	_, found, err := s.store.Run(a, run)
	var facts []RunFact
	if err == nil && found {
		facts, err = s.store.Facts(a, run)
	}
	switch {
	case err != nil:
		fail(w, http.StatusInternalServerError, "the facts can't be read: "+err.Error())
	case !found:
		fail(w, http.StatusNotFound, fmt.Sprintf("the Upkeep server has no run %s of %s", short(run), a))
	default:
		reply(w, http.StatusOK, map[string]any{"facts": append([]RunFact{}, facts...)})
	}
}
