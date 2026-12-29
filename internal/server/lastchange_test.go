package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// ran are the messages of a run that began at at and ended with result, or has not if that is "". unblocked is the run whose block it was to end.
func ran(at int64, result, unblocked string) []*upkeepv1.RunMsg {
	first := event(at, "started, asked for by root", "")
	if unblocked != "" {
		first = event(at, "started, to unblock the agent, which patch #1 blocked, asked for by root", "")
	}
	msgs := []*upkeepv1.RunMsg{first}
	if result != "" {
		msgs = append(msgs, event(at+1, "ended", result))
	}
	for _, m := range msgs {
		m.GetEvent().Unblocks = unblocked
	}
	return msgs
}

// saying is a run whose agent says with its end whether it changed the machine.
func saying(at int64, result string, changed bool) []*upkeepv1.RunMsg {
	msgs := ran(at, result, "")
	msgs[len(msgs)-1].GetEvent().Changed = &changed
	return msgs
}

// older is a run whose agent, an older one, only says with its end what became of it.
func older(at int64, result, text string) []*upkeepv1.RunMsg {
	return []*upkeepv1.RunMsg{event(at, "started", ""), event(at+1, text, result)}
}

const stillNeeded = "reboot pending after 9s: step patch: command 03, /patch: exit code 11 (nothing to do); a reboot is still needed: step patch of patch #1 asked for it"

