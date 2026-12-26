package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// ask sends a request with these headers, and gives the status and the body.
func (pp *people) ask(method, path, body string, head map[string]string, cookies ...*http.Cookie) (int, string) {
	pp.t.Helper()
	req, _ := http.NewRequest(method, pp.base+path, strings.NewReader(body))
	req.Host = "upkeep.example.com"
	for k, v := range head {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := pp.c.Do(req)
	if err != nil {
		pp.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

var fromThePage = map[string]string{"Origin": "https://upkeep.example.com", "Sec-Fetch-Site": "same-origin"}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// cliSignIn asks the page for a code, as somebody signed in to it, and gives what upkeepctl gets for that.
func (pp *people) cliSignIn(s *http.Cookie) string {
	pp.t.Helper()
	status, body := pp.ask("POST", "/api/v1/sign-in/code", "", fromThePage, s)
	var c struct{ Code string }
	if status != 200 || json.Unmarshal([]byte(body), &c) != nil || !regexp.MustCompile(`^[0-9A-Z]{4}-[0-9A-Z]{4}-[0-9A-Z]{4}$`).MatchString(c.Code) {
		pp.t.Fatalf("a code: %d %s", status, body)
	}
	typed := strings.ToLower(strings.ReplaceAll(c.Code, "-", " "))
	status, body = pp.ask("POST", "/api/v1/sign-in", `{"code":"`+typed+`"}`, nil)
	var got struct{ Token, Name, Role string }
	if status != 200 || json.Unmarshal([]byte(body), &got) != nil || got.Token == "" || got.Name != "kabs" {
		pp.t.Fatalf("a sign-in with %q: %d %s", typed, status, body)
	}
	if status, _ := pp.ask("POST", "/api/v1/sign-in", `{"code":"`+typed+`"}`, nil); status != http.StatusForbidden {
		pp.t.Errorf("the same code again: %d", status)
	}
	return got.Token
}

// Somebody who is signed in to the page, with a second factor, gets a code there, and upkeepctl can do with it what they can,
// until the page's session ends.
func TestSignInWithUpkeepctl(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	kabs := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
	two := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "aud": "upkeep-changes", "amr": []string{"pwd", "mfa"}}
	resp, _ := pp.signIn(kabs, nil, nil)
	s := cookie(resp, sessionCookie)
	if status, body := pp.ask("POST", "/api/v1/sign-in/code", "", fromThePage, s); status != http.StatusForbidden || !strings.Contains(body, `"second_factor":true`) {
		t.Errorf("a code before the second factor: %d %s", status, body)
	}
	resp, _ = pp.signInAs("upkeep-changes", "&second=1", two, nil, nil, s)
	s = cookie(resp, sessionCookie)
	for name, head := range map[string]map[string]string{"another site": {"Origin": "https://evil.example.net", "Sec-Fetch-Site": "cross-site"}, "no origin": nil} {
		if status, _ := pp.ask("POST", "/api/v1/sign-in/code", "", head, s); status != http.StatusForbidden {
			t.Errorf("a code for %s: %d", name, status)
		}
	}
	pp.expectLog(`refused kabs a code for upkeepctl: the request is not from the web interface" person=kabs sub=u-1 origin=https://evil.example.net`)
	if status, _ := pp.ask("POST", "/api/v1/sign-in/code", "", bearer("op-token-of-at-least-32-characters")); status != http.StatusForbidden {
		t.Errorf("a code for an API token: %d", status)
	}

	token := pp.cliSignIn(s)
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != 200 || !strings.Contains(body, `"via":"upkeepctl"`) || !strings.Contains(body, `"changes":true`) || !strings.Contains(body, `"name":"kabs"`) {
		t.Errorf("me: %d %s", status, body)
	}
	run := "/api/v1/agents/a.example.com/jobs/patch/run" // the agent is not connected
	if status, body := pp.ask("POST", run, `{"reason":"a test"}`, bearer(token)); status != http.StatusServiceUnavailable {
		t.Errorf("a change: %d %s", status, body)
	}
	pp.expectLog(`msg="kabs asks for POST ` + run + `" person=kabs sub=u-1 with=upkeepctl from=127.0.0.1`)
	if status, _ := pp.ask("POST", "/api/v1/sign-in/code", "", bearer(token)); status != http.StatusForbidden {
		t.Errorf("a code from upkeepctl itself: %d", status)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", nil, &http.Cookie{Name: sessionCookie, Value: token}); status != http.StatusUnauthorized {
		t.Errorf("upkeepctl's token as a browser's cookie: %d", status)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(s.Value)); status != http.StatusUnauthorized {
		t.Errorf("the browser's cookie as upkeepctl's token: %d", status)
	}

	// The page's session gets a new cookie, at another second factor, and upkeepctl stays signed in.
	resp, _ = pp.signInAs("upkeep-changes", "&second=1", two, nil, nil, s)
	s = cookie(resp, sessionCookie)
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != 200 {
		t.Errorf("after another second factor: %d", status)
	}
	other := pp.cliSignIn(s) // on another computer
	if status, _ := pp.ask("POST", "/api/v1/sign-out", "", bearer(other)); status != 200 {
		t.Errorf("signing out of upkeepctl: %d", status)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(other)); status != http.StatusUnauthorized {
		t.Errorf("after signing out of upkeepctl: %d", status)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != 200 {
		t.Errorf("the other upkeepctl, after that: %d", status)
	}
	if status, _ := pp.ask("POST", "/api/v1/sign-out", "", bearer("op-token-of-at-least-32-characters")); status != http.StatusBadRequest {
		t.Errorf("signing out with an API token: %d", status)
	}
	pp.ask("POST", "/sign-out", "", fromThePage, s)
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized || !strings.Contains(body, "sign-in to upkeepctl that has ended") {
		t.Errorf("after signing out of the page: %d %s", status, body)
	}
	if n := len(pp.srv.in.sessions); n != 0 {
		t.Errorf("%d sessions are left", n)
	}
}

// A new sign-in in the same browser ends upkeepctl's, unless it is a second factor for the same role: upkeepctl could otherwise
// do what the page cannot any more, and whoever once had the cookie would keep what they made with it.
func TestSignInAgainEndsUpkeepctl(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	claims := func(group, aud string) map[string]any {
		return map[string]any{"preferred_username": "kabs", "groups": []string{group}, "aud": aud, "amr": []string{"pwd", "mfa"}}
	}
	plain := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
	for name, again := range map[string]func(s *http.Cookie) *http.Response{
		"without a second factor": func(s *http.Cookie) *http.Response {
			resp, _ := pp.signInAs("upkeep", "", plain, nil, nil, s)
			return resp
		},
		"with another role": func(s *http.Cookie) *http.Response {
			resp, _ := pp.signInAs("upkeep-changes", "&second=1", claims("staff", "upkeep-changes"), nil, nil, s)
			return resp
		},
	} {
		resp, _ := pp.signIn(plain, nil, nil)
		resp, _ = pp.signInAs("upkeep-changes", "&second=1", claims("ops", "upkeep-changes"), nil, nil, cookie(resp, sessionCookie))
		s := cookie(resp, sessionCookie)
		token := pp.cliSignIn(s)
		s = cookie(again(s), sessionCookie)
		if status, body := pp.ask("GET", "/api/v1/me", "", nil, s); status != 200 {
			t.Fatalf("%s: the page: %d %s", name, status, body)
		}
		if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized {
			t.Errorf("%s: upkeepctl is still signed in: %d", name, status)
		}
	}
}

// A code is for two minutes and ends with its session, a viewer needs no second factor for one, upkeepctl's session ends when
// the page's would, and with somebody else's sign-in in the same browser.
func TestCodesEnd(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	kabs := map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}
	resp, _ := pp.signIn(kabs, nil, nil)
	s := cookie(resp, sessionCookie)
	code := func() string {
		_, body := pp.ask("POST", "/api/v1/sign-in/code", "", fromThePage, s)
		var c struct{ Code string }
		json.Unmarshal([]byte(body), &c)
		return `{"code":"` + c.Code + `"}`
	}
	refused := func(what, body string) {
		t.Helper()
		if status, says := pp.ask("POST", "/api/v1/sign-in", body, nil); status != http.StatusForbidden || !strings.Contains(says, "each works once, for two minutes") {
			t.Errorf("%s: %d %s", what, status, says)
		}
	}
	first := code()
	code()
	refused("a code after another one", first)
	old := code()
	pp.wait(codeFor)
	refused("a code of two minutes ago", old)
	refused("no code", `{"code":""}`)
	if status, _ := pp.ask("POST", "/api/v1/sign-in", `{"code":"x","role":"admin"}`, nil); status != http.StatusBadRequest {
		t.Errorf("a field that is not one: %d", status)
	}
	last := code()
	pp.ask("POST", "/sign-out", "", fromThePage, s)
	refused("a code of a session that has ended", last)

	resp, _ = pp.signIn(kabs, nil, nil)
	s = cookie(resp, sessionCookie)
	token := pp.cliSignIn(s)
	if status, _ := pp.ask("POST", "/api/v1/schedules/x/pause", `{"reason":"a test"}`, bearer(token)); status != http.StatusForbidden {
		t.Errorf("a viewer's change: %d", status)
	}
	pp.wait(sessionFor)
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized {
		t.Errorf("after the page's session: %d", status)
	}

	resp, _ = pp.signIn(kabs, nil, nil)
	s = cookie(resp, sessionCookie)
	token = pp.cliSignIn(s)
	pp.signInAs("upkeep", "", map[string]any{"sub": "u-2", "preferred_username": "ann", "groups": []string{"staff"}}, nil, func(url.Values, *http.Cookie) {}, s)
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized {
		t.Errorf("after somebody else signed in to the page in that browser: %d", status)
	}

	// Many of upkeepctl's never push out the page's session that they are from.
	resp, _ = pp.signIn(kabs, nil, nil)
	s = cookie(resp, sessionCookie)
	for range perPerson + 3 {
		pp.wait(time.Millisecond)
		token = pp.cliSignIn(s)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != 200 {
		t.Errorf("after many sign-ins: %d", status)
	}
	pp.expectLog("ended a session of kabs, the oldest")
}

// A session of the page that is ended for being the oldest takes those of upkeepctl along. Left behind, they were no good but counted
// among the person's, so that the next sign-in ended a good one.
func TestOldestEndsUpkeepctl(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	page := func() *http.Cookie {
		pp.wait(time.Second)
		resp, _ := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil)
		return cookie(resp, sessionCookie)
	}
	first, second := page(), page()
	var token string
	for range perPerson - 2 {
		pp.wait(time.Second)
		token = pp.cliSignIn(first)
	}
	third := page() // one too many: ends the first
	if n := len(pp.srv.in.sessions); n != 2 {
		t.Errorf("%d sessions are kept, and 2 are good", n)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized {
		t.Errorf("upkeepctl, after its page's session: %d", status)
	}
	fourth := page()
	for i, s := range []*http.Cookie{second, third, fourth} {
		if status, _ := pp.ask("GET", "/api/v1/me", "", nil, s); status != 200 {
			t.Errorf("session %d: %d", i+2, status)
		}
	}
}
