package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// The server's log is the record of who did what, and the journal takes only so many lines of a service, and keeps only so many. So
// what somebody outside can cause without end is said a few times a minute and then counted, by who causes it. What was asked for,
// and done, is said each time.

// Requests by nobody are a few lines a minute, and then a number.
func TestRefusedRequestsInTheLog(t *testing.T) {
	pp := rolesPeople(t)
	const n = 3 * refusals
	for range n {
		pp.ask("GET", "/api/v1/me", "", bearer("a-wrong-token-of-at-least-32-characters"))
	}
	if got := strings.Count(pp.logs.String(), "the people port refused a request"); got != refusals {
		t.Errorf("%d refused requests are %d lines in the log; of agents' connections, %d are said each minute", n, got, refusals)
	}
	pp.srv.report()
	if l := pp.logs.String(); !strings.Contains(l, "refused somebody who has shown no token and no session 20 more times, which aren't in the log one by one") {
		t.Errorf("the log doesn't say how many more:\n%s", l)
	}
}

// What the server refuses a token is counted for that token, and hides nothing of another's. What a token may do is in the log each
// time, however often.
func TestWhoAskedIsAlwaysInTheLog(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.held = map[string]Held{}
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "eye", Role: "viewer", SHA256: hexSum("viewer-token-of-at-least-32-characters"), Expires: "2999-01-01"},
		Token{Name: "eye2", Role: "viewer", SHA256: hexSum("viewer2-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	post := func(token, path string, want int) {
		t.Helper()
		req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/"+path, strings.NewReader(`{"reason":"the-reason"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	for range 100 {
		post("viewer-token-of-at-least-32-characters", "pause", http.StatusForbidden)
	}
	post("viewer2-token-of-at-least-32-characters", "pause", http.StatusForbidden)
	for range 50 {
		post("op-token-of-at-least-32-characters", "pause", http.StatusOK)
		post("op-token-of-at-least-32-characters", "resume", http.StatusOK)
	}
	pp.srv.report()
	l := pp.logs.String()
	for says, want := range map[string]int{"eye, a viewer, may not POST": perMinute, "eye2, a viewer, may not POST": 1, "ci asks for POST": 100,
		"ci paused the agent": 50, "ci resumed the agent": 50, "the people port refused eye 90 more requests, which aren't in the log one by one": 1} {
		if n := strings.Count(l, says); n != want {
			t.Errorf("%q is in the log %d times, not %d", says, n, want)
		}
	}
	pp.srv.mu.Lock()
	callers := len(pp.srv.callers)
	pp.srv.mu.Unlock()
	pp.wait(time.Hour)
	pp.srv.report()
	if len(pp.srv.callers) != 0 || callers != 2 {
		t.Errorf("%d callers are counted, and %d an hour later", callers, len(pp.srv.callers))
	}
}

// Whoever is signed in and sends changes that aren't from the page, and sign-ins that don't work, are said a few times too.
func TestRefusedPeopleInTheLog(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	resp, _ := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}, nil, nil)
	for range 2 * perMinute {
		pp.get("POST", "/api/v1/agents/a.example.com/pause", "", cookie(resp, sessionCookie))
		pp.get("GET", "/sign-in/done?state=x&code=y", "")
	}
	pp.srv.report()
	l := pp.logs.String()
	if n := strings.Count(l, "kabs may not POST"); n != perMinute || !strings.Contains(l, "the people port refused kabs 10 more requests") {
		t.Errorf("%d lines of a person's refused requests", n)
	}
	if n := strings.Count(l, "refused a sign-in: "); n != refusals {
		t.Errorf("%d lines of sign-ins that didn't work", n)
	}
	if !strings.Contains(l, "kabs signed in to the page") {
		t.Error("nothing says that kabs signed in")
	}
}

// An agent can't fill the server's log with what it sends, nor by connecting again and again. One kind doesn't hide the other.
func TestLogOfOneAgent(t *testing.T) {
	const sent = 200
	for _, c := range []struct{ name, says, more string }{
		{"a batch after a gap", "asked for the rest again", ""},
		{"a number that can't be stored", "it sends them again", ""},
	} {
		first := uint64(5)
		if c.says == "it sends them again" {
			first = 1 << 63
		}
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a.example.com")
			w.store = bothStores(t)[0]
			w.start()
			a := w.connect("a.example.com")
			for range sent {
				send(t, a, &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Runs{Runs: &upkeepv1.RunMsgs{Run: "patch-1", First: first, Msgs: []*upkeepv1.RunMsg{event(1, "x", "")}}}})
			}
			a.CloseSend()
			w.expectLog("a.example.com's stream ended: it ended it") // of the other kind
			if n := strings.Count(w.logs.String(), c.says); n != perMinute {
				t.Errorf("%d messages of one agent within a minute made %d lines in the log", sent, n)
			}
			w.srv.report()
			w.expectLog(fmt.Sprintf("a.example.com: %d more lines about its runs' messages, which aren't in the log one by one", sent-perMinute))
		})
	}
	t.Run("streams", func(t *testing.T) {
		w := newWorld(t, "a.example.com", "b.example.com")
		w.start()
		s := w.srv
		for range sent {
			sess := s.open(t.Context(), "a.example.com", nil, "192.0.2.1:1", &upkeepv1.Hello{})
			s.close(sess, nil)
		}
		w.connect("b.example.com")
		l := w.logs.String()
		if n := strings.Count(l, "a.example.com's stream ended"); n != perMinute {
			t.Errorf("%d streams of one agent made %d lines", sent, n)
		}
		if !strings.Contains(l, "b.example.com connected") {
			t.Error("one agent's streams hid another's")
		}
	})
}
