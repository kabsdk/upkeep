package server

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/kabsdk/upkeep/internal/keys"
)

func (w *world) looks() error {
	w.t.Helper()
	return w.srv.lookAtList()
}

// inFeed are the texts of what people did, the first first.
func (w *world) inFeed() (all []string) {
	w.t.Helper()
	es, err := w.srv.store.Entries(w.t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 50})
	if err != nil {
		w.t.Fatal(err)
	}
	for _, e := range slices.Backward(es) {
		all = append(all, fmt.Sprintf("%s: %s %s", e.Agent, e.By, e.Text))
	}
	return all
}

// A changed list counts from the next look on, and what changed is in the log and in the feed.
func TestListChanges(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com", "c.example.com")
	w.lists("a.example.com", "b.example.com", "c.example.com", "agent d.example.com none", "agent e.example.com none")
	w.start()
	a, b := w.connect("a.example.com"), w.connect("b.example.com")
	was := w.key("b.example.com").Hash().Short()
	delete(w.keys, "b.example.com")
	gone := w.key("c.example.com").Hash().Short()
	w.lists("a.example.com", "b.example.com", "agent c.example.com none", "d.example.com", "f.example.com", "agent g.example.com none")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	expectEnd(t, b, nil, codes.Unauthenticated, "b.example.com: the list of machines has another key for it")
	short := func(name string) string { return w.key(name).Hash().Short() }
	want := []string{
		"b.example.com: root on the server's machine gave the agent another key in the list of machines, " + short("b.example.com") + " in place of " + was,
		"c.example.com: root on the server's machine took the agent's key, " + gone + ", out of the list of machines",
		"d.example.com: root on the server's machine gave the agent its key in the list of machines, " + short("d.example.com"),
		"e.example.com: root on the server's machine took the agent out of the list of machines",
		"f.example.com: root on the server's machine put the agent in the list of machines, with the key " + short("f.example.com"),
		"g.example.com: root on the server's machine put the agent in the list of machines, without a key",
	}
	if got := w.inFeed(); !slices.Equal(got, want) {
		t.Errorf("the feed has\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, line := range want {
		w.expectLog(line)
	}
	b = w.connect("b.example.com") // with its new key
	w.connect("f.example.com")
	send(t, a, leaseTo("b.example.com", "x"))
	expectLease(t, b, leaseTo("b.example.com", "x"))
	if err := w.looks(); err != nil || len(w.inFeed()) != len(want) {
		t.Errorf("a look at the same list: %v, %q", err, w.inFeed())
	}
	w.lists("a.example.com", "b.example.com", "agent c.example.com none", "d.example.com", "f.example.com", "agent g.example.com none", "# a remark", "agent h.example.com sha256//cut")
	if err := w.looks(); err != nil || len(w.inFeed()) != len(want) {
		t.Errorf("a list that says the same: %v, %q", err, w.inFeed())
	}
	const odd = "the key's hash has 11 characters, and not 52: its end is missing"
	w.expectLog(w.path("machines") + ", line 8: " + odd)
	w.lists("a.example.com", "b.example.com", "agent h.example.com sha256//cut", "agent i.example.com sha256//cut")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	w.expectLog(w.path("machines") + ", line 4: " + odd)
	if n := strings.Count(w.logs.String(), odd); n != 2 {
		t.Errorf("what is wrong with 2 lines is in the log %d times", n)
	}
}

// A list that cannot be used changes nothing in a running server, which says so once, and goes by it again as soon as it can.
func TestListStays(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(w *world)
		says string
	}{
		{"gone", func(w *world) { os.Remove(w.path("machines")) }, "machines does not exist"},
		{"empty", func(w *world) { w.write("machines", nil) }, "machines has no line that counts"},
		{"another file", func(w *world) { w.write("machines", []byte("root:x:0:0:root:/root:/bin/bash\n")) }, "machines has no line that counts"},
		{"others may write it", func(w *world) { os.Chmod(w.path("machines"), 0o666) }, "machines is writable by its group and others"},
		{"too long", func(w *world) { w.write("machines", make([]byte, 1<<20+1)) }, "machines is longer than 1 MB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a.example.com", "b.example.com")
			w.start()
			a, b := w.connect("a.example.com"), w.connect("b.example.com")
			c.do(w)
			for range 3 {
				if err := w.looks(); err == nil || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("got %v", err)
				}
			}
			if n := strings.Count(w.logs.String(), `level=ERROR msg="the list of machines cannot be used, so the Upkeep server goes on with the one it had: `); n != 1 {
				t.Errorf("the log says it %d times:\n%s", n, w.logs)
			}
			if why := w.srv.listProblem(); !strings.Contains(why, c.says) {
				t.Errorf("the page says %q", why)
			}
			send(t, a, leaseTo("b.example.com", "x"))
			expectLease(t, b, leaseTo("b.example.com", "x"))
			w.connect("a.example.com")
			os.Remove(w.path("machines"))
			w.lists("a.example.com", "b.example.com")
			if err := w.looks(); err != nil || w.srv.listProblem() != "" {
				t.Errorf("once it is right: %v, %q", err, w.srv.listProblem())
			}
			w.expectLog(`msg="the list of machines can be used now"`)
			if got := w.inFeed(); len(got) != 0 {
				t.Errorf("the feed: %q", got)
			}
		})
	}
}

