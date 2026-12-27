package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	agentA = "a.example.com"
	agentB = "b.example.com"
	agentC = "c.example.com"
	agentX = "x.example.com"
	agentY = "y.example.com"
)

func group(members ...string) *AgentConfig { return &AgentConfig{Group: "lb", Members: members} }

// lb is a and b, as lab() has it. Each case adds what other agents say, and who is quarantined.
func TestWhoCountsForAGroup(t *testing.T) {
	ab := []string{agentA, agentB}
	for _, c := range []struct {
		what        string
		say         map[string]*AgentConfig
		quarantined []string
		want        []string // nil: the group cannot be told
	}{
		{"one outsider", map[string]*AgentConfig{agentX: group(agentA, agentB, agentX)}, nil, ab},
		{"two outsiders that name only themselves", map[string]*AgentConfig{agentX: group(agentA, agentB, agentX), agentY: group(agentA, agentB, agentY)}, nil, ab},
		{"two that name each other: a second group of that name", map[string]*AgentConfig{agentX: group(agentX, agentY), agentY: group(agentX, agentY)}, nil, nil},
		{"an outsider that another outsider names", map[string]*AgentConfig{agentX: group(agentA, agentB, agentX), agentY: group(agentA, agentB, agentX, agentY)}, nil, nil},
		{"two that name each other, one of them quarantined", map[string]*AgentConfig{agentX: group(agentX, agentY), agentY: group(agentX, agentY)}, []string{agentY}, ab},
		{"two that name each other, both quarantined", map[string]*AgentConfig{agentX: group(agentX, agentY), agentY: group(agentX, agentY)}, []string{agentX, agentY}, ab},
		{"a member that the others still name is quarantined, and last said the same", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentB: group(agentA, agentB, agentX), agentX: group(agentA, agentB, agentX)}, []string{agentX}, []string{agentA, agentB, agentX}},
		{"a member that the others still name is quarantined, and last said no group", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentB: group(agentA, agentB, agentX), agentX: {}}, []string{agentX}, []string{agentA, agentB, agentX}},
		{"a member that the others still name is quarantined, and last said another list", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentB: group(agentA, agentB, agentX), agentX: group(agentX, agentY)}, []string{agentX}, []string{agentA, agentB, agentX}},
		{"a member that the others no longer name is quarantined", map[string]*AgentConfig{agentX: group(agentA, agentB, agentX)}, []string{agentX}, ab},
		{"a member that is not quarantined says no group", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentB: group(agentA, agentB, agentX), agentX: {}}, nil, nil},
		{"an outsider names a quarantined member", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentB: group(agentA, agentB, agentX), agentX: group(agentA, agentB, agentX), agentY: group(agentX, agentY)}, []string{agentX}, []string{agentA, agentB, agentX}},
		// Nobody can tell these two apart: each is one agent's word, and the agent that both name has none.
		{"one member is left, the other is quarantined, and an outsider names that one", map[string]*AgentConfig{agentY: group(agentB, agentY)}, []string{agentB}, nil},
		{"one member is left, the other is quarantined, and an outsider names nobody that is there", map[string]*AgentConfig{agentY: group(agentY, "q.example.com")}, []string{agentB}, nil},
		// What is left open: two agents that name each other have the name, while the group's own member has nobody that names it.
		{"one member is left, the other is quarantined, and two others name each other", map[string]*AgentConfig{agentX: group(agentX, agentY), agentY: group(agentX, agentY)}, []string{agentB}, []string{agentX, agentY}},
		{"only one member has said its config, and an outsider names it", map[string]*AgentConfig{agentB: nil, agentX: group(agentA, agentX)}, nil, nil},
		{"the group grows, and the new member has its config first", map[string]*AgentConfig{agentX: group(agentA, agentB, agentX)}, nil, ab},
		{"the group grows, and one old member has its config too", map[string]*AgentConfig{agentA: group(agentA, agentB, agentX), agentX: group(agentA, agentB, agentX)}, nil, nil},
	} {
		k := lab()
		for a, cfg := range c.say {
			if k.configs[a] = cfg; cfg == nil {
				delete(k.configs, a)
			}
		}
		k.quarantined = map[string]bool{}
		for _, a := range c.quarantined {
			k.quarantined[a] = true
		}
		m, why := k.members("lb")
		if !slices.Equal(m, c.want) {
			t.Errorf("%s: group:lb is %v (%s), want %v", c.what, m, why, c.want)
		}
	}
}

