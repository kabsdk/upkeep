package server

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

const opToken = "op-token-of-at-least-32-characters"

func latestFirst(a, b RunInfo) int { return order(RunQuery{}.placeOf(a), RunQuery{}.placeOf(b)) }

// allRunsPlainly is what a list of all agents' runs has, read from every run that there is: of one agent more than half only where
// there is room.
const allRunsPlainly = `SELECT agent, run, started, ended, result FROM (
		SELECT agent, run, started, ended, result, row_number() OVER (PARTITION BY agent ORDER BY started DESC, run) > (?1 + 1) / 2 AS more FROM runs)
	ORDER BY more, started DESC, agent, run LIMIT ?1`

func TestAllRunsReadsTheLatest(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{store: st}
	if l, err := gather([]source{s.runsFrom(RunQuery{})}, place{}, 10, 5); err != nil || len(l.Items) != 0 || l.More != "" {
		t.Errorf("without a run: %v, %v", l, err)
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
		var want []string
		for rows.Next() {
			var r RunInfo
			if err := rows.Scan(&r.Agent, &r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
				t.Fatal(err)
			}
			want = append(want, RunQuery{}.placeOf(r).String())
		}
		l, err := gather([]source{s.runsFrom(RunQuery{})}, place{}, limit, (limit+1)/2)
		var got []string
		for _, it := range l.Items {
			got = append(got, it.String())
		}
		if !slices.IsSortedFunc(l.Items, func(a, b item) int { return order(a.place, b.place) }) {
			t.Errorf("at most %d: they aren't in order", limit)
		}
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("at most %d: %d runs, %v; from all of them %d", limit, len(got), err, len(want))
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

// What one agent has beyond its share is counted, of its runs and of its connections, also when it isn't enough to fill the list.
func TestLeftOut(t *testing.T) {
	for i, st := range bothStores(t) {
		pp := newPeople(t, "a.example.com")
		pp.srv.UseStore(st)
		at := pp.clock().UnixMilli() - 10_000_000
		for n := range int64(150) {
			st.SaveEntry(Entry{At: at + n, Kind: actPerson, By: "ann", Text: fmt.Sprint("asked ", n)})
		}
		for n := range int64(feedOfOne + 10) {
			st.SaveEntry(Entry{At: at + 1000 + n, Kind: actConnection, Agent: "a.example.com", Text: fmt.Sprint("connected ", n)})
			st.Add("a.example.com", fmt.Sprintf("patch-%d", n+1), 1, []*upkeepv1.RunMsg{event(at+1000+n, "started", ""), event(at+1000+n, "done", "succeeded")})
		}
		first := ask[ActivityAnswer](t, pp, "/activity", nil)
		if len(first.Entries) != feedLimit || first.LeftOut["a.example.com"] != 20 || first.Entries[99].Kind == actPerson || first.Entries[100].Kind != actPerson {
			t.Errorf("store %d: %d entries, and %v left out, of 20", i, len(first.Entries), first.LeftOut)
		}
		if next := ask[ActivityAnswer](t, pp, "/activity", url.Values{"before": {first.More}}); len(next.Entries) != 50 || next.More != "" || len(next.LeftOut) != 0 {
			t.Errorf("store %d: then %d entries, and %v left out", i, len(next.Entries), next.LeftOut)
		}
	}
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
				a, job = agents[1+rnd.IntN(3)], "find-updates"
			}
			at := began + int64(rnd.IntN(900)) // so most have another at the same time
			end := event(at+int64(rnd.IntN(3)), "done", "succeeded")
			if rnd.IntN(20) == 0 {
				end = event(at+int64(rnd.IntN(2000)), "it failed", "failed")
				failed[a]++
			}
			msgs := []*upkeepv1.RunMsg{event(at, "started", ""), end}
			if n%600 == 0 {
				msgs = msgs[:1] // it goes on
				if end.GetEvent().GetResult() == "failed" {
					failed[a]--
				}
			}
			of[a]++
			jobs[a+" "+job]++
			if _, err := st.Add(a, fmt.Sprintf("%s-%d", job, of[a]), 1, msgs); err != nil {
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
				if err := st.SaveDocument(Document{Revision: int64(n/10 + 1)}, Change{Revision: int64(n/10 + 1), At: at, By: "ann", What: []string{fmt.Sprint("changed ", n)}}); err != nil {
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
		// A run's number, however old it is, also of one whose name another took.
		if _, err := st.Add("b.example.com", "patch-7.1", 1, []*upkeepv1.RunMsg{event(1, "started", ""), event(2, "done", "succeeded")}); err != nil {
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
		// A plain time: what was before it.
		at := began + 450
		for _, e := range ask[ActivityAnswer](t, pp, "/activity", url.Values{"before": {fmt.Sprint(at)}}).Entries {
			if e.At >= at {
				t.Errorf("store %d: an entry of %d is before %d", i, e.At, at)
			}
		}
		for path, q := range map[string]string{"/runs": "before=yesterday", "/activity": "before=0", "/agents/" + noisy + "/runs": "each=5&before=77", "/schedules/changes": "before=5.9.1",
			"/schedules/apps/runs": "before=x"} {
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
	for _, p := range []place{{at: 5, of: inEntries, id: 7}, {at: 5, of: inRuns, agent: "a.example.com", run: "patch-5.1"}, {at: 5, of: inChanges, id: 1}} {
		if got, err := parsePlace(p.String()); err != nil || got != p {
			t.Errorf("%v: %+v, %v", p, got, err)
		}
	}
	for _, bad := range []string{"", "x", "-5", "5.", "5.3.1", "5.1.a", "5.1.a/b", "5.1.a/patch-0", "5.0.x", "99999999999999999999"} {
		if p, err := parsePlace(bad); err == nil {
			t.Errorf("%q is taken as %+v", bad, p)
		}
	}
}
