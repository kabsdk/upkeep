package server

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// What a change would do: the same as the change then does, and nothing of it is kept.
func TestTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		old := Schedule{Name: "w", Job: "backup", Targets: []string{"a.example.com", "c.example.com"}, At: "02:00", StopOnFailure: new(true)}
		w.put("kabs", old)
		doc, _ := w.s.status()

		sc := old
		sc.At, sc.Window, sc.Days = "", "03:00-05:00", []string{"sat"}
		got := w.s.try([]Schedule{sc}, nil, "w")
		if want := []string{"changed w: days every day → sat; at 02:00 → none; window none → 03:00-05:00"}; !reflect.DeepEqual(got.What, want) || got.Problems != nil || got.Unblocks != "" {
			t.Errorf("%+v", got)
		}
		var next []string
		for _, ms := range got.Next {
			next = append(next, time.UnixMilli(ms).In(w.s.loc).Format("Mon 02 15:04"))
		}
		if want := []string{"Sat 01 03:00", "Sat 08 03:00", "Sat 15 03:00", "Sat 22 03:00"}; !reflect.DeepEqual(next, want) {
			t.Errorf("next: %q", next)
		}
		if after, _ := w.s.status(); !reflect.DeepEqual(after, doc) {
			t.Errorf("it is kept: %+v", after)
		}

		// What the server would refuse, and what it warns of.
		if got := w.s.try([]Schedule{{Name: "w", Job: "backup", Targets: []string{"x.example.com"}, At: "2"}}, nil, "w"); len(got.Problems) != 2 || got.What == nil || len(got.What) != 0 || got.Next != nil {
			t.Errorf("%+v", got)
		}
		if got := w.s.try([]Schedule{old, {Name: "x", Job: "backup", Targets: []string{"c.example.com"}, At: "04:00"}}, nil, "x"); len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "in schedule w too") ||
			got.Schedule.AtOnce != 1 || got.Schedule.StopOnFailure == nil {
			t.Errorf("%+v", got)
		}

		if got := w.s.try([]Schedule{old, {Name: "x", Job: "backup", Targets: []string{"c.example.com"}, At: "04:00"}}, nil, ""); len(got.Warnings) == 0 || !strings.HasPrefix(got.Warnings[0], "schedule ") || got.Schedule != nil {
			t.Errorf("of no schedule: %+v", got)
		}

		// An agent that somebody paused is skipped.
		f.mu.Lock()
		f.held = map[string]Held{"c.example.com": {Paused: &Pause{Action: Action{By: "alice"}}}}
		f.mu.Unlock()
		if got := w.s.try([]Schedule{old}, nil, "w"); len(got.Warnings) != 1 || got.Warnings[0] != "c.example.com is paused, by alice, and is skipped until somebody ends that" {
			t.Errorf("warnings: %q", got.Warnings)
		}
		f.mu.Lock()
		f.held = nil
		f.mu.Unlock()

		// The agent that failed is taken out: the block ends.
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		f.end(t, "a.example.com", "backup-1", "failed")
		synctest.Wait()
		if w.status("w").Blocked == nil {
			t.Fatal("it is not blocked")
		}
		if got := w.s.try([]Schedule{sc}, nil, "w"); got.Unblocks != "" {
			t.Errorf("another time unblocks it: %s", got.Unblocks)
		}
		sc = old
		sc.Targets = []string{"c.example.com"}
		if got := w.s.try([]Schedule{sc}, nil, "w"); got.Unblocks != "the agents that failed are not in it any more" {
			t.Errorf("unblocks: %q", got.Unblocks)
		}
		if w.status("w").Blocked == nil {
			t.Error("asking unblocked it")
		}
		w.put("kabs", sc)
		if w.status("w").Blocked != nil {
			t.Error("it is still blocked")
		}
		w.logs.expect(t, "schedule w is no longer blocked: the agents that failed are not in it any more")
	})
}

// The clocks go forward over a window, so the schedule misses that start, and the trial does not promise it.
func TestTryClocksForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2000, 3, 25, 12, 0, 0, 0, time.UTC)))
		w := newSched(t, newFleet(), NewMemoryStore())
		loc, err := time.LoadLocation("Europe/Copenhagen")
		if err != nil {
			t.Skip(err)
		}
		w.s.loc = loc
		got := w.s.try([]Schedule{{Name: "w", Job: "backup", Targets: []string{"c.example.com"}, Window: "02:00-03:00"}}, nil, "w")
		if len(got.Next) != 4 || time.UnixMilli(got.Next[0]).In(loc).Format("02 15:04") != "27 02:00" {
			t.Errorf("next: %v, problems %q", got.Next, got.Problems)
		}
	})
}