// The last change is the newest run that changed the machine, of the jobs asked for, and what had nothing to change is only since.
func TestLastChangeOfJobs(t *testing.T) {
	for _, s := range bothStores(t) {
		for _, r := range []struct {
			agent, run string
			msgs       []*upkeepv1.RunMsg
		}{
			{"a.example.com", "patch-1", ran(10, "succeeded", "")},
			{"a.example.com", "patch-2", ran(20, "blocked", "")},
			{"a.example.com", "patch-3", ran(30, "succeeded", "patch-2")},
			{"a.example.com", "patch-4", ran(40, "nothing to do", "")},
			{"a.example.com", "patch-5", ran(50, "", "")},
			{"a.example.com", "ipv6-reboot-7", ran(5, "reboot pending", "")},
			{"a.example.com", "patch-kernel-1", ran(60, "succeeded", "")},
			{"a.example.com", "db-9", []*upkeepv1.RunMsg{event(1, "started", ""), event(90, "ended", "succeeded")}}, // it took long, and was not the last to begin
			{"a.example.com", "db-8.1", ran(4, "succeeded", "")},                                                    // another took its name
			{"b.example.com", "patch-1", ran(70, "succeeded", "")},
			{"a.example.com", "web-1", saying(10, "succeeded", true)},
			{"a.example.com", "web-2", saying(20, "reboot pending", false)},
			{"a.example.com", "web-3", saying(30, "failed", true)}, // after its steps with the lease
			{"a.example.com", "web-4", saying(40, "failed", false)},
			{"a.example.com", "web-5", saying(50, "reboot pending", false)},
			{"a.example.com", "web-6", saying(60, "deferred", false)},
			{"a.example.com", "old-1", ran(10, "reboot pending", "")},
			{"a.example.com", "old-2", older(20, "reboot pending", stillNeeded)},
			{"a.example.com", "idle-1", ran(10, "blocked", "")},
			{"a.example.com", "idle-2", ran(20, "succeeded", "idle-1")},
			{"a.example.com", "idle-3", append(ran(30, "succeeded", "idle-1"), event(35, "blocked: nobody knows how its lease ended", "blocked"))},
			{"a.example.com", "none-1", saying(10, "nothing to do", false)},
			{"a.example.com", "none-2", saying(20, "failed", false)},
			// The lease of a run that had ended blocks the agent, and that says nothing of what the run did.
			{"a.example.com", "late-1", ran(10, "succeeded", "")},
			{"a.example.com", "late-2", append(saying(20, "nothing to do", false), event(25, "blocked: nobody knows how its lease ended", "blocked"))},
		} {
			if _, err := s.Add(r.agent, r.run, 1, r.msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range []struct {
			jobs         []string
			change, idle string
		}{
			{[]string{"patch", "ipv6-reboot"}, "patch-2", "patch-4"},
			{[]string{"db"}, "db-8.1", ""},
			{[]string{"ipv6-reboot"}, "ipv6-reboot-7", ""},
			{[]string{"patch", "patch-kernel"}, "patch-kernel-1", ""},
			{[]string{"ipv6"}, "", ""},
			{[]string{"web"}, "web-3", "web-5"},
			{[]string{"old"}, "old-1", "old-2"},
			{[]string{"idle"}, "idle-1", ""}, // an unblock is not one that had nothing to do
			{[]string{"none"}, "", "none-1"},
			{[]string{"late"}, "late-1", ""},
		} {
			change, idle, err := s.LastChange("a.example.com", c.jobs)
			name := func(r *RunInfo) string {
				if r == nil {
					return ""
				}
				return r.Run
			}
			if err != nil || name(change) != c.change || name(idle) != c.idle {
				t.Errorf("%T: of %v: %q, then %q, %v; want %q, then %q", s, c.jobs, name(change), name(idle), err, c.change, c.idle)
			}
		}
		for _, c := range []struct {
			job     string
			results []string
			want    string
		}{
			{"patch", nil, "patch-4"}, // the fifth goes on
			{"patch", []string{"succeeded"}, "patch-1"},
			{"db", successes, "db-8.1"},
			{"ipv6", nil, ""},
			{"ipv6-reboot", nil, "ipv6-reboot-7"},
			{"ipv6-reboot", successes, ""},
			{"web", nil, "web-6"},
			{"web", successes, "web-1"},
			{"idle", nil, "idle-1"},
			{"idle", successes, ""},
		} {
			got, err := s.Newest("a.example.com", c.job, c.results...)
			if err != nil || got == nil && c.want != "" || got != nil && (got.Run != c.want || got.Agent != "") {
				t.Errorf("%T: the newest run of %s that ended with %v: %+v, %v, want %s", s, c.job, c.results, got, err, c.want)
			}
		}
		if st, ok := s.(*SQLStore); ok {
			st.Close()
			if change, idle, err := st.LastChange("a.example.com", []string{"patch"}); change != nil || idle != nil || err == nil {
				t.Errorf("a database that cannot be read says %v, %v, %v", change, idle, err)
			}
			if _, err := st.Newest("a.example.com", "patch"); err == nil {
				t.Error("a database that cannot be read says that a job never ran")
			}
		}
	}
}

// A schedule takes a failure as one that did not change the machine only of a run that ended as failed, of which the agent said so, and
// that began with the config that the agent has now. Where the run failed does not count: one whose steps with the lease had nothing to
// do, and that failed in a step after them, says so too (TestChanged of the jobs). It is not one whose agent did not say, also after a
// restart of the server, nor one that the store does not have, that it cannot read, or that blocked the agent afterwards.
func TestUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	db, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	check := func(st Store, when string, want map[string]bool) {
		t.Helper()
		s := &Server{store: st}
		for _, run := range []string{"patch-1", "patch-2", "patch-3", "patch-4", "patch-5", "patch-6", "patch-7", "patch-8", "patch-9"} {
			if got := s.unchanged("a.example.com", run, "1"); got != want[run] {
				t.Errorf("%T%s: %s did not change the machine: %v, want %v", st, when, run, got, want[run])
			}
		}
		for _, now := range []string{"2", ""} {
			if s.unchanged("a.example.com", "patch-1", now) || s.unchanged("a.example.com", "patch-9", now) {
				t.Errorf("%T%s: a run counts for an agent whose config is %q now", st, when, now)
			}
		}
		if s.unchanged("b.example.com", "patch-1", "1") {
			t.Errorf("%T%s: a run of another agent counts", st, when)
		}
	}
	for _, st := range []Store{db, NewMemoryStore()} {
		for run, msgs := range map[string][]*upkeepv1.RunMsg{
			"patch-1": saying(10, "failed", false),
			"patch-2": saying(20, "failed", true), // after a step with the lease did something
			"patch-3": saying(30, "deferred", false),
			"patch-4": saying(40, "nothing to do", false),
			"patch-5": ran(50, "", ""),
			"patch-6": append(saying(60, "failed", false), event(65, "blocked: nobody knows how its lease ended", "blocked")),
			"patch-8": ran(80, "failed", ""), // its agent does not say whether it changed the machine, as one that cannot tell
		} {
			if _, err := st.Add("a.example.com", run, 1, msgs, "1"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.Add("a.example.com", "patch-9", 1, saying(90, "failed", false), ""); err != nil { // nor with which config it began
			t.Fatal(err)
		}
		check(st, "", map[string]bool{"patch-1": true})
	}
	// A restart notes changed for the runs that have none, and that is not the agent's word.
	restart := func(change string) {
		t.Helper()
		if _, err := db.db.Exec(change); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if db, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
	}
	restart(`UPDATE runs SET changed = NULL`)
	check(db, " after a restart", map[string]bool{"patch-1": true})
	restart(`ALTER TABLE runs DROP COLUMN unchanged`) // as the server before this one left it
	check(db, " with the runs of an older server", nil)
	db.Close()
	check(db, " that cannot be read", nil)
}

// When a machine was last changed is what a job that needs the lease did, however often others ran since; and a check that failed is
// still what the agent's last run says, until it passes. A run that was deferred does not stay so: the next run of any job takes its place.
func TestLastChange(t *testing.T) {
	jobs := []JobInfo{{Name: "patch", Lease: true}, {Name: "reboot", Lease: true}, {Name: "find-updates"}}
	for _, c := range []struct {
		name                  string
		cfg                   *AgentConfig
		runs                  map[string][]*upkeepv1.RunMsg
		last, change, nothing string
		st                    *agentStatus // what the Upkeep server knows of its state
	}{
		{"others ran since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "find-updates-1": ran(20, "succeeded", "")},
			"find-updates-1", "patch-1", "", nil},
		{"a check failed since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"find-updates-1": ran(10, "failed", ""), "patch-1": ran(20, "reboot pending", "")},
			"find-updates-1", "patch-1", "", nil},
		{"and passed again", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"find-updates-1": ran(10, "failed", ""), "patch-1": ran(20, "succeeded", ""),
			"find-updates-2": ran(30, "succeeded", "")}, "find-updates-2", "patch-1", "", nil},
		{"the patch failed", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"reboot-1": ran(10, "succeeded", ""), "patch-1": ran(20, "failed", "")},
			"patch-1", "reboot-1", "", nil},
		{"nothing to do since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "patch-2": ran(20, "nothing to do", ""),
			"patch-3": ran(30, "nothing to do", "")}, "patch-3", "patch-1", "patch-3", nil},
		{"nothing to do before", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "nothing to do", ""), "patch-2": ran(20, "succeeded", "")},
			"patch-2", "patch-2", "", nil},
		{"never but nothing to do", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "nothing to do", "")}, "patch-1", "", "patch-1", nil},
		{"only unblocked", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "blocked", ""), "patch-2": ran(20, "succeeded", "patch-1")},
			"patch-2", "patch-1", "", nil},
		{"blocked and had nothing to do since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "patch-2": ran(20, "blocked", ""),
			"patch-3": ran(30, "succeeded", "patch-2"), "patch-4": ran(40, "nothing to do", "")}, "patch-4", "patch-2", "patch-4", nil},
		{"nothing to do while a reboot waits", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": saying(10, "reboot pending", true),
			"patch-2": saying(20, "reboot pending", false), "patch-3": saying(30, "reboot pending", false)}, "patch-3", "patch-1", "patch-3", nil},
		{"failed once it had patched", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": saying(10, "succeeded", true),
			"patch-2": saying(20, "failed", true), "patch-3": saying(30, "nothing to do", false)}, "patch-3", "patch-2", "patch-3", nil},
		{"deferred, and another job ran since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "patch-2": ran(20, "deferred", ""),
			"find-updates-1": ran(30, "succeeded", "")}, "find-updates-1", "patch-1", "", nil},
		{"deferred last", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "find-updates-1": ran(20, "succeeded", ""),
			"patch-2": ran(30, "deferred", "")}, "patch-2", "patch-1", "", nil},
		{"failed, and deferred since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "failed", ""), "patch-2": ran(20, "deferred", ""),
			"find-updates-1": ran(30, "succeeded", "")}, "patch-1", "", "", nil},
		{"no job needs the lease", &AgentConfig{Jobs: jobs[2:]}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", "")}, "patch-1", "", "", nil},
		{"the Upkeep server does not know its jobs", nil, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", "")}, "patch-1", "", "", nil},
		{"root could not give the lease back", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "lease-1": ran(20, "succeeded", ""),
			"lease-2": ran(30, "failed", ""), "find-updates-1": ran(40, "succeeded", "")}, "lease-2", "patch-1", "", &agentStatus{lease: &LeaseInfo{Run: "lease-1", Held: true}}},
		{"and is not sure of it since the machine booted", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"lease-2": ran(30, "failed", ""), "find-updates-1": ran(40, "succeeded", "")},
			"lease-2", "", "", &agentStatus{lease: &LeaseInfo{Run: "lease-1"}}},
		{"and does not have it any more, as on a machine that was rebuilt", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "lease-2": ran(30, "failed", "")},
			"patch-1", "patch-1", "", &agentStatus{}},
		{"and is away since the Upkeep server started", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "lease-2": ran(30, "failed", "")},
			"lease-2", "patch-1", "", nil},
		{"and its last report could not be used", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "lease-2": ran(30, "failed", "")},
			"lease-2", "patch-1", "", &agentStatus{refused: "a lease without its run"}},
		{"and a job has it now", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"lease-2": ran(30, "failed", ""), "find-updates-1": ran(40, "succeeded", "")},
			"find-updates-1", "", "", &agentStatus{lease: &LeaseInfo{Run: "patch-1", Held: true}}},
		{"root gave the lease back", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "lease-2": ran(30, "succeeded", "")},
			"lease-2", "patch-1", "", &agentStatus{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			for run, msgs := range c.runs {
				if _, err := pp.srv.store.Add("a.example.com", run, 1, msgs, ""); err != nil {
					t.Fatal(err)
				}
			}
			pp.srv.mu.Lock()
			if c.cfg != nil {
				pp.srv.configs["a.example.com"] = c.cfg
			}
			if c.st != nil {
				pp.srv.statuses["a.example.com"] = c.st
			}
			pp.srv.mu.Unlock()
			var got struct{ Agents []AgentInfo }
			_, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
			if err := json.Unmarshal([]byte(body), &got); err != nil || len(got.Agents) != 1 {
				t.Fatalf("%v %s", err, body)
			}
			a := got.Agents[0]
			for _, x := range []struct {
				what string
				got  *RunInfo
				want string
			}{{"last", a.Last, c.last}, {"last_change", a.LastChange, c.change}, {"nothing_to_do", a.NothingToDo, c.nothing}} {
				switch {
				case x.got == nil && x.want != "", x.got != nil && x.got.Run != x.want:
					t.Errorf("%s: %+v, want %q", x.what, x.got, x.want)
				case x.got != nil && x.got.Job != jobOf(x.want):
					t.Errorf("%s has job %q", x.what, x.got.Job)
				}
			}
			// What does not stay as the last run is still among the agent's runs.
			var all struct{ Runs []RunInfo }
			_, body = pp.get("GET", "/api/v1/agents/a.example.com/runs", "op-token-of-at-least-32-characters")
			if err := json.Unmarshal([]byte(body), &all); err != nil || len(all.Runs) != len(c.runs) {
				t.Errorf("%d of its %d runs: %v %s", len(all.Runs), len(c.runs), err, body)
			}
			var need []string
			if c.cfg != nil && len(c.cfg.Jobs) > 1 {
				need = []string{"patch", "reboot"}
			}
			if !slices.Equal(a.LeaseJobs, need) {
				t.Errorf("lease_jobs: %v, want %v", a.LeaseJobs, need)
			}
		})
	}
}