// The last agent stays when only its line is taken out, as an empty list may be a full disk's. The server says so, and none puts it out.
func TestLastAgentOut(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	a := w.connect("a.example.com")
	w.lists()
	const says = "machines has no line that counts. To put the last agent out, keep its line, with none in place of the hash"
	if err := w.looks(); err == nil || !strings.Contains(err.Error(), says) || !strings.Contains(w.srv.listProblem(), says) {
		t.Errorf("got %v, and the page says %q", err, w.srv.listProblem())
	}
	w.expectLog("so the Upkeep server goes on with the one it had: " + w.path(says))
	if w.session("a.example.com") == nil {
		t.Error("it is out")
	}
	w.lists("agent a.example.com none")
	if err := w.looks(); err != nil || w.srv.listProblem() != "" {
		t.Errorf("got %v, and the page says %q", err, w.srv.listProblem())
	}
	expectEnd(t, a, nil, codes.Unauthenticated, "a.example.com: the list of machines has no key (none) for it")
	w.noConns()
}

// A server that never had an agent in its list does not say that it goes on with one.
func TestListNeverUsed(t *testing.T) {
	w := newWorld(t)
	w.lists()
	w.start()
	w.write("machines", nil)
	if err := w.looks(); err == nil {
		t.Fatal("it takes an empty list")
	}
	w.expectLog(`level=ERROR msg="the list of machines cannot be used, so no agent can connect: ` + w.path("machines") + ` has no line that counts" `)
}

// Whoever writes the list may be in the middle of it: what counts is what two looks saw.
func TestListHalfWritten(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	w.srv.settle = 300 * time.Millisecond
	w.lists("a.example.com")
	done := make(chan error)
	go func() { done <- w.srv.lookAtList() }()
	time.Sleep(100 * time.Millisecond)
	w.lists("a.example.com", "b.example.com", "c.example.com")
	if err := <-done; !errors.Is(err, errChanging) {
		t.Errorf("got %v", err)
	}
	if got := w.srv.list.Load().names; !slices.Equal(got, []string{"a.example.com", "b.example.com"}) {
		t.Errorf("the server goes by %q", got)
	}
	if err := w.looks(); err != nil || !w.srv.list.Load().has("c.example.com") {
		t.Errorf("the next look: %v", err)
	}
}

// The server looks at the list by itself.
func TestListIsLookedAt(t *testing.T) {
	w := newWorld(t, "a.example.com")
	srv := must(New(w.cfg, w.machine(), w.clock, testLog(w)))
	srv.every, srv.settle = 20*time.Millisecond, 10*time.Millisecond
	w.srv = srv
	go srv.watch(t.Context())
	w.lists("a.example.com", "b.example.com")
	for deadline := time.Now().Add(5 * time.Second); !srv.list.Load().has("b.example.com"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server did not look")
		}
	}
	if d := must(New(w.cfg, w.machine(), w.clock, testLog(w))); d.every != 30*time.Second || d.settle != time.Second {
		t.Errorf("it looks every %s, and again after %s", d.every, d.settle)
	}
}

