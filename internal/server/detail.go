package server

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// What the page shows of a run besides its result (decision 49): who asked for it, how it ended in the agent's words, and
// each step that it came to, from when to when. All of it is in the run's events; nothing is read out of their text.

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
			events = append(events, e)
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
		if r.Result == "" {
			continue
		}
		if err := st.db.QueryRow(`SELECT substr(text, 1, 4096) FROM msgs INDEXED BY msgs_events WHERE agent = ? AND run = ? AND command = 0 AND result != '' ORDER BY n DESC LIMIT 1`,
			r.Agent, r.Run).Scan(&r.Text); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// AllRuns are the runs of every agent, the latest first, at most limit.
func (st *SQLStore) AllRuns(limit int) ([]RunInfo, error) {
	rows, err := st.db.Query(`SELECT agent, run, started, ended, result FROM runs ORDER BY started DESC, agent, run LIMIT ?`, limit)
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
	return all, rows.Err()
}

func (m *memoryStore) Detail(runs []RunInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range runs {
		r := &runs[i]
		var events []runEvent
		for n, msg := range m.runs[[2]string{r.Agent, r.Run}] {
			e, ok := msg.GetMsg().(*upkeepv1.RunMsg_Event)
			if !ok {
				continue
			}
			if n == 0 {
				r.By = e.Event.GetBy()
			}
			if e.Event.GetResult() != "" {
				r.Text = e.Event.GetText()
			}
			if len(events) == maxRunEvents {
				continue
			}
			events = append(events, runEvent{msg.GetAtUnixMs(), e.Event.GetStep(), e.Event.GetBad(), e.Event.GetResult() != ""})
		}
		r.Steps = stepsOf(events)
		if last := len(r.Steps) - 1; last >= 0 && r.Steps[last].To == 0 {
			r.Steps[last].To = r.Ended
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
	slices.SortFunc(all, func(a, b RunInfo) int {
		return cmp.Or(cmp.Compare(b.Started, a.Started), cmp.Compare(a.Agent, b.Agent), cmp.Compare(a.Run, b.Run))
	})
	return all[:min(limit, len(all))], nil
}
