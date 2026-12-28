package server

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

func pausedJob(by string, until int64) JobPause {
	return JobPause{Pause: Pause{Action: Action{At: 1, By: by, Reason: "a kernel"}, Until: until}}
}

// A schedule skips one job on one agent, and has the others and the agent's other jobs run. Which pause it names is the one that holds longer.
func TestPausedJobSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		at := func(s string) int64 { return clockOn(t, s) }
		f.held = map[string]Held{
			"a.example.com": {Jobs: JobPauses{"backup": pausedJob("ann", 0)}},
			"c.example.com": {Jobs: JobPauses{"patch": pausedJob("ann", 0)}},
			"d.example.com": {Paused: &Pause{Action: Action{By: "bob"}, Until: at("2000-01-02 12:00")}, Jobs: JobPauses{"backup": pausedJob("ann", at("2000-01-04 01:00"))}},
		}
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"a.example.com", "c.example.com", "d.example.com"}, At: "02:00"})
		next := w.s.nextRuns()
		if a, c, d := next["a.example.com"][0], next["c.example.com"][0], next["d.example.com"][0]; a.Off != "job paused" || a.At != 0 || c.At != at("2000-01-01 02:00") || c.Off != "" || d.At != at("2000-01-04 02:00") {
			t.Errorf("next: %+v", next)
		}
		time.Sleep(2 * time.Hour)
		w.expect("w", 1, "a skipped, c running, d waiting")
		f.end(t, "c.example.com", "backup-1", "succeeded")
		if r := w.expect("w", 1, "a skipped, c succeeded, d skipped"); r.Agents[0].Note != "backup is paused on it, by ann" || r.Agents[2].Note != "backup is paused on it, by ann" {
			t.Errorf("%+v", r.Agents)
		}
		f.holds(map[string]Held{"d.example.com": {Paused: &Pause{Action: Action{By: "bob"}}, Jobs: JobPauses{"backup": pausedJob("ann", 0)}}})
		if d := w.s.nextRuns()["d.example.com"][0]; d.Off != "agent paused" {
			t.Errorf("with both: %+v", d)
		}

		// A run that goes on keeps its job. So who waits in it is skipped also if the schedule has another job since.
		f.holds(nil)
		w.sleepTo("2000-01-02 02:00")
		w.expect("w", 2, "a running, c waiting, d waiting")
		f.holds(map[string]Held{"c.example.com": {Jobs: JobPauses{"backup": pausedJob("ann", at("2000-01-02 08:00"))}}})
		sc := Schedule{Name: "w", Job: "patch", Targets: []string{"a.example.com", "c.example.com", "d.example.com"}, At: "02:00"}
		w.put("kabs", sc)
		if c, d := w.s.nextRuns()["c.example.com"], w.s.nextRuns()["d.example.com"]; len(c) != 1 || c[0].Job != "patch" || c[0].Waits != 0 || len(d) != 2 || d[0].Job != "backup" || d[0].Waits != 2 {
			t.Errorf("c %+v, d %+v", c, d)
		}
		f.holds(map[string]Held{"c.example.com": {Paused: &Pause{Action: Action{By: "bob"}, Until: at("2000-01-02 05:00")}, Jobs: JobPauses{"patch": pausedJob("ann", at("2000-01-02 08:00"))}}})
		if got := w.s.try([]Schedule{sc}, nil, "w"); !slices.Contains(got.Warnings, "c.example.com skips patch until 2000-01-02 08:00: ann paused it there") {
			t.Errorf("%q", got.Warnings)
		}
	})
}