// A new server has no list yet, and that is no error. One that knew agents misses it.
func TestNoListAtTheStart(t *testing.T) {
	for name, knows := range map[string]bool{"a new server": false, "one that knew an agent": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			os.Remove(w.path("machines"))
			w.store = openStore(t)
			if knows {
				if err := w.store.SaveConfig("a.example.com", &AgentConfig{Jobs: []JobInfo{}, BootTimeout: Duration(time.Hour)}); err != nil {
					t.Fatal(err)
				}
			}
			w.start()
			if knows {
				w.expectLog(`level=ERROR msg="the list of machines cannot be used, so no agent can connect: `)
			} else {
				w.expectLog("so no agent can connect. An agent's machine prints the command that adds it here when it registers, and later with sudo upkeep-agent key")
			}
			w.looks()
			w.looks()
			if got := strings.Contains(w.logs.String(), "level=ERROR"); got != knows {
				t.Errorf("an error in the log: %v\n%s", got, w.logs)
			}
			if got := w.srv.listProblem(); (got != "") != knows {
				t.Errorf("the page says %q", got)
			}
			w.lists("a.example.com")
			if err := w.looks(); err != nil {
				t.Fatal(err)
			}
			if c, _ := w.srv.configOf("a.example.com"); knows && c == nil {
				t.Error("the server does not know the agent's config, which it had")
			}
			w.connect("a.example.com")
			os.Remove(w.path("machines")) // from now on it misses the list, whatever was there when it started
			w.looks()
			if why := w.srv.listProblem(); !strings.Contains(why, "machines does not exist") {
				t.Errorf("once the list is gone the page says %q", why)
			}
		})
	}
}

