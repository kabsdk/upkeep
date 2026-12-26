package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

const asideAgent = "a.example.com"

// texts are what a run's messages say, one a line.
func texts(t *testing.T, s Store, run string) string {
	t.Helper()
	all, err := s.Messages(asideAgent, run, 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, m := range all {
		fmt.Fprintln(&b, m.Msg.GetEvent().GetText()+m.Msg.GetLine().GetText())
	}
	return b.String()
}

// A rebuilt machine counts its runs from 1 again. The older runs keep their messages, facts and lease under names of their
// own, and what named them from before then names them still.
func TestRebuiltMachine(t *testing.T) {
	for _, s := range bothStores(t) {
		_, sql := s.(*SQLStore)
		ran := func(at int64, result string, facts ...*upkeepv1.Fact) {
			t.Helper()
			first := event(at, fmt.Sprintf("started at %d", at), "")
			first.GetEvent().Lease, first.GetEvent().Facts, first.GetEvent().Step = "taken", facts, "patch"
			msgs := []*upkeepv1.RunMsg{first, line(at+1, 1, fmt.Sprintf("output of %d", at))}
			if result != "" {
				msgs = append(msgs, event(at+2, "ended", result))
			}
			if n, err := s.Add(asideAgent, "patch-1", 1, msgs, ""); err != nil || n != uint64(len(msgs)) {
				t.Fatalf("%T: Add = %d, %v", s, n, err)
			}
		}
		born := func(at int64, want string) {
			t.Helper()
			if old, err := s.Born(asideAgent, "patch-1", at, at, true, true); err != nil || old != want {
				t.Errorf("%T: Born(%d) = %q, %v; want %q", s, at, old, err, want)
			}
		}
		born(1000, "")
		ran(1000, "succeeded", &upkeepv1.Fact{Key: "kernel", Value: "one"})
		born(1000, "") // the same messages again
		if err := s.SaveEntry(Entry{At: 999, Kind: actPerson, Agent: asideAgent, Run: "patch-1", Text: "asked for a run"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveRun(&SchedRun{Schedule: "web", N: 7, Started: 998, Ended: 1003, Result: "succeeded", Agents: []Turn{
			{Agent: "b.example.com", Run: "patch-1"}, {Agent: asideAgent, Run: "patch-1"}}}); err != nil {
			t.Fatal(err)
		}

		born(2000, "patch-1.1")
		if r, found, err := s.Run(asideAgent, "patch-1"); err != nil || found {
			t.Errorf("%T: the new run before its messages: %+v, %v", s, r, err)
		}
		ran(2000, "")
		born(3000, "patch-1.2") // rebuilt again, in the middle of it
		ran(3000, "failed")
		for run, at := range map[string]int64{"patch-1.1": 1000, "patch-1.2": 2000, "patch-1": 3000} {
			if got := texts(t, s, run); !strings.HasPrefix(got, fmt.Sprintf("started at %d\noutput of %d\n", at, at)) {
				t.Errorf("%T: %s says %q", s, run, got)
			}
		}
		if runs, err := s.JobRuns(t.Context(), asideAgent, "patch", 10); err != nil || len(runs) != 3 || runs[0].Run != "patch-1" || runs[2].Run != "patch-1.1" {
			t.Errorf("%T: JobRuns = %+v, %v", s, runs, err)
		}
		if last, err := s.LastRuns(asideAgent); err != nil || len(last) != 1 || last[0].Run != "patch-1" || last[0].Result != "failed" {
			t.Errorf("%T: LastRuns = %+v, %v", s, last, err)
		}
		if !sql {
			continue
		}
		if r, _, err := s.Run(asideAgent, "patch-1.2"); err != nil || r.Result != resultForgotten || r.Ended != 2001 {
			t.Errorf("the run in the middle of which it was rebuilt: %+v, %v", r, err)
		}
		if got := texts(t, s, "patch-1.2"); got != "started at 2000\noutput of 2000\nits end never came: the machine was rebuilt or restored from a backup, and began another patch-1\n" {
			t.Errorf("it says %q", got)
		}
		if f, err := s.Facts(asideAgent, "patch-1.1"); err != nil || len(f) != 1 {
			t.Errorf("its facts: %+v, %v", f, err)
		}
		if f, err := s.LatestFacts(asideAgent); err != nil || len(f[asideAgent]) != 1 || f[asideAgent][0].Run != "patch-1.1" {
			t.Errorf("the latest facts: %+v, %v", f, err)
		}
		if e, err := s.Entries(t.Context(), EntryQuery{Limit: 10}); err != nil || len(e) == 0 || !slices.ContainsFunc(e, func(e Entry) bool { return e.Text == "asked for a run" && e.Run == "patch-1.1" }) {
			t.Errorf("the feed: %+v, %v", e, err)
		}
		if r, err := s.SchedRun("web", 7); err != nil || r.Agents[0].Run != "patch-1" || r.Agents[1].Run != "patch-1.1" {
			t.Errorf("the schedule's run: %v, %v", r, err)
		}
	}
}

// A machine that was restored from a backup in the middle of a run sends other messages with numbers that the server has.
// The server keeps those that it has as another run, and says that it has none of this one.
func TestRestoredMidRun(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var aside []string
	add := func(first uint64, want uint64, msgs ...*upkeepv1.RunMsg) {
		t.Helper()
		if first == 1 {
			if _, err := st.Born(asideAgent, "patch-1", msgs[0].GetAtUnixMs(), 1, true, true); err != nil {
				t.Fatal(err)
			}
		}
		old, err := st.Restored(asideAgent, "patch-1", first, msgs, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		if old != "" {
			aside = append(aside, old)
		}
		if n, err := st.Add(asideAgent, "patch-1", first, msgs, ""); err != nil || n != want {
			t.Fatalf("Add(%d) = %d, %v; want %d", first, n, err, want)
		}
	}
	a, b, c := event(1, "started", ""), line(2, 1, "one"), line(3, 1, "two")
	add(1, 3, a, b, c)
	add(3, 4, line(9, 1, "two"), line(4, 1, "three")) // sent again: its time does not matter
	other := event(8, "the machine restarted in the middle of it", "failed")
	add(3, 0, other)
	add(1, 3, a, b, other)
	if got := texts(t, st, "patch-1"); got != "started\none\nthe machine restarted in the middle of it\n" {
		t.Errorf("it says %q", got)
	}
	if got := texts(t, st, "patch-1.1"); !strings.HasPrefix(got, "started\none\ntwo\nthree\nits end never came: ") {
		t.Errorf("the older one says %q", got)
	}
	// The whole of it in one batch: the run is stored at once.
	add(1, 3, a, b, event(8, "it went on in yet another way", "failed"))
	if r, _, err := st.Run(asideAgent, "patch-1.2"); err != nil || r.Result != "failed" {
		t.Errorf("the second one: %+v, %v", r, err)
	}
	if want := []string{"patch-1.1", "patch-1.2"}; !slices.Equal(aside, want) {
		t.Errorf("put aside: %v, want %v", aside, want)
	}
}

// A database from before the server noted when runs began knows only what it shows of them.
func TestBornBefore(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Add(asideAgent, "patch-1", 1, []*upkeepv1.RunMsg{event(5, "started", "")}, ""); err != nil {
		t.Fatal(err)
	}
	if old, err := st.Born(asideAgent, "patch-1", 5, 5, true, true); err != nil || old != "" {
		t.Errorf("the same run: %q, %v", old, err)
	}
	if old, err := st.Born(asideAgent, "patch-1", 6, 6, true, true); err != nil || old != "patch-1.1" {
		t.Errorf("another one: %q, %v", old, err)
	}
}

// Through the server: the times that it corrects do not make a run another one, an answer with a new run's name moves the
// older one before anybody looks at it, and the API gives both.
func TestRunOfTheSameName(t *testing.T) {
	pp := newPeople(t, asideAgent)
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	pp.srv.UseStore(st)
	sess := &session{name: asideAgent, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 9)}
	sess.asking.answers = make(chan *upkeepv1.Answer, 1)
	pp.srv.mu.Lock()
	pp.srv.sessions[asideAgent] = sess
	pp.srv.mu.Unlock()
	acked := func(first uint64, msgs ...*upkeepv1.RunMsg) uint64 {
		t.Helper()
		if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: "patch-1", First: first, Msgs: msgs}); err != nil {
			t.Fatal(err)
		}
		return (<-sess.out).GetAck().GetUpto()
	}
	ahead := pp.clock().Add(time.Hour).UnixMilli() // the machine's clock is an hour ahead
	if n := acked(1, event(ahead, "started", "")); n != 1 {
		t.Errorf("acknowledged %d", n)
	}
	pp.wait(time.Second)
	if n := acked(1, event(ahead, "started", ""), event(ahead+5, "ended", "succeeded")); n != 2 {
		t.Errorf("the same run again: acknowledged %d", n)
	}
	if _, found, _ := st.Run(asideAgent, "patch-1.1"); found {
		t.Error("the same run, sent again, is another one")
	}
	go func() {
		q := (<-sess.out).GetRequest()
		sess.asking.answers <- &upkeepv1.Answer{Seq: q.Seq, LastSeq: q.Seq, Job: q.Job, Run: "patch-1", StartedMs: ahead + 60_000}
	}()
	if run, err := pp.srv.Ask(t.Context(), asideAgent, "patch", "kabs", "a test"); err != nil || run != "patch-1" {
		t.Fatalf("Ask = %q, %v", run, err)
	}
	if _, r, err := pp.srv.follow(Turn{Agent: asideAgent, Run: "patch-1", Born: ahead + 60_000, Started: pp.clock().UnixMilli()}); err != nil || r != "" {
		t.Errorf("a schedule takes the older run's result for the new one's: %q, %v", r, err)
	}
	if n := acked(1, event(ahead+60_000, "started again", "")); n != 1 {
		t.Errorf("the new one: acknowledged %d", n)
	}
	for run, want := range map[string]string{"patch-1": `"text":"started again"`, "patch-1.1": `"result":"succeeded"`} {
		if resp, body := pp.get("GET", "/api/v1/agents/"+asideAgent+"/runs/"+run+"/messages", "op-token-of-at-least-32-characters"); resp.StatusCode != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: %s %s", run, resp.Status, body)
		}
		if resp, body := pp.get("GET", "/api/v1/agents/"+asideAgent+"/runs/"+run+"/facts", "op-token-of-at-least-32-characters"); resp.StatusCode != http.StatusOK {
			t.Errorf("%s's facts: %s %s", run, resp.Status, body)
		}
	}
	var got struct{ Runs []RunInfo }
	if _, body := pp.get("GET", "/api/v1/agents/"+asideAgent+"/runs?job=patch", "op-token-of-at-least-32-characters"); json.Unmarshal([]byte(body), &got) != nil || len(got.Runs) != 2 || got.Runs[1].Run != "patch-1.1" || got.Runs[1].Job != "patch" {
		t.Errorf("the runs: %s", body)
	}
	if resp, body := pp.get("GET", "/api/v1/agents/"+asideAgent+"/runs/patch-1.0/messages", "op-token-of-at-least-32-characters"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a name that is not one: %s %s", resp.Status, body)
	}
	if resp, body := pp.get("POST", "/api/v1/agents/"+asideAgent+"/runs/patch-1.1/abort", "op-token-of-at-least-32-characters"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an abort of a run whose name the agent does not know: %s %s", resp.Status, body)
	}
	// A batch from the middle says by its time which run it is of. One of a run that the server has nothing of leaves nothing behind.
	for run, began := range map[string]int64{"patch-1": ahead + 60_000, "patch-77": 5} {
		if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: 5000, BeganMs: began, Msgs: []*upkeepv1.RunMsg{event(ahead, "x", "")}}); err != nil {
			t.Fatal(err)
		}
		<-sess.out
	}
	var rows int
	if err := st.db.QueryRow(`SELECT count(*) FROM born WHERE run = 'patch-77'`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d rows of a run that the server has nothing of, %v", rows, err)
	}
	// An answer that comes after the first message of its run puts nothing aside.
	if err := pp.srv.born(asideAgent, "patch-1", ahead+59_000, false); err != nil {
		t.Error(err)
	}
	if _, found, _ := st.Run(asideAgent, "patch-1.2"); found {
		t.Error("an answer put the run that it names aside")
	}
	// Whoever has the agent cannot replace what a run said without a word, nor without end.
	for i := range asidesAnHour + 5 {
		acked := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: "patch-1", First: 1, Msgs: []*upkeepv1.RunMsg{event(ahead+60_000, fmt.Sprint("nothing happened ", i), "")}})
		if acked != nil {
			t.Fatal(acked)
		}
		select {
		case <-sess.out:
		default:
		}
	}
	if _, found, _ := st.Run(asideAgent, fmt.Sprintf("patch-1.%d", asidesAnHour)); !found {
		t.Errorf("%d runs were not put aside", asidesAnHour)
	}
	if _, found, _ := st.Run(asideAgent, fmt.Sprintf("patch-1.%d", asidesAnHour+1)); found {
		t.Errorf("more than %d runs were put aside within an hour", asidesAnHour)
	}
	// A run whose name is free is taken all the same, and so is the rest of one that the server has.
	for n, text := range []string{"started", "goes on"} {
		if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: "find-updates-900", First: uint64(n + 1), BeganMs: ahead + 70_000,
			Msgs: []*upkeepv1.RunMsg{event(ahead+70_000, text, "")}}); err != nil {
			t.Fatal(err)
		}
		if len(sess.out) == 0 {
			t.Fatalf("a new run's message %d, past the limit, is not acknowledged: %s", n+1, pp.logs.String())
		}
		if got := (<-sess.out).GetAck(); got.GetRun() != "find-updates-900" || got.GetUpto() != uint64(n+1) {
			t.Errorf("a new run's message %d, past the limit: %v", n+1, got)
		}
	}
	if err := pp.srv.born(asideAgent, "find-updates-901", ahead+80_000, false); err != nil {
		t.Errorf("an answer that names a new run, past the limit: %v", err)
	}
	if log := pp.logs.String(); !strings.Contains(log, "The older run is now patch-1.2") || !strings.Contains(log, "the Upkeep server takes no other one of that kind for a while") {
		t.Errorf("the log: %s", log)
	}
	if e, err := st.Entries(t.Context(), EntryQuery{Limit: 100}); err != nil || !slices.ContainsFunc(e, func(e Entry) bool {
		return e.Agent == asideAgent && e.Run == "patch-1.2" && strings.Contains(e.Text, "the older patch-1 is now patch-1.2")
	}) {
		t.Errorf("the feed: %+v, %v", e, err)
	}
	pp.wait(time.Hour)
	if n := acked(1, event(ahead+60_000, "after an hour", "")); n != 1 {
		t.Errorf("an hour later: acknowledged %d", n)
	}
	// An agent cannot give a run such a name.
	if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: "patch-1.1", First: 1, Msgs: []*upkeepv1.RunMsg{event(1, "x", "")}}); err == nil {
		t.Error("an agent wrote to an older run")
	}
}

