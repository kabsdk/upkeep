package server

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// The facts that the steps of runs report (decision 84), as the agents send them: each run's, by the step that reported them, and of
// each job on an agent the latest value of every fact (decision 57). The server shows them, finds agents by them, and decides nothing
// by them.

// AgentFact is the latest value of a fact that a job reports on an agent, and the run and the step that reported it. Another
// job there may report one of the same name: each has its own.
type AgentFact struct {
	Job   string `json:"job"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Run   string `json:"run"`
	Step  string `json:"step"`
	At    int64  `json:"at"` // Unix milliseconds
	// A run of the job that began after that one passed, and did not report it: the job may never do so again.
	Old bool `json:"old,omitempty"`
}

// FactFrom is where the latest value of a fact is from, as in AgentFact.
type FactFrom struct {
	Run string `json:"run"`
	At  int64  `json:"at"`
	Old bool   `json:"old,omitempty"`
}

// RunFact is a fact of a run, and the step that reported it.
type RunFact struct {
	Step  string `json:"step"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

// FactRun is what one of a job's runs reported as a fact: a value for each step that reported it, in the order of the run.
type FactRun struct {
	Run     string      `json:"run"`
	Started int64       `json:"started"` // Unix milliseconds
	Values  []FactValue `json:"values"`
}

// FactValue is what a step reported.
type FactValue struct {
	Step  string `json:"step"`
	Value string `json:"value"`
}

// What the server takes of an agent's facts: as many of a run as an agent keeps, and the latest value of so many of all of
// an agent's jobs, which are more than its scripts have.
const (
	maxRunFacts   = 128
	maxAgentFacts = 512
	maxFactValue  = 256 // bytes
)

// factRunsLimit is how many values of one fact the API gives at once.
const factRunsLimit = 200

// summaryKey is the fact that is shown as its run's summary.
const summaryKey = "summary"

var factKey = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

const factsSchema = `
CREATE TABLE IF NOT EXISTS facts (
	agent TEXT NOT NULL,
	run   TEXT NOT NULL,
	step  TEXT NOT NULL,
	key   TEXT NOT NULL,
	value TEXT NOT NULL,
	n     INTEGER NOT NULL, -- the run's message that said so: the last value of a key in a run has the highest
	PRIMARY KEY (agent, run, key, step) -- in this order to find a key in many runs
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

// passedPerJob makes and fills job_passed in a database of a server that did not have it: of each job of an agent, the latest run that passed.
// began is by the agent's clock, but never after the server heard of the run: one that was ahead would make later facts old.
func passedPerJob(db *sql.DB) error {
	var has bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'job_passed')`).Scan(&has); err != nil || has {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE job_passed (agent TEXT NOT NULL, job TEXT NOT NULL, run TEXT NOT NULL, began INTEGER NOT NULL, PRIMARY KEY (agent, job)) WITHOUT ROWID`); err != nil {
		return err
	}
	// SQLite takes the other columns of a row with max() from the row that has the max.
	if _, err := tx.Exec(`INSERT INTO job_passed (agent, job, run, began) SELECT agent, job, run, began FROM (
		SELECT *, row_number() OVER (PARTITION BY agent ORDER BY began DESC, job) AS nth FROM (
			SELECT agent, substr(run, 1, length(rtrim(run, '0123456789.')) - 1) AS job, run, max(min(started, seen)) AS began FROM (
				SELECT r.*, coalesce(b.seen, r.started) AS seen FROM runs AS r LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run)
			WHERE unblocks IS NOT 1 AND result IN (`+marks(len(passes))+`) GROUP BY agent, job)) WHERE nth <= ?`, append(anys(passes), maxAgentFacts)...); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM job_passed AS p WHERE `+leftOut("p"), knowsNotKept); err != nil {
		return err
	}
	return tx.Commit()
}

// leftOut is true for a run of which the server did not keep everything: it may have reported facts that the server does not have.
func leftOut(table string) string {
	return `EXISTS (SELECT 1 FROM msgs AS m WHERE m.agent = ` + table + `.agent AND m.run = ` + table + `.run AND m.command = 0 AND m.step = '' AND instr(m.text, ?) = 1)`
}