// Pauses add up: none ends another one. Only whoever resumes an agent that is paused resumes its jobs with it (decision 95).
func TestPauseOneJob(t *testing.T) {
	guidetest.Says(t, "pause-until", "Ending one of these ends no other.", "whoever resumes a paused machine resumes all its jobs, also those that were paused on their own.",
		"A machine's pause that ends by its own time ends none of them.")
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.begins()
	post := func(path, body string, code int, says string) {
		t.Helper()
		if got, b := pp.ask("POST", "/api/v1/agents/"+path, body, bearer(opToken)); got != code || !strings.Contains(b, says) {
			t.Errorf("%s: %d %s, not %d %s", path, got, b, code, says)
		}
	}
	held := func() Held {
		all, err := pp.srv.store.Held()
		if err != nil {
			t.Fatal(err)
		}
		return all["a.example.com"]
	}
	has := func(what string) {
		t.Helper()
		var is []string
		if held().Paused != nil {
			is = append(is, "agent")
		}
		for _, job := range []string{"backup", "patch"} {
			if held().Jobs.of(job) != nil {
				is = append(is, job)
			}
		}
		if got := strings.Join(is, " "); got != what {
			t.Errorf("paused: %q, not %q", got, what)
		}
	}
	const why, job = `{"reason":"a kernel"}`, "a.example.com/jobs/patch"
	post(job+"/pause", why, 409, `"the Upkeep server has nothing of a.example.com's config: `) // so any name would do
	pp.srv.mu.Lock()
	pp.srv.configs["a.example.com"] = jobsOf("backup", "patch")
	pp.srv.mu.Unlock()
	post(job+"/resume", why, 409, `"patch is not paused on it"`)
	post("a.example.com/jobs/Patch/pause", why, 404, `a.example.com has no job Patch"`)
	post(job+"/pause", `{"reason":"a kernel","until":"2027-01-16 02:00"}`, 200, `{"paused":true}`)
	post(job+"/pause", why, 409, `ci paused it already, on `)
	post("b.example.com/resume", why, 409, `"it is not paused"`)
	post("a.example.com/resume", why, 409, `"it is not paused itself, only patch (paused by ci). To end that: upkeepctl agent resume a.example.com --job patch"`)
	has("patch")

	post("a.example.com/pause", why, 200, `{"paused":true,"jobs":{"patch":{"at":`)
	has("agent patch")
	post("a.example.com/pause", why, 409, `: a kernel; resume it first to change that. That resumes patch (paused by ci) too"`)
	post(job+"/resume", why, 200, `{"paused":false,"agent":{"at":`) // which stays
	has("agent")
	post(job+"/resume", why, 409, `"patch is not paused on it: the whole agent is, by ci on `)
	post(job+"/pause", why, 200, "")
	post("a.example.com/jobs/backup/pause", why, 200, "")
	has("agent backup patch")
	pp.srv.hold("a.example.com", func(h *Held) error { h.Paused = nil; return nil }) // as at its end
	post("a.example.com/resume", why, 409, `"it is not paused itself, only backup (paused by ci) and patch (paused by ci). To end that: upkeepctl agent resume a.example.com --job JOB"`)
	post("a.example.com/pause", why, 200, "")
	post("a.example.com/resume", why, 200, `{"paused":false,"jobs":{"backup":{"at":`)
	has("")

	entries, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Agent: "a.example.com", Limit: 20})
	var texts []string
	for _, e := range entries {
		texts = append(texts, e.Text)
	}
	if got := strings.Join(texts, "\n"); got != "resumed the agent, and with it backup (paused by ci) and patch (paused by ci)\npaused the agent\npaused backup on the agent\npaused patch on the agent\n"+
		"resumed patch on the agent\npaused the agent\npaused patch on the agent until 2027-01-16 02:00" {
		t.Errorf("the feed:\n%s", got)
	}

	// What the server knows of the machine counts.
	pp.srv.mu.Lock()
	pp.srv.configs["a.example.com"] = jobsOf("backup")
	pp.srv.statuses["a.example.com"] = &agentStatus{blocked: []BlockInfo{{Run: "backup-12"}}}
	pp.srv.mu.Unlock()
	post(job+"/pause", why, 404, `"a.example.com has no job patch"`)
	pp.srv.mu.Lock()
	pp.srv.held["a.example.com"] = Held{Jobs: JobPauses{"patch": pausedJob("ann", 0)}} // from when the config still had it
	pp.srv.mu.Unlock()
	post(job+"/resume", why, 200, `{"paused":false}`)
	post("a.example.com/jobs/backup/resume", why, 409, `"backup is not paused on it. The agent is blocked, which only root on that machine can end: sudo upkeep-agent resume"`)
	post("a.example.com/resume", why, 409, `"it is not paused. The agent is blocked, which only root on that machine can end: sudo upkeep-agent resume"`)
}

