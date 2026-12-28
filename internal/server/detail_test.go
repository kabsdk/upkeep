package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

func stepEvent(at int64, step, text string, bad bool) *upkeepv1.RunMsg {
	return &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Step: step, Text: text, Bad: bad}}}
}

// bothStores are an empty store on the disk and one in memory.
func bothStores(t *testing.T) []Store {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return []Store{st, NewMemoryStore()}
}

// A step is from its first event to the next step's, or to an event of no step after its last, such as the lease's or the
// run's end; an event of its own after that opens it again.
func TestStepsOf(t *testing.T) {
	for _, c := range []struct {
		name   string
		events []runEvent
		want   []StepRun
	}{
		{"none", nil, nil},
		{"asked for only", []runEvent{{at: 1}}, nil},
		{"goes on", []runEvent{{at: 1}, {at: 2, step: "pre"}, {at: 5, step: "patch"}}, []StepRun{{Name: "pre", From: 2, To: 5}, {Name: "patch", From: 5}}},
		{"the lease between two steps", []runEvent{{at: 1}, {at: 2, step: "pre"}, {at: 4, step: "pre"}, {at: 4}, {at: 9}, {at: 9, step: "patch"}, {at: 20, result: true}},
			[]StepRun{{Name: "pre", From: 2, To: 4}, {Name: "patch", From: 9, To: 20}}},
		{"back after a reboot", []runEvent{{at: 2, step: "reboot"}, {at: 90}, {at: 95, step: "reboot"}, {at: 96, step: "post"}},
			[]StepRun{{Name: "reboot", From: 2, To: 96}, {Name: "post", From: 96}}},
		{"it failed", []runEvent{{at: 2, step: "patch"}, {at: 9, step: "patch", bad: true}, {at: 10, result: true, bad: true}},
			[]StepRun{{Name: "patch", From: 2, To: 10, Bad: true}}},
		{"it failed, and then it did not", []runEvent{{at: 2, step: "check", bad: true}, {at: 9, step: "check"}, {at: 10, result: true}},
			[]StepRun{{Name: "check", From: 2, To: 10}}},
		{"the end names a step", []runEvent{{at: 2, step: "patch"}, {at: 10, step: "patch", result: true}}, []StepRun{{Name: "patch", From: 2, To: 10}}},
	} {
		if got := stepsOf(c.events); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Who asked for a run, how it ended and its steps are the same from the disk as from memory, and so is the order of all
// the agents' runs.
func TestDetail(t *testing.T) {
	asked := event(10, "started, asked for by root", "")
	asked.GetEvent().By = "root"
	for _, s := range bothStores(t) {
		for _, x := range []struct {
			agent, run string
			msgs       []*upkeepv1.RunMsg
		}{
			{"b.example.com", "patch-1", []*upkeepv1.RunMsg{asked, stepEvent(11, "patch", "step patch: command 01", false), line(12, 1, "Installing"),
				line(13, 2, "a second command"), stepEvent(20, "patch", "exit code 1", true), event(21, "failed after 11s: exit code 1", "failed")}},
			{"a.example.com", "patch-7", []*upkeepv1.RunMsg{event(30, "started", ""), stepEvent(31, "pre", "step pre", false)}},
			{"a.example.com", "find-updates-2", []*upkeepv1.RunMsg{event(5, "started", ""), event(6, "nothing to do", "nothing to do")}},
		} {
			if _, err := s.Add(x.agent, x.run, 1, x.msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		runs, err := s.Runs(t.Context(), RunQuery{Limit: 10})
		if err == nil {
			err = s.Detail(runs)
		}
		if err != nil || len(runs) != 3 {
			t.Fatalf("%T: %v %+v", s, err, runs)
		}
		if r := runs[0]; r.Agent != "a.example.com" || r.Run != "patch-7" || r.Result != "" || r.By != "" || r.Text != "" ||
			!reflect.DeepEqual(r.Steps, []StepRun{{Name: "pre", From: 31}}) {
			t.Errorf("%T, the one that goes on: %+v", s, r)
		}
		if r := runs[1]; r.Agent != "b.example.com" || r.Run != "patch-1" || r.By != "root" || r.Text != "failed after 11s: exit code 1" ||
			r.Started != 10 || r.Ended != 21 || !reflect.DeepEqual(r.Steps, []StepRun{{Name: "patch", From: 11, To: 21, Bad: true}}) {
			t.Errorf("%T, the one that failed: %+v", s, r)
		}
		if r := runs[2]; r.Run != "find-updates-2" || r.Steps != nil || r.Text != "nothing to do" {
			t.Errorf("%T, the one without a step: %+v", s, r)
		}
		if runs, err := s.Runs(t.Context(), RunQuery{Limit: 1}); err != nil || len(runs) != 1 || runs[0].Run != "patch-7" {
			t.Errorf("%T, only one: %v %+v", s, err, runs)
		}
	}
}

// The runs of the page are read fast, also when each has much output: their events by their index.
func TestDetailOfMuchOutput(t *testing.T) {
	st := bothStores(t)[0].(*SQLStore)
	if _, err := st.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(1, "started", ""), stepEvent(2, "patch", "step patch", false)}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`WITH RECURSIVE c(i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM c WHERE i < 200000) INSERT INTO msgs (agent, run, n, at, command, text)
		SELECT 'a.example.com', 'patch-1', i, i, 1, 'a line' FROM c`); err != nil {
		t.Fatal(err)
	}
	runs := make([]RunInfo, 300)
	for i := range runs {
		runs[i] = RunInfo{Agent: "a.example.com", Run: "patch-1", Result: "succeeded"}
	}
	start := time.Now()
	if err := st.Detail(runs); err != nil || len(runs[299].Steps) != 1 {
		t.Fatalf("%v %+v", err, runs[299])
	}
	if d := time.Since(start); d > 4*time.Second { // without the index, each is some 20 ms
		t.Errorf("300 runs took %s", d)
	} else {
		t.Logf("300 runs took %s", d)
	}
}

// Each job's latest runs, however many another job had since; or one job's.
func TestJobRuns(t *testing.T) {
	for _, s := range bothStores(t) {
		for i := range 30 {
			for _, r := range []string{fmt.Sprintf("health-%d", i+10), fmt.Sprintf("health-check-%d", i+10)} {
				s.Add("a.example.com", r, 1, []*upkeepv1.RunMsg{event(int64(100+i), "started", "")}, "")
			}
		}
		s.Add("a.example.com", "patch-9", 1, []*upkeepv1.RunMsg{event(1, "started", ""), event(2, "done", "succeeded")}, "")
		s.Add("a.example.com", "patch-10", 1, []*upkeepv1.RunMsg{event(3, "started", "")}, "")
		s.Add("b.example.com", "patch-11", 1, []*upkeepv1.RunMsg{event(4, "started", "")}, "")
		for _, c := range []struct {
			job  string
			each int
			want string
		}{
			{"patch", 200, "patch-10 patch-9"}, {"patch", 1, "patch-10"}, {"health", 2, "health-39 health-38"}, {"nope", 5, ""}, {"heal%", 5, ""},
			{"", 1, "health-39 health-check-39 patch-10"},
		} {
			runs, err := s.JobRuns(t.Context(), "a.example.com", c.job, c.each)
			var got []string
			for _, r := range runs {
				got = append(got, r.Run)
			}
			if c.job == "" { // two of them started at once
				slices.Sort(got)
			}
			if err != nil || strings.Join(got, " ") != c.want {
				t.Errorf("%T, %d of %q: %v %v, want %s", s, c.each, c.job, got, err, c.want)
			}
		}
	}
}

// The feed's entries come back latest first, by kind and by agent, and the store drops the oldest of one kind of one agent alone.
func TestEntries(t *testing.T) {
	for _, s := range bothStores(t) {
		for _, e := range []Entry{
			{At: 1, Kind: actPerson, By: "kabs", Reason: "why", Text: "asked for a run", Agent: "a.example.com", Run: "patch-1"},
			{At: 2, Kind: actConnection, Text: "connected", Agent: "a.example.com"},
			{At: 3, Kind: actConnection, Text: "connected", Agent: "b.example.com"},
			{At: 4, Kind: actAlert, Text: "blocked", Schedule: "lb", N: 3},
		} {
			if err := s.SaveEntry(e); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range []struct {
			kind, agent string
			limit       int
			want        string
		}{{"", "", 10, "4 3 2 1"}, {"", "", 2, "4 3"}, {actConnection, "", 10, "3 2"}, {"", "a.example.com", 10, "2 1"}, {actConnection, "a.example.com", 10, "2"}, {actRun, "", 10, ""}} {
			q := EntryQuery{Agent: c.agent, Limit: c.limit}
			if c.kind != "" {
				q.Kinds = []string{c.kind}
			}
			all, err := s.Entries(t.Context(), q)
			var at []string
			for _, e := range all {
				at = append(at, fmt.Sprint(e.At))
			}
			if got := strings.Join(at, " "); err != nil || got != c.want {
				t.Errorf("%T, %q of %q: %s, %v; want %s", s, c.kind, c.agent, got, err, c.want)
			}
		}
		if all, _ := s.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 1}); len(all) != 1 || all[0].By != "kabs" || all[0].Reason != "why" || all[0].Run != "patch-1" {
			t.Errorf("%T: %+v", s, all)
		}
	}
	st := bothStores(t)[0].(*SQLStore)
	if err := st.SaveEntry(Entry{At: 1, Kind: actPerson, By: "kabs"}); err != nil {
		t.Fatal(err)
	}
	// As if an agent's connection had come and gone all night.
	many := func(agent string, n int) {
		t.Helper()
		if _, err := st.db.Exec(`WITH RECURSIVE c(i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM c WHERE i < ?) INSERT INTO activity (at, kind, agent, entry)
			SELECT i, 'connection', ?, '{}' FROM c`, n, agent); err != nil {
			t.Fatal(err)
		}
	}
	many("a", keptOfAgent+299)
	many("b", 10)
	many("", keptOfNone)
	saves := func(agent string, at int64) {
		t.Helper()
		if err := st.SaveEntry(Entry{At: at, Kind: actConnection, Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	left := func(want string) {
		t.Helper()
		var got string
		if err := st.db.QueryRow(`SELECT group_concat(of, ' ') FROM (SELECT kind || ':' || agent || ':' || count(*) || ':' || min(at) AS of FROM activity GROUP BY kind, agent ORDER BY kind, agent)`).Scan(&got); err != nil || got != want {
			t.Errorf("%v\n%s are left, want\n%s", err, got, want)
		}
	}
	saves("a", 7) // it is told late, and is among the oldest
	saves("b", 1)
	left(fmt.Sprintf("connection::%d:2 connection:a:%d:300 connection:b:10:1 person::1:1", keptOfNone-1, keptOfAgent))
	saves("", 1)
	left(fmt.Sprintf("connection::%d:1 connection:a:%d:300 connection:b:10:1 person::1:1", keptOfNone, keptOfAgent))
	saves("", 1e6)
	left(fmt.Sprintf("connection::%d:2 connection:a:%d:300 connection:b:10:1 person::1:1", keptOfNone, keptOfAgent))
	saves("a", 8) // too late: it goes at once, and all since 299 is there as before
	if got, err := st.Dropped("", actKinds); err != nil || fmt.Sprint(got) != "[{connection a 299} {connection  1}]" {
		t.Errorf("it says that it dropped %v, %v", got, err)
	}
}

// What an agent says of its runs is made fit for everybody's page: a time that cannot be, a step, a result and texts that
// are no such thing.
func TestTidy(t *testing.T) {
	now := time.UnixMilli(1e12)
	for _, c := range []struct{ at, want int64 }{{5, 5}, {-1, 1e12}, {1e12 + 59000, 1e12 + 59000}, {1e12 + 61000, 1e12}, {1<<63 - 1, 1e12}} {
		m := line(c.at, 1, "a line")
		if tidy(m, now); m.AtUnixMs != c.want {
			t.Errorf("at %d: %d, want %d", c.at, m.AtUnixMs, c.want)
		}
	}
	m := &upkeepv1.RunMsg{Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Step: strings.Repeat("x", 300000), Text: "a\x1b[2J\nb" + strings.Repeat("é", 300000),
		By: strings.Repeat("k", 300000), Result: "succeeded\x00"}}}
	tidy(m, now)
	e := m.GetEvent()
	if len(e.Step) > 70 || len(e.Text) > maxEventText || !strings.HasPrefix(e.Text, "a?[2J\nbé") || len(e.By) > maxEventBy || e.Result != "unknown" {
		t.Errorf("step of %d, text of %d: %.20q, by of %d, result %q", len(e.Step), len(e.Text), e.Text, len(e.By), e.Result)
	}
	said := line(5, 1, "a\nb\n"+strings.Repeat("é", maxLineText))
	if tidy(said, now); !strings.HasPrefix(said.GetLine().Text, "a b éé") || len(said.GetLine().Text) != maxLineText {
		t.Errorf("a line of %d: %.20q", len(said.GetLine().Text), said.GetLine().Text)
	}
	good := stepEvent(5, "pre-check", "step pre-check: command 01, /usr/bin/true", true)
	good.GetEvent().By, good.GetEvent().Result = "the Upkeep server, for kabs", "reboot pending"
	want := good.String()
	if tidy(good, now); good.String() != want {
		t.Errorf("changed %s to %s", want, good)
	}
}

// A run with more events or steps than any real one costs the page no more than its share, also when it was stored before
// the server tidied them.
func TestDetailIsBounded(t *testing.T) {
	for _, s := range bothStores(t) {
		var msgs []*upkeepv1.RunMsg
		for i := range 2 * maxRunEvents {
			msgs = append(msgs, stepEvent(int64(i+1), fmt.Sprintf("s%d-%s", i%2, strings.Repeat("x", 200)), "x", false))
		}
		msgs = append(msgs, event(99999, strings.Repeat("y", 100000), "failed"))
		if _, err := s.Add("a.example.com", "patch-1", 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
		runs := []RunInfo{{Agent: "a.example.com", Run: "patch-1", Result: "failed", Ended: 99999}}
		if err := s.Detail(runs); err != nil {
			t.Fatal(err)
		}
		r := runs[0]
		if len(r.Steps) != maxRunSteps || r.Steps[maxRunSteps-1].To == 0 {
			t.Errorf("%T: %d steps, the last to %d", s, len(r.Steps), r.Steps[len(r.Steps)-1].To)
		}
		if _, disk := s.(*SQLStore); disk && (len(r.Text) != 4096 || len(r.Steps[0].Name) != 64) {
			t.Errorf("a text of %d and a step of %d", len(r.Text), len(r.Steps[0].Name))
		}
	}
}

// One agent whose connection comes and goes, or that has many runs, hides nobody else's entries.
func TestOneAgentInTheFeed(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	at := pp.clock().UnixMilli()
	pp.srv.noteConnection(Entry{Agent: "b.example.com", Text: "connected"})
	pp.srv.note(Entry{Kind: actAlert, Text: "blocked", Schedule: "lb"})
	for range 5000 {
		pp.srv.noteConnection(Entry{Agent: "a.example.com", Text: "connected"})
	}
	for i := range 300 {
		if _, err := pp.srv.store.Add("a.example.com", fmt.Sprintf("patch-%d", i+1), 1, []*upkeepv1.RunMsg{event(at+int64(i), "started", ""), event(at+int64(i), "done", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, others := range []int{0, 150} { // with room for more than its share of the day, and without
		for i := range others {
			pp.srv.note(Entry{At: at + int64(i), Kind: actPerson, Text: "paused the agent"})
		}
		n, feed := map[string]int{}, ask[ActivityAnswer](t, pp, "/activity", nil)
		for _, e := range feed.Entries {
			n[e.Kind+" "+e.Agent]++
		}
		runs := n["run a.example.com"]
		if runs < feedOfOne || runs > feedOfOne+1 || others == 0 && (n["alert "] != 1 || n["connection b.example.com"] != 1) || feed.LeftOut["a.example.com"] < 299-runs { // one stands after all others
			t.Errorf("the feed has %v, and left out %v", n, feed.LeftOut)
		}
	}
	all, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actConnection}, Agent: "a.example.com", Limit: 1000})
	if len(all) != connectionsNoted || !strings.Contains(all[0].Text, "comes and goes") {
		t.Errorf("%d entries, the last %+v", len(all), all[0])
	}
	pp.wait(time.Hour)
	pp.srv.noteConnection(Entry{Agent: "a.example.com", Text: "connected"})
	if all, _ = pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actConnection}, Agent: "a.example.com", Limit: 1000}); len(all) != connectionsNoted+1 {
		t.Errorf("an hour later: %d entries", len(all))
	}
}

// An agent that answers with a run that is not one of the job's is not believed, and why it refused is a text to show.
func TestAskAnswers(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	sess := &session{name: "a.example.com", ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 1)}
	sess.asking = newAsking(0)
	pp.srv.mu.Lock()
	pp.srv.sessions["a.example.com"] = sess
	pp.srv.mu.Unlock()
	for _, c := range []struct {
		answer *upkeepv1.Answer
		run    string
		err    string
	}{
		{&upkeepv1.Answer{Run: "patch-4"}, "patch-4", ""},
		{&upkeepv1.Answer{Run: "reboot-4"}, "", "says that it started reboot-4, which is not a run of patch"},
		{&upkeepv1.Answer{Run: "patch-4\n" + strings.Repeat("x", 1000)}, "", "says that it started patch-4?xxx"},
		{&upkeepv1.Answer{Refused: "it is \x1b[31mblocked"}, "", "the agent refused: it is ?[31mblocked"},
	} {
		go func() {
			q := (<-sess.out).GetRequest()
			c.answer.Seq, c.answer.LastSeq, c.answer.Job = q.Seq, q.Seq, q.Job
			sess.asking.answers <- c.answer
		}()
		run, err := pp.srv.Ask(t.Context(), "a.example.com", "patch", "kabs", "a test")
		if run != c.run || (err == nil) != (c.err == "") || err != nil && (!strings.Contains(err.Error(), c.err) || len(err.Error()) > 300) {
			t.Errorf("%.40q: %q, %v", c.answer.Run+c.answer.Refused, run, err)
		}
	}
	body := `{"reason":"a test"}`
	asks := func(answer *upkeepv1.Answer) string {
		go func() {
			q := (<-sess.out).GetRequest()
			answer.Seq, answer.LastSeq, answer.Job = q.Seq, q.Seq, q.Job
			sess.asking.answers <- answer
		}()
		_, said := pp.ask("POST", "/api/v1/agents/a.example.com/jobs/patch/run", body, bearer(opToken))
		return strings.TrimSpace(said)
	}
	// Whoever asks in a freeze hears of that, and the agent is not asked unless they say that they pass it.
	if got := asks(&upkeepv1.Answer{Run: "patch-8"}); got != `{"run":"patch-8"}` {
		t.Error(got)
	}
	pp.srv.sched.mu.Lock()
	today := pp.srv.now().In(pp.srv.sched.loc).Format(time.DateOnly)
	pp.srv.sched.hold(Document{Freezes: []Freeze{{today, today, "the move"}}})
	pp.srv.sched.mu.Unlock()
	if code, said := pp.ask("POST", "/api/v1/agents/a.example.com/jobs/patch/run", body, bearer(opToken)); code != http.StatusConflict ||
		strings.TrimSpace(said) != fmt.Sprintf(`{"error":"there is a freeze on %s: the move","despite":["freeze"]}`, today) {
		t.Errorf("%d %s", code, said)
	}
	body = `{"reason":"a test","despite":["freeze"]}`
	if got := asks(&upkeepv1.Answer{Run: "patch-9"}); got != fmt.Sprintf(`{"run":"patch-9","frozen":{"from":%[1]q,"to":%[1]q,"reason":"the move"}}`, today) {
		t.Error(got)
	}
	if a := ask[ActivityAnswer](t, pp, "/activity", url.Values{}); a.Entries[0].Text != "asked for a run, despite the freeze on "+today {
		t.Errorf("%+v", a.Entries[0])
	}
	if l := pp.logs.String(); !strings.Contains(l, " asked for patch, despite the freeze on "+today) {
		t.Errorf("the log: %s", l)
	}
	// What a person asked for in vain is found by that.
	asks(&upkeepv1.Answer{Refused: "it is blocked"})
	if a := ask[ActivityAnswer](t, pp, "/activity", url.Values{"result": {"refused"}}); len(a.Entries) != 1 || !strings.Contains(a.Entries[0].Text, "asked for patch, despite the freeze on "+today+", which the agent refused: it is blocked") {
		t.Errorf("refused: %+v", a.Entries)
	}
}