// With ?job=, only the agents that have the job, each with what goes for that job.
func TestAgentsOfJob(t *testing.T) {
	names := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}
	pp := newPeople(t, names...)
	add := func(agent, run string, msgs []*upkeepv1.RunMsg) {
		t.Helper()
		if _, err := pp.srv.store.Add(agent, run, 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	add("a.example.com", "patch-1", ran(10, "succeeded", ""))
	add("a.example.com", "patch-2", ran(20, "nothing to do", ""))
	add("a.example.com", "patch-3", ran(30, "reboot pending", "")) // nobody has checked the machine after it
	add("a.example.com", "find-updates-1", ran(40, "succeeded", ""))
	add("b.example.com", "patch-1", ran(10, "blocked", ""))
	add("b.example.com", "patch-2", ran(20, "succeeded", "patch-1")) // it only unblocked the agent
	add("c.example.com", "patch-1", ran(10, "succeeded", ""))        // it had the job once
	pp.srv.mu.Lock()
	for _, a := range names[:2] {
		pp.srv.configs[a] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Lease: true}, {Name: "find-updates"}}}
	}
	pp.srv.configs["c.example.com"] = &AgentConfig{Jobs: []JobInfo{{Name: "find-updates"}}}
	pp.srv.configs["e.example.com"] = &AgentConfig{}
	pp.srv.mu.Unlock()
	if err := pp.srv.sched.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	op := bearer("op-token-of-at-least-32-characters")
	if status, said := pp.ask("PUT", "/api/v1/schedules", `{"revision":0,"reason":"r","schedules":[{"name":"p","job":"patch","targets":["a.example.com"],"at":"02:00"},
		{"name":"f","job":"find-updates","targets":["a.example.com"],"at":"01:00"}]}`, op); status != http.StatusOK {
		t.Fatalf("%d %s", status, said)
	}
	run := func(r *RunInfo) string {
		if r == nil {
			return ""
		}
		return r.Run + " " + r.Job
	}
	for _, c := range []struct{ query, agents, without, unknown, next string }{
		{"", "a:find-updates-1 find-updates,,patch-3 patch b:patch-2 patch,,patch-1 patch c:patch-1 patch,, d:,, e:,,", "", "", "f p"},
		{"?job=patch", "a:patch-3 patch,patch-2 patch, b:patch-1 patch,,", "c.example.com e.example.com", "d.example.com", "p"},
		{"?job=find-updates", "a:find-updates-1 find-updates,find-updates-1 find-updates, b:,, c:,,", "e.example.com", "d.example.com", "f"},
		{"?job=nope", "", "a.example.com b.example.com c.example.com e.example.com", "d.example.com", ""},
	} {
		var got AgentsAnswer
		_, body := pp.get("GET", "/api/v1/agents"+c.query, "op-token-of-at-least-32-characters")
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("%v %s", err, body)
		}
		var said, next []string
		for _, a := range got.Agents {
			for _, n := range a.Next {
				next = append(next, n.Schedule)
			}
			said = append(said, a.Name[:1]+":"+run(a.Last)+","+run(a.LastSuccess)+","+run(a.LastChange))
		}
		if s := strings.Join(said, " "); s != c.agents {
			t.Errorf("%q: %q, want %q", c.query, s, c.agents)
		}
		slices.Sort(next)
		if n := strings.Join(next, " "); n != c.next {
			t.Errorf("%q: next by %q, want %q", c.query, n, c.next)
		}
		if got.Agents == nil || strings.Join(got.Without, " ") != c.without || strings.Join(got.Unknown, " ") != c.unknown || "?job="+got.Job != c.query && got.Job+c.query != "" {
			t.Errorf("%q: job %q, without %q, unknown %q", c.query, got.Job, got.Without, got.Unknown)
		}
	}
}

