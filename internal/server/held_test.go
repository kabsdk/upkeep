package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/keys"
)

// A schedule skips an agent that somebody paused, also if that happens while it waits for its turn, and goes on.
func TestPausedAgentSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		f.held = map[string]Held{"a.example.com": {Paused: &Pause{Action: Action{By: "kabs", Reason: "a disk"}}}}
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"a.example.com", "c.example.com", "d.example.com"}, At: "02:00"})
		if n := w.s.nextRuns(); n["a.example.com"][0].Off != "agent paused" || n["a.example.com"][0].At != 0 || n["c.example.com"][0].At == 0 {
			t.Errorf("next: %+v", n)
		}
		time.Sleep(2 * time.Hour)
		r := w.expect("w", 1, "a skipped, c running, d waiting")
		if r.Agents[0].Note != "it is paused, by kabs" {
			t.Errorf("a: %s", r.Agents[0].Note)
		}
		f.mu.Lock()
		f.held["d.example.com"] = Held{Paused: &Pause{Action: Action{By: "eve"}}, Quarantined: &Action{By: "alice"}}
		f.mu.Unlock()
		f.end(t, "c.example.com", "backup-1", "succeeded")
		if r = w.expect("w", 1, "a skipped, c succeeded, d skipped"); r.Agents[2].Note != "it is quarantined, by alice" || w.s.nextRuns()["d.example.com"][0].Off != "agent quarantined" {
			t.Errorf("d: %+v", r.Agents[2])
		}
		if r.Result != "incomplete" || w.status("w").Blocked != nil {
			t.Errorf("result %s", r.Result)
		}
	})
}

// Pausing and quarantining on the API: who may, what it answers, and that a quarantined agent is out until that ends,
// also over a restart of the server.
func TestHold(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "root", Role: "admin", SHA256: hexSum("admin-token-of-at-least-32-characters"), Expires: "2999-01-01"},
		Token{Name: "eye", Role: "viewer", SHA256: hexSum("viewer-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	post := func(path, token, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	expect := func(path, token, body string, code int, says string) {
		t.Helper()
		if got, b := post(path, token, body); got != code || !strings.Contains(b, says) {
			t.Errorf("%s: %d %s, not %d %s", path, got, b, code, says)
		}
	}
	const why = `{"reason":"a new disk"}`
	expect("a.example.com/pause", "op-token-of-at-least-32-characters", why, http.StatusServiceUnavailable, "") // before the server has read what it had
	pp.begins()
	expect("a.example.com/pause", "viewer-token-of-at-least-32-characters", why, http.StatusForbidden, "is a viewer's")
	expect("a.example.com/pause", "op-token-of-at-least-32-characters", `{}`, http.StatusBadRequest, "reason")
	expect("z.example.com/pause", "op-token-of-at-least-32-characters", why, http.StatusNotFound, "")
	expect("a.example.com/resume", "op-token-of-at-least-32-characters", why, http.StatusConflict, "it is not paused")
	expect("a.example.com/pause", "op-token-of-at-least-32-characters", why, http.StatusOK, `"paused":true`)
	expect("a.example.com/pause", "op-token-of-at-least-32-characters", why, http.StatusConflict, "ci paused it already, on ")
	expect("a.example.com/quarantine", "op-token-of-at-least-32-characters", why, http.StatusForbidden, "needs an admin")
	expect("b.example.com/quarantine", "admin-token-of-at-least-32-characters", why, http.StatusOK, `"quarantined":true`)
	expect("b.example.com/jobs/patch/run", "op-token-of-at-least-32-characters", why, http.StatusServiceUnavailable, "b.example.com is quarantined, by root on ")
	expect("a.example.com/jobs/patch/run", "op-token-of-at-least-32-characters", why, http.StatusServiceUnavailable, "a.example.com is not connected")
	var got struct{ Agents []AgentInfo }
	_, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
	json.Unmarshal([]byte(body), &got)
	if a, b := got.Agents[0], got.Agents[1]; a.Paused == nil || a.Paused.By != "ci" || a.Paused.Reason != "a new disk" || a.Status != "lost" || b.Status != "quarantined" || b.Quarantined.By != "root" {
		t.Errorf("agents: %s", body)
	}
	if held, _ := pp.srv.store.Held(); held["a.example.com"].Paused == nil || held["b.example.com"].Quarantined == nil {
		t.Errorf("kept: %+v", held)
	}
	expect("a.example.com/resume", "op-token-of-at-least-32-characters", why, http.StatusOK, `"paused":false`)
	expect("b.example.com/quarantine/end", "admin-token-of-at-least-32-characters", why, http.StatusConflict, "still has the key that b.example.com had before the quarantine: "+pp.key("b.example.com").Hash().Short())
	expect("b.example.com/quarantine/end", "op-token-of-at-least-32-characters", why, http.StatusForbidden, "needs an admin")
	expect("b.example.com/quarantine/end", "admin-token-of-at-least-32-characters", `{"reason":"a false alarm","same_key":true}`, http.StatusOK, `{"quarantined":false,"key":"`+pp.key("b.example.com").Hash().String()+`","since":1797508800000}`)
	if held, _ := pp.srv.store.Held(); len(held) != 0 {
		t.Errorf("kept: %+v", held)
	}
	if all, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 10}); len(all) != 4 || all[0].Text != "ended the agent's quarantine: it keeps its key, "+pp.key("b.example.com").Hash().Short() || all[3].Text != "paused the agent" || all[3].Reason != "a new disk" {
		t.Errorf("the feed: %+v", all)
	}
}