// One of a schedule's runs, and the latest that has ended.
func TestSchedRunOf(t *testing.T) {
	for _, s := range bothStores(t) {
		for _, r := range []*SchedRun{{Schedule: "lb", N: 1, Started: 1, Ended: 2, Result: "succeeded"}, {Schedule: "lb", N: 2, Started: 3, Ended: 4, Result: "failed"},
			{Schedule: "lb", N: 3, Started: 5}, {Schedule: "db", N: 9, Started: 5, Ended: 6}} {
			if err := s.SaveRun(r); err != nil {
				t.Fatal(err)
			}
		}
		if r, err := s.SchedRun("lb", 1); err != nil || r == nil || r.N != 1 || r.Schedule != "lb" {
			t.Errorf("%T, #1: %+v %v", s, r, err)
		}
		if r, err := s.SchedRun("lb", 9); err != nil || r != nil {
			t.Errorf("%T, one that is not: %+v %v", s, r, err)
		}
		if r, err := s.LastSchedRun("lb"); err != nil || r == nil || r.N != 2 {
			t.Errorf("%T, the last: %+v %v", s, r, err)
		}
		if r, err := s.LastSchedRun("none"); err != nil || r != nil {
			t.Errorf("%T, the last of none: %+v %v", s, r, err)
		}
	}
}

