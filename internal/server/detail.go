package server

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

// What the page shows of a run besides its result (decision 49): who asked for it, how it ended in the agent's words, each
// step that it came to, from when to when, and its scripts' summary of it. Nothing is read out of the events' text.

// StepRun is a step that a run came to.
type StepRun struct {
	Name string `json:"name"`
	From int64  `json:"from"`          // Unix milliseconds of its first event
	To   int64  `json:"to,omitempty"`  // when the run went on from it, or ended; none while the run is at it
	Bad  bool   `json:"bad,omitempty"` // the last that the agent said of it is that something failed
}

// The most events of a run that its steps are made of, and the most steps: more than any real run has, and few enough
// that one agent's runs can't keep the server busy whenever somebody looks at a page.
const (
	maxRunEvents = 5000
	maxRunSteps  = 256
)

// runEvent is what stepsOf needs of a run's event.
type runEvent struct {
	at     int64
	step   string
	bad    bool
	result bool
}

// stepsOf are the steps that a run came to, by its events in their order. An event of no step, such as that the run asks
// for the lease, ends the step before it, unless that step goes on after it.
func stepsOf(events []runEvent) []StepRun {
	var all []StepRun
	for _, e := range events {
		last := len(all) - 1
		switch {
		case last+1 == maxRunSteps && e.step != all[last].Name && e.step != "":
		case e.step == "" || e.result:
			if last >= 0 && all[last].To == 0 {
				all[last].To = e.at
			}
		case last >= 0 && all[last].Name == e.step:
			all[last].To, all[last].Bad = 0, e.bad
		default:
			if last >= 0 && all[last].To == 0 {
				all[last].To = e.at
			}
			all = append(all, StepRun{Name: e.step, From: e.at, Bad: e.bad})
		}
	}
	return all
}