// addPassed notes that a run has passed: it makes older what earlier runs of its job reported and it did not.
func addPassed(tx *sql.Tx, agent, run string) error {
	if _, err := tx.Exec(`INSERT INTO job_passed (agent, job, run, began) SELECT agent, ?, run, min(started, ?) FROM runs WHERE agent = ? AND run = ? AND NOT `+leftOut("runs")+`
		ON CONFLICT DO UPDATE SET run = excluded.run, began = excluded.began WHERE excluded.began >= began`, jobOf(run), time.Now().UnixMilli(), agent, run, knowsNotKept); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM job_passed WHERE agent = ?1 AND job IN (SELECT job FROM job_passed WHERE agent = ?1 ORDER BY began DESC, job LIMIT -1 OFFSET ?2)`, agent, maxAgentFacts)
	return err
}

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
	if _, err := tx.Exec(`INSERT OR IGNORE INTO job_facts (agent, job, key, value, run, step, at)
		SELECT agent, job, key, value, run, step, started FROM (
			SELECT *, row_number() OVER (PARTITION BY agent, job, key ORDER BY started DESC, run, n DESC) AS nth FROM (
				SELECT f.*, substr(f.run, 1, length(rtrim(f.run, '0123456789.')) - 1) AS job, r.started FROM facts AS f JOIN runs AS r ON r.agent = f.agent AND r.run = f.run))
		WHERE nth = 1`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE latest_facts`); err != nil {
		return err
	}
	return tx.Commit()
}