// What the schedules do is in the feed, with who asked for it; and each agent has its next runs, soonest first.
func TestFeedAndNextRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"},
			Schedule{Name: "backup", Job: "backup", Targets: []string{"a.example.com"}, At: "01:00"})
		hour := func(h int) int64 { return time.Date(2000, 1, 1, h, 0, 0, 0, time.UTC).UnixMilli() }
		next := w.s.nextRuns()
		if want := []NextRun{{Schedule: "backup", Job: "backup", At: hour(1)}, {Schedule: "lb", Job: "patch", Lease: true, At: hour(2)}}; !reflect.DeepEqual(next["a.example.com"], want) {
			t.Errorf("next of a: %+v", next["a.example.com"])
		}
		if len(next["c.example.com"]) != 0 {
			t.Errorf("next of c, which is in no schedule: %+v", next["c.example.com"])
		}
		if err := w.s.pause("backup", true, 0, "kabs", "disks"); err != nil {
			t.Fatal(err)
		}
		if next := w.s.nextRuns()["a.example.com"]; next[0].Schedule != "lb" || next[1].Off != "paused" || next[1].At != 0 {
			t.Errorf("next of a, with backup paused: %+v", next)
		}
		if _, err := w.s.runNow("lb", "kabs", "now"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if next := w.s.nextRuns()["b.example.com"]; next[0].Waits != 1 {
			t.Errorf("next of b, which waits for a: %+v", next)
		}
		f.end(t, "a.example.com", "patch-1", "failed")
		if next := w.s.nextRuns()["b.example.com"]; next[0].Waits != 0 || next[0].Off != "blocked" {
			t.Errorf("next of b, once a failed: %+v", next)
		}
		all, err := w.st.Entries(t.Context(), EntryQuery{Limit: 100})
		var got []string
		for _, e := range all {
			got = append(got, strings.TrimSpace(fmt.Sprintf("%s %s%s: %s %s", e.Kind, e.Schedule, pick(e.N == 0, "", fmt.Sprintf(" #%d", e.N)), pick(e.Kind == actPerson, e.By, e.Agent), e.Text)))
		}
		want := []string{"run lb #1:  " + w.run("lb", 1).Summary, "alert lb #1: a.example.com blocked: patch-1 failed", "person lb #1: kabs ran the schedule now", "person backup: kabs paused the schedule"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the feed: %v\n%s\nwant\n%s", err, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// A start that it misses is an alert at its time; not while it is meant to miss them.
		before := len(all)
		time.Sleep(26 * time.Hour)
		synctest.Wait()
		if all, _ := w.st.Entries(t.Context(), EntryQuery{Limit: 100}); len(all) != before {
			t.Errorf("paused and blocked: %+v", all[:len(all)-before])
		}
	})
}

