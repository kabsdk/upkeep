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
			{"a.example.com", "db-9", []*upkeepv1.RunMsg{event(1, "started", ""), event(90, "ended", "succeeded")}}, // it took long, and wasn't the last to begin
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
			{"a.example.com", "none-1", saying(10, "nothing to do", false)},
			{"a.example.com", "none-2", saying(20, "failed", false)},
			// The lease of a run that had ended blocks the agent, and that says nothing of what the run did.
			{"a.example.com", "late-1", ran(10, "succeeded", "")},
			{"a.example.com", "late-2", append(saying(20, "nothing to do", false), event(25, "blocked: nobody knows how its lease ended", "blocked"))},
		} {
			if _, err := s.Add(r.agent, r.run, 1, r.msgs); err != nil {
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
			{[]string{"idle"}, "idle-1", ""}, // an unblock isn't one that had nothing to do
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
		if st, ok := s.(*SQLStore); ok {
			st.Close()
			if change, idle, err := st.LastChange("a.example.com", []string{"patch"}); change != nil || idle != nil || err == nil {
				t.Errorf("a database that can't be read says %v, %v, %v", change, idle, err)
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
		{"nothing to do while a reboot waits", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": saying(10, "reboot pending", true),
			"patch-2": saying(20, "reboot pending", false), "patch-3": saying(30, "reboot pending", false)}, "patch-3", "patch-1", "patch-3"},
		{"failed once it had patched", &AgentConfig{Jobs: jobs}, map[string][]*upkeepv1.RunMsg{"patch-1": saying(10, "succeeded", true),
			"patch-2": saying(20, "failed", true), "patch-3": saying(30, "nothing to do", false)}, "patch-3", "patch-2", "patch-3"},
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

// A database of a server that didn't note it: which runs changed the machine, and which only unblocked their agent, is in what they say.
func TestChangesNoted(t *testing.T) {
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
	add("a.example.com", "web-1", ran(10, "reboot pending", ""))
	add("a.example.com", "web-2", older(20, "reboot pending", stillNeeded))
	add("a.example.com", "web-3", []*upkeepv1.RunMsg{event(5, "started", ""), event(6, stillNeeded, ""), event(7, "ended", "reboot pending")}) // that isn't its end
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
			if _, err := st.Add("a.example.com", "patch-3", 2, []*upkeepv1.RunMsg{end}); err != nil {
				t.Fatal(err)
			}
			add("a.example.com", "patch-4", ran(25, "succeeded", ""))
			if _, err := st.Add("a.example.com", "mail-1", 2, []*upkeepv1.RunMsg{event(31, "ended", "succeeded")}); err != nil {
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