// What became of the reboot that a job's last run left to do. The agent names only the run that asked first, here apps-2.
func TestLastReboot(t *testing.T) {
	const a = "a.example.com"
	pp := newPeople(t, a)
	if _, err := pp.srv.store.Add(a, "patch-5", 1, ran(10, "reboot pending", ""), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := pp.srv.store.Add(a, "find-updates-1", 1, ran(10, "succeeded", ""), ""); err != nil {
		t.Fatal(err)
	}
	pp.srv.mu.Lock()
	pp.srv.configs[a] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Lease: true}, {Name: "find-updates"}}}
	pp.srv.mu.Unlock()
	last, err := pp.srv.store.Newest(a, "patch")
	if err != nil || last == nil {
		t.Fatal(last, err)
	}
	end := last.Ended
	waits := func(since int64) *RebootInfo { return &RebootInfo{Run: "apps-2", Step: "reboot", Since: since} }
	for _, c := range []struct {
		name, job string
		said      *agentStatus
		want      string
	}{
		{"nothing, since the server started", "patch", nil, ""},
		{"what the Upkeep server cannot use", "patch", &agentStatus{at: end + 9, refused: "x"}, ""},
		{"what was so before the run ended", "patch", &agentStatus{at: end - 1}, ""},
		{"no reboot", "patch", &agentStatus{at: end + 9}, "done"},
		{"one that another job's run asked for before", "patch", &agentStatus{at: end + 9, reboot: waits(end - 9)}, "waits"},
		{"one that a step of this run asked for", "patch", &agentStatus{at: end, reboot: waits(end)}, "waits"},
		{"one that was asked for since", "patch", &agentStatus{at: end + 9, reboot: waits(end + 1)}, "done"},
		{"a reboot, and the job's last run left none", "find-updates", &agentStatus{at: end + 9, reboot: waits(end)}, ""},
		{"a reboot, and no job is asked for", "", &agentStatus{at: end + 9, reboot: waits(end)}, ""},
	} {
		for _, connected := range []bool{false, true} {
			pp.srv.mu.Lock()
			delete(pp.srv.sessions, a)
			if connected {
				pp.srv.sessions[a] = &session{name: a}
			}
			delete(pp.srv.statuses, a)
			if c.said != nil {
				pp.srv.statuses[a] = c.said
			}
			pp.srv.mu.Unlock()
			var got AgentsAnswer
			_, body := pp.get("GET", "/api/v1/agents?job="+c.job, "op-token-of-at-least-32-characters")
			if err := json.Unmarshal([]byte(body), &got); err != nil || len(got.Agents) != 1 {
				t.Fatalf("%v %s", err, body)
			}
			if r := got.Agents[0].LastReboot; r != c.want {
				t.Errorf("it said %s, connected %v: %q, want %q", c.name, connected, r, c.want)
			}
		}
	}
}