// jobsOf is the config of an agent with these jobs.
func jobsOf(names ...string) *AgentConfig {
	c := &AgentConfig{}
	for _, name := range names {
		c.Jobs = append(c.Jobs, JobInfo{Name: name})
	}
	return c
}

// Nobody but Activity and the log knows the pauses of the jobs that ended with the agent's: so they have all of them.
func TestResumeSaysAll(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.begins()
	var names, each []string
	for i := range 8 {
		names = append(names, fmt.Sprintf("job-%d", i))
		each = append(each, names[i]+" (paused by ci)")
	}
	pp.srv.mu.Lock()
	pp.srv.configs["a.example.com"] = jobsOf(names...)
	pp.srv.mu.Unlock()
	do := func(path string) {
		t.Helper()
		if code, b := pp.ask("POST", "/api/v1/agents/a.example.com/"+path, `{"reason":"x"}`, bearer(opToken)); code != 200 {
			t.Fatalf("%s: %d %s", path, code, b)
		}
	}
	for _, job := range names {
		do("jobs/" + job + "/pause")
	}
	do("pause")
	do("resume")
	want := "resumed the agent, and with it " + strings.Join(each[:7], ", ") + " and " + each[7]
	if e, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Agent: "a.example.com", Limit: 1}); len(e) != 1 || e[0].Text != want || !strings.Contains(pp.logs.String(), want) {
		t.Errorf("%+v\n%s", e, pp.logs)
	}
}

// A person's start of a job names every pause that is in its way, and passes them all with one word. Another job's pause is not in its way.
func TestDespiteJobPause(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.sched.loc = time.UTC
	pp.scheduled()
	pp.srv.mu.Lock()
	pp.srv.held = map[string]Held{"a.example.com": {Paused: &Pause{Action: Action{At: 1, By: "bob", Reason: "a disk"}}, Jobs: JobPauses{"patch": pausedJob("ann", 0)}}}
	pp.srv.mu.Unlock()
	const bob, ann = "it is paused, by bob on 1970-01-01 00:00: a disk", "patch is paused on it, by ann on 1970-01-01 00:00: a kernel"
	for _, x := range []struct {
		job, error string
		d          Despite
		passed     string
	}{
		{"patch", bob + "; " + ann, nil, ""},
		{"patch", "", Despite{aPause}, ", despite the pause by bob and the pause of patch by ann"},
		{"backup", bob, nil, ""},
		{"backup", "", Despite{aPause}, ", despite the pause by bob"},
	} {
		passed, err := pp.srv.mayRun("a.example.com", x.job, x.d)
		if passed != x.passed || fmt.Sprint(err) != cmpOr(x.error, "<nil>") {
			t.Errorf("%s %v: %q, %v", x.job, x.d, passed, err)
		}
	}
}

