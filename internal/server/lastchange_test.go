package server

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// ran are the messages of a run that began at at and ended with result, or hasn't if that is "". unblocked is the run whose block it was to end.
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

// The newest run is of one of the jobs asked for and ended with one of the results. One that was only to unblock the agent isn't it.
func TestNewest(t *testing.T) {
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
			{"a.example.com", "db-9", []*upkeepv1.RunMsg{event(1, "started", ""), event(90, "ended", "succeeded")}}, // it took long, and wasn't the last to begin
			{"a.example.com", "db-8.1", ran(4, "succeeded", "")},                                                    // another took its name
			{"b.example.com", "patch-1", ran(70, "succeeded", "")},
		} {
			if _, err := s.Add(r.agent, r.run, 1, r.msgs); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range []struct {
			jobs, results []string
			want          string
		}{
			{[]string{"patch", "ipv6-reboot"}, worked, "patch-2"},
			{[]string{"db"}, worked, "db-8.1"},
			{[]string{"db", "patch"}, passes, "patch-4"},
			{[]string{"patch"}, passes, "patch-4"},
			{[]string{"ipv6-reboot"}, worked, "ipv6-reboot-7"},
			{[]string{"patch", "patch-kernel"}, worked, "patch-kernel-1"},
			{[]string{"ipv6"}, worked, ""},
		} {
			got, ok, err := s.Newest("a.example.com", c.jobs, c.results...)
			if err != nil || got.Run != c.want || ok != (c.want != "") {
				t.Errorf("%T: the newest of %v that ended with %v: %+v, %v, %v, want %s", s, c.jobs, c.results, got, ok, err, c.want)
			}
		}
		if st, ok := s.(*SQLStore); ok {
			st.Close()
			if _, ok, err := st.Newest("a.example.com", []string{"patch"}, worked...); ok || err == nil {
				t.Errorf("a database that can't be read says %v, %v", ok, err)
			}
		}
	}
}

// When a machine was last changed is what a job that needs the lease did, however often others ran since; and a check that failed is
// still what the agent's last run says, until it passes.
func TestLastChange(t *testing.T) {
	jobs := []JobInfo{{Name: "patch", Lease: true}, {Name: "reboot", Lease: true}, {Name: "find-updates"}}
	for _, c := range []struct {
		name                  string
		cfg                   *AgentConfig
		runs                  map[string][]*upkeepv1.RunMsg
		last, change, nothing string
	}{
		{"others ran since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "find-updates-1": ran(20, "succeeded", "")},
			"find-updates-1", "patch-1", ""},
		{"a check failed since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"find-updates-1": ran(10, "failed", ""), "patch-1": ran(20, "reboot pending", "")},
			"find-updates-1", "patch-1", ""},
		{"and passed again", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"find-updates-1": ran(10, "failed", ""), "patch-1": ran(20, "succeeded", ""),
			"find-updates-2": ran(30, "succeeded", "")}, "find-updates-2", "patch-1", ""},
		{"the patch failed", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"reboot-1": ran(10, "succeeded", ""), "patch-1": ran(20, "failed", "")},
			"patch-1", "reboot-1", ""},
		{"nothing to do since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "patch-2": ran(20, "nothing to do", ""),
			"patch-3": ran(30, "nothing to do", "")}, "patch-3", "patch-1", "patch-3"},
		{"nothing to do before", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "nothing to do", ""), "patch-2": ran(20, "succeeded", "")},
			"patch-2", "patch-2", ""},
		{"never but nothing to do", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "nothing to do", "")}, "patch-1", "", "patch-1"},
		{"only unblocked", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "blocked", ""), "patch-2": ran(20, "succeeded", "patch-1")},
			"patch-2", "patch-1", ""},
		{"blocked and had nothing to do since", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", ""), "patch-2": ran(20, "blocked", ""),
			"patch-3": ran(30, "succeeded", "patch-2"), "patch-4": ran(40, "nothing to do", "")}, "patch-4", "patch-2", "patch-4"},
		{"no job needs the lease", &AgentConfig{Jobs: jobs[2:]}, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", "")}, "patch-1", "", ""},
		{"the server doesn't know its jobs", nil, map[string][]*upkeepv1.RunMsg{"patch-1": ran(10, "succeeded", "")}, "patch-1", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			for run, msgs := range c.runs {
				if _, err := pp.srv.store.Add("a.example.com", run, 1, msgs); err != nil {
					t.Fatal(err)
				}
			}
			if c.cfg != nil {
				pp.srv.mu.Lock()
				pp.srv.configs["a.example.com"] = c.cfg
				pp.srv.mu.Unlock()
			}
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

// A database of a server that didn't note it: which runs only unblocked their agent is in what they say first.
func TestUnblocksNoted(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	add := func(agent, run string, msgs []*upkeepv1.RunMsg) {
		t.Helper()
		if _, err := st.Add(agent, run, 1, msgs); err != nil {
			t.Fatal(err)
		}
	}
	add("a.example.com", "patch-1", append(ran(10, "", ""), event(11, "started, to unblock the agent, says a script", ""), event(12, "ended", "succeeded"))) // that isn't what it said first
	add("a.example.com", "patch-2", ran(20, "succeeded", "patch-1"))
	add("a.example.com", "patch-3", ran(30, "", "patch-1"))
	add("b.example.com", "patch-1", ran(10, "succeeded", "patch-0")) // another agent's of that name
	if _, err := st.db.Exec(`ALTER TABLE runs DROP COLUMN unblocks`); err != nil {
		t.Fatal(err)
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
			if _, err := st.Add("a.example.com", "patch-3", 2, []*upkeepv1.RunMsg{end}); err != nil {
				t.Fatal(err)
			}
			add("a.example.com", "patch-4", ran(25, "succeeded", ""))
		}
		if got, _, err := st.Newest("a.example.com", []string{"patch"}, worked...); err != nil || got.Run != want {
			t.Errorf("the newest: %+v, %v, want %s", got, err, want)
		}
		if want == "patch-1" { // the older server is back for a while, and says nothing of it
			if _, err := st.db.Exec(`UPDATE runs SET unblocks = NULL`); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.Close()
}