// Detail fills in who asked for each of the runs, how it ended, and its steps. Each has its agent. The index is named, as
// SQLite would read all of a run's output for its few events.
func (st *SQLStore) Detail(runs []RunInfo) error {
	for i := range runs {
		r := &runs[i]
		rows, err := st.db.Query(`SELECT at, substr(step, 1, 64), bad, result != '' FROM msgs INDEXED BY msgs_events
			WHERE agent = ? AND run = ? AND command = 0 ORDER BY n LIMIT ?`, r.Agent, r.Run, maxRunEvents)
		if err != nil {
			return err
		}
		var events []runEvent
		for rows.Next() {
			var e runEvent
			if err := rows.Scan(&e.at, &e.step, &e.bad, &e.result); err != nil {
				rows.Close()
				return err
			}
			if events = append(events, e); e.result {
				break // see ends
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		r.Steps = stepsOf(events)
		if last := len(r.Steps) - 1; last >= 0 && r.Steps[last].To == 0 { // it ended after more events than those
			r.Steps[last].To = r.Ended
		}
		if err := st.db.QueryRow(`SELECT substr(by, 1, 512) FROM msgs WHERE agent = ? AND run = ? AND n = 1`, r.Agent, r.Run).Scan(&r.By); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		asked, err := st.askedFor(r.Agent, r.Run)
		if err != nil {
			return err
		}
		r.By = whoAsked(r.By, asked)
		if r.Summary, err = st.summary(r.Agent, r.Run); err != nil {
			return err
		}
		if err := st.db.QueryRow(`SELECT taken, over FROM leases WHERE agent = ? AND run = ?`, r.Agent, r.Run).Scan(&r.LeaseTaken, &r.LeaseOver); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if r.Result == "" {
			continue
		}
		if err := st.db.QueryRow(`SELECT substr(text, 1, 4096) FROM msgs INDEXED BY msgs_events WHERE agent = ? AND run = ? AND command = 0 AND result = ? ORDER BY n LIMIT 1`,
			r.Agent, r.Run, r.Result).Scan(&r.Text); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// The lease of a group in its members' runs, as the agents tell it: for the group's page, and for when a member was last
// out. Who has it now is the agents' own word (decision 48).
const leasesSchema = `
CREATE TABLE IF NOT EXISTS leases (
	agent TEXT NOT NULL,
	run   TEXT NOT NULL,
	taken INTEGER NOT NULL DEFAULT 0, -- when the run got it; 0 if it was an earlier run's, or root's
	over  INTEGER NOT NULL DEFAULT 0, -- when the run ended it; 0 if the machine kept it
	PRIMARY KEY (agent, run)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS leases_over ON leases (agent, over);
`

// newLease is what a batch of a run's messages says of the lease. A run that asks for it again, as after a restart, has had
// it since the first time.
type newLease struct{ taken, over int64 }

func (n *newLease) add(at int64, says string) {
	switch {
	case says == link.LeaseTaken && n.taken == 0:
		n.taken = at
	case says == link.LeaseOver:
		n.over = at
	}
}

func addLease(tx *sql.Tx, agent, run string, n newLease) error {
	if n == (newLease{}) {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO leases (agent, run, taken, over) VALUES (?, ?, ?, ?) ON CONFLICT DO UPDATE SET
		taken = CASE taken WHEN 0 THEN excluded.taken ELSE taken END, over = max(over, excluded.over)`, agent, run, n.taken, n.over)
	return err
}

// LastOut is when a lease of an agent's was last over, or 0.
func (st *SQLStore) LastOut(agent string) (at int64, err error) {
	err = st.db.QueryRow(`SELECT coalesce(max(over), 0) FROM leases WHERE agent = ?`, agent).Scan(&at)
	return at, err
}

func (m *memoryStore) LastOut(agent string) (at int64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, msgs := range m.runs {
		for _, msg := range msgs {
			if k[0] == agent && msg.GetEvent().GetLease() == link.LeaseOver {
				at = max(at, msg.GetAtUnixMs())
			}
		}
	}
	return at, nil
}

// allRunsQuery reads only the latest runs of each agent, by the index: all of them are too many for a page that asks again every few
// seconds.
const allRunsQuery = `WITH RECURSIVE names (agent) AS (SELECT min(agent) FROM runs
		UNION ALL SELECT (SELECT min(r.agent) FROM runs AS r WHERE r.agent > names.agent) FROM names WHERE names.agent IS NOT NULL)
	SELECT agent, run, started, ended, result FROM (
		SELECT r.agent, r.run, r.started, r.ended, r.result,
			row_number() OVER (PARTITION BY r.agent ORDER BY r.started DESC, r.run) > (?1 + 1) / 2 AS more
		FROM names CROSS JOIN runs AS r ON r.agent = names.agent
			AND r.run IN (SELECT l.run FROM runs AS l WHERE l.agent = names.agent ORDER BY l.started DESC, l.run LIMIT ?1))
	ORDER BY more, started DESC, agent, run LIMIT ?1`

// AllRuns are the runs of every agent, the latest first, at most limit. Those of one agent beyond half of that come only where
// there is room, or an agent that has many would hide that another's failed.
func (st *SQLStore) AllRuns(limit int) ([]RunInfo, error) {
	rows, err := st.look.Query(allRunsQuery, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RunInfo
	for rows.Next() {
		var r RunInfo
		if err := rows.Scan(&r.Agent, &r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	slices.SortFunc(all, latestFirst)
	return all, rows.Err()
}

func latestFirst(a, b RunInfo) int {
	return cmp.Or(cmp.Compare(b.Started, a.Started), cmp.Compare(a.Agent, b.Agent), cmp.Compare(a.Run, b.Run))
}

func (m *memoryStore) Detail(runs []RunInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range runs {
		r := &runs[i]
		var events []runEvent
		var lease newLease
		ended := ""
		for n, msg := range m.runs[[2]string{r.Agent, r.Run}] {
			e, ok := msg.GetMsg().(*upkeepv1.RunMsg_Event)
			if !ok {
				continue
			}
			if n == 0 {
				r.By = whoAsked(e.Event.GetBy(), m.askedFor([2]string{r.Agent, r.Run}))
			}
			if had := ended; ends(ended, e.Event.GetResult()) {
				if ended = e.Event.GetResult(); ended != had {
					r.Text = e.Event.GetText()
				}
				if had != "" {
					continue
				}
			} else if ended != "" {
				continue
			}
			lease.add(msg.GetAtUnixMs(), e.Event.GetLease())
			if len(events) == maxRunEvents {
				continue
			}
			events = append(events, runEvent{msg.GetAtUnixMs(), e.Event.GetStep(), e.Event.GetBad(), e.Event.GetResult() != ""})
		}
		r.LeaseTaken, r.LeaseOver = lease.taken, lease.over
		r.Steps = stepsOf(events)
		if last := len(r.Steps) - 1; last >= 0 && r.Steps[last].To == 0 {
			r.Steps[last].To = r.Ended
		}
		for _, f := range factsOf(m.runs[[2]string{r.Agent, r.Run}]) {
			if v := cmp.Or(f.After, f.Before); f.Key == summaryKey {
				r.Summary = v.Value
			}
		}
	}
	return nil
}

func (m *memoryStore) AllRuns(limit int) ([]RunInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []RunInfo
	for k, msgs := range m.runs {
		if len(msgs) > 0 {
			r := info(k[1], msgs)
			r.Agent = k[0]
			all = append(all, r)
		}
	}
	slices.SortFunc(all, latestFirst)
	of := map[string]int{}
	var some, more []RunInfo
	for _, r := range all {
		if of[r.Agent]++; of[r.Agent] <= (limit+1)/2 {
			some = append(some, r)
		} else {
			more = append(more, r)
		}
	}
	some = append(some, more...)
	some = some[:min(limit, len(some))]
	slices.SortFunc(some, latestFirst)
	return some, nil
}
