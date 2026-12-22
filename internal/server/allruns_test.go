package server

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// allRunsPlainly is what AllRuns says, read from every run that there is.
const allRunsPlainly = `SELECT agent, run, started, ended, result FROM (
		SELECT agent, run, started, ended, result, row_number() OVER (PARTITION BY agent ORDER BY started DESC, run) > (?1 + 1) / 2 AS more FROM runs)
	ORDER BY more, started DESC, agent, run LIMIT ?1`

// AllRuns reads only the latest runs of each agent, and says the same as if it had read all of them.
func TestAllRunsReadsTheLatest(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if all, err := st.AllRuns(10); err != nil || len(all) != 0 {
		t.Errorf("without a run: %v, %v", all, err)
	}
	const seed = 7
	rnd := rand.New(rand.NewPCG(seed, seed))
	for agent, n := range []int{0, 1, 3, 40, 200} {
		for run := range n {
			// Few times, so that many runs began at the same one.
			if _, err := st.db.Exec(`INSERT INTO runs (agent, run, n, started, ended, result) VALUES (?, ?, 1, ?, 5, 'succeeded')`,
				fmt.Sprintf("a%d.example.com", agent), fmt.Sprintf("patch-%d", run+1), 1000+rnd.IntN(60)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, limit := range []int{1, 2, 3, 7, 50, 81, 200, 1000} {
		rows, err := st.db.Query(allRunsPlainly, limit)
		if err != nil {
			t.Fatal(err)
		}
		var want []RunInfo
		for rows.Next() {
			var r RunInfo
			if err := rows.Scan(&r.Agent, &r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
				t.Fatal(err)
			}
			want = append(want, r)
		}
		slices.SortFunc(want, latestFirst)
		got, err := st.AllRuns(limit)
		name := func(r RunInfo) string { return fmt.Sprint(r.Agent, " ", r.Run, " ", r.Started) }
		if err != nil || !slices.EqualFunc(got, want, func(a, b RunInfo) bool { return name(a) == name(b) }) {
			t.Errorf("at most %d: %d runs, %v; from all of them %d", limit, len(got), err, len(want))
		}
	}
	rows, err := st.db.Query(`EXPLAIN QUERY PLAN `+allRunsQuery, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, not int
		var what string
		if err := rows.Scan(&id, &parent, &not, &what); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(what, "SCAN r") {
			t.Errorf("it reads every run: %s", what)
		}
		t.Log(what)
	}
}
