package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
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

const opToken = "op-token-of-at-least-32-characters"

func latestFirst(a, b RunInfo) int { return order(RunQuery{}.placeOf(a), RunQuery{}.placeOf(b)) }

// allRunsPlainly is every run, the latest first, and whether it is among its agent's first ?1 of its 24 hours.
const allRunsPlainly = `SELECT agent, run, started, ended, result, row_number() OVER (PARTITION BY agent, ((SELECT max(started) FROM runs) - started) / 86400000 ORDER BY started DESC, run) <= ?1
	FROM runs ORDER BY started DESC, agent, run`

func TestAllRunsReadsTheLatest(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{store: st}
	if l, err := gather([]source{s.runsFrom(t.Context(), RunQuery{})}, place{}, 10, 5); err != nil || len(l.Items) != 0 || l.More != "" {
		t.Errorf("without a run: %v, %v", l, err)
	}
	const seed = 7
	rnd := rand.New(rand.NewPCG(seed, seed))
	for agent, n := range []int{0, 1, 3, 40, 200} {
		for run := range n {
			// Few times, so that many runs began at the same one.
			if _, err := st.db.Exec(`INSERT INTO runs (agent, run, n, started, ended, result) VALUES (?, ?, 1, ?, 5, 'succeeded')`,
				fmt.Sprintf("a%d.example.com", agent), fmt.Sprintf("patch-%d", run+1), 86400000*(1+rnd.IntN(3))+rnd.IntN(60)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, limit := range []int{1, 2, 3, 7, 50, 81, 200, 1000} {
		rows, err := st.db.Query(allRunsPlainly, (limit+1)/2)
		if err != nil {
			t.Fatal(err)
		}
		var want, over []string
		left := map[string]int{}
		for of := map[string]int{}; rows.Next() && len(want) < limit; {
			var r RunInfo
			var own bool
			if err := rows.Scan(&r.Agent, &r.Run, &r.Started, &r.Ended, &r.Result, &own); err != nil {
				t.Fatal(err)
			}
			name := RunQuery{}.placeOf(r).String()
			if !own {
				over = append(over, name)
				of[r.Agent]++
				continue
			}
			for a, n := range of {
				left[a] += n
			}
			clear(of)
			want, over = append(want, name), nil
		}
		rows.Close()
		want = append(want, over[:min(limit-len(want), len(over))]...) // nothing is behind these
		l, err := gather([]source{s.runsFrom(t.Context(), RunQuery{})}, place{}, limit, (limit+1)/2)
		var got []string
		for _, it := range l.Items {
			got = append(got, it.String())
		}
		if err != nil || !slices.Equal(got, want) || !maps.Equal(l.LeftOut, left) || (l.More == "") != (limit == 1000) {
			t.Errorf("at most %d: %d runs, %v left out, then %q, %v; from all of them %d, and %v", limit, len(got), l.LeftOut, l.More, err, len(want), left)
		}
	}
}

// ask gets an answer of the API as a viewer or more, and fails the test if there is none.
func ask[T any](t *testing.T, pp *people, path string, q url.Values) (a T) {
	t.Helper()
	resp, body := pp.get("GET", "/api/v1"+path+"?"+q.Encode(), opToken)
	if resp.StatusCode != 200 {
		t.Fatalf("%s?%s: %d %s", path, q.Encode(), resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// walk goes from the newest of a list to its oldest by what each answer says as more, and gives what it saw and what it was told was
// left out. page gives a part's names and times.
func walk[T any](t *testing.T, pp *people, path string, q url.Values, page func(T) (names []string, at []int64, more string, out map[string]int)) (map[string]int, map[string]int) {
	t.Helper()
	seen, left, last := map[string]int{}, map[string]int{}, int64(math.MaxInt64)
	for n := 0; ; n++ {
		names, at, more, out := page(ask[T](t, pp, path, q))
		for i, name := range names {
			if seen[name]++; seen[name] > 1 {
				t.Errorf("%s?%s: %s comes twice", path, q.Encode(), name)
			}
			if at[i] > last {
				t.Errorf("%s?%s: %s is newer than the one before it", path, q.Encode(), name)
			}
			last = at[i]
		}
		for a, n := range out {
			left[a] += n
		}
		if more == "" {
			return seen, left
		}
		if n > 200 || len(names) == 0 {
			t.Fatalf("%s?%s: %d parts, the last with %d in it, and it says that there are more", path, q.Encode(), n, len(names))
		}
		q.Set("before", more)
	}
}

func runsPage(a RunsAnswer) (names []string, at []int64, more string, out map[string]int) {
	for _, r := range a.Runs {
		names, at = append(names, r.Agent+"/"+r.Run), append(at, r.Started)
	}
	return names, at, a.More, a.LeftOut
}

func feedPage(a ActivityAnswer) (names []string, at []int64, more string, out map[string]int) {
	for _, e := range a.Entries {
		name := e.Agent + "/" + e.Run
		if e.Run == "" || e.Kind != actRun {
			name = fmt.Sprint(e.Kind, " ", e.Text)
		}
		names, at = append(names, name), append(at, e.At)
	}
	return names, at, a.More, a.LeftOut
}

// What one agent has beyond its share of a day is counted, of its runs and of its connections by themselves, and no agent is named
// that has no more.
func TestLeftOut(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	day := (24 * time.Hour).Milliseconds()
	for i, st := range bothStores(t) {
		pp := newPeople(t, a, b)
		pp.srv.UseStore(st)
		at := pp.clock().UnixMilli()/day*day - 10*day
		run := func(agent string, n, at int64) {
			t.Helper()
			if _, err := st.Add(agent, fmt.Sprintf("patch-%d", n), 1, []*upkeepv1.RunMsg{event(at, "started", ""), event(at, "done", "succeeded")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		for n := range int64(150) {
			st.SaveEntry(Entry{At: at + n, Kind: actPerson, By: "ann", Text: fmt.Sprint("asked ", n)})
		}
		run(b, 1, at+500)
		for n := range int64(feedOfOne + 10) {
			st.SaveEntry(Entry{At: at + 1000 + n, Kind: actConnection, Agent: a, Text: fmt.Sprint("connected ", n)})
			run(a, n+1, at+1000+n)
		}
		first := ask[ActivityAnswer](t, pp, "/activity", nil)
		if len(first.Entries) != feedLimit || !maps.Equal(first.LeftOut, map[string]int{a: 20}) || first.Entries[99].Kind == actPerson || first.Entries[101].Kind != actPerson {
			t.Errorf("store %d: %d entries, and %v left out, of 20", i, len(first.Entries), first.LeftOut)
		}
		if next := ask[ActivityAnswer](t, pp, "/activity", url.Values{"before": {first.More}}); len(next.Entries) != 51 || next.More != "" || next.LeftOut != nil {
			t.Errorf("store %d: then %d entries, and %v left out", i, len(next.Entries), next.LeftOut)
		}
		// Its own list has all, however many a day.
		if own := ask[ActivityAnswer](t, pp, "/activity", url.Values{"agent": {a}}); len(own.Entries) != 2*(feedOfOne+10) || own.LeftOut != nil {
			t.Errorf("store %d: %d entries of %s, and %v left out", i, len(own.Entries), a, own.LeftOut)
		}
	}
}

// Around midnight one agent has one share, not two: the others' failures of last night are in the first answer.
func TestShareAroundMidnight(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	day := (24 * time.Hour).Milliseconds()
	for i, st := range bothStores(t) {
		pp := newPeople(t, a, b)
		pp.srv.UseStore(st)
		midnight, minute := pp.clock().UnixMilli()/day*day, time.Minute.Milliseconds()
		run := func(agent string, n, at int64, result string) {
			t.Helper()
			if _, err := st.Add(agent, fmt.Sprintf("patch-%d", n), 1, []*upkeepv1.RunMsg{event(at, "started", ""), event(at, "done", result)}, ""); err != nil {
				t.Fatal(err)
			}
		}
		run(b, 1, midnight-180*minute, "failed")
		for n := range int64(300) {
			run(a, n+1, midnight+(n-150)*minute/2, "succeeded")
			st.SaveEntry(Entry{At: midnight + (n-150)*minute/2, Kind: actConnection, Agent: a, Text: fmt.Sprint("connected ", n)})
		}
		for path, page := range map[string]func() []string{
			"/activity": func() []string {
				names, _, _, _ := feedPage(ask[ActivityAnswer](t, pp, "/activity", nil))
				return names
			},
			"/runs": func() []string { names, _, _, _ := runsPage(ask[RunsAnswer](t, pp, "/runs", nil)); return names },
		} {
			if names := page(); !slices.Contains(names, b+"/patch-1") {
				t.Errorf("store %d: %s has %d things, and none of %s", i, path, len(names), b)
			}
		}
	}
}

// An agent with very many runs in a day costs an answer only so much: it ends early, and the next goes on right after it.
func TestReadsOnlySoMany(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const n = 2*readMost + 500
	if _, err := st.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO runs (agent, run, n, started, ended, result)
		SELECT 'a.example.com', 'patch-' || i, 1, 1e9 + i, 1e9 + i, 'succeeded' FROM n UNION ALL SELECT 'b.example.com', 'patch-1', 1, 1e9, 1e9, 'failed'`, n); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: st}
	seen, left, parts := 0, 0, 0
	for after := (place{}); ; parts++ {
		l, err := gather([]source{s.runsFrom(t.Context(), RunQuery{})}, after, 200, 50)
		if err != nil {
			t.Fatal(err)
		}
		if seen, left = seen+len(l.Items), left+l.LeftOut["a.example.com"]; l.More == "" {
			if last := l.Items[len(l.Items)-1].Run; last.Agent != "b.example.com" {
				t.Errorf("the last is %+v", last)
			}
			break
		}
		if after, err = parsePlace(l.More); err != nil {
			t.Fatal(err)
		}
	}
	if seen+left != n+1 || parts != 2 {
		t.Errorf("%d seen and %d left out of %d, in %d parts and one", seen, left, n+1, parts)
	}
	given, up := context.WithCancel(t.Context())
	up()
	if _, err := st.Runs(given, RunQuery{Limit: 1}); err == nil {
		t.Error("it reads on for a request that was given up")
	}
	if n := st.look.Stats().MaxOpenConnections; n <= finders {
		t.Errorf("the pages share %d connections with %d searches", n, finders)
	}
}

// Where a list can begin and go on: also at things without a time, and not at a time that nothing can have.
func TestEdgesOfBefore(t *testing.T) {
	const a = "a.example.com"
	for i, st := range bothStores(t) {
		pp := newPeople(t, a)
		pp.srv.UseStore(st)
		for n := range runsLimit + 10 {
			if _, err := st.Add(a, fmt.Sprintf("patch-%d", n+1), 1, []*upkeepv1.RunMsg{event(0, "started", ""), event(0, "done", "succeeded")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		if seen, _ := walk(t, pp, "/agents/"+a+"/runs", url.Values{}, runsPage); len(seen) != runsLimit+10 {
			t.Errorf("store %d: %d runs without a time, of %d", i, len(seen), runsLimit+10)
		}
		for _, before := range []string{"0", "-1", "0.0.0", "5.0.0", "5.0.-1", "9223372036854775807", "9223372036854775807.0.1", "1.5", "5.3.1", "5.1.a", "x", " 5"} {
			if resp, body := pp.get("GET", "/api/v1/activity?before="+url.QueryEscape(before), opToken); resp.StatusCode != 400 {
				t.Errorf("before=%s: %d %.100s", before, resp.StatusCode, body)
			}
		}
	}
}

// How something ended that this server has no word for is found as unknown, and what is found by a result has one.
func TestResultsAreFound(t *testing.T) {
	const a = "a.example.com"
	for i, st := range bothStores(t) {
		pp := newPeople(t, a)
		pp.srv.UseStore(st)
		for n, result := range []string{"succeeded", "timed out", "unknown", "failed", ""} {
			msgs := []*upkeepv1.RunMsg{event(int64(n+1), "started", ""), event(int64(n+1), "done", result)}
			if _, err := st.Add(a, fmt.Sprintf("patch-%d", n+1), 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		for _, e := range []Entry{{At: 1, Kind: actPerson, By: "ann", Text: "asked"}, {At: 1, Kind: actConnection, Agent: a, Text: "connected"}, {At: 9, Kind: actRun, Schedule: "lb", N: 1, Result: "melted"}} {
			if err := st.SaveEntry(e); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.SaveDocument(Document{Revision: 1}, Change{Revision: 1, At: 2, By: "ann", What: []string{"added lb"}}, nil); err != nil {
			t.Fatal(err)
		}
		for result, want := range map[string][]string{"unknown": {"run ", a + "/patch-3", a + "/patch-2"}, "failed": {a + "/patch-4"}, "failed,unknown": {"run ", a + "/patch-4", a + "/patch-3", a + "/patch-2"}, "refused": nil} {
			if names, _, _, _ := feedPage(ask[ActivityAnswer](t, pp, "/activity", url.Values{"result": {result}})); !slices.Equal(names, want) {
				t.Errorf("store %d, %s: %q, and not %q", i, result, names, want)
			}
		}
	}
}

// What an agent refused is found by that, also from before the server noted it as a result.
func TestOldRefusalsAreFound(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"asked for patch, which the agent refused: it is blocked", "asked for patch, and does not know whether it runs", "quarantined the agent"} {
		if err := st.SaveEntry(Entry{At: 5, Kind: actPerson, By: "ann", Agent: "a.example.com", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if st, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if all, err := st.Entries(t.Context(), EntryQuery{Results: []string{"refused"}, Limit: 10}); err != nil || len(all) != 1 || all[0].By != "ann" || !strings.HasSuffix(all[0].Text, "refused: it is blocked") {
		t.Errorf("%+v, %v", all, err)
	}
	if all, err := st.Entries(t.Context(), EntryQuery{Limit: 10}); err != nil || len(all) != 3 {
		t.Errorf("%d entries, %v", len(all), err)
	}
}

// Of a small fleet the whole year is there, also what lies between two things that are far apart.
func TestSmallFleet(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	day := (24 * time.Hour).Milliseconds()
	for i, st := range bothStores(t) {
		pp := newPeople(t, a, b)
		pp.srv.UseStore(st)
		at, runs := pp.clock().UnixMilli()-365*day, 0
		if err := st.SaveEntry(Entry{At: at, Kind: actPerson, By: "ann", Text: "asked"}); err != nil {
			t.Fatal(err)
		}
		for d := range int64(364) {
			for k, agent := range []string{a, b} {
				if k == 1 && d%7 != 0 {
					continue
				}
				if _, err := st.Add(agent, fmt.Sprintf("patch-%d", d+1), 1, []*upkeepv1.RunMsg{event(at+(d+1)*day, "started", ""), event(at+(d+1)*day, "done", "succeeded")}, ""); err != nil {
					t.Fatal(err)
				}
				runs++
			}
		}
		for path, page := range map[string]func() (map[string]int, map[string]int){
			"/activity": func() (map[string]int, map[string]int) { return walk(t, pp, "/activity", url.Values{}, feedPage) },
			"/runs":     func() (map[string]int, map[string]int) { return walk(t, pp, "/runs", url.Values{}, runsPage) },
		} {
			if seen, left := page(); len(left) != 0 || len(seen) < runs {
				t.Errorf("store %d: %s has %d of %d runs, and left out %v", i, path, len(seen), runs, left)
			}
		}
	}
}

// The server keeps so many entries of an agent, and says of which it dropped some, and since when it has all.
func TestDropped(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	pp := newPeople(t, a, b)
	pp.srv.UseStore(st)
	many := func(kind, agent string, from, n int) {
		t.Helper()
		if _, err := st.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < ?4 - 1)
			INSERT INTO activity (at, kind, agent, entry) SELECT i + ?3, ?1, ?2, json_object('at', i + ?3, 'kind', ?1, 'agent', ?2, 'text', 'x') FROM n`, kind, agent, from, n); err != nil {
			t.Fatal(err)
		}
	}
	saves := func(kind, agent string, at int64) {
		t.Helper()
		if err := st.SaveEntry(Entry{At: at, Kind: kind, Agent: agent, Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	is := func(q url.Values, want ...Dropped) {
		t.Helper()
		if got := ask[ActivityAnswer](t, pp, "/activity", q).Dropped; !slices.Equal(got, want) {
			t.Errorf("%v: %v, and not %v", q, got, want)
		}
	}
	many(actConnection, a, 1, keptOfAgent-1)
	saves(actConnection, a, keptOfAgent)
	is(nil)
	for i := range int64(5) {
		saves(actConnection, a, keptOfAgent+1+i)
	}
	is(nil, Dropped{actConnection, a, 5})
	is(url.Values{"kind": {actConnection}}, Dropped{actConnection, a, 5})
	is(url.Values{"kind": {actPerson}})
	is(url.Values{"agent": {b}})
	is(url.Values{"result": {"failed"}}) // none of them can be a connection
	is(url.Values{"result": {"failed"}, "kind": {actConnection}})
	// An agent's own list has its starts too, which the page calls connections.
	many(actStart, a, 50, keptOfAgent)
	saves(actStart, a, 1e6)
	is(url.Values{"agent": {a}}, Dropped{actConnection, a, 50})
	many(actPerson, b, 1, keptOfAgent)
	saves(actPerson, b, 1e6)
	is(nil, Dropped{actConnection, a, 5}, Dropped{actPerson, b, 1})

	// After a year the entries go, but not by a clock that is years ahead.
	const year = int64(365 * 24 * 60 * 60 * 1000)
	forgets := func(before int64, want int) {
		t.Helper()
		var n int
		if err := errors.Join(st.ForgetEntries(before), st.db.QueryRow(`SELECT count(*) FROM activity`).Scan(&n)); err != nil || n != want {
			t.Errorf("%d are left, and not %d: %v", n, want, err)
		}
	}
	all := 3 * keptOfAgent
	forgets(9*year, all)
	if _, err := st.Add(a, "patch-1", 1, ran(year+10, "succeeded", ""), ""); err != nil {
		t.Fatal(err)
	}
	forgets(3, all-1)       // b's second one, as its first is gone
	forgets(9*year, all-12) // those before 10
	is(nil)                 // all that came since the last that was dropped is there, and nothing older is kept

	// A database that the server of 0.1.0 wrote: it kept the last 10,000 of each kind, whoever they were of.
	if _, err := st.db.Exec(`DELETE FROM activity; CREATE INDEX activity_kind ON activity (kind, id)`); err != nil {
		t.Fatal(err)
	}
	many(actConnection, a, 100, 9999)
	many(actConnection, b, 200, 1)
	many(actPerson, b, 300, 9999)
	for range 2 {
		st.Close()
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		pp.srv.UseStore(st)
		is(nil, Dropped{actConnection, "", 100})
		is(url.Values{"agent": {b}}, Dropped{actConnection, "", 100})
		many(actPerson, b, 20_000, 10) // more than 0.1.0 kept, and nothing is dropped
	}

	// Of more agents than that it says it of the latest.
	var latest []Dropped
	for i := range int64(droppedSaid + 5) {
		d := Dropped{actAlert, fmt.Sprintf("m%02d.example.com", i), 1000 + i}
		if _, err := st.db.Exec(`INSERT INTO activity_dropped (kind, agent, at) VALUES (?, ?, ?)`, d.Kind, d.Agent, d.At); err != nil {
			t.Fatal(err)
		}
		latest = append([]Dropped{d}, latest...)
	}
	is(nil, latest[:20]...)
}

// The runs that passed in a schedule's run stand under that one once it has ended, and the others for themselves.
func TestRunsUnderTheirSchedules(t *testing.T) {
	const a, b, c, d, e = "a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"
	path := filepath.Join(t.TempDir(), DBFile)
	sqlite, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { sqlite.Close() }()
	for name, st := range map[string]Store{"memory": NewMemoryStore(), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			pp := newPeople(t, a, b, c, d, e)
			pp.srv.UseStore(st)
			feed := func(q url.Values) (all string) {
				t.Helper()
				for _, x := range ask[ActivityAnswer](t, pp, "/activity", q).Entries {
					all += fmt.Sprintf("%s%s ", strings.TrimSuffix(x.Agent, ".example.com"), cmp.Or(strings.TrimPrefix(x.Run, "patch"), x.Schedule))
				}
				return strings.TrimSpace(all)
			}
			in := func(agent, run string) string {
				t.Helper()
				if of := ask[RunAnswer](t, pp, "/agents/"+agent+"/runs/"+run, nil).ScheduleRun; of != nil {
					return fmt.Sprintf("%s #%d", of.Schedule, of.N)
				}
				return ""
			}
			at := int64(1e12)
			ends := func(agent, run, result string, by ...string) {
				t.Helper()
				at += 1000
				for _, by := range by {
					if err := st.Asked(agent, run, by, at, 0); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := st.Add(agent, run, 1, ran(at, result, ""), ""); err != nil {
					t.Fatal(err)
				}
			}
			ends(a, "patch-1", "succeeded", "schedule nightly")
			ends(b, "patch-1", "nothing to do", "schedule nightly")
			ends(c, "patch-1", "failed", "schedule nightly")
			ends(a, "patch-2", "succeeded")                     // by hand
			ends(d, "patch-1", "succeeded", "schedule nightly") // after the schedule had given up on it
			ends(e, "patch-1", "reboot pending", "schedule nightly, run now by ann")
			ends(a, "patch-3", "succeeded", "schedule weekly")
			// Of another schedule's run with the same number, the entry was never written.
			if err := st.SaveRun(&SchedRun{Schedule: "weekly", N: 7, Started: 1e12, Ended: at, Result: "succeeded", Agents: []Turn{{Agent: a, Run: "patch-3", State: "succeeded"}}}); err != nil {
				t.Fatal(err)
			}
			run := &SchedRun{Schedule: "nightly", N: 7, Started: 1e12, Agents: []Turn{{Agent: a, Run: "patch-1", State: "succeeded"}, {Agent: b, Run: "patch-1", State: "nothing to do"},
				{Agent: c, Run: "patch-1", State: "failed"}, {Agent: d, Run: "patch-1", State: turnLost}, {Agent: e, Run: "patch-1", State: "reboot pending"}, {Agent: "f.example.com", State: turnSkipped}}}
			pp.srv.sched.going["nightly"] = &going{run: run}
			if err := st.SaveRun(run); err != nil {
				t.Fatal(err)
			}
			const each = "a-3 e-1 d-1 a-2 c-1 b-1 a-1"
			if got := feed(nil); got != each {
				t.Errorf("while the schedule's run goes on: %s", got)
			}
			if of := pp.srv.sched.turnOf("f.example.com", "patch-1", 0); of != nil {
				t.Errorf("another agent's run with that name is in %v", of)
			}
			if in(a, "patch-1") != "nightly #7" || in(a, "patch-2") != "" {
				t.Errorf("while it goes on, a's runs are in %s and %s", in(a, "patch-1"), in(a, "patch-2"))
			}
			delete(pp.srv.sched.going, "nightly")
			run.Ended, run.Result = at+500, "failed"
			if err := st.SaveRun(run); err != nil {
				t.Fatal(err)
			}
			if got := feed(nil); got != each {
				t.Errorf("without the entry of the schedule's run nothing stands for them: %s", got)
			}
			if err := st.SaveEntry(Entry{At: run.Ended, Kind: actRun, Schedule: "nightly", N: 7, Result: "failed"}); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				for _, x := range []struct {
					q    url.Values
					want string
				}{{nil, "nightly a-3 d-1 a-2 c-1"}, {url.Values{"kind": {actRun}}, "nightly a-3 d-1 a-2 c-1"}, {url.Values{"agent": {b}}, "b-1"},
					{url.Values{"result": {"succeeded,nothing to do"}}, "a-3 d-1 a-2 b-1 a-1"}, {url.Values{"kind": {actPerson}}, ""}} {
					if got := feed(x.q); got != x.want {
						t.Errorf("%v: %q, want %q", x.q, got, x.want)
					}
				}
				for of, want := range map[[2]string]string{{a, "patch-1"}: "nightly #7", {c, "patch-1"}: "nightly #7", {d, "patch-1"}: "nightly #7", {a, "patch-3"}: "weekly #7", {a, "patch-2"}: ""} {
					if got := in(of[0], of[1]); got != want {
						t.Errorf("%v is in the schedule's run %s, want %s", of, got, want)
					}
				}
			}
			check()
			if name == "sqlite" { // as 0.1.0 left it
				for _, q := range []string{`DROP INDEX runs_apart`, `ALTER TABLE runs DROP COLUMN schedule`, `ALTER TABLE runs DROP COLUMN turn_of`, `ALTER TABLE runs DROP COLUMN under`} {
					if _, err := sqlite.db.Exec(q); err != nil {
						t.Fatal(q, err)
					}
				}
				for range 2 {
					sqlite.Close()
					if sqlite, err = OpenStore(path); err != nil {
						t.Fatal(err)
					}
					st = sqlite
					pp.srv.UseStore(st)
					check()
				}
				// 0.1.0 opened it again meanwhile, and its runs of then have no place yet.
				if _, err := sqlite.db.Exec(`UPDATE runs SET schedule = NULL, turn_of = NULL, under = NULL; CREATE INDEX activity_kind ON activity (kind, id)`); err != nil {
					t.Fatal(err)
				}
				sqlite.Close()
				if sqlite, err = OpenStore(path); err != nil {
					t.Fatal(err)
				}
				st = sqlite
				pp.srv.UseStore(st)
				check()
			}
			// The agent tells of a run only after the schedule had given up on it, and its run had ended.
			late := &SchedRun{Schedule: "nightly", N: 8, Started: 2e12, Ended: 2e12 + 1, Result: "failed", Agents: []Turn{{Agent: b, Run: "patch-9", State: turnLost}}}
			if err := st.SaveRun(late); err != nil {
				t.Fatal(err)
			}
			at += 1000
			for i, agent := range []string{b, c} {
				by, told := []string{"schedule nightly, run now by ann", "ann"}[i], ran(at+int64(i), "succeeded", "")
				told[0].GetEvent().By = throughServer + by
				if err := st.Asked(agent, "patch-9", by, at+int64(i), 0); err != nil {
					t.Fatal(err)
				}
				if _, err := st.Add(agent, "patch-9", 1, told, ""); err != nil {
					t.Fatal(err)
				}
			}
			if in(b, "patch-9") != "nightly #8" || in(c, "patch-9") != "" {
				t.Errorf("runs of which an agent told late are in %s and %s", in(b, "patch-9"), in(c, "patch-9"))
			}
			// The machine is rebuilt: its older run gets another name, and stays under the schedule's.
			if old, err := st.Born(a, "patch-1", at+9000, at+9000, true, true); old != "patch-1.1" || err != nil {
				t.Fatal(old, err)
			}
			ends(a, "patch-1", "succeeded")
			if got := feed(nil); got != "a-1 c-9 b-9 nightly a-3 d-1 a-2 c-1" || in(a, "patch-1.1") != "nightly #7" || in(a, "patch-1") != "" {
				t.Errorf("after a rebuild: %s; the older one is in %s and the new one in %s", got, in(a, "patch-1.1"), in(a, "patch-1"))
			}
		})
	}
}

// What a schedule's run that passed hides from the feed is only what it asked for, and what passed: whatever an agent does with the names of
// its runs, and whatever becomes of a run later.
func TestRunsThatNoScheduleHides(t *testing.T) {
	const a, b, c, d = "a.example.com", "b.example.com", "c.example.com", "d.example.com"
	for i, st := range bothStores(t) {
		pp := newPeople(t, a, b, c, d)
		pp.srv.UseStore(st)
		is := func(when, want string) {
			t.Helper()
			var all []string
			for _, x := range ask[ActivityAnswer](t, pp, "/activity", nil).Entries {
				all = append(all, strings.TrimSpace(strings.TrimSuffix(x.Agent, ".example.com")+" "+cmp.Or(x.Run, x.Schedule)+" "+cmp.Or(x.Result, "goes on")))
			}
			if got := strings.Join(all, ", "); got != want {
				t.Errorf("store %d, %s: %s\nwant %s", i, when, got, want)
			}
		}
		add := func(agent, run string, first uint64, by string, msgs ...*upkeepv1.RunMsg) {
			t.Helper()
			if by != "" {
				if err := st.Asked(agent, run, by, msgs[0].GetAtUnixMs(), 0); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.Add(agent, run, first, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		in := func(agent, run string, want TurnOf) {
			t.Helper()
			var got TurnOf
			if of := ask[RunAnswer](t, pp, "/agents/"+agent+"/runs/"+run, nil).ScheduleRun; of != nil {
				got = *of
			}
			if got != want {
				t.Errorf("store %d: %s of %s is in %v, want %v", i, run, agent, got, want)
			}
		}
		const at = int64(1e12)
		nightly := TurnOf{"nightly", 7}
		add(c, "patch-4", 1, "ann", ran(at, "succeeded", "")...)
		// c was rebuilt with a clock that is behind: the schedule got another patch-4, which has not said anything yet.
		if err := st.Asked(c, "patch-4", "schedule nightly", at-5000, 0); err != nil {
			t.Fatal(err)
		}
		add(a, "patch-1", 1, "schedule nightly", ran(at+1000, "succeeded", "")...)
		add(b, "patch-1", 1, "schedule nightly", ran(at+2000, "succeeded", "")...)
		if _, err := st.Born(d, "patch-1", at+3000, at+3000, true, true); err != nil {
			t.Fatal(err)
		}
		add(d, "patch-1", 1, "schedule nightly", ran(at+3000, "succeeded", "")...)
		run := &SchedRun{Schedule: "nightly", N: 7, Started: at, Agents: []Turn{{Agent: a, Run: "patch-1", State: "succeeded"}, {Agent: b, Run: "patch-1", State: "succeeded"},
			{Agent: c, Run: "patch-4", State: "succeeded"}, {Agent: d, Run: "patch-1", Born: at + 3000, State: "succeeded"}}}
		pp.srv.sched.going["nightly"] = &going{run: run}
		add(b, "patch-1", 3, "", event(at+4000, "blocked", "blocked")) // before the schedule's run ends
		// d is rebuilt meanwhile.
		if old, err := st.Born(d, "patch-1", at+5000, at+5000, true, true); old != "patch-1.1" || err != nil {
			t.Fatal(old, err)
		}
		add(d, "patch-1", 1, "", ran(at+5000, "", "")...)
		in(d, "patch-1.1", nightly)
		in(d, "patch-1", TurnOf{})
		delete(pp.srv.sched.going, "nightly")
		run.Ended, run.Result = at+6000, "succeeded"
		if err := errors.Join(st.SaveRun(run), st.SaveEntry(Entry{At: at + 6000, Kind: actRun, Schedule: "nightly", N: 7, Result: "succeeded"})); err != nil {
			t.Fatal(err)
		}
		is("once it has ended", "nightly succeeded, d patch-1 goes on, b patch-1 blocked, c patch-4 succeeded")
		in(a, "patch-1", nightly)
		in(b, "patch-1", nightly)
		in(c, "patch-4", TurnOf{})
		in(d, "patch-1.1", nightly)
		in(d, "patch-1", TurnOf{})
		if r, err := st.SchedRun("nightly", 7); err != nil || r.Agents[3].Run != "patch-1.1" || run.Agents[3].Run != "patch-1" {
			t.Errorf("store %d: the schedule's run names %v, %v", i, r, err)
		}
		add(a, "patch-1", 3, "", event(at+7000, "blocked", "blocked"))
		add(d, "patch-1", 2, "", event(at+8000, "failed", "failed"))
		is("later", "d patch-1 failed, a patch-1 blocked, nightly succeeded, b patch-1 blocked, c patch-4 succeeded")

		// Two schedules asked for the same run, and the first got no answer.
		add(a, "patch-2", 1, "schedule db", ran(at+9000, "succeeded", "")...)
		if err := errors.Join(st.Asked(a, "patch-2", "schedule apps", at+9000, 0),
			st.SaveRun(&SchedRun{Schedule: "apps", N: 3, Ended: at + 9500, Agents: []Turn{{Agent: a, Run: "patch-2", State: "succeeded"}}})); err != nil {
			t.Fatal(err)
		}
		in(a, "patch-2", TurnOf{"apps", 3})
	}
}

// An entry of the feed outlives its schedule's run, and what its link leads to says so.
func TestScheduleRunNotKept(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	st := bothStores(t)[0] // the one in memory keeps all
	pp.srv.UseStore(st)
	for _, n := range []int64{1, keptRuns + 1} {
		if err := st.SaveRun(&SchedRun{Schedule: "nightly", N: n, Started: n, Ended: n + 1, Result: "succeeded"}); err != nil {
			t.Fatal(err)
		}
	}
	for n, want := range map[int]string{1: "schedule nightly #1 is not kept any more: the Upkeep server has the last 1000 of each schedule. Its agents' runs are still on their own pages",
		keptRuns + 2: "there is no schedule nightly #1002"} {
		if resp, body := pp.get("GET", fmt.Sprintf("/api/v1/schedules/nightly/runs/%d", n), viewerToken); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, want) {
			t.Errorf("#%d: %d %s", n, resp.StatusCode, body)
		}
	}
}

// An agent that was away for a moment is one entry, also where one part ends and the next begins between the two.
func TestShortlyAwayBetweenParts(t *testing.T) {
	for i, st := range bothStores(t) {
		pp := newPeople(t, "a.example.com")
		pp.srv.UseStore(st)
		for _, e := range []Entry{{At: 1e12, Text: "disconnected"}, {At: 1e12 + 5000, Text: "reconnected after 5s", Away: 5000}} {
			e.Kind, e.Agent = actConnection, "a.example.com"
			if err := st.SaveEntry(e); err != nil {
				t.Fatal(err)
			}
		}
		for before, want := range map[string]int{"1000000009000": 1, "1000000003000": 0} {
			if a := ask[ActivityAnswer](t, pp, "/activity", url.Values{"before": {before}}); len(a.Entries) != want {
				t.Errorf("store %d, before %s: %v", i, before, a.Entries)
			}
		}
		if a := ask[ActivityAnswer](t, pp, "/activity", url.Values{"agent": {"a.example.com"}}); len(a.Entries) != 2 {
			t.Errorf("store %d: its own has %v", i, a.Entries)
		}
	}
}

// Without these indexes a year of runs would be read, and sorted, for each part.
func TestListsHaveAnIndex(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	after := place{at: 77, of: inRuns, agent: "a.example.com", run: "patch-1"}
	for index, q := range map[string]RunQuery{"runs_over": {ByEnd: true, After: after}, "runs_started": {After: after}, "runs_latest": {Agent: "a.example.com", After: after},
		"runs_apart": {ByEnd: true, Apart: true, After: after}, "runs_bad_over": {ByEnd: true, Results: []string{"refused", "unknown"}, After: after},
		"runs_bad_started": {Results: []string{"stopped"}, After: after}} {
		at, where, args := q.where()
		if plan := planOf(t, st, `SELECT agent, run FROM runs WHERE `+where+` ORDER BY `+at+` DESC, agent, run LIMIT 200`, args...); !strings.Contains(plan, index) {
			t.Errorf("%+v: %s", q, plan)
		}
	}
	if plan := planOf(t, st, `SELECT id, entry FROM activity WHERE (at, id) < (?, ?) ORDER BY at DESC, id DESC LIMIT ?`, 77, 5, 200); !strings.Contains(plan, "activity_at") || strings.Contains(plan, "TEMP B-TREE") {
		t.Error(plan)
	}
}

func planOf(t *testing.T, st *SQLStore, what string, args ...any) (plan string) {
	t.Helper()
	rows, err := st.db.Query("EXPLAIN QUERY PLAN "+what, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c int
		var s string
		if err := rows.Scan(&a, &b, &c, &s); err != nil {
			t.Fatal(err)
		}
		plan += s + "; "
	}
	return plan
}

// From the newest to the oldest, a list has each thing once, or says of whose it left out how many. There are many at the same time,
// and one agent has most of them.
func TestOlder(t *testing.T) {
	const noisy = "a.example.com"
	agents := []string{noisy, "b.example.com", "c.example.com", "d.example.com"}
	for i, st := range bothStores(t) {
		pp := newPeople(t, agents...)
		pp.srv.UseStore(st)
		rnd := rand.New(rand.NewPCG(7, 7))
		began := pp.clock().UnixMilli() - 10_000_000
		of, failed, jobs, noted := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
		for n := range 2400 {
			a, job := noisy, "patch"
			if rnd.IntN(10) == 0 {
				if a, job = agents[1+rnd.IntN(3)], "find-updates"; rnd.IntN(3) == 0 {
					job = "patch"
				}
			}
			at := began + int64(rnd.IntN(900)) // so most have another at the same time
			end := event(at+int64(rnd.IntN(3)), "done", "succeeded")
			if rnd.IntN(20) == 0 {
				end = event(at+int64(rnd.IntN(2000)), "it failed", "failed")
				failed[a]++
			}
			asked := event(at, "started, asked for by ann", "")
			asked.GetEvent().By = "ann"
			msgs := []*upkeepv1.RunMsg{asked, stepEvent(at, job, "succeeded after 0s", false), end}
			if n%600 == 0 {
				msgs = msgs[:2] // it goes on
				if end.GetEvent().GetResult() == "failed" {
					failed[a]--
				}
			}
			of[a]++
			jobs[a+" "+job]++
			if _, err := st.Add(a, fmt.Sprintf("%s-%d", job, of[a]), 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
			if n%4 == 0 {
				e := Entry{At: at, Kind: actConnection, Agent: a, Text: fmt.Sprintf("connected %d", n)}
				noted[a]++
				if n%8 == 0 {
					e = Entry{At: at, Kind: actPerson, By: "ann", Text: fmt.Sprintf("asked %d", n)}
					noted[a]--
					noted[""]++
				}
				if err := st.SaveEntry(e); err != nil {
					t.Fatal(err)
				}
			}
			if n%10 == 0 {
				noted[""]++
				if err := st.SaveDocument(Document{Revision: int64(n/10 + 1)}, Change{Revision: int64(n/10 + 1), At: at, By: "ann", What: []string{fmt.Sprint("changed ", n)}}, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		holds := func(what string, seen, left map[string]int, want map[string]int) {
			t.Helper()
			got := map[string]int{}
			for name := range seen {
				a, _, isRun := strings.Cut(name, "/")
				if !isRun {
					a = ""
				}
				got[a]++
			}
			for a, n := range left {
				got[a] += n
			}
			for a, n := range want {
				if got[a] != n {
					t.Errorf("store %d, %s: %d of %q, with those that it says it left out, and there are %d", i, what, got[a], a, n)
				}
			}
		}
		seen, left := walk(t, pp, "/runs", url.Values{}, runsPage)
		holds("runs", seen, left, of)
		if left[noisy] == 0 || len(left) != 1 {
			t.Errorf("store %d: it left out %v", i, left)
		}
		seen, left = walk(t, pp, "/runs", url.Values{"result": {"failed"}}, runsPage)
		holds("failed runs", seen, left, failed)
		seen, left = walk(t, pp, "/activity", url.Values{"kind": {"run"}}, feedPage)
		holds("the feed's runs", seen, left, of)
		seen, left = walk(t, pp, "/activity", url.Values{"result": {"failed,blocked"}}, feedPage)
		holds("what failed", seen, left, failed)
		seen, left = walk(t, pp, "/activity", url.Values{}, feedPage)
		all := map[string]int{}
		for name := range seen {
			all[strings.SplitN(name, " ", 2)[0]]++
		}
		if n := len(seen) + left[noisy]; n != 2400+600+240 || len(left) != 1 {
			t.Errorf("store %d: the feed gave %d, with %v that it left out, and there are %d", i, len(seen), left, 2400+600+240)
		}
		if all["person"] != noted[""] {
			t.Errorf("store %d: the feed has %d of what people did, of %d", i, all["person"], noted[""])
		}
		for _, a := range agents { // one agent's own leave nothing out
			seen, left = walk(t, pp, "/agents/"+a+"/runs", url.Values{}, runsPage)
			if len(seen) != of[a] || len(left) != 0 {
				t.Errorf("store %d: %d runs of %s, and %v left out, of %d", i, len(seen), a, left, of[a])
			}
			seen, left = walk(t, pp, "/activity", url.Values{"agent": {a}}, feedPage)
			if len(seen) != of[a]+noted[a] || len(left) != 0 {
				t.Errorf("store %d: %d in the feed of %s, and %v left out, of %d", i, len(seen), a, left, of[a]+noted[a])
			}
			seen, _ = walk(t, pp, "/agents/"+a+"/runs", url.Values{"job": {"find-updates"}}, runsPage)
			if len(seen) != jobs[a+" find-updates"] {
				t.Errorf("store %d: %d runs of find-updates on %s, of %d", i, len(seen), a, jobs[a+" find-updates"])
			}
		}
		seen, _ = walk(t, pp, "/schedules/changes", url.Values{}, func(a ChangesAnswer) (names []string, at []int64, more string, _ map[string]int) {
			for _, c := range a.Changes {
				names, at = append(names, fmt.Sprint(c.Revision)), append(at, c.At)
			}
			return names, at, a.More, nil
		})
		if len(seen) != 240 {
			t.Errorf("store %d: %d changes of 240", i, len(seen))
		}
		for n := range int64(2*schedRuns + 5) {
			if err := st.SaveRun(&SchedRun{Schedule: "apps", N: n + 1, Started: n, Ended: n + 1}); err != nil {
				t.Fatal(err)
			}
		}
		seen, _ = walk(t, pp, "/schedules/apps/runs", url.Values{}, func(a SchedRunsAnswer) (names []string, at []int64, more string, _ map[string]int) {
			for _, r := range a.Runs {
				names, at = append(names, fmt.Sprint(r.N)), append(at, r.N)
			}
			return names, at, a.More, nil
		})
		if len(seen) != 2*schedRuns+5 {
			t.Errorf("store %d: %d runs of the schedule, of %d", i, len(seen), 2*schedRuns+5)
		}
		// From a job's latest run to its first and back, one by one, as its list has them.
		var L []string
		listed := map[string]RunInfo{}
		for q := (url.Values{"job": {"find-updates"}}); len(L) == 0 || q.Get("before") != ""; {
			a := ask[RunsAnswer](t, pp, "/agents/b.example.com/runs", q)
			for _, r := range a.Runs {
				L = append(L, r.Run)
				listed[r.Run] = r
			}
			q.Set("before", a.More)
		}
		for n, run := range L {
			want := RunAnswer{}
			if n > 0 {
				want.Newer = L[n-1]
			}
			if n+1 < len(L) {
				want.Older = L[n+1]
			}
			is := ask[RunAnswer](t, pp, "/agents/b.example.com/runs/"+run, url.Values{})
			if !reflect.DeepEqual(is.Run, listed[run]) || !strings.HasSuffix(is.Run.By, "ann") || len(is.Run.Steps) != 1 {
				t.Fatalf("store %d: %s is %+v, and in the list %+v", i, run, is.Run, listed[run])
			}
			if is.Older != want.Older || is.Newer != want.Newer {
				t.Fatalf("store %d: beside %s are %s and %s, and in the list %s and %s", i, is.Run.Run, is.Older, is.Newer, want.Older, want.Newer)
			}
		}
		if resp, body := pp.get("GET", "/api/v1/agents/b.example.com/runs/patch-999", opToken); len(L) < 20 || resp.StatusCode != 404 {
			t.Errorf("store %d: %d runs; of one that is not there: %d %s", i, len(L), resp.StatusCode, body)
		}
		// A run's number, however old it is, also of one whose name another took.
		if _, err := st.Add("b.example.com", "patch-7.1", 1, []*upkeepv1.RunMsg{event(1, "started", ""), event(2, "done", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range ask[RunsAnswer](t, pp, "/runs", url.Values{"number": {"7"}}).Runs {
			names = append(names, r.Agent[:1]+" "+r.Run)
		}
		slices.Sort(names)
		if want := 5; len(names) != want || !slices.Contains(names, "b patch-7.1") {
			t.Errorf("store %d: number 7 finds %q", i, names)
		}
		if own := ask[RunsAnswer](t, pp, "/agents/"+noisy+"/runs", url.Values{"number": {"7"}, "job": {"patch"}}); len(own.Runs) != 1 || own.Runs[0].Run != "patch-7" {
			t.Errorf("store %d: number 7 of %s's patch is %+v", i, noisy, own.Runs)
		}
		// A plain time: what was before it.
		at := began + 450
		for _, e := range ask[ActivityAnswer](t, pp, "/activity", url.Values{"before": {fmt.Sprint(at)}}).Entries {
			if e.At >= at {
				t.Errorf("store %d: an entry of %d is before %d", i, e.At, at)
			}
		}
		for path, q := range map[string]string{"/runs": "before=yesterday", "/activity": "before=0", "/agents/" + noisy + "/runs": "each=5&before=77", "/schedules/changes": "before=5.9.1",
			"/schedules/apps/runs": "before=x", "/agents/b.example.com/runs": "each=5&number=7", "/agents/c.example.com/runs": "number=x", "/agents/d.example.com/runs": "each=5&result=failed"} {
			if resp, body := pp.get("GET", "/api/v1"+path+"?"+q, opToken); resp.StatusCode != 400 {
				t.Errorf("%s?%s: %d %s", path, q, resp.StatusCode, body)
			}
		}
		for _, q := range []string{"result=fine", "number=x", "number=5%25"} {
			if resp, body := pp.get("GET", "/api/v1/runs?"+q, opToken); resp.StatusCode != 400 {
				t.Errorf("/runs?%s: %d %s", q, resp.StatusCode, body)
			}
		}
	}
}

func TestPlace(t *testing.T) {
	for _, p := range []place{{at: 5e12, of: inEntries, id: 7}, {at: 5, of: inRuns, agent: "a.example.com", run: "patch-5.1"}, {at: 5e12, of: inChanges, id: 1}} {
		if got, err := parsePlace(p.String()); err != nil || got != p {
			t.Errorf("%v: %+v, %v", p, got, err)
		}
	}
	for _, bad := range []string{"", "x", "-5", "5.", "5000000000000.3.1", "5.1.a", "5.1.a/b", "5.1.a/patch-0", "5000000000000.0.x", "99999999999999999999",
		"17.02.2026", "1.2.2026", "1.1.2026", "2026.2.17", "20261217", "1797465600"} {
		if p, err := parsePlace(bad); err == nil {
			t.Errorf("%q is taken as %+v", bad, p)
		}
	}
}