// A job's pause ends by itself, which ends no other, and holds again if the clock goes back.
func TestJobPauseEnds(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.sched.loc = time.UTC
	pp.begins()
	post := func(path, body string) {
		t.Helper()
		if code, b := pp.ask("POST", "/api/v1/agents/a.example.com/"+path, body, bearer(opToken)); code != 200 {
			t.Fatalf("%s: %d %s", path, code, b)
		}
	}
	pp.srv.mu.Lock()
	pp.srv.configs["a.example.com"] = jobsOf("backup", "patch")
	pp.srv.mu.Unlock()
	post("jobs/patch/pause", `{"reason":"a kernel","until":"2027-01-15 09:00"}`)
	post("jobs/backup/pause", `{"reason":"a kernel"}`)
	post("pause", `{"reason":"a disk","until":"2027-01-16 02:00"}`)
	if next := pp.srv.endPauses(pp.clock()); next.UnixMilli() != clockOn(t, "2027-01-15 09:00") {
		t.Errorf("the first one ends at %s", next)
	}
	is := func() (what string) {
		h := pp.srv.heldOf("a.example.com")
		return fmt.Sprint(h.Paused != nil, h.Jobs)
	}
	at := func(clock string) {
		pp.wait(time.UnixMilli(clockOn(t, clock)).Sub(pp.clock()))
		pp.srv.endPauses(pp.clock())
		pp.srv.endPauses(pp.clock())
	}
	for _, x := range [][2]string{{"2027-01-15 10:00", "true backup (paused by ci)"}, {"2027-01-16 03:00", "false backup (paused by ci)"},
		{"2027-01-15 08:00", "true backup (paused by ci) and patch (paused by ci)"}} {
		if at(x[0]); is() != x[1] {
			t.Errorf("at %s: %s, not %s", x[0], is(), x[1])
		}
	}
	entries, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Agent: "a.example.com", Limit: 20})
	var said strings.Builder
	for _, e := range entries {
		fmt.Fprintln(&said, e.Kind, e.By, e.Text)
	}
	for text, n := range map[string]int{"had paused patch on the agent until now": 1, "had paused the agent until now": 1,
		"the Upkeep server's clock went back, and patch is paused on it again until 2027-01-15 09:00, as ci had it": 1,
		"the Upkeep server's clock went back, and it is paused again until 2027-01-16 02:00, as ci had it":          1} {
		if strings.Count(said.String(), text) != n {
			t.Errorf("%d times in the feed: %s\n%s", strings.Count(said.String(), text), text, &said)
		}
	}

	// It is kept for a day, and then an older server can start again.
	kept := func() JobPauses {
		held, _ := pp.srv.store.Held()
		return held["a.example.com"].Jobs
	}
	post("jobs/backup/resume", `{"reason":"it is in"}`)
	if at("2027-01-16 08:59"); kept().of("patch") == nil {
		t.Error("the pause of patch is gone before a day has passed")
	}
	if at("2027-01-16 09:01"); kept() != nil {
		t.Errorf("a day later: %+v", kept())
	}
}

// A restore keeps every pause of the database that was here, each job's on its own, unless the copy has one there that holds for longer.
func TestRestoreKeepsJobPauses(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir + "/" + DBFile)
	if err != nil {
		t.Fatal(err)
	}
	soon, later := time.Now().Add(time.Hour).UnixMilli(), time.Now().Add(9*time.Hour).UnixMilli()
	save := func(agent string, h Held) {
		t.Helper()
		if err := st.SaveHeld(agent, h); err != nil {
			t.Fatal(err)
		}
	}
	save("a.example.com", Held{Jobs: JobPauses{"patch": pausedJob("copy", later), "backup": pausedJob("copy", soon)}})
	copied := copyMade(t, dir)
	save("a.example.com", Held{Jobs: JobPauses{"patch": pausedJob("here", soon), "backup": pausedJob("here", 0), "over": pausedJob("here", 5)}})
	save("b.example.com", Held{Jobs: JobPauses{"patch": pausedJob("here", 0)}})
	st.Close()
	did, err := Restore(dir, bytes.NewReader(copied))
	if err != nil {
		t.Fatal(err)
	}
	said := strings.Join(did.Said, "\n")
	for _, says := range []string{"backup is still paused on a.example.com, patch is still paused on b.example.com.",
		"Paused: backup on a.example.com, patch on a.example.com until " + onClock(later) + ", patch on b.example.com."} {
		if !strings.Contains(said, says) {
			t.Errorf("the restore does not say %q: %s", says, said)
		}
	}
	if st, err = OpenStore(dir + "/" + DBFile); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	all, err := st.Held()
	a, b := all["a.example.com"].Jobs, all["b.example.com"].Jobs
	if err != nil || len(a) != 2 || a["patch"].By != "copy" || a["backup"].By != "here" || len(b) != 1 || b["patch"].By != "here" {
		t.Errorf("%+v, %v", all, err)
	}
}

// A change of one agent's pauses is its own: what somebody has read before stays as it was.
func TestPausesAreNotShared(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.begins()
	pause := func(job string) func(h *Held) error {
		return func(h *Held) error { h.put(job, pausedJob("ann", 0)); return nil }
	}
	if err := pp.srv.hold("a.example.com", pause("patch")); err != nil {
		t.Fatal(err)
	}
	pp.srv.mu.Lock()
	before := pp.srv.held["a.example.com"]
	pp.srv.mu.Unlock()
	if err := pp.srv.hold("a.example.com", pause("backup")); err != nil {
		t.Fatal(err)
	}
	if len(before.Jobs) != 1 || len(pp.srv.heldOf("a.example.com").Jobs) != 2 {
		t.Errorf("%+v", before)
	}
}