// A database of a server that did not note it: which runs changed the machine, and which only unblocked their agent, is in what they say.
func TestChangesNoted(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	add := func(agent, run string, msgs []*upkeepv1.RunMsg) {
		t.Helper()
		if _, err := st.Add(agent, run, 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	add("a.example.com", "patch-1", append(ran(10, "", ""), event(11, "started, to unblock the agent, says a script", ""), event(12, "ended", "succeeded"))) // that is not what it said first
	add("a.example.com", "patch-2", ran(20, "succeeded", "patch-1"))
	add("a.example.com", "patch-3", ran(30, "", "patch-1"))
	add("a.example.com", "web-1", ran(10, "reboot pending", ""))
	add("a.example.com", "web-2", older(20, "reboot pending", stillNeeded))
	add("a.example.com", "web-3", []*upkeepv1.RunMsg{event(5, "started", ""), event(6, stillNeeded, ""), event(7, "ended", "reboot pending")}) // that is not its end
	add("a.example.com", "db-1", ran(10, "blocked", ""))
	add("a.example.com", "db-2", ran(20, "failed", ""))
	add("a.example.com", "mail-1", []*upkeepv1.RunMsg{event(10, "started", "")}) // it goes on, and patches the machine
	add("b.example.com", "patch-1", ran(10, "succeeded", "patch-0"))             // another agent's of that name
	add("b.example.com", "web-1", older(10, "reboot pending", stillNeeded))
	for _, column := range []string{"unblocks", "changed"} {
		if _, err := st.db.Exec(`ALTER TABLE runs DROP COLUMN ` + column); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"patch-1", "patch-1", "patch-4"} {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		if want == "patch-4" {
			end := event(31, "ended", "succeeded") // the one that went on while the server was replaced
			end.GetEvent().Unblocks = "patch-1"
			if _, err := st.Add("a.example.com", "patch-3", 2, []*upkeepv1.RunMsg{end}, ""); err != nil {
				t.Fatal(err)
			}
			add("a.example.com", "patch-4", ran(25, "succeeded", ""))
			if _, err := st.Add("a.example.com", "mail-1", 2, []*upkeepv1.RunMsg{event(31, "ended", "succeeded")}, ""); err != nil {
				t.Fatal(err)
			}
			add("a.example.com", "mail-2", saying(40, "succeeded", false)) // what an agent says stays, also after another start
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			if st, err = OpenStore(path); err != nil {
				t.Fatal(err)
			}
			if got, idle, err := st.LastChange("a.example.com", []string{"mail"}); err != nil || got == nil || got.Run != "mail-1" || idle == nil || idle.Run != "mail-2" {
				t.Errorf("mail's last change: %+v, then %+v, %v", got, idle, err)
			}
		}
		for job, want := range map[string]string{"patch": want, "web": "web-1", "db": "db-1"} {
			if got, _, err := st.LastChange("a.example.com", []string{job}); err != nil || got == nil || got.Run != want {
				t.Errorf("the last change: %+v, %v, want %s", got, err, want)
			}
		}
		if want == "patch-1" { // the older server is back for a while, and says nothing of it
			if _, err := st.db.Exec(`UPDATE runs SET unblocks = NULL, changed = NULL`); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.Close()
}