// A stream that began before the quarantine and says Hello only after it is not let in, and nothing it says reaches a peer.
// The agent is not told who quarantined it, or why: somebody else may have its key.
func TestQuarantineBeforeHello(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	b := w.connect("b.example.com")
	a, err := w.dial(w.key("a.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the server has let it in, and waits for its Hello
	if err := w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "kabs", Reason: "stolen"}; return nil }); err != nil {
		t.Fatal(err)
	}
	a.Send(hello("a.example.com"))
	a.Send(leaseTo("b.example.com", "yes"))
	if _, err := a.Recv(); err == nil || !strings.Contains(err.Error(), "quarantined") || strings.Contains(err.Error(), "kabs") || strings.Contains(err.Error(), "stolen") {
		t.Errorf("a's late stream: %v", err)
	}
	if strings.Contains(w.logs.String(), "a.example.com connected") {
		t.Error("the server took it as connected")
	}
	w.lets("a.example.com")
	w.connect("a.example.com").Send(leaseTo("b.example.com", "after"))
	if m, err := b.Recv(); err != nil || string(m.GetLease().GetBody()) != "after" {
		t.Errorf("b got %v, %v", m, err)
	}
}

// lets ends an agent's quarantine with the key that it had.
func (w *world) lets(agent string) {
	w.t.Helper()
	k := w.key(agent).Hash()
	if err := w.srv.holdAndKeep(agent, func(h *Held) ([]keys.Hash, error) { h.Quarantined = nil; return []keys.Hash{k}, nil }); err != nil {
		w.t.Fatal(err)
	}
}

func TestQuarantine(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SaveHeld("b.example.com", Held{Quarantined: &Action{At: 1, By: "kabs", Reason: "its key is out"}}); err != nil {
		t.Fatal(err)
	}
	w.store = st
	w.start()
	refused := func(name string) {
		t.Helper()
		s, err := w.dial(w.key(name))
		if err == nil {
			s.Send(hello(name))
			_, err = s.Recv()
		}
		if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "quarantined") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for range 3 {
		refused("b.example.com") // by what the store had when the server started
	}
	if n := strings.Count(w.logs.String(), `msg="b.example.com is quarantined; refused" agent=b.example.com`); n != 1 {
		t.Errorf("three refusals within a minute are in the log %d times", n)
	}
	a := w.connect("a.example.com")
	if err := w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "kabs"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Recv(); err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Errorf("a's stream: %v", err)
	}
	refused("a.example.com")
	w.lets("a.example.com")
	w.connect("a.example.com")
}

// Between a quarantine and the end of the agent's stream, the server asks it nothing more.
func TestQuarantinedStreamIsAskedNothing(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.begins()
	sess := pp.open("a.example.com")
	if err := pp.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "root", Reason: "its key is out"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if run, err := pp.srv.Ask(t.Context(), "a.example.com", "patch", "root", "a test"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("asked: %q, %v", run, err)
	}
	if err := pp.srv.AbortRun("a.example.com", "patch-1", "root", "a test"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("aborted: %v", err)
	}
	if n := len(sess.out); n != 0 {
		t.Errorf("%d messages for a stream that is ending", n)
	}
}