// Runs of more than a year ago go, with all that the server has of them, but never a job's last on an agent, nor one that a
// latest fact is from.
func TestForget(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add := func(agent, run string, at int64, facts ...*upkeepv1.Fact) {
		t.Helper()
		e := event(at, "started", "")
		e.GetEvent().Facts, e.GetEvent().Step, e.GetEvent().Lease = facts, "patch", "taken"
		if _, err := st.Born(agent, run, at, at, true, true); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Add(agent, run, 1, []*upkeepv1.RunMsg{e, event(at+1, "ended", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 45 {
		add(asideAgent, fmt.Sprintf("patch-%d", i+1), int64(i+1)*10)
	}
	add(asideAgent, "check-1", 1, &upkeepv1.Fact{Key: "kernel", Value: "one"})
	add(asideAgent, "check-2", 2)
	add(asideAgent, "check-3", 1000)
	add(asideAgent, "reboot-1", 1) // the job's only run

	for i, result := range []string{"succeeded", "succeeded", "blocked", "succeeded", "nothing to do", "nothing to do"} { // the third is the last that changed the machine
		unblocks := map[int]string{3: "apps-3"}[i]
		if _, err := st.Add(asideAgent, fmt.Sprintf("apps-%d", i+1), 1, ran(int64(i+2), result, unblocks), ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, result := range []string{"succeeded", "nothing to do", "reboot pending", "failed", "failed"} { // the last success is before the last that changed the machine
		if _, err := st.Add(asideAgent, fmt.Sprintf("web-%d", i+1), 1, ran(int64(i+20), result, ""), ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, result := range []string{"nothing to do", "succeeded"} { // the first is no change, and has a later one
		if _, err := st.Add(asideAgent, fmt.Sprintf("mail-%d", i+1), 1, ran(int64(i+30), result, ""), ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, result := range []string{"succeeded", "blocked", "succeeded", "failed"} { // the third only unblocked the agent, so the first is the last success
		unblocks := map[int]string{2: "home-2"}[i]
		if _, err := st.Add(asideAgent, fmt.Sprintf("home-%d", i+1), 1, ran(int64(i+40), result, unblocks), ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 9 { // all at one time, as an agent may say
		if _, err := st.Add(asideAgent, fmt.Sprintf("same-%d", i+1), 1, ran(0, "succeeded", ""), ""); err != nil {
			t.Fatal(err)
		}
	}
	add("b.example.com", "patch-1", 300) // another agent's
	pp := newPeople(t, asideAgent)
	pp.srv.UseStore(st)
	pp.wait(time.UnixMilli(401).Add(keepRuns).Sub(pp.clock()))
	left := func() (n int) {
		t.Helper()
		if err := st.db.QueryRow(`SELECT count(*) FROM runs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	was := left()
	if pp.srv.forget(context.Background()); left() != was {
		t.Errorf("%d of %d runs left, though the newest says that the server's clock is a year ahead", left(), was)
	}
	add("c.example.com", "patch-1", 1000+keepRuns.Milliseconds()) // the newest run of all
	// An agent's clock was wrong: the server goes by when it heard of the run.
	if _, err := st.db.Exec(`UPDATE runs SET started = 1 WHERE agent = ? AND run = 'patch-44'`, asideAgent); err != nil {
		t.Fatal(err)
	}
	for i, run := range []string{"patch-1", "patch-45", ""} { // the first one's config goes with it
		_, err := st.SaveVersion(asideAgent, fmt.Sprint(i), "x", 1)
		if _, serr := st.db.Exec(`UPDATE runs SET config = ? WHERE agent = ? AND run = ?`, fmt.Sprint(i), asideAgent, run); err != nil || serr != nil {
			t.Fatal(err, serr)
		}
	}
	for _, at := range []int64{400, 402} {
		if err := st.SaveEntry(Entry{At: at, Kind: actPerson, Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	pp.srv.forget(context.Background())
	if all, err := st.Entries(t.Context(), EntryQuery{Limit: 10}); err != nil || len(all) != 1 || all[0].At != 402 {
		t.Errorf("the entries that are left: %v, %v", all, err)
	}
	var configs string
	if err := st.db.QueryRow(`SELECT group_concat(hash ORDER BY hash) FROM configs`).Scan(&configs); err != nil || configs != "1,2" {
		t.Errorf("the configs that are left: %s, %v", configs, err)
	}
	runs, err := st.Runs(t.Context(), RunQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range runs {
		got = append(got, r.Run)
	}
	if want := []string{"patch-1", "check-3", "patch-45", "patch-43", "patch-42", "patch-41", "patch-1", "home-4", "home-2", "home-1", "mail-2", "web-5", "web-3", "web-2", "apps-6", "apps-3", "check-1", "patch-44", "reboot-1", "same-1"}; !slices.Equal(got, want) {
		t.Errorf("left: %v, want %v", got, want)
	}
	for _, table := range []string{"msgs", "facts", "leases", "born"} {
		var n int
		if err := st.db.QueryRow(`SELECT count(*) FROM ` + table + ` AS t WHERE NOT EXISTS (SELECT 1 FROM runs WHERE runs.agent = t.agent AND runs.run = t.run)`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s has %d rows of runs that are gone, %v", table, n, err)
		}
	}
	// Another run has taken the name since the old one was picked.
	if err := st.Forget(400, [][2]string{{asideAgent, "patch-45"}, {asideAgent, "patch-41"}}); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"patch-45", "patch-41"} {
		if _, found, err := st.Run(asideAgent, run); err != nil || !found {
			t.Errorf("%s, which is not older than that, is gone: %v", run, err)
		}
	}
	if !strings.Contains(pp.logs.String(), "deleted 57 runs that began more than a year ago") {
		t.Errorf("the log: %s", pp.logs)
	}
}

// What names an older run is told from what names the new one by the server's clock, however wrong the agent's is.
func TestAsideWithAWrongClock(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Born(asideAgent, "patch-1", 10, 1000, true, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Add(asideAgent, "patch-1", 1, []*upkeepv1.RunMsg{event(10, "started", "")}, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEntry(Entry{At: 1500, Kind: actPerson, Agent: asideAgent, Run: "patch-1", Text: "asked for an abort"}); err != nil {
		t.Fatal(err)
	}
	if old, err := st.Born(asideAgent, "patch-1", 20, 2000, true, true); err != nil || old != "patch-1.1" { // an hour behind, say
		t.Fatalf("Born = %q, %v", old, err)
	}
	if e, err := st.Entries(t.Context(), EntryQuery{Limit: 10}); err != nil || len(e) != 1 || e[0].Run != "patch-1.1" {
		t.Errorf("the feed: %+v, %v", e, err)
	}
}

// Of the runs without an end, the server tells an agent how much it has.
func TestUnended(t *testing.T) {
	for _, s := range bothStores(t) {
		for run, msgs := range map[string][]*upkeepv1.RunMsg{"patch-1": {event(1, "started", ""), event(2, "ended", "failed")}, "patch-2": {event(3, "started", ""), line(4, 1, "one")}} {
			if _, err := s.Add(asideAgent, run, 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := s.Unended(asideAgent, 10); err != nil || len(got) != 1 || got["patch-2"] != 2 {
			t.Errorf("%T: %v, %v", s, got, err)
		}
		if got, err := s.Unended("b.example.com", 10); err != nil || len(got) != 0 {
			t.Errorf("%T: another agent's: %v, %v", s, got, err)
		}
	}
}