// factsByStep changes the facts in a database of 0.1.0, which kept of each key one value from before the first step that needs the lease
// and one from then on. Their steps come in the order in which the run's messages name them last.
func factsByStep(db *sql.DB) error {
	var old bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('facts') WHERE name = 'before')`).Scan(&old); err != nil || !old {
		return err
	}
	slog.Info("the facts in the database are put by step, once after an upgrade. That can take minutes with a large one, and the Upkeep server answers after it")
	began := time.Now()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A step may have reported a key on both sides, if it ran again to put things back: what it said last counts. Of a run with more
	// messages than the server keeps, the last steps have none.
	if _, err := tx.Exec(`ALTER TABLE facts RENAME TO facts_before; ` + factsSchema + `
		INSERT OR REPLACE INTO facts (agent, run, step, key, value, n)
			SELECT f.agent, f.run, f.step, f.key, f.value, coalesce(m.n, CASE WHEN f.before THEN 0 ELSE r.n END, 1) FROM facts_before AS f LEFT JOIN (
				SELECT agent, run, step, max(n) AS n FROM msgs
				WHERE step != '' AND (agent, run) IN (SELECT agent, run FROM facts_before) GROUP BY agent, run, step
			) AS m ON m.agent = f.agent AND m.run = f.run AND m.step = f.step LEFT JOIN runs AS r ON r.agent = f.agent AND r.run = f.run ORDER BY f.before DESC;
		DROP TABLE facts_before`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("the facts are by step now", "after", time.Since(began).Round(time.Millisecond))
	return nil
}

// tidyFacts drops the facts of an event that an agent would not send.
func tidyFacts(e *upkeepv1.RunEvent) {
	e.Facts = slices.DeleteFunc(e.Facts, func(f *upkeepv1.Fact) bool {
		return e.Step == "" || f == nil || !factKey.MatchString(f.Key) || shown(f.Value, maxFactValue) != f.Value || strings.Contains(f.Value, "\n")
	})
	e.Facts = e.Facts[:min(len(e.Facts), maxRunFacts)]
}

// newFacts are the facts that a batch of a run's messages reports, each with its last value. An agent may send the same fact in every
// event, and the store writes each once.
type newFacts struct {
	all []newFact // at most maxRunFacts
	at  map[[2]string]int
}

type newFact struct {
	RunFact
	n  uint64 // the message that said so
	ms int64  // and when that was
}

func (f *newFacts) add(n uint64, ms int64, e *upkeepv1.RunEvent) {
	for _, x := range e.GetFacts() {
		is := newFact{RunFact{e.GetStep(), x.GetKey(), x.GetValue()}, n, ms}
		if f.at == nil {
			f.at = map[[2]string]int{}
		}
		i, ok := f.at[[2]string{is.Step, is.Key}]
		if !ok && len(f.all) >= maxRunFacts { // as the agent does it: the last value of a key takes the place of its oldest
			i = -1
			for at, was := range f.all {
				if was.Key == is.Key && (i < 0 || was.n < f.all[i].n) {
					i = at
				}
			}
			if i < 0 {
				continue
			}
			delete(f.at, [2]string{f.all[i].Step, is.Key})
		} else if !ok {
			i, f.all = len(f.all), append(f.all, is)
		}
		f.all[i], f.at[[2]string{is.Step, is.Key}] = is, i
	}
}

// inOrder are the facts by their steps, in the order of the run, and by their keys. A step that reported something again, as one that is
// tried again does, stands where it did so last.
func (f *newFacts) inOrder() []RunFact {
	last := map[string]uint64{}
	for _, x := range f.all {
		last[x.Step] = max(last[x.Step], x.n)
	}
	slices.SortFunc(f.all, func(a, b newFact) int {
		return cmp.Or(cmp.Compare(last[a.Step], last[b.Step]), cmp.Compare(a.Step, b.Step), cmp.Compare(a.Key, b.Key))
	})
	var all []RunFact
	for _, x := range f.all {
		all = append(all, x.RunFact)
	}
	return all
}

// addFacts keeps what a batch of a run's messages reported.
func addFacts(tx *sql.Tx, agent, run string, f newFacts) error {
	if len(f.all) == 0 {
		return nil
	}
	ins, err := tx.Prepare(`INSERT INTO facts (agent, run, step, key, value, n) SELECT ?1, ?2, ?3, ?4, ?5, ?6
		WHERE EXISTS (SELECT 1 FROM facts WHERE agent = ?1 AND run = ?2 AND step = ?3 AND key = ?4)
			OR (SELECT count(*) FROM facts WHERE agent = ?1 AND run = ?2) < ?7
		ON CONFLICT DO UPDATE SET value = excluded.value, n = excluded.n`)
	if err != nil {
		return err
	}
	defer ins.Close()
	oldest, err := tx.Prepare(`DELETE FROM facts WHERE agent = ?1 AND run = ?2 AND key = ?3
		AND step = (SELECT step FROM facts WHERE agent = ?1 AND run = ?2 AND key = ?3 ORDER BY n, step LIMIT 1)`)
	if err != nil {
		return err
	}
	defer oldest.Close()
	latest, err := tx.Prepare(`INSERT INTO job_facts (agent, job, key, value, run, step, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET value = excluded.value, run = excluded.run, step = excluded.step, at = excluded.at
		WHERE excluded.at >= at`)
	if err != nil {
		return err
	}
	defer latest.Close()
	now := time.Now().UnixMilli()
	slices.SortStableFunc(f.all, func(a, b newFact) int { return cmp.Compare(a.n, b.n) })
	last := map[string]newFact{} // of each key, whichever step reported it
	for _, x := range f.all {
		last[x.Key] = x
		done, err := rowsOf(ins.Exec(agent, run, x.Step, x.Key, x.Value, x.n, maxRunFacts))
		if err == nil && done == 0 { // the run is full: see newFacts.add
			if done, err = rowsOf(oldest.Exec(agent, run, x.Key)); err == nil && done > 0 {
				_, err = ins.Exec(agent, run, x.Step, x.Key, x.Value, x.n, maxRunFacts)
			}
		}
		if err != nil {
			return err
		}
	}
	for _, x := range last {
		at := min(x.ms, now) // or a fact of a machine whose clock was ahead would stay the latest
		if _, err := latest.Exec(agent, jobOf(run), x.Key, x.Value, run, x.Step, at); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`DELETE FROM job_facts WHERE agent = ?1 AND (job, key) IN (SELECT job, key FROM job_facts WHERE agent = ?1
		ORDER BY at DESC, job, key LIMIT -1 OFFSET ?2)`, agent, maxAgentFacts)
	return err
}

func rowsOf(r sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// Facts are a run's facts, by their steps in the order of the run, and by their keys.
func (st *SQLStore) Facts(agent, run string) ([]RunFact, error) {
	rows, err := st.db.Query(`SELECT step, key, value, n FROM facts WHERE agent = ? AND run = ?`, agent, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var f newFacts
	for rows.Next() {
		var x newFact
		if err := rows.Scan(&x.Step, &x.Key, &x.Value, &x.n); err != nil {
			return nil, err
		}
		f.all = append(f.all, x)
	}
	return f.inOrder(), rows.Err()
}

// LatestFacts are the latest values of the facts of each of an agent's jobs, or of every agent's if agent is "", by their
// jobs and keys.
func (st *SQLStore) LatestFacts(agent string) (map[string][]AgentFact, error) {
	where, args := "", []any{}
	if agent != "" {
		where, args = "WHERE f.agent = ?", append(args, agent)
	}
	rows, err := st.look.Query(`SELECT f.agent, f.job, f.key, f.value, f.run, f.step, f.at, coalesce(p.began > f.at AND p.run != f.run, 0)
		FROM job_facts AS f LEFT JOIN job_passed AS p ON p.agent = f.agent AND p.job = f.job `+where+` ORDER BY f.agent, f.job, f.key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string][]AgentFact{}
	for rows.Next() {
		var a string
		var f AgentFact
		if err := rows.Scan(&a, &f.Job, &f.Key, &f.Value, &f.Run, &f.Step, &f.At, &f.Old); err != nil {
			return nil, err
		}
		all[a] = append(all[a], f)
	}
	return all, rows.Err()
}

