package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// Finding text in the output of the runs that the server has, the newest first (decision 50). It reads the runs one after
// another until it has enough, and stops after findFor: there is no index, which would be as big as the output.

// Found is a run whose output has the text, and the first line of it that does.
type Found struct {
	Agent   string `json:"agent"`
	Run     string `json:"run"`
	Job     string `json:"job"`
	Started int64  `json:"started"`
	Text    string `json:"text"` // the line, or the part of a long one around what was looked for
}

// How little and how much text is looked for; how many runs are found, and how many of one agent, so that the runs of one
// do not hide the others'; how long it may take, and how long in one run; how many may look at once; and how much of a line
// is given.
const (
	findLeast  = 3
	findMost   = 200
	foundLimit = 8
	foundOfOne = 3
	findFor    = 2 * time.Second
	findInOne  = findFor / 4
	finders    = 2
	foundText  = 160
)

// Search is what a search found, the newest run first.
type Search struct {
	Runs []Found `json:"runs"`
	// The time was up, or a run took too much of it, before it had looked in every run. Then Back is the start of the
	// earliest run that it looked in, in Unix milliseconds, or 0 if it looked in none.
	Cut  bool  `json:"cut,omitempty"`
	Back int64 `json:"back_to,omitempty"`
}

// FindOutput finds the latest runs whose output has text in it, at most foundOfOne of an agent and limit in all. Of the
// letters, only a to z are found whatever their case, as that is all that SQLite knows. When ctx ends first, it gives what
// it has.
func (st *SQLStore) FindOutput(ctx context.Context, text string, limit int) (Search, error) {
	var s Search
	of, back := map[string]int{}, int64(0)
	for last := (Found{Started: 1<<63 - 1}); ; {
		page, err := st.runsBefore(ctx, last)
		if err != nil {
			s.Cut, s.Back = true, back
			return s, unlessLate(ctx, err)
		}
		if len(page) == 0 {
			if s.Cut {
				s.Back = back
			}
			return s, nil
		}
		for _, r := range page {
			last = r
			if of[r.Agent] == foundOfOne {
				continue
			}
			line, hit, err := st.findIn(ctx, r, text)
			switch {
			case ctx.Err() != nil:
				s.Cut, s.Back = true, back
				return s, nil
			case errors.Is(err, context.DeadlineExceeded): // only this run's part of the time: the others get theirs
				s.Cut = true
				continue
			case err != nil:
				return s, err
			}
			back = r.Started
			if !hit {
				continue
			}
			of[r.Agent]++
			r.Job, r.Text = jobOf(r.Run), around(line, text)
			if s.Runs = append(s.Runs, r); len(s.Runs) == limit {
				return s, nil
			}
		}
	}
}

// findIn gives the first line of a run's output that has text in it, if it finds one within findInOne.
func (st *SQLStore) findIn(ctx context.Context, r Found, text string) (line string, hit bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, findInOne)
	defer cancel()
	err = st.look.QueryRowContext(ctx, `SELECT text FROM msgs WHERE agent = ? AND run = ? AND command > 0 AND instr(lower(text), lower(?)) > 0
		ORDER BY n LIMIT 1`, r.Agent, r.Run, text).Scan(&line)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil && ctx.Err() != nil:
		err = ctx.Err()
	}
	return line, err == nil, err
}

// unlessLate is no error when it is only that the time was up.
func unlessLate(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// runsBefore are the next runs to look in, the latest first, after one of them.
func (st *SQLStore) runsBefore(ctx context.Context, r Found) ([]Found, error) {
	rows, err := st.look.QueryContext(ctx, `SELECT agent, run, started FROM runs WHERE (started, agent, run) < (?, ?, ?)
		ORDER BY started DESC, agent DESC, run DESC LIMIT 100`, r.Started, r.Agent, r.Run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []Found
	for rows.Next() {
		var f Found
		if err := rows.Scan(&f.Agent, &f.Run, &f.Started); err != nil {
			return nil, err
		}
		page = append(page, f)
	}
	return page, rows.Err()
}

// around is the part of a line around what was looked for, on one line, as a page can show it.
func around(line, text string) string {
	i := max(0, strings.Index(strings.ToLower(line), strings.ToLower(text))-foundText/4)
	for i < len(line) && !utf8.RuneStart(line[i]) {
		i++
	}
	return strings.Join(strings.Fields(shown(line[min(i, len(line)):], foundText)), " ")
}

func (m *memoryStore) FindOutput(ctx context.Context, text string, limit int) (s Search, err error) {
	runs, err := m.Runs(ctx, RunQuery{Limit: math.MaxInt})
	of := map[string]int{}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range runs {
		msgs := m.runs[[2]string{r.Agent, r.Run}]
		i := slices.IndexFunc(msgs, func(x *upkeepv1.RunMsg) bool {
			return x.GetLine() != nil && strings.Contains(strings.ToLower(x.GetLine().GetText()), strings.ToLower(text))
		})
		if i >= 0 && len(s.Runs) < limit && of[r.Agent] < foundOfOne {
			of[r.Agent]++
			s.Runs = append(s.Runs, Found{r.Agent, r.Run, jobOf(r.Run), r.Started, around(msgs[i].GetLine().GetText(), text)})
		}
	}
	return s, err
}

// apiFind finds ?q= in the output of the runs.
func (s *Server) apiFind(w http.ResponseWriter, r *http.Request, _ caller) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) < findLeast || len(q) > findMost || !utf8.ValidString(q) {
		fail(w, http.StatusBadRequest, fmt.Sprintf("q is what to look for in the output, of %d to %d bytes", findLeast, findMost))
		return
	}
	select {
	case s.finding <- struct{}{}:
		defer func() { <-s.finding }()
	case <-time.After(findFor):
		fail(w, http.StatusTooManyRequests, "others look for something in the output now; try again soon")
		return
	case <-r.Context().Done():
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), findFor) // from now on: it does not get less for having waited
	defer cancel()
	found, err := s.store.FindOutput(ctx, q, foundLimit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the output cannot be read: "+err.Error())
		return
	}
	found.Runs = append([]Found{}, found.Runs...)
	reply(w, http.StatusOK, found)
}