func TestLasts(t *testing.T) {
	for _, c := range []struct {
		name   string
		turns  []turnOf
		atOnce int
		wait   string
		want   int64
		last   int64
	}{
		{"none", nil, 1, "", 0, 0},
		{"one after another", []turnOf{{"", 10}, {"", 20}, {"", 30}}, 1, "", 60, 30},
		{"with a wait between two, and none after the last", []turnOf{{"", 10}, {"", 20}}, 1, "100ms", 130, 110},
		{"two at once", []turnOf{{"", 10}, {"", 30}, {"", 15}}, 2, "", 30, 10},
		{"the wait holds a place, and not the group's next member", []turnOf{{"lb", 10}, {"lb", 20}}, 2, "100ms", 30, 10},
		{"a group's members never together", []turnOf{{"lb", 10}, {"lb", 20}, {"", 5}}, 2, "", 30, 10},
	} {
		if got, last := lasts(c.turns, Schedule{AtOnce: c.atOnce, Wait: c.wait}); got != c.want || last != c.last {
			t.Errorf("%s: %d, the last from %d, want %d and %d", c.name, got, last, c.want, c.last)
		}
	}
}

func TestCheckAPI(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "eye", Role: "viewer", SHA256: hexSum("viewer-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	add := func(agent, run string, took int64, result string) {
		if _, err := pp.srv.store.Add(agent, run, 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(1000+took, result, result)}, ""); err != nil {
			t.Fatal(err)
		}
	}
	add("a.example.com", "patch-1", 100, "succeeded")
	add("a.example.com", "patch-2", 300, "succeeded")
	add("a.example.com", "patch-3", 200, "reboot pending")
	add("a.example.com", "patch-4", 1, "nothing to do")
	add("a.example.com", "patch-5", 9000, "failed")
	ask := func(token, body string) (int, Trial) {
		t.Helper()
		req, _ := http.NewRequest("POST", pp.base+"/api/v1/schedules/check", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var got Trial
		json.Unmarshal(b, &got)
		return resp.StatusCode, got
	}
	const one = `{"name":"n","job":"patch","targets":["a.example.com"],"at":"02:00"}`
	if code, got := ask("viewer-token-of-at-least-32-characters", `{"name":"n","schedules":[`+one+`]}`); code != 200 || len(got.What) != 1 || len(got.Next) != 4 || got.Usually != 200 || got.AtMost != 300 {
		t.Errorf("%d %+v", code, got)
	}
	if code, got := ask("viewer-token-of-at-least-32-characters", `{"name":"n","schedules":[`+strings.Replace(one, `"a.`, `"b.example.com","a.`, 1)+`]}`); code != 200 || got.Usually != 0 || got.AtMost != 0 {
		t.Errorf("one has no runs: %d %+v", code, got)
	}
	if code, _ := ask("viewer-token-of-at-least-32-characters", `{"schedules":[],"reason":"x"}`); code != 400 {
		t.Errorf("a field it does not know: %d", code)
	}
	for _, body := range []string{`{}`, `{"schedules":null}`, `{"schedules":[]} {}`} {
		if code, _ := ask("viewer-token-of-at-least-32-characters", body); code != 400 {
			t.Errorf("%s: %d", body, code)
		}
	}
	// As many mistakes as fit into a request do not make an answer that is longer than it.
	if code, got := ask("viewer-token-of-at-least-32-characters", `{"schedules":[{"name":"a","job":"p","at":"02:00","targets":[`+strings.Repeat(`"a",`, 200000)+`"a"]}]}`); code != 200 || len(got.Problems) != 1 || !strings.Contains(got.Problems[0], "it has 200001 targets") {
		t.Errorf("too many targets: %d %d", code, len(got.Problems))
	}
	if code, got := ask("viewer-token-of-at-least-32-characters", `{"schedules":[{"name":"a","job":"p","at":"02:00","targets":[`+strings.Repeat(`"z",`, 400)+`"z"]},{"name":"B"}]}`); code != 200 || len(got.Problems) != maxProblems+1 {
		t.Errorf("many wrong targets: %d %d", code, len(got.Problems))
	}
	// Requests whose body never comes keep nobody else from asking.
	for range finders {
		body, end := io.Pipe()
		defer end.Close()
		req, _ := http.NewRequest("POST", pp.base+"/api/v1/schedules/check", body)
		req.Header.Set("Authorization", "Bearer viewer-token-of-at-least-32-characters")
		go pp.c.Do(req)
	}
	time.Sleep(100 * time.Millisecond)
	if code, _ := ask("viewer-token-of-at-least-32-characters", `{"schedules":[]}`); code != 200 {
		t.Errorf("while others hang: %d", code)
	}
	if code, _ := ask("", `{"schedules":[]}`); code != 401 {
		t.Errorf("nobody: %d", code)
	}
}