// FactRuns are the runs of an agent's job that reported a fact and stand after a place, the latest first, at most limit.
func (st *SQLStore) FactRuns(ctx context.Context, agent, job, key string, after place, limit int) ([]FactRun, error) {
	_, where, args := RunQuery{Agent: agent, Job: job, After: after}.where()
	rows, err := st.look.QueryContext(ctx, `SELECT r.run, r.started, f.step, f.value FROM (SELECT agent, run, started FROM runs
			WHERE `+where+` AND EXISTS (SELECT 1 FROM facts AS f WHERE f.agent = runs.agent AND f.run = runs.run AND f.key = ?)
			ORDER BY started DESC, run LIMIT ?) AS r
		JOIN facts AS f ON f.agent = r.agent AND f.run = r.run AND f.key = ? ORDER BY r.started DESC, r.run, f.n, f.step`, append(args, key, limit, key)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []FactRun
	for rows.Next() {
		var r FactRun
		var v FactValue
		if err := rows.Scan(&r.Run, &r.Started, &v.Step, &v.Value); err != nil {
			return nil, err
		}
		if n := len(all); n == 0 || all[n-1].Run != r.Run {
			all = append(all, r)
		}
		f := &all[len(all)-1]
		f.Values = append(f.Values, v)
	}
	return all, rows.Err()
}

// summary is what a run's scripts say of it, in the fact of that name: the last one that they reported.
func (st *SQLStore) summary(agent, run string) (string, error) {
	var s string
	err := st.db.QueryRow(`SELECT value FROM facts WHERE agent = ? AND run = ? AND key = ? ORDER BY n DESC LIMIT 1`, agent, run, summaryKey).Scan(&s)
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
	f := reportedIn(msgs)
	return f.inOrder()
}

func reportedIn(msgs []*upkeepv1.RunMsg) (f newFacts) {
	for i, msg := range msgs {
		if i > 0 && msgs[i-1].GetEvent().GetResult() != "" { // see ends
			break
		}
		f.add(uint64(i+1), msg.GetAtUnixMs(), msg.GetEvent())
	}
	return f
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
					last[id] = AgentFact{Job: id[1], Key: f.GetKey(), Value: f.GetValue(), Run: k[1], Step: msg.GetEvent().GetStep(), At: msg.GetAtUnixMs()}
				}
			}
		}
	}
	passed := map[[2]string]RunInfo{} // of each job, the latest run that passed
	for k, msgs := range m.runs {
		if len(msgs) == 0 {
			continue
		}
		left := func(m *upkeepv1.RunMsg) bool {
			return noteOfNotKept(m.GetLine().GetCommand(), m.GetEvent().GetStep(), m.GetEvent().GetText())
		}
		if r, id := info(k[1], msgs), [2]string{k[0], jobOf(k[1])}; !r.unblocks && slices.Contains(passes, r.Result) && r.Started >= passed[id].Started && !slices.ContainsFunc(msgs, left) {
			passed[id] = r
		}
	}
	all := map[string][]AgentFact{}
	for k, f := range last {
		p := passed[[2]string{k[0], k[1]}]
		f.Old = p.Started > f.At && p.Run != f.Run
		all[k[0]] = append(all[k[0]], f)
	}
	for _, facts := range all {
		slices.SortFunc(facts, func(a, b AgentFact) int { return cmp.Or(cmp.Compare(a.Job, b.Job), cmp.Compare(a.Key, b.Key)) })
	}
	return all, nil
}

