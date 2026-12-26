package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// reported is an event of a step that reports facts: key=value.
func reported(at int64, step string, facts ...string) *upkeepv1.RunMsg {
	m := stepEvent(at, step, "step "+step+" reported something", false)
	for _, f := range facts {
		k, v, _ := strings.Cut(f, "=")
		m.GetEvent().Facts = append(m.GetEvent().Facts, &upkeepv1.Fact{Key: k, Value: v})
	}
	return m
}

func TestFacts(t *testing.T) {
	for _, s := range bothStores(t) {
		add := func(agent, run string, first uint64, msgs ...*upkeepv1.RunMsg) {
			t.Helper()
			if _, err := s.Add(agent, run, first, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		add("a.example.com", "patch-1", 1, event(10, "started", ""), reported(11, "pre-check", "pending=9", "kernel=5.14.1", "summary=9 pending"),
			reported(20, "patch", "pending=5", "installed=9", "pending=3", "summary=9 installed"), reported(30, "check", "pending=1"), reported(31, "check", "pending=0", "kernel=5.14.1"),
			event(32, "done", "succeeded"))
		add("a.example.com", "patch-1", 2, reported(11, "pre-check", "pending=1000")) // again: it is kept as it was
		add("a.example.com", "check-7", 1, reported(40, "check", "pending=2"))
		add("a.example.com", "check-6", 1, reported(15, "check", "pending=5", "disk=80")) // sent late: an older value
		add("b.example.com", "patch-1", 1, event(5, "started", ""), reported(6, "pre-check", "summary=only one"))

		facts, err := s.Facts("a.example.com", "patch-1")
		want := []RunFact{{"pre-check", "kernel", "5.14.1"}, {"pre-check", "pending", "9"}, {"pre-check", "summary", "9 pending"},
			{"patch", "installed", "9"}, {"patch", "pending", "3"}, {"patch", "summary", "9 installed"}, {"check", "kernel", "5.14.1"}, {"check", "pending", "0"}}
		if err != nil || !reflect.DeepEqual(facts, want) {
			got, _ := json.Marshal(facts)
			t.Errorf("%T: the run's facts are %s, %v", s, got, err)
		}
		latest, err := s.LatestFacts("a.example.com")
		if want := []AgentFact{{"check", "disk", "80", "check-6", "check", 15, false}, {"check", "pending", "2", "check-7", "check", 40, false},
			{"patch", "installed", "9", "patch-1", "patch", 20, false}, {"patch", "kernel", "5.14.1", "patch-1", "check", 31, false},
			{"patch", "pending", "0", "patch-1", "check", 31, false}, {"patch", "summary", "9 installed", "patch-1", "patch", 20, false}}; err != nil || len(latest) != 1 || !reflect.DeepEqual(latest["a.example.com"], want) {
			t.Errorf("%T: the latest facts are %+v, %v", s, latest, err)
		}
		if all, err := s.LatestFacts(""); err != nil || len(all) != 2 || len(all["b.example.com"]) != 1 {
			t.Errorf("%T: every agent's facts are %+v, %v", s, all, err)
		}
		runs := []RunInfo{{Agent: "a.example.com", Run: "patch-1"}, {Agent: "b.example.com", Run: "patch-1"}, {Agent: "a.example.com", Run: "check-7"}}
		if err := s.Detail(runs); err != nil || runs[0].Summary != "9 installed" || runs[1].Summary != "only one" || runs[2].Summary != "" {
			t.Errorf("%T: the summaries are %+v, %v", s, runs, err)
		}

		// An agent in the wrong hands: as many as an agent keeps of a run, and not without end over its runs.
		for run := range 10 {
			var many []string
			for i := range maxRunFacts + 6 {
				many = append(many, fmt.Sprintf("r%d.k%d=x", run, i))
			}
			add("c.example.com", fmt.Sprintf("patch-%d", run+1), 1, reported(int64(run), "patch", many[:100]...), reported(int64(run), "check", many[100:]...))
			add("c.example.com", fmt.Sprintf("patch-%d", run+1), 3, reported(int64(run), "check", "more=1", "still=2"), reported(int64(run), "patch", many[0]+"y"))
		}
		if facts, err := s.Facts("c.example.com", "patch-1"); err != nil || len(facts) != maxRunFacts || !slices.Contains(facts, RunFact{"patch", "r0.k0", "xy"}) {
			t.Errorf("%T: %d facts of a run with more, %v", s, len(facts), err)
		}
		if latest, err := s.LatestFacts("c.example.com"); err != nil || len(latest["c.example.com"]) > 10*(maxRunFacts+8) {
			t.Errorf("%T: %d facts, %v", s, len(latest["c.example.com"]), err)
		} else if _, disk := s.(*SQLStore); disk && len(latest["c.example.com"]) != maxAgentFacts {
			t.Errorf("%d facts of an agent are kept, not %d", len(latest["c.example.com"]), maxAgentFacts)
		}
	}
}

// A fact is old once a later run of its job passed without it: by when the runs began, and not one of another job, one that failed or
// goes on, or one that only unblocked the agent.
func TestOldFacts(t *testing.T) {
	const a = "a.example.com"
	for _, c := range []struct {
		later string
		at    int64
		end   *upkeepv1.RunEvent
		old   bool
	}{
		{"check-8", 50, &upkeepv1.RunEvent{Result: "succeeded"}, true},
		{"check-8", 50, &upkeepv1.RunEvent{Result: "nothing to do"}, true},
		{"check-8", 50, &upkeepv1.RunEvent{Result: "reboot pending"}, true},
		{"check-1", 50, &upkeepv1.RunEvent{Result: "succeeded"}, true}, // of a machine that was built anew
		{"check-8", 5, &upkeepv1.RunEvent{Result: "succeeded"}, false}, // it came late
		{"check-8", 50, &upkeepv1.RunEvent{Result: "failed"}, false},
		{"check-8", 50, &upkeepv1.RunEvent{}, false},
		{"check-8", 50, &upkeepv1.RunEvent{Result: "succeeded", Unblocks: "check-7"}, false},
		{"check-disk-8", 50, &upkeepv1.RunEvent{Result: "succeeded"}, false},
		{"patch-8", 50, &upkeepv1.RunEvent{Result: "succeeded"}, false},
	} {
		for _, s := range bothStores(t) {
			end := &upkeepv1.RunMsg{AtUnixMs: c.at + 2, Msg: &upkeepv1.RunMsg_Event{Event: c.end}}
			for run, msgs := range map[string][]*upkeepv1.RunMsg{
				"check-7": {event(10, "started", ""), reported(30, "check", "gone=1", "kept=1"), event(31, "done", "succeeded")},
				c.later:   {event(c.at, "started", ""), reported(c.at+1, "check", "kept=2"), end},
			} {
				if _, err := s.Add(a, run, 1, msgs, ""); err != nil {
					t.Fatal(err)
				}
			}
			facts, err := s.LatestFacts("")
			old := map[string]bool{}
			for _, f := range facts[a] {
				old[f.Job+" "+f.Key] = f.Old
			}
			if err != nil || old["check gone"] != c.old || old["check kept"] {
				t.Errorf("%T: with %s at %d, %v: %v, %v", s, c.later, c.at, c.end, old, err)
			}
		}
	}
}

// A run whose machine's clock was two hours ahead is no later than the ones after it. The store knows it by when it heard of the run, and
// one of a server that had not noted that yet finds the same.
func TestOldFactsOfAWrongClock(t *testing.T) {
	const a = "a.example.com"
	path := filepath.Join(t.TempDir(), "upkeep.db")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	add := func(run string, at int64, facts ...string) {
		t.Helper()
		if _, err := st.Born(a, run, at, time.Now().UnixMilli(), true, true); err != nil {
			t.Fatal(err)
		}
		for i, m := range []*upkeepv1.RunMsg{event(at, "started", ""), reported(at+1, "check", facts...), event(at+2, "done", "succeeded")} {
			if _, err := st.Add(a, run, uint64(i+1), []*upkeepv1.RunMsg{m}, ""); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	is := func(want string) {
		t.Helper()
		facts, err := st.LatestFacts(a)
		got := ""
		for _, f := range facts[a] {
			got += fmt.Sprintf("%s=%s %s %v, ", f.Key, f.Value, f.Run, f.Old)
		}
		if err != nil || got != want {
			t.Errorf("%s %v, want %s", got, err, want)
		}
	}
	ahead := time.Now().Add(2 * time.Hour).UnixMilli()
	add("check-7", ahead, "gone=1", "pending=1")
	is("gone=1 check-7 false, pending=1 check-7 false, ")
	if _, err := st.Born(a, "check-7", ahead-3600e3, time.Now().UnixMilli(), true, true); err != nil { // another run of that name
		t.Fatal(err)
	}
	is("gone=1 check-7.1 false, pending=1 check-7.1 false, ")
	add("check-8", time.Now().UnixMilli(), "pending=2")
	is("gone=1 check-7.1 true, pending=2 check-8 false, ")
	if _, err := st.db.Exec(`DROP TABLE job_passed`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	is("gone=1 check-7.1 true, pending=2 check-8 false, ")
	tx, err := st.db.Begin() // somebody writes, and takes long
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	read := make(chan error, 1)
	go func() {
		_, err := st.LatestFacts("")
		_, runs := st.FactRuns(ctx, a, "check", "pending", place{at: math.MaxInt64}, 5)
		read <- errors.Join(err, runs)
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Error(err)
		}
	case <-ctx.Done():
		t.Error("the facts wait for whoever writes")
		tx.Rollback()
	}
}

// A run whose facts the server left out, as the agent's day was full, makes nothing old: it may well have reported them.
func TestOldFactsOfAFullDay(t *testing.T) {
	bound(t, 64<<10, dayRuns)
	for i, st := range bothStores(t) {
		o := newOneAgent(t, st)
		is := func(when, want string) {
			t.Helper()
			facts, err := st.LatestFacts("a.example.com")
			got := ""
			for _, f := range facts["a.example.com"] {
				got += fmt.Sprintf("%s=%s %v, ", f.Key, f.Value, f.Old)
			}
			if err != nil || got != want {
				t.Errorf("store %d, %s: %s %v, want %s", i, when, got, err, want)
			}
		}
		o.send("check-1", 1, event(1000, "started", ""), reported(1001, "check", "gone=1", "pending=12"), event(1002, "done", "succeeded"))
		for n := range uint64(10) {
			o.send("loud-1", n+1, line(1000, 1, strings.Repeat("x", 8<<10)))
		}
		o.send("check-2", 1, event(1200, "started", ""), reported(1201, "check", "pending=40"), event(1202, "done", "succeeded"))
		is("after the full day", "gone=1 false, pending=12 false, ")
		if st, ok := st.(*SQLStore); ok { // and in a database of a server that noted nothing yet
			if _, err := st.db.Exec(`DROP TABLE job_passed`); err != nil {
				t.Fatal(err)
			}
			if err := passedPerJob(st.db); err != nil {
				t.Fatal(err)
			}
			is("filled anew", "gone=1 false, pending=12 false, ")
		}
		o.wait(aDay)
		o.send("check-3", 1, event(1300, "started", ""), reported(1301, "check", "pending=41"), event(1302, "done", "succeeded"))
		is("a day later", "gone=1 true, pending=41 false, ")
	}
}

// An agent that gives each run a job of its own fills no table, and what a run made old stays so when that run is deleted.
func TestPassedJobsAreFew(t *testing.T) {
	const a = "a.example.com"
	st, err := OpenStore(filepath.Join(t.TempDir(), "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ran := func(run string, at int64, facts ...string) {
		t.Helper()
		if _, err := st.Add(a, run, 1, []*upkeepv1.RunMsg{event(at, "started", ""), reported(at+1, "check", facts...), event(at+2, "done", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := range int64(maxAgentFacts + 20) {
		ran(fmt.Sprintf("job%d-1", i), 100+i)
	}
	few := func(when string) {
		t.Helper()
		var n, first int
		if err := st.db.QueryRow(`SELECT count(*), min(began) FROM job_passed`).Scan(&n, &first); err != nil || n != maxAgentFacts || first != 120 {
			t.Errorf("%s: %d jobs, the first from %d, %v", when, n, first, err)
		}
	}
	few("noted at each end")
	if _, err := st.db.Exec(`DROP TABLE job_passed`); err != nil {
		t.Fatal(err)
	}
	if err := passedPerJob(st.db); err != nil {
		t.Fatal(err)
	}
	few("filled from the runs")

	ran("check-1", 5000, "gone=1")
	ran("check-2", 6000)
	if err := st.Forget(7000, [][2]string{{a, "check-2"}}); err != nil {
		t.Fatal(err)
	}
	if facts, err := st.LatestFacts(a); err != nil || len(facts[a]) != 1 || !facts[a][0].Old {
		t.Errorf("once the run that made it old is deleted: %+v, %v", facts, err)
	}
}

// One fact over a job's runs goes back to the first. A job whose name begins the same has its own.
func TestFactRuns(t *testing.T) {
	const a, path = "a.example.com", "/agents/a.example.com/jobs/check/facts/pending"
	for i, st := range bothStores(t) {
		pp := newPeople(t, a, "b.example.com")
		pp.srv.UseStore(st)
		add := func(agent, run string, msgs ...*upkeepv1.RunMsg) {
			t.Helper()
			if _, err := st.Add(agent, run, 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		const n = 2*factRunsLimit + 3
		for k := range int64(n) {
			add(a, fmt.Sprintf("check-%d", k+1), reported(k*10, "check", fmt.Sprintf("pending=%d", k/factRunsLimit), "other=x"))
		}
		add(a, "check-disk-1", reported(15, "check", "pending=80"))
		add(a, "patch-1", reported(15, "check", "pending=81"))
		add("b.example.com", "check-1", reported(15, "check", "pending=82"))
		add(a, "check-9000", reported(16, "check", "other=x"))
		if some, err := st.FactRuns(t.Context(), a, "check", "pending", place{at: 31}, 3); err != nil || len(some) != 3 || some[2].Run != "check-2" { // one without it is no gap
			t.Errorf("store %d: of three from %+v, %v", i, some, err)
		}

		seen, _ := walk(t, pp, path, url.Values{}, func(x FactRunsAnswer) (names []string, at []int64, more string, _ map[string]int) {
			for _, v := range x.Values {
				names, at = append(names, v.Run+"="+v.Values[0].Value), append(at, v.Started)
			}
			if len(names) > factRunsLimit {
				t.Errorf("store %d: %d at once", i, len(names))
			}
			return names, at, x.More, nil
		})
		if len(seen) != n || seen["check-1=0"] != 1 || seen[fmt.Sprintf("check-%d=2", n)] != 1 {
			t.Errorf("store %d: %d values of %d", i, len(seen), n)
		}
	}
}

// One fact in each run has a value for each step that reported it, in the order of the run.
func TestFactRunsBySteps(t *testing.T) {
	for _, st := range bothStores(t) {
		for i, msgs := range [][]*upkeepv1.RunMsg{
			{reported(1, "pre-check", "x=1")},
			{reported(2, "pre-check", "x=5"), reported(2, "patch", "x=3", "y=1"), reported(2, "check", "x=1"), reported(2, "check", "x=0")},
			{reported(3, "check", "x=2", "y=2")},
		} {
			if _, err := st.Add("a.example.com", fmt.Sprintf("patch-%d", i+1), 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		pp := newPeople(t, "a.example.com")
		pp.srv.UseStore(st)
		var got []string
		for _, v := range ask[FactRunsAnswer](t, pp, "/agents/a.example.com/jobs/patch/facts/x", nil).Values {
			got = append(got, fmt.Sprint(v.Run, " ", v.Values))
		}
		if want := []string{"patch-3 [{check 2}]", "patch-2 [{pre-check 5} {patch 3} {check 0}]", "patch-1 [{pre-check 1}]"}; !slices.Equal(got, want) {
			t.Errorf("%T: %q", st, got)
		}
	}
}

// A database of 0.1.0 loses no fact: also a restored copy is one. Its run that goes on gets the rest by step, and a step that reported
// a key on both sides has the value that it said last.
func TestFactsOfAnOlderDatabase(t *testing.T) {
	const a = "a.example.com"
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	for run, msgs := range map[string][]*upkeepv1.RunMsg{
		"patch-1": {event(10, "started", ""), stepEvent(11, "pre-check", "began", false), stepEvent(12, "patch", "began", false), stepEvent(13, "drain", "put back", false),
			stepEvent(14, "check", "began", false), event(15, "done", "succeeded")},
		"patch-2": {event(20, "started", ""), stepEvent(21, "pre-check", "began", false), stepEvent(22, "patch", "began", false)},
		"patch-4": {event(30, "started", ""), stepEvent(31, "pre-check", "began", false), stepEvent(32, "patch", "began", false)}, // the rest were too many to keep
	} {
		if _, err := st.Add(a, run, 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`DROP TABLE facts;
		CREATE TABLE facts (agent TEXT NOT NULL, run TEXT NOT NULL, key TEXT NOT NULL, before INTEGER NOT NULL, value TEXT NOT NULL, step TEXT NOT NULL, PRIMARY KEY (agent, run, key, before)) WITHOUT ROWID;
		INSERT INTO facts (agent, run, key, before, value, step) VALUES
			('a.example.com', 'patch-1', 'pending', 1, '9', 'pre-check'), ('a.example.com', 'patch-1', 'pending', 0, '0', 'check'),
			('a.example.com', 'patch-1', 'pods', 1, '12', 'drain'), ('a.example.com', 'patch-1', 'pods', 0, '3', 'drain'),
			('a.example.com', 'patch-1', 'summary', 0, '9 installed', 'patch'), ('a.example.com', 'patch-1', 'kernel', 1, '5.14', 'pre-check'),
			('a.example.com', 'patch-2', 'pending', 1, '4', 'pre-check'), ('a.example.com', 'patch-2', 'pending', 0, '2', 'patch'),
			('a.example.com', 'patch-4', 'pending', 1, '4', 'pre-check'), ('a.example.com', 'patch-4', 'pending', 0, '2', 'after'),
			('a.example.com', 'patch-3', 'pending', 0, '1', 'check'), ('a.example.com', 'patch-3', 'pending', 1, '2', 'pre-check')`); err != nil {
		t.Fatal(err)
	}
	for _, again := range []string{"at the first start", "at the next one"} {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		for run, want := range map[string]string{
			"patch-1": "[{pre-check kernel 5.14} {pre-check pending 9} {patch summary 9 installed} {drain pods 3} {check pending 0}]",
			"patch-2": "[{pre-check pending 4} {patch pending 2}]",
			"patch-3": "[{pre-check pending 2} {check pending 1}]", // without its messages
			"patch-4": "[{pre-check pending 4} {after pending 2}]",
		} {
			if facts, err := st.Facts(a, run); err != nil || fmt.Sprint(facts) != want {
				t.Errorf("%s, %s: %v, %v", again, run, facts, err)
			}
		}
		if s, err := st.summary(a, "patch-1"); s != "9 installed" || err != nil {
			t.Errorf("%s, its summary: %q, %v", again, s, err)
		}
	}
	var tables int
	if err := st.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name GLOB 'facts*'`).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("%d tables of facts, %v", tables, err)
	}
	if _, err := st.Add(a, "patch-2", 4, []*upkeepv1.RunMsg{reported(23, "patch", "pending=1", "summary=3 installed"), reported(24, "check", "pending=0")}, ""); err != nil {
		t.Fatal(err)
	}
	if facts, err := st.Facts(a, "patch-2"); err != nil || fmt.Sprint(facts) != "[{pre-check pending 4} {patch pending 1} {patch summary 3 installed} {check pending 0}]" {
		t.Errorf("the run that went on: %v, %v", facts, err)
	}
}

// What an agent would not send as a fact is not kept, and the rest is.
func TestTidyFacts(t *testing.T) {
	m := reported(1, "patch", "a=1", "B=2", "=3", "c=\x1b[31m", "d="+strings.Repeat("x", maxFactValue+1), "e=x\xff", "f=two\nlines", "g=")
	m.GetEvent().Facts = append(m.GetEvent().Facts, nil)
	tidy(m, time.UnixMilli(2))
	none := reported(1, "", "a=1") // of no step
	if tidy(none, time.UnixMilli(2)); len(none.GetEvent().GetFacts()) != 0 {
		t.Errorf("%v is left", none.GetEvent().GetFacts())
	}
	var got []string
	for _, f := range m.GetEvent().GetFacts() {
		got = append(got, f.Key+"="+f.Value)
	}
	if strings.Join(got, " ") != "a=1 g=" {
		t.Errorf("%q are left", got)
	}
}

func TestFactsAPI(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.srv.store.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{reported(11, "pre-check", "pending=9"), reported(20, "patch", "pending=0")}, "")
	pp.srv.store.Add("c.example.com", "patch-1", 1, []*upkeepv1.RunMsg{reported(11, "patch", "pending=1")}, "") // it was taken out of the list
	for _, c := range []struct {
		path string
		code int
		body string
	}{
		{"/api/v1/agents/a.example.com/facts", 200, `{"facts":[{"job":"patch","key":"pending","value":"0","run":"patch-1","step":"patch","at":20}]}`},
		{"/api/v1/agents/b.example.com/facts", 200, `{"facts":[]}`},
		{"/api/v1/agents/c.example.com/facts", 404, `is not in the Upkeep server's list`},
		{"/api/v1/agents/a.example.com/runs/patch-1/facts", 200, `{"facts":[{"step":"pre-check","key":"pending","value":"9"},{"step":"patch","key":"pending","value":"0"}]}`},
		{"/api/v1/agents/a.example.com/runs/patch-2/facts", 404, `has no run patch-2 of a.example.com`},
		{"/api/v1/facts", 200, `{"agents":{"a.example.com":{"patch":{"pending":"0"}}},"from":{"a.example.com":{"patch":{"pending":{"run":"patch-1","at":20}}}}}`},
		{"/api/v1/agents/a.example.com/jobs/patch/facts/pending", 200, `{"values":[{"run":"patch-1","started":11,"values":[{"step":"pre-check","value":"9"},{"step":"patch","value":"0"}]}]}`},
		{"/api/v1/agents/b.example.com/jobs/patch/facts/pending", 200, `{"values":[]}`},
		{"/api/v1/agents/c.example.com/jobs/patch/facts/pending", 404, `is not in the Upkeep server's list`},
		{"/api/v1/agents/a.example.com/jobs/Patch/facts/pending", 400, `\"Patch\" is not a job's name`},
		{"/api/v1/agents/a.example.com/jobs/patch/facts/Pending", 400, `\"Pending\" is not a fact's`},
		{"/api/v1/agents/a.example.com/jobs/patch/facts/pending?before=x", 400, `before is what an earlier answer said as more`},
	} {
		resp, body := pp.get("GET", c.path, "op-token-of-at-least-32-characters")
		if resp.StatusCode != c.code || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %s", c.path, resp.StatusCode, body)
		}
		if resp, _ := pp.get("GET", c.path, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d", c.path, resp.StatusCode)
		}
	}
	pp.srv.store.Add("a.example.com", "patch-2", 1, []*upkeepv1.RunMsg{event(30, "started", ""), event(31, "done", "succeeded")}, "")
	if _, body := pp.get("GET", "/api/v1/facts", "op-token-of-at-least-32-characters"); !strings.Contains(body, `"pending":{"run":"patch-1","at":20,"old":true}`) {
		t.Errorf("a fact that is not reported any more: %s", body)
	}
}

func TestFindOutput(t *testing.T) {
	for _, s := range bothStores(t) {
		for i := range 250 {
			text := "nothing here"
			if i%50 == 0 {
				text = fmt.Sprintf("  Upgrading   : OpenSSL-libs-3.2.%d 50%% done", i)
			}
			s.Add("a.example.com", fmt.Sprintf("patch-%d", i+1), 1, []*upkeepv1.RunMsg{event(int64(i), "started, openssl", ""), line(int64(i), 1, text), line(int64(i), 1, "Complete!")}, "")
		}
		for _, c := range []struct {
			text  string
			limit int
			want  string
		}{
			{"openssl", 10, "patch-201 patch-151 patch-101"}, {"openssl", 2, "patch-201 patch-151"}, {"50% D", 1, "patch-201"}, {"_pen", 10, ""}, {"Complete", 1, "patch-250"},
		} {
			found, err := s.FindOutput(t.Context(), c.text, c.limit)
			var got []string
			for _, f := range found.Runs {
				got = append(got, f.Run)
			}
			if err != nil || found.Cut || found.Back != 0 || strings.Join(got, " ") != c.want {
				t.Errorf("%T: %q is in %v, %+v, %v; want %s", s, c.text, got, found, err, c.want)
			}
		}
		if found, _ := s.FindOutput(t.Context(), "openssl", 1); len(found.Runs) != 1 || found.Runs[0].Text != "Upgrading : OpenSSL-libs-3.2.200 50% done" || found.Runs[0].Job != "patch" {
			t.Errorf("%T: %+v", s, found)
		}
		// The runs of one agent do not hide another's.
		s.Add("b.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(1, "started", ""), line(1, 1, "openssl, long ago")}, "")
		if found, _ := s.FindOutput(t.Context(), "openssl", 8); len(found.Runs) != foundOfOne+1 || found.Runs[foundOfOne].Agent != "b.example.com" {
			t.Errorf("%T: %+v", s, found)
		}
	}
	// When the time is up, it says so, and that is not an error. Here it has not looked in any run yet.
	st := bothStores(t)[0].(*SQLStore)
	st.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(7, "started", "")}, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if found, err := st.FindOutput(ctx, "x", 1); err != nil || found.Runs != nil || !found.Cut || found.Back != 0 {
		t.Errorf("%+v, %v", found, err)
	}
	if got := around(strings.Repeat("ø", 500)+"needle"+strings.Repeat("ø", 500), "needle"); !strings.Contains(got, "needle") || len(got) > foundText || strings.Contains(got, "?") {
		t.Errorf("%d bytes: %s", len(got), got)
	}
}

// The search reads through a connection that cannot write.
func TestLookOnly(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.look.Exec(`DELETE FROM runs`); err == nil {
		t.Error("it writes")
	}
}

func TestFindAPI(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.store.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(7, "started", ""), line(8, 1, "Upgrading: openssl")}, "")
	for _, c := range []struct {
		q    string
		code int
		body string
	}{
		{"open", 200, `{"runs":[{"agent":"a.example.com","run":"patch-1","job":"patch","started":7,"text":"Upgrading: openssl"}]}`},
		{"nope", 200, `{"runs":[]}`}, {"ab", 400, "of 3 to 200 bytes"}, {strings.Repeat("x", 201), 400, "of 3 to 200 bytes"},
	} {
		if resp, body := pp.get("GET", "/api/v1/find?q="+c.q, "op-token-of-at-least-32-characters"); resp.StatusCode != c.code || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %s", c.q, resp.StatusCode, body)
		}
	}
}

// All agents connect after the server's start, which is one line in the feed, and so is an agent that restarts.
func TestCameAndWent(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	s := pp.srv
	feed := func(query string) (texts []string) {
		t.Helper()
		var got struct{ Entries []Entry }
		_, body := pp.get("GET", "/api/v1/activity"+query, "op-token-of-at-least-32-characters")
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		for _, e := range got.Entries {
			texts = append(texts, strings.TrimSpace(e.Agent+" "+e.Text))
		}
		return texts
	}
	if e, ok := s.allCame(); ok {
		t.Errorf("nobody has connected, and it says %q", e.Text)
	}
	went := func(a, text string) {
		s.mu.Lock()
		s.gone[a] = went{at: s.now()}
		s.mu.Unlock()
		s.noteConnection(Entry{Agent: a, Text: text})
	}
	s.noteCame("a.example.com", "boot-1", "1.0")
	pp.wait(3 * time.Second)
	s.noteCame("b.example.com", "boot-1", "1.0")
	if e, ok := s.allCame(); !ok || e.Text != "all 2 agents connected within 3s of the Upkeep server's start" {
		t.Errorf("all have connected: %q, %v", e.Text, ok)
	}
	if got := feed(""); got != nil {
		t.Errorf("after the start, the feed has %q", got)
	}
	if got := feed("?agent=a.example.com&kind=connection"); !reflect.DeepEqual(got, []string{"a.example.com connected, version 1.0"}) {
		t.Errorf("the agent's feed has %q", got)
	}
	pp.wait(10 * time.Second)
	went("a.example.com", "disconnected") // its agent restarts, with a new version
	pp.wait(2 * time.Second)
	s.noteCame("a.example.com", "boot-1", "1.1")
	pp.wait(time.Hour)
	went("a.example.com", "went down for its reboot")
	pp.wait(3 * time.Minute)
	s.noteCame("a.example.com", "boot-2", "1.1")
	went("b.example.com", "disconnected")
	want := []string{"b.example.com disconnected", "a.example.com back after a reboot, away for 3m0s", "a.example.com went down for its reboot", "a.example.com reconnected after 2s, version 1.1"}
	got := feed("?kind=connection")
	if len(got) > 1 && strings.HasPrefix(got[0], "a.") { // at the same time
		got[0], got[1] = got[1], got[0]
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the feed has %q, want %q", got, want)
	}
	// The agent's own feed has each, and so does the feed of all once there is a reason.
	if got := feed("?agent=a.example.com&kind=connection"); len(got) != 5 || got[3] != "a.example.com disconnected" {
		t.Errorf("the agent's feed has %q", got)
	}
	went("a.example.com", "disconnected: its line is gone from the list")
	pp.wait(5 * time.Second)
	s.noteCame("a.example.com", "boot-2", "1.1")
	if got := feed("?kind=connection")[:2]; !reflect.DeepEqual(got, []string{"a.example.com reconnected after 5s, version 1.1", "a.example.com disconnected: its line is gone from the list"}) {
		t.Errorf("the feed has %q", got)
	}
	// A new stream takes the place of one that the server thought was well, long after the agent was last away.
	pp.wait(90 * time.Hour)
	s.noteCame("a.example.com", "boot-2", "1.1")
	pp.wait(time.Hour)
	s.noteCame("a.example.com", "boot-3", "1.1")
	if got := feed("?kind=connection")[:2]; !reflect.DeepEqual(got, []string{"a.example.com back after a reboot, before the Upkeep server knew that it was away",
		"a.example.com connected again, before the Upkeep server knew that it was away, version 1.1"}) {
		t.Errorf("the feed has %q", got)
	}
}

func TestNotAllCame(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com")
	pp.srv.noteCame("b.example.com", "boot-1", "1.0")
	pp.wait(startFor - time.Second)
	if e, ok := pp.srv.allCame(); ok {
		t.Errorf("too soon, and it says %q", e.Text)
	}
	pp.wait(time.Second)
	if e, ok := pp.srv.allCame(); !ok || e.Text != "1 of 5 agents connected within 2m0s of the Upkeep server's start, and not a.example.com, c.example.com, d.example.com and 1 more" {
		t.Errorf("%q, %v", e.Text, ok)
	}
}

// What an agent sends is written once a batch, however often it says it.
func TestFactsOfABatch(t *testing.T) {
	for _, s := range bothStores(t) {
		var msgs []*upkeepv1.RunMsg
		for i := range 1000 {
			msgs = append(msgs, reported(int64(i), "pre-check", fmt.Sprintf("n=%d", i), fmt.Sprintf("m=%d", i), fmt.Sprintf("k%d=x", i)))
		}
		if _, err := s.Add("a.example.com", "patch-1", 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
		facts, err := s.Facts("a.example.com", "patch-1")
		if err != nil || len(facts) != maxRunFacts || !slices.ContainsFunc(facts, func(f RunFact) bool { return f.Key == "n" && f.Value == "999" }) {
			t.Errorf("%T: %d facts, %v", s, len(facts), err)
		}
	}
}

// In a run that is full the last value of a key takes the place of its oldest, whether its messages come together or one by one. It
// stands for the run, and for the job.
func TestFactsOfAFullRun(t *testing.T) {
	const a, n = "a.example.com", maxRunFacts/2 - 3
	steps := []string{"pre-check", "patch", "post-check"}
	var msgs []*upkeepv1.RunMsg
	for i, step := range steps {
		facts := []string{"summary=" + step}
		for k := range n {
			facts = append(facts, fmt.Sprintf("k%d=%d", k, i))
		}
		msgs = append(msgs, reported(int64(i+1), step, facts...))
	}
	msgs = append(msgs, reported(9, "after", "new=1", "k0=9"), event(10, "done", "succeeded"))
	for _, together := range []bool{true, false} {
		for _, s := range bothStores(t) {
			for i, m := range msgs {
				if together && i > 0 {
					break
				}
				some := []*upkeepv1.RunMsg{m}
				if together {
					some = msgs
				}
				if _, err := s.Add(a, "patch-1", uint64(i+1), some, ""); err != nil {
					t.Fatal(err)
				}
			}
			facts, err := s.Facts(a, "patch-1")
			if err != nil || len(facts) != maxRunFacts || slices.Contains(facts, RunFact{"pre-check", "k9", "0"}) || !slices.Contains(facts, RunFact{"after", "k0", "9"}) {
				t.Errorf("%T, together %v: %d facts, %v", s, together, len(facts), err)
			}
			for _, step := range []string{"summary", "k1", fmt.Sprintf("k%d", n-1)} {
				if !slices.ContainsFunc(facts, func(f RunFact) bool { return f.Step == "post-check" && f.Key == step }) {
					t.Errorf("%T, together %v: post-check's %s is lost", s, together, step)
				}
			}
			latest, err := s.LatestFacts(a)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range latest[a] {
				if want := map[string]string{"summary": "post-check", "k0": "9", "new": "1"}[f.Key]; f.Value != cmp.Or(want, "2") {
					t.Errorf("%T, together %v: the job has %+v", s, together, f)
				}
			}
			runs := []RunInfo{{Agent: a, Run: "patch-1"}}
			if err := s.Detail(runs); err != nil || runs[0].Summary != "post-check" {
				t.Errorf("%T, together %v: the run's summary is %q, %v", s, together, runs[0].Summary, err)
			}
		}
	}
}

// A step that reports a key again in a full run takes no other step's place, and comes last then.
func TestFactsAgainInAFullRun(t *testing.T) {
	const a = "a.example.com"
	var rest []string
	for i := range maxRunFacts - 2 {
		rest = append(rest, fmt.Sprintf("k%d=x", i))
	}
	for _, s := range bothStores(t) {
		for i, m := range []*upkeepv1.RunMsg{reported(1, "pre-check", "x=1"), reported(2, "patch", "x=2"), reported(3, "patch", rest...), reported(4, "pre-check", "x=3"), reported(5, "pre-check", "x=4")} {
			if _, err := s.Add(a, "patch-1", uint64(i+1), []*upkeepv1.RunMsg{m}, ""); err != nil {
				t.Fatal(err)
			}
		}
		runs, err := s.FactRuns(t.Context(), a, "patch", "x", place{}, 9)
		if got := fmt.Sprint(runs); err != nil || got != "[{patch-1 1 [{patch 2} {pre-check 4}]}]" {
			t.Errorf("%T: %s, %v", s, got, err)
		}
		if facts, err := s.Facts(a, "patch-1"); err != nil || len(facts) != maxRunFacts {
			t.Errorf("%T: %d facts, %v", s, len(facts), err)
		}
	}
}

// A database of a server that kept an agent's latest facts together gets them by job, from its runs, and only once.
func TestFactsPerJob(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		run string
		msg *upkeepv1.RunMsg
	}{
		{"find-updates-9", reported(10, "list", "pending=8")}, {"find-updates-10", reported(20, "list", "pending=0", "kernel=5")},
		{"patch-1", reported(12, "pre-check", "pending=8", "free=1")}, {"patch-2.1", reported(5, "patch", "pending=99")},
	} {
		if _, err := st.Add("a.example.com", x.run, 1, []*upkeepv1.RunMsg{x.msg}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Add("a.example.com", "patch-1", 2, []*upkeepv1.RunMsg{reported(15, "patch", "pending=3")}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM job_facts; CREATE TABLE latest_facts (agent TEXT, key TEXT)`); err != nil {
		t.Fatal(err)
	}
	want := []AgentFact{{"find-updates", "kernel", "5", "find-updates-10", "list", 20, false}, {"find-updates", "pending", "0", "find-updates-10", "list", 20, false},
		{"patch", "free", "1", "patch-1", "pre-check", 12, false}, {"patch", "pending", "3", "patch-1", "patch", 12, false}}
	for range 2 {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		if got, err := st.LatestFacts("a.example.com"); err != nil || !reflect.DeepEqual(got["a.example.com"], want) {
			t.Errorf("%+v, %v", got, err)
		}
	}
	st.Close()
}