// What the page reads beside what upkeepctl does: all runs, one run of a schedule, the feed, and the server.
func TestPageAPI(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com", "c.example.com")
	at := pp.clock().UnixMilli()
	for _, x := range []struct {
		agent, run string
		msgs       []*upkeepv1.RunMsg
	}{
		{"a.example.com", "patch-1", []*upkeepv1.RunMsg{event(at, "started", ""), stepEvent(at+5, "patch", "step patch", false), event(at+9, "succeeded after 9s", "succeeded")}},
		{"b.example.com", "patch-4", []*upkeepv1.RunMsg{event(at+20, "started", ""), stepEvent(at+25, "pre", "step pre", false)}},
	} {
		if _, err := pp.srv.store.Add(x.agent, x.run, 1, x.msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	pp.srv.store.SaveRun(&SchedRun{Schedule: "lb", N: 1, Started: at, Ended: at + 30, Result: "succeeded", Summary: "2 of 2 succeeded",
		Agents: []Turn{{Agent: "a.example.com", Run: "patch-1", State: "succeeded"}, {Agent: "b.example.com", Run: "patch-9"}, {Agent: "b.example.com"}}})
	pp.srv.store.SaveDocument(Document{Revision: 1}, Change{Revision: 1, At: at + 1, By: "kabs", Reason: "a test", What: []string{"added lb", "added db"}}, nil)
	pp.srv.note(Entry{At: at + 40, Kind: actConnection, Agent: "a.example.com", Text: "connected, version 1.2"})
	get := func(path string, v any) {
		t.Helper()
		resp, body := pp.get("GET", path, "op-token-of-at-least-32-characters")
		if err := json.Unmarshal([]byte(body), v); resp.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %v %s", path, resp.StatusCode, err, body)
		}
	}
	var runs struct{ Runs []RunInfo }
	get("/api/v1/runs", &runs)
	if len(runs.Runs) != 2 || runs.Runs[0].Agent != "b.example.com" || runs.Runs[0].Job != "patch" || runs.Runs[0].Steps != nil || runs.Runs[1].Result != "succeeded" {
		t.Errorf("all runs: %+v", runs.Runs)
	}
	get("/api/v1/agents/a.example.com/runs", &runs)
	if len(runs.Runs) != 1 || runs.Runs[0].Job != "patch" || !reflect.DeepEqual(runs.Runs[0].Steps, []StepRun{{Name: "patch", From: at + 5, To: at + 9}}) {
		t.Errorf("a's runs: %+v", runs.Runs)
	}
	get("/api/v1/agents/a.example.com/runs?job=patch", &runs)
	if len(runs.Runs) != 1 || runs.Runs[0].Agent != "a.example.com" || len(runs.Runs[0].Steps) != 1 {
		t.Errorf("a's runs of patch: %+v", runs.Runs)
	}
	get("/api/v1/agents/a.example.com/runs?each=3", &runs)
	if len(runs.Runs) != 1 {
		t.Errorf("a's 3 runs of each: %+v", runs.Runs)
	}
	var agents struct{ Agents []AgentInfo }
	get("/api/v1/agents", &agents)
	if a, b, c := agents.Agents[0], agents.Agents[1], agents.Agents[2]; a.NeverConnected || a.LostSince == 0 || b.NeverConnected || !c.NeverConnected || c.LostSince != 0 || c.Status != "lost" {
		t.Errorf("only c never connected: %+v", agents.Agents)
	}
	if r := agents.Agents[1].Running; r == nil || len(r.Steps) != 1 || r.Steps[0].Name != "pre" {
		t.Errorf("what b runs: %+v", r)
	}
	var one struct {
		Run  SchedRun
		Runs []RunInfo
	}
	get("/api/v1/schedules/lb/runs/1", &one)
	if one.Run.N != 1 || len(one.Run.Agents) != 3 || len(one.Runs) != 1 || one.Runs[0].Agent != "a.example.com" || one.Runs[0].Job != "patch" || len(one.Runs[0].Steps) != 1 {
		t.Errorf("the schedule's run: %+v", one)
	}
	for path, want := range map[string]int{"/api/v1/schedules/lb/runs/2": 404, "/api/v1/schedules/lb/runs/x": 404, "/api/v1/schedules/LB/runs/1": 404,
		"/api/v1/activity?kind=other": 400, "/api/v1/agents/a.example.com/runs?each=0": 400, "/api/v1/agents/a.example.com/runs?job=A%20B": 400, "/api/v1/agents?job=patch%20": 400, "/api/v1/agents?job=Patch": 400,
		"/api/v1/agents/a.example.com/runs?each=201": 400, "/api/v1/activity?agent=z.example.com": 404} {
		if resp, body := pp.get("GET", path, "op-token-of-at-least-32-characters"); resp.StatusCode != want {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	for _, path := range []string{"/api/v1/runs", "/api/v1/activity", "/api/v1/server", "/api/v1/schedules/lb/runs/1"} {
		if resp, _ := pp.get("GET", path, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s of nobody: %d", path, resp.StatusCode)
		}
	}
	for query, want := range map[string]string{
		"":                                     "connection a.example.com, run b.example.com, run a.example.com, person",
		"?kind=person":                         "person",
		"?kind=run":                            "run b.example.com, run a.example.com",
		"?kind=alert":                          "",
		"?agent=a.example.com":                 "connection a.example.com, run a.example.com",
		"?agent=b.example.com&kind=run":        "run b.example.com",
		"?agent=a.example.com&kind=connection": "connection a.example.com",
	} {
		var feed struct{ Entries []Entry }
		get("/api/v1/activity"+query, &feed)
		var got []string
		for _, e := range feed.Entries {
			got = append(got, strings.TrimSpace(e.Kind+" "+e.Agent))
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("activity%s: %s; want %s", query, strings.Join(got, ", "), want)
		}
	}
	var srv struct {
		Name              string
		Agents, Connected int
	}
	get("/api/v1/server", &srv)
	if srv.Name != pp.srv.cfg.Name || srv.Agents != 3 || srv.Connected != 0 {
		t.Errorf("the server: %+v", srv)
	}
	// When it was last out: when it last ended the lease of its group.
	last := func() int64 { agents.Agents = nil; get("/api/v1/agents", &agents); return agents.Agents[0].LastOut }
	if got := last(); got != 0 {
		t.Errorf("in no group, and last out at %d", got)
	}
	pp.srv.heard("a.example.com", &upkeepv1.Hello{Config: &upkeepv1.AgentConfig{Group: "lb", Members: []string{"a.example.com", "b.example.com"}, BootTimeoutMs: 1000,
		Jobs: []*upkeepv1.JobInfo{{Name: "patch", Lease: true, Steps: []*upkeepv1.JobStep{{Name: "pre"}, {Name: "patch", Lease: true}}}}}})
	if got := last(); got != 0 {
		t.Errorf("it has not had the lease, and was last out at %d", got)
	}
	for _, r := range []struct {
		run  string
		msgs []*upkeepv1.RunMsg
	}{
		{"patch-2", []*upkeepv1.RunMsg{event(at+100, "started", ""), leaseEvent(at+101, "taken"), stepEvent(at+102, "patch", "step patch", false), leaseEvent(at+105, "over"), event(at+109, "succeeded", "succeeded")}},
		{"patch-3", []*upkeepv1.RunMsg{event(at+200, "started", ""), stepEvent(at+205, "pre", "step pre", true), event(at+209, "failed", "failed")}},
	} {
		if _, err := pp.srv.store.Add("a.example.com", r.run, 1, r.msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := last(); got != at+105 {
		t.Errorf("last out at %d, not when patch-2 ended the lease, %d", got, at+105)
	}
}

func leaseEvent(at int64, says string) *upkeepv1.RunMsg {
	return &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "of the lease", Lease: says}}}
}

// When a run got the lease and when it ended it, also in more than one batch, and what an agent would not say.
func TestLeaseOfARun(t *testing.T) {
	for _, s := range bothStores(t) {
		for _, r := range []struct {
			run  string
			msgs []*upkeepv1.RunMsg
		}{
			{"patch-1", []*upkeepv1.RunMsg{event(1, "started", ""), leaseEvent(2, "taken"), leaseEvent(5, "taken"), event(9, "blocked", "blocked")}}, // asked again after a restart
			{"patch-2", []*upkeepv1.RunMsg{event(11, "started, to unblock", ""), leaseEvent(14, "over"), event(15, "unblocked", "succeeded")}},
			{"patch-3", []*upkeepv1.RunMsg{event(21, "started", ""), leaseEvent(22, "taken"), leaseEvent(28, "over"), leaseEvent(29, "mine"), event(30, "done", "succeeded")}},
			{"check-1", []*upkeepv1.RunMsg{event(41, "started", ""), event(45, "done", "succeeded")}},
		} {
			for i, m := range r.msgs {
				tidy(m, time.UnixMilli(1000))
				if _, err := s.Add("a.example.com", r.run, uint64(i+1), []*upkeepv1.RunMsg{m}, ""); err != nil {
					t.Fatal(err)
				}
			}
		}
		runs := []RunInfo{{Agent: "a.example.com", Run: "patch-1"}, {Agent: "a.example.com", Run: "patch-2"}, {Agent: "a.example.com", Run: "patch-3"}, {Agent: "a.example.com", Run: "check-1"}}
		if err := s.Detail(runs); err != nil {
			t.Fatal(err)
		}
		var got [][2]int64
		for _, r := range runs {
			got = append(got, [2]int64{r.LeaseTaken, r.LeaseOver})
		}
		if want := [][2]int64{{2, 0}, {0, 14}, {22, 28}, {0, 0}}; !reflect.DeepEqual(got, want) {
			t.Errorf("%T: %v, want %v", s, got, want)
		}
		if at, err := s.LastOut("a.example.com"); at != 28 || err != nil {
			t.Errorf("%T: last out at %d, %v", s, at, err)
		}
		if at, err := s.LastOut("b.example.com"); at != 0 || err != nil {
			t.Errorf("%T: one that never had it was out at %d, %v", s, at, err)
		}
	}
}