func (m *memoryStore) FactRuns(ctx context.Context, agent, job, key string, after place, limit int) (all []FactRun, err error) {
	runs, err := m.Runs(ctx, RunQuery{Agent: agent, Job: job, After: after, Limit: math.MaxInt})
	for _, r := range runs {
		facts, _ := m.Facts(agent, r.Run)
		var values []FactValue
		for _, f := range facts {
			if f.Key == key {
				values = append(values, FactValue{f.Step, f.Value})
			}
		}
		if len(values) > 0 && len(all) < limit {
			all = append(all, FactRun{r.Run, r.Started, values})
		}
	}
	return all, err
}

// apiAgentFacts gives the latest value of each fact of each of an agent's jobs.
func (s *Server) apiAgentFacts(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	facts, err := s.store.LatestFacts(a)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the facts cannot be read: "+err.Error())
		return
	}
	reply(w, http.StatusOK, AgentFactsAnswer{append([]AgentFact{}, facts[a]...)})
}

// apiFactRuns gives what the runs of an agent's job reported as one fact.
func (s *Server) apiFactRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	job, key := r.PathValue("job"), r.PathValue("key")
	if !jobName.MatchString(job) || !factKey.MatchString(key) {
		fail(w, http.StatusBadRequest, fmt.Sprintf("%s is not a job's name, or %s is not a fact's", short(strconv.Quote(job)), short(strconv.Quote(key))))
		return
	}
	after, _, ok := paged(w, url.Values{"before": r.URL.Query()["before"]})
	if !ok {
		return
	}
	all, err := s.store.FactRuns(r.Context(), a, job, key, after, factRunsLimit+1)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the facts cannot be read: "+err.Error())
		return
	}
	more := ""
	if len(all) > factRunsLimit {
		all = all[:factRunsLimit]
		last := all[factRunsLimit-1]
		more = RunQuery{}.placeOf(RunInfo{Agent: a, Run: last.Run, Started: last.Started}).String()
	}
	reply(w, http.StatusOK, FactRunsAnswer{append([]FactRun{}, all...), more})
}

// apiFacts gives the latest facts of every agent's jobs, and where they are from, to find agents by them.
func (s *Server) apiFacts(w http.ResponseWriter, _ *http.Request, _ caller) {
	facts, err := s.store.LatestFacts("")
	if err != nil {
		fail(w, http.StatusInternalServerError, "the facts cannot be read: "+err.Error())
		return
	}
	all := FactsAnswer{map[string]map[string]map[string]string{}, map[string]map[string]map[string]FactFrom{}}
	for a, list := range facts {
		if !s.list.Load().has(a) {
			continue
		}
		values, from := map[string]map[string]string{}, map[string]map[string]FactFrom{}
		for _, f := range list {
			if values[f.Job] == nil {
				values[f.Job], from[f.Job] = map[string]string{}, map[string]FactFrom{}
			}
			values[f.Job][f.Key], from[f.Job][f.Key] = f.Value, FactFrom{f.Run, f.At, f.Old}
		}
		all.Agents[a], all.From[a] = values, from
	}
	reply(w, http.StatusOK, all)
}

// apiRunFacts gives a run's facts, by their steps.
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
		fail(w, http.StatusInternalServerError, "the facts cannot be read: "+err.Error())
	case !found:
		fail(w, http.StatusNotFound, fmt.Sprintf("the Upkeep server has no run %s of %s", short(run), a))
	default:
		reply(w, http.StatusOK, RunFactsAnswer{append([]RunFact{}, facts...)})
	}
}