// What the server had of an agent's config is there again when the agent comes back into the list.
func TestConfigOfWhoComesBack(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.store = openStore(t)
	for _, a := range []string{"b.example.com", "c.example.com"} {
		if err := w.store.SaveConfig(a, &AgentConfig{Jobs: []JobInfo{{Name: "patch"}}, BootTimeout: Duration(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	w.start()
	if c, _ := w.srv.configOf("b.example.com"); c != nil {
		t.Error("the server has the config of an agent that is not in its list")
	}
	w.lists("a.example.com", "b.example.com")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	if c, _ := w.srv.configOf("b.example.com"); c.job("patch") == nil {
		t.Errorf("b's config: %+v", c)
	}
	if c, _ := w.srv.configOf("c.example.com"); c != nil {
		t.Error("c's config is there")
	}
}

// Whoever has left the list counts in no group any more, as after a restart: a machine has another name now, and then one is gone though the
// other still names it.
func TestGroupOfWhoLeftTheList(t *testing.T) {
	const a, b, c = "a.example.com", "b.example.com", "c.example.com"
	w := newWorld(t, a, b)
	w.store = openStore(t)
	app := func(members ...string) *AgentConfig {
		return &AgentConfig{Group: "app", Members: members, Jobs: []JobInfo{{Name: "patch", Lease: true, Remote: true}}, BootTimeout: Duration(time.Hour)}
	}
	for name, cfg := range map[string]*AgentConfig{a: app(a, b), b: app(b, c), c: app(b, c)} {
		must(0, w.store.SaveConfig(name, cfg))
	}
	w.start()
	says := func() string {
		return strings.Join(w.srv.view().warnings([]Schedule{{Name: "night", Job: "patch", Targets: []string{"group:app"}, At: "02:00"}}, time.UTC, "UTC", w.now), "\n")
	}
	if got := says(); !strings.Contains(got, a) {
		t.Fatalf("a is not in it at first: %q", got)
	}
	for _, step := range []struct {
		list []string
		want string
	}{
		{[]string{b, c}, ""},
		{[]string{b}, "schedule night: group app has " + c + ", which is not in the Upkeep server's list of machines, so its run skips the group"},
	} {
		w.lists(step.list...)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
		at := says()
		w.start()
		if got := says(); got != step.want || at != got {
			t.Errorf("with %v: %q, after a restart %q, not %q", step.list, at, got, step.want)
		}
	}
}

// Whoever was not let in is on the page for an hour: a name of the list's at its agent, and others by themselves, of which there are only
// so many, as whoever reaches the port can make them up.
func TestRefusalsOnThePage(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	s := pp.srv
	refuse := func(name, from string) { s.turnAway(name, from, s.list.Load().refuses(name, keys.Hash{1})) }
	refuse("a.example.com", "192.0.2.1:4000")
	pp.wait(time.Minute)
	refuse("a.example.com", "[2001:db8::1]:4001")
	at := pp.clock().UnixMilli()
	agents := func() map[string]*Refusal {
		t.Helper()
		var got AgentsAnswer
		if _, body := pp.get("GET", "/api/v1/agents", "viewer-token-of-at-least-32-characters"); json.Unmarshal([]byte(body), &got) != nil {
			t.Fatal(body)
		}
		all := map[string]*Refusal{}
		for _, a := range got.Agents {
			all[a.Name] = a.Refused
		}
		return all
	}
	server := func() (got ServerAnswer) {
		t.Helper()
		if _, body := pp.get("GET", "/api/v1/server", "viewer-token-of-at-least-32-characters"); json.Unmarshal([]byte(body), &got) != nil {
			t.Fatal(body)
		}
		return got
	}
	want := map[string]*Refusal{"a.example.com": {Name: "a.example.com", From: "2001:db8::1", Why: "the list of machines has another key for it", At: at, Times: 2}, "b.example.com": nil}
	if got := agents(); !reflect.DeepEqual(got, want) {
		t.Errorf("the agents: %+v", got["a.example.com"])
	}
	for i := range strangersKept + 5 {
		pp.wait(time.Second)
		refuse(fmt.Sprintf("x%d.example.com", i), "192.0.2.9:4000")
	}
	got := server().Refused
	if len(got) != strangersKept || got[0].Name != "x24.example.com" || got[len(got)-1].Name != "x5.example.com" || got[0].Why != "it is not in the list of machines" {
		t.Errorf("%d strangers: %+v", len(got), got)
	}
	if agents()["a.example.com"] == nil {
		t.Error("strangers pushed out what is said of an agent")
	}
	// Once one of them is in the list, it is an agent, and what was said of it is over. So it is once an agent connects.
	pp.lists("a.example.com", "b.example.com", "x24.example.com")
	s.settle = 0
	if err := s.lookAtList(); err != nil {
		t.Fatal(err)
	}
	if got := server().Refused; got[0].Name != "x23.example.com" || agents()["x24.example.com"] != nil {
		t.Errorf("after it is in the list: %+v, %+v", got[0], agents()["x24.example.com"])
	}
	pp.open("a.example.com")
	if r := agents()["a.example.com"]; r != nil {
		t.Errorf("after it connected: %+v", r)
	}
	refuse("b.example.com", "192.0.2.1:4000")
	pp.wait(time.Hour)
	if got := server().Refused; len(got) != 0 || agents()["b.example.com"] != nil {
		t.Errorf("after an hour: %+v, %+v", got, agents()["b.example.com"])
	}
}

// The page has what is wrong with the list, and which agents have no key.
func TestListOnThePage(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.lists("a.example.com", "agent b.example.com none", "agent c.example.com", "agent c.example.com")
	pp.srv.settle = 0
	if err := pp.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	_, body := pp.get("GET", "/api/v1/agents", "viewer-token-of-at-least-32-characters")
	if !strings.Contains(body, `"name":"b.example.com","connected":false,"status":"lost"`) || strings.Count(body, `"no_key":true`) != 1 || strings.Contains(body, `"name":"c.example.com"`) {
		t.Errorf("the agents: %s", body)
	}
	for _, path := range []string{"agents", "agents?job=patch", "server"} {
		_, body = pp.get("GET", "/api/v1/"+path, "viewer-token-of-at-least-32-characters")
		if !strings.Contains(body, `"list_lines":["line 3: a line has 3 parts`) || !strings.Contains(body, `line 3: c.example.com has 2 lines, so none of them counts: lines 3 and 4`) || strings.Contains(body, "list_problem") {
			t.Errorf("%s: %s", path, body)
		}
	}
	if m := string(pp.srv.metrics()); !strings.Contains(m, "\nupkeep_server_list_usable{server=\"upkeep.example.com\"} 1\n") {
		t.Errorf("the metrics:\n%s", m)
	}
	var many []string
	for i := range 15 {
		many = append(many, fmt.Sprintf("agent x%d.example.com cut", i))
	}
	if got := newRoster([]byte(strings.Join(many, "\n"))).wrong(); len(got) != 11 || got[10] != "and 5 more lines" {
		t.Errorf("%q", got)
	}
	os.Remove(pp.path("machines"))
	pp.srv.lookAtList()
	for _, path := range []string{"agents", "server"} {
		if _, body = pp.get("GET", "/api/v1/"+path, "viewer-token-of-at-least-32-characters"); !strings.Contains(body, `machines does not exist"`) {
			t.Errorf("%s: %s", path, body)
		}
	}
	if m := string(pp.srv.metrics()); !strings.Contains(m, "\nupkeep_server_list_usable{server=\"upkeep.example.com\"} 0\n") {
		t.Errorf("the metrics without a list:\n%s", m)
	}
	if status, body := pp.get("POST", ListPath, "op-token-of-at-least-32-characters"); status.StatusCode != 404 && status.StatusCode != 405 {
		t.Errorf("the people port has %s: %d %s", ListPath, status.StatusCode, body)
	}
	if got := pp.srv.away("b.example.com"); got != "b.example.com has no key (none) in the Upkeep server's list of machines, so it cannot connect" {
		t.Errorf("whoever asks something of it is told %q", got)
	}
}

// Root has the server read the list at once, as upkeep-server add does.
func TestReadListAtOnce(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	r := w.roots()
	w.lists("a.example.com", "b.example.com")
	if status, body := r.ask("POST", ListPath, "ann", ""); status != 200 || strings.TrimSpace(body) != `{"agents":2}` {
		t.Errorf("%d %s", status, body)
	}
	if resp, _ := newPeople(t, "a.example.com").get("POST", ListPath, "op-token-of-at-least-32-characters"); resp.StatusCode != 404 && resp.StatusCode != 405 {
		t.Errorf("on the people port: %s", resp.Status) // only root on the server's machine has a word in it
	}
	w.connect("b.example.com")
	w.lists("a.example.com", "agent c.example.com none")
	r.ask("POST", ListPath, "ann", "")
	w.write("machines", nil)
	if status, body := r.ask("GET", KnowsPath, "ann", ""); status != 200 || strings.TrimSpace(body) != `{"agents":["a.example.com"],"now":true}` { // and not whom the file has
		t.Errorf("%d %s", status, body)
	}
	if resp, _ := newPeople(t, "a.example.com").get("GET", KnowsPath, "op-token-of-at-least-32-characters"); resp.StatusCode != 404 && resp.StatusCode != 405 {
		t.Errorf("on the people port: %s", resp.Status)
	}
	if status, body := r.ask("POST", ListPath, "ann", ""); status != 409 || !strings.Contains(body, "machines has no line that counts") {
		t.Errorf("%d %s", status, body)
	}
}

// The agents' port has places for as many agents as the list has, also after it grew.
func TestPlacesFollowTheList(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	w.connect("a.example.com")
	total := func() int {
		w.srv.mu.Lock()
		defer w.srv.mu.Unlock()
		w.srv.places.mu.Lock()
		defer w.srv.places.mu.Unlock()
		return w.srv.places.total
	}
	if n := total(); n != 64 {
		t.Errorf("%d places", n)
	}
	var many []string
	for i := range 100 {
		many = append(many, fmt.Sprintf("agent x%d.example.com %s", i, keys.Hash{byte(i)}))
	}
	w.lists(many...)
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	if n := total(); n != 400 {
		t.Errorf("%d places for 100 agents", n)
	}
}

// After its start the server waits for the agents that can connect, and not for one without a key.
func TestAllCameWithoutTheKeyless(t *testing.T) {
	w := newWorld(t)
	w.lists("a.example.com", "agent b.example.com none")
	w.start()
	w.connect("a.example.com")
	if e, ok := w.srv.allCame(); !ok || !strings.HasPrefix(e.Text, "all 1 agents connected within ") {
		t.Errorf("%v, %+v", ok, e)
	}
	w.lists("agent a.example.com none", "agent b.example.com none")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	if e, ok := w.srv.allCame(); ok {
		t.Errorf("nobody can connect any more, and it says %q", e.Text)
	}
}

// The members of a group know each other by keys. If they do not all have the same one of a member, the group differs, and the page says of whom.
func TestKeysDiffer(t *testing.T) {
	one, two := keys.Hash{1}.String(), keys.Hash{2}.String()
	lb := []string{"a", "b", "c"}
	says := func(ks ...string) *AgentConfig {
		return &AgentConfig{Group: "lb", Members: lb, MemberKeys: ks, File: "x"}
	}
	for _, c := range []struct {
		name string
		said map[string]*AgentConfig
		want []string
	}{
		{"all the same", map[string]*AgentConfig{"a": says(one, two, "none"), "b": says(one, two, "none"), "c": says(one, two, "none")}, nil},
		{"one has another", map[string]*AgentConfig{"a": says(one, two, one), "b": says(one, one, one), "c": says(one, two, one)}, []string{"b"}},
		{"one has none of another", map[string]*AgentConfig{"a": says(one, two, one), "b": says(one, two, "none")}, []string{"c"}},
		{"an older one says none", map[string]*AgentConfig{"a": says(one, two, one), "b": says(), "c": says(one, two, one)}, nil},
	} {
		gs := groupsOf(lb, c.said)
		if len(gs) != 1 || !slices.Equal(gs[0].KeysDiffer, c.want) || (len(gs[0].Differ) > 0) != (c.want != nil) {
			t.Errorf("%s: %+v", c.name, gs)
		}
	}
}

// Without a list, nobody can say that somebody is not in it.
func TestRefusedWithoutAList(t *testing.T) {
	w := newWorld(t, "a.example.com")
	os.Remove(w.path("machines"))
	w.start()
	s, err := w.dial(w.key("a.example.com"))
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	ended(t, s, err)
	w.expectLog("it says that it is a.example.com, and the Upkeep server cannot use its list of machines, so it knows nobody: " + w.path("machines") + " does not exist")
}

// An agent that knows another key as the server's does not say who it is. The server says all the same that somebody did not take its key.
func TestServersKeyRefused(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	r := w.roots()
	conn, err := tls.Dial("tcp", w.addr, &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{must(w.key("a.example.com").Certificate())},
		VerifyConnection: func(tls.ConnectionState) error { return errors.New("another key") }})
	if err == nil {
		conn.Close()
		t.Fatal("it took the server's key")
	}
	const why = "it does not take this Upkeep server's key. If it is an agent, its list of machines needs the line that sudo upkeep-server key prints"
	w.expectLog(" refused the Upkeep server\" from=127.0.0.1:")
	w.expectLog(why)
	refused := func() (got AgentsAnswer) {
		t.Helper()
		if _, body := r.ask("GET", "/api/v1/agents", "ann", ""); json.Unmarshal([]byte(body), &got) != nil {
			t.Fatal(body)
		}
		return got
	}
	if got := refused().Refused; len(got) != 1 || got[0] != (Refusal{From: "127.0.0.1", Why: why, At: w.clock().UnixMilli(), Times: 1}) {
		t.Errorf("%+v", got)
	}
	w.connect("a.example.com") // from the same address
	if got := refused().Refused; len(got) != 0 {
		t.Errorf("after an agent there connected: %+v", got)
	}
	// Whoever only knocks is no agent.
	if c, err := net.Dial("tcp", w.addr); err != nil {
		t.Fatal(err)
	} else {
		c.Write([]byte("GET / HTTP/1.0\r\n\r\n"))
		io.Copy(io.Discard, c)
		c.Close()
	}
	if got := refused().Refused; len(got) != 0 {
		t.Errorf("after somebody else came: %+v", got)
	}
}

// Those with an old line for the server try all the time too, and it knows only their addresses.
func TestEachWhoRefusesTheServerInTheLog(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	const why = "it does not take this server's key"
	lines := func() (all []string) {
		for l := range strings.Lines(w.logs.String()) {
			if strings.Contains(l, " refused the Upkeep server") || strings.Contains(l, "the Upkeep server was refused ") {
				all = append(all, l)
			}
		}
		return all
	}
	for range 20 { // half a minute each
		for i := range 3 {
			w.srv.turnAway("", fmt.Sprintf("192.0.2.%d:4000", i), why)
		}
		w.srv.turnAway("stranger.example.com", "192.0.2.99:4000", "it is not in the list of machines")
		w.srv.report()
		w.wait(30 * time.Second)
	}
	if all := lines(); len(all) != 3 || !strings.Contains(all[2], `msg="somebody at 192.0.2.2:4000 refused the Upkeep server" from=192.0.2.2:4000 error="`+why+`" times=1`) {
		t.Errorf("in ten minutes: %q", all)
	}
	if n := strings.Count(w.logs.String(), "it says that it is stranger.example.com"); n != 20 {
		t.Errorf("they hid somebody else, who is in the log %d times", n)
	}
	// One of them has the new line now.
	w.srv.turnAway("", "192.0.2.1:4000", why)
	c, err := w.srv.begin(remote{at: "192.0.2.1:5000"}, time.Now(), "a.example.com", w.key("a.example.com").Hash())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if all := lines(); len(all) != 4 || !strings.Contains(all[3], "from=192.0.2.1:4000") || !strings.HasSuffix(all[3], " times=20\n") {
		t.Errorf("once that one has connected: %q", all)
	}
	w.wait(time.Hour)
	w.srv.report()
	if all := lines(); len(all) != 6 || !strings.Contains(all[4], `msg="the Upkeep server was refused 19 more times, the last from 192.0.2.`) || !strings.HasSuffix(all[5], " times=19\n") {
		t.Errorf("an hour later: %q", all)
	}
	// Nobody fills the log, or the memory, from many addresses.
	w.wait(time.Hour)
	w.srv.report()
	before := len(lines())
	for i := range 200 {
		w.srv.turnAway("", fmt.Sprintf("198.51.100.%d:4000", i), why)
		w.wait(10 * time.Second)
	}
	if !strings.Contains(lines()[len(lines())-1], `msg="somebody at 198.51.100.20:4000 refused the Upkeep server"`) {
		t.Errorf("the last line: %s", lines()[len(lines())-1])
	}
	if n := len(lines()) - before; n != strangersKept+1 || len(w.srv.nameless) != strangersKept+1 {
		t.Errorf("200 addresses are in the log %d times, and %d in the memory", n, len(w.srv.nameless))
	}
	w.wait(time.Hour)
	for range 3 {
		w.srv.report()
		w.wait(time.Hour)
	}
	if len(w.srv.nameless) != 0 {
		t.Errorf("hours later it still has %d", len(w.srv.nameless))
	}
}

// When all agents come back at once, as after a list that was wrong for a while, what the log says of that is limited too.
func TestRefusedAgentsComeBackAtOnce(t *testing.T) {
	var names []string
	for i := range 2 * refusedMost {
		names = append(names, fmt.Sprintf("a%02d.example.com", i))
	}
	w := newWorld(t, names...)
	w.start()
	for _, a := range names {
		w.srv.turnAway(a, "192.0.2.7:4000", "it is a test")
		w.srv.turnAway(a, "192.0.2.7:4000", "it is a test")
	}
	for _, a := range names {
		c, err := w.srv.begin(remote{at: "192.0.2.1:4000"}, time.Now(), a, w.key(a).Hash())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	if n := strings.Count(w.logs.String(), "it is a test"); n != refusedMost {
		t.Errorf("within a minute they are in the log %d times", n)
	}
}

// Agents that are not let in try all the time. Each is in the log for each new reason, and then once an hour, so none hides another.
func TestEachRefusedAgentInTheLog(t *testing.T) {
	const agents = 2 * refusedMost
	var names []string
	for i := range agents {
		names = append(names, fmt.Sprintf("a%02d.example.com", i))
	}
	w := newWorld(t, names...)
	w.lists(names...)
	w.start()
	said := func(what string) int { return strings.Count(w.logs.String(), what) }
	const why = "the list of machines has another key for it"
	for range 20 { // half a minute each
		for i, a := range names {
			w.srv.turnAway(a, fmt.Sprintf("192.0.2.%d:%d", i, 4000), why)
		}
		w.srv.turnAway("stranger.example.com", "192.0.2.99:4000", "it is not in the list of machines")
		w.wait(30 * time.Second)
	}
	for _, a := range names {
		if n := said("it says that it is " + a + ", and " + why + `"`); n != 1 {
			t.Errorf("%s is in the log %d times", a, n)
		}
	}
	if n := said("it says that it is stranger.example.com"); n < 10 {
		t.Errorf("a stranger is in the log %d times", n) // as before
	}
	one := func(from, why string) { w.srv.turnAway(names[0], from, why) }
	one("192.0.2.0:5000", "the list of machines has no key (none) for it")
	if n := said("has no key (none) for it"); n != 1 {
		t.Errorf("a new reason is in the log %d times", n)
	}
	one("[2001:db8::7]:4000", why)
	if n := said("refused a connection from [2001:db8::7]:4000"); n != 1 {
		t.Errorf("a new address is in the log %d times", n)
	}
	w.wait(time.Hour)
	one("192.0.2.0:6000", why)
	if l := w.logs.String(); !strings.Contains(l, `msg="refused 20 more connections, the last from 192.0.2.0:6000"`) || !strings.Contains(l, "agent="+names[0]+" times=20\n") {
		t.Errorf("an hour later, the log ends with %s", l[max(0, len(l)-600):])
	}
	// Whoever reaches the port may come from everywhere, in any agent's name. The first addresses have a line each, one machine's /64 counts as
	// one, and the rest are counted together.
	a, turns := names[1], func() (all []string) {
		for l := range strings.Lines(w.logs.String()) {
			if strings.Contains(l, "it says that it is "+names[1]) {
				all = append(all, l)
			}
		}
		return all
	}
	reports := func() { // the lines of all agents share a minute's
		for range 4 {
			w.srv.report()
			w.wait(time.Minute)
		}
	}
	reports()
	w.wait(time.Hour)
	reports()
	before := len(turns())
	for i := range 200 {
		w.srv.turnAway(a, fmt.Sprintf("[2001:db8:0:%x::%x]:4000", i/2, i), why)
		if n := len(turns()) - before; i == 1 && n != 1 {
			t.Errorf("two addresses of one /64 are in the log %d times", n)
		}
		w.wait(10 * time.Second)
	}
	w.srv.turnAway(a, "192.0.2.200:4000", "the list of machines has no key (none) for it")
	all := turns()
	if n := len(all) - before; n != turnedKept+1 {
		t.Errorf("one name from 100 addresses in half an hour is in the log %d times", n)
	}
	w.wait(time.Hour)
	reports()
	times := 0
	for _, l := range turns()[before:] {
		n, _ := strconv.Atoi(strings.TrimSpace(l[strings.LastIndex(l, "times=")+len("times="):]))
		times += n
	}
	if last := turns(); times != 201 || !strings.Contains(strings.Join(last[len(all):], ""), `msg="refused 184 more connections from several addresses, the last from 192.0.2.200:4000"`) {
		t.Errorf("an hour later the log has %d of 201, and %s", times, last[len(all):])
	}
	// What is not said yet when the agent itself comes is said then, and what comes after that is new.
	w.wait(time.Hour)
	reports()
	mine := newKey(t, keys.Agent, a)
	w.lists(mine.Line())
	if err := w.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	w.srv.turnAway(a, "192.0.2.7:1", why)
	w.srv.turnAway(a, "192.0.2.7:2", why)
	n := len(turns())
	c, err := w.srv.begin(remote{at: "192.0.2.1:4000"}, time.Now(), a, mine.Hash())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if last := turns()[n:]; len(last) != 1 || !strings.Contains(last[0], "from 192.0.2.7:2") || !strings.HasSuffix(last[0], "times=1\n") {
		t.Errorf("once the agent has connected: %s", last)
	}
	// But an agent that comes and goes does not fill the log so, and hides nobody.
	w.srv.report()
	n = len(turns())
	for i := range 600 { // ten minutes
		c, err := w.srv.begin(remote{at: "192.0.2.7:4000"}, time.Now(), a, mine.Hash())
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		w.srv.turnAway(a, "192.0.2.7:4", why)
		w.srv.turnAway("", "192.0.2.7:5", "it does not take this server's key")
		if i == 300 {
			w.srv.turnAway(names[2], "192.0.2.8:4000", "a reason that is new")
		}
		w.wait(time.Second)
	}
	if got := len(turns()) - n; got > 1 || strings.Count(w.logs.String(), "somebody at 192.0.2.7:5 refused the Upkeep server") > 2 {
		t.Errorf("an agent that comes and goes is in the log %d times more", got)
	}
	if !strings.Contains(w.logs.String(), "and a reason that is new") {
		t.Error("it hid another agent")
	}
	if n := strings.Count(w.logs.String(), "which are not in the log one by one"); n == 0 {
		t.Error("the log does not say that there were more strangers")
	}
}