// With the real server: a member that the others still name is quarantined, and last said something else. The group is what
// the others say, for the schedules and for the page, and stays so over a restart of the server.
func TestQuarantinedMemberSaysNothing(t *testing.T) {
	w := newWorld(t, agentA, agentB, agentC)
	w.start()
	w.connect(agentC) // so that the server has started
	all := []string{agentA, agentB, agentC}
	w.srv.mu.Lock()
	w.srv.configs[agentA], w.srv.configs[agentB], w.srv.configs[agentC] = group(all...), group(all...), &AgentConfig{}
	w.srv.mu.Unlock()
	if _, why := w.srv.view().members("lb"); why == "" {
		t.Fatal("a member that says no group, and is not quarantined, does not hold its group")
	}
	if err := w.srv.hold(agentC, func(h *Held) error {
		h.Quarantined = &Action{At: 1, By: "kabs", Reason: "somebody broke into it"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if m, why := w.srv.view().members("lb"); !slices.Equal(m, all) {
		t.Errorf("a schedule of group:lb has %v: %s", m, why)
	}
	for _, g := range w.srv.groups() {
		if g.Name != "lb" || !slices.Equal(g.Members, all) || g.Differ != nil {
			t.Errorf("the page's group: %+v", g)
		}
	}
}

// An agent that says it is in a group whose members do not name it holds up neither their schedule nor their status.
func TestGroupOfOthers(t *testing.T) {
	k := lab()
	k.configs["d.example.com"] = &AgentConfig{Group: "lb", Members: []string{agentA, agentB, "d.example.com"}}
	if m, why := k.members("lb"); !slices.Equal(m, []string{agentA, agentB}) {
		t.Errorf("a schedule of group:lb has %v: %s", m, why)
	}
	for _, g := range groupsOf([]string{agentA, agentB, agentC, "d.example.com"}, k.configs) {
		for _, d := range g.Differ {
			if d.Agent == agentA || d.Agent == agentB {
				t.Errorf("the status of %s is that its config differs, though it and its only peer agree", d.Agent)
			}
		}
	}
}

// Nothing that a quarantined agent says counts any more (decision 51), what it said of a group that is not its own included.
func TestQuarantinedAgentInNoGroup(t *testing.T) {
	w := newWorld(t, agentA, agentB, agentC)
	w.start()
	w.connect(agentC) // so that the server has started
	w.srv.mu.Lock()
	for a, members := range map[string][]string{agentA: {agentA, agentB}, agentB: {agentA, agentB}, agentC: {agentA, agentB, agentC}} {
		w.srv.configs[a] = &AgentConfig{Group: "lb", Members: members}
	}
	w.srv.mu.Unlock()
	if err := w.srv.hold(agentC, func(h *Held) error {
		h.Quarantined = &Action{At: 1, By: "kabs", Reason: "somebody broke into it"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if m, why := w.srv.view().members("lb"); !slices.Equal(m, []string{agentA, agentB}) {
		t.Errorf("%s is quarantined, and a schedule of group:lb still has %v: %s", agentC, m, why)
	}
}

// An agent outside the group that it names is shown, and only that one: by its status, on the group's page and in the schedules'
// warnings. In a group whose own members disagree about it, it is one of those that differ.
func TestOutsiderIsShown(t *testing.T) {
	pp := newPeople(t, agentA, agentB, agentC)
	for a, members := range map[string][]string{agentA: {agentA, agentB}, agentB: {agentA, agentB}, agentC: {agentA, agentB, agentC}} {
		f, cut := pp.fake(a, false)
		defer cut()
		was := pp.session(a)
		go pp.srv.Session(f)
		f.give(t, helloWith(a, "lb", members))
		f.next(t)
		pp.opened(a, was)
	}
	agents := func() map[string]AgentInfo {
		t.Helper()
		resp, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
		var r struct{ Agents []AgentInfo }
		if err := json.Unmarshal([]byte(body), &r); resp.StatusCode != http.StatusOK || err != nil {
			t.Fatal(resp.Status, body, err)
		}
		all := map[string]AgentInfo{}
		for _, a := range r.Agents {
			all[a.Name] = a
		}
		return all
	}
	got := agents()
	if x := got[agentC]; x.Status != "config differs" || x.DiffersIn != "lb" || !x.Outside {
		t.Errorf("the outsider: %+v", x)
	}
	for _, a := range []string{agentA, agentB} {
		if x := got[a]; x.Status != "state unknown" || x.DiffersIn != "" || x.Outside { // this test has them say nothing of it
			t.Errorf("a member: %+v", x)
		}
	}
	const want = `{"groups":[{"name":"lb","members":["a.example.com","b.example.com"],"outside":[{"agent":"c.example.com","group":"lb",` +
		`"members":["a.example.com","b.example.com","c.example.com"]}]}]}`
	if _, body := pp.get("GET", "/api/v1/groups", "op-token-of-at-least-32-characters"); body != want+"\n" {
		t.Errorf("the groups: %s", body)
	}
	warned := func() string {
		return strings.Join(pp.srv.view().warnings([]Schedule{{Name: "night", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"}}, time.UTC, "UTC", time.Now()), "\n")
	}
	if w := warned(); !strings.Contains(w, "schedule night: c.example.com says that it is in group lb, and none of its members names it, so the schedule leaves it out") {
		t.Errorf("the warnings: %s", w)
	}

	// One of the members names it now, and the other does not: all of them differ, and it is not outside.
	pp.srv.mu.Lock()
	pp.srv.configs[agentA] = group(agentA, agentB, agentC)
	pp.srv.mu.Unlock()
	for a, x := range agents() {
		if x.Status != "config differs" || x.Outside {
			t.Errorf("%s: %+v", a, x)
		}
	}
	if w := warned(); strings.Contains(w, "leaves it out") || !strings.Contains(w, "do not agree on who is in it") {
		t.Errorf("the warnings: %s", w)
	}
}

// Two members of a group never have their turn at once, whatever each says of itself, and an agent outside the group waits for none of them.
func TestTurnsInAGroup(t *testing.T) {
	const agentD = "d.example.com"
	jobs := []JobInfo{{Name: "patch", Remote: true}}
	says := func(members ...string) *AgentConfig { return &AgentConfig{Group: "lb", Members: members, Jobs: jobs} }
	for _, c := range []struct {
		what    string
		configs map[string]*AgentConfig // besides c's, which is in no group
		targets []string
		out     string // quarantined as the run starts, and not any more when c ends
		first   string // the turns then
		then    string // and once c has ended
	}{
		{"a quarantined member of whose config the Upkeep server has nothing", map[string]*AgentConfig{agentA: says(agentA, agentB)},
			[]string{agentC, "group:lb"}, agentB, "c running, a running, b waiting", "c succeeded, a running, b waiting"},
		{"a quarantined member that last said no group", map[string]*AgentConfig{agentA: says(agentA, agentB), agentB: {Jobs: jobs}},
			[]string{agentC, "group:lb"}, agentB, "c running, a running, b waiting", "c succeeded, a running, b waiting"},
		{"the same, each named by itself", map[string]*AgentConfig{agentA: says(agentA, agentB)},
			[]string{agentC, agentA, agentB}, agentB, "c running, a running, b waiting", "c succeeded, a running, b waiting"},
		{"two members that do not agree, each named by itself", map[string]*AgentConfig{agentA: says(agentA, agentB), agentB: says(agentB, agentA)},
			[]string{agentC, agentA, agentB}, "", "c running, a running, b waiting", "c succeeded, a running, b waiting"},
		{"an outsider", map[string]*AgentConfig{agentA: says(agentA, agentB), agentB: says(agentA, agentB), agentD: says(agentA, agentB, agentD)},
			[]string{agentD, "group:lb"}, "", "d running, a running, b waiting", "d running, a running, b waiting"},
		{"two in no group, which another one names in its own", map[string]*AgentConfig{agentA: {Jobs: jobs}, agentD: says(agentA, agentC, agentD)},
			[]string{agentC, agentA}, "", "c running, a running", "c succeeded, a running"},
	} {
		t.Run(c.what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFleet()
				for _, a := range []string{agentA, agentB, agentD} {
					f.conn[a] = true
					if f.k.configs[a] = c.configs[a]; c.configs[a] == nil {
						delete(f.k.configs, a)
					}
				}
				if c.out != "" {
					f.held = map[string]Held{c.out: {Quarantined: &Action{By: "kabs"}}}
				}
				w := newSched(t, f, NewMemoryStore())
				w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: c.targets, At: "02:00", AtOnce: 2})
				time.Sleep(2 * time.Hour)
				w.expect("lb", 1, c.first)
				if c.targets[0] == agentC {
					f.mu.Lock()
					f.held = nil
					f.mu.Unlock()
					f.end(t, agentC, "patch-1", "succeeded")
				}
				w.expect("lb", 1, c.then)
			})
		})
	}
}
