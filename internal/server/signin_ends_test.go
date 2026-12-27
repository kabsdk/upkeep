package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// can says whether a session can change things now.
func (pp *people) can(s *http.Cookie) bool {
	pp.t.Helper()
	_, body := pp.get("GET", "/api/v1/me", "", s)
	return strings.Contains(body, `"changes":true`)
}

// Somebody signs in once more, in another browser, and the provider now gives them a lower role, or none. The server knows then
// that the higher one was taken away, and the session that they had must not go on with it.
func TestRoleTakenAwayEndsOldSessions(t *testing.T) {
	for name, now := range map[string][]string{"a viewer now": {"staff"}, "no role now": {"former"}} {
		t.Run(name, func(t *testing.T) {
			pp := rolesPeople(t)
			was := pp.strong("ops")
			token := pp.cliSignIn(was)
			pause := "/api/v1/agents/a.example.com/pause"
			pp.signIn(map[string]any{"preferred_username": "kabs", "groups": now}, nil, nil)
			if status, body := pp.ask("POST", pause, `{"reason":"a test"}`, fromThePage, was); status == 200 {
				t.Errorf("the page's older session still changes things: %d %s", status, body)
			}
			if status, body := pp.ask("POST", "/api/v1/agents/a.example.com/resume", `{"reason":"a test"}`, bearer(token)); status == 200 {
				t.Errorf("upkeepctl's older session still changes things: %d %s", status, body)
			}
		})
	}
}

// When the provider says that somebody is in no group with a role any more, the session that this browser has, and
// their others, give them no role either.
func TestNoRoleAnyMoreEndsTheSessions(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{}, ""
	strong := someClaims(map[string]any{"amr": []string{"pwd", "mfa"}})
	resp, _ := pp.signIn(strong, nil, nil)
	here := cookie(resp, sessionCookie)
	resp, _ = pp.signIn(strong, nil, nil)
	elsewhere := cookie(resp, sessionCookie)
	pp.wait(time.Minute)
	strong["groups"] = []string{"former"}
	if resp, body := pp.signInAs("upkeep", "&second=1", strong, nil, nil, here); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "None of them gives you a role") {
		t.Fatalf("without a role: %d %s", resp.StatusCode, body)
	}
	for where, s := range map[string]*http.Cookie{"this browser": here, "another browser": elsewhere} {
		if code, body := pp.change("https://upkeep.example.com", "same-origin", s); code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Errorf("%s: a change by somebody without a role: %d %s", where, code, body)
		}
	}
}

// What the provider says of somebody's groups goes for all their sessions, whatever becomes of the sign-in that brought it; and
// for nobody else's.
func TestAnotherRoleEndsSessions(t *testing.T) {
	const pause = "/api/v1/agents/a.example.com/pause"
	both := []string{"pwd", "otp", "mfa"}
	as := func(group string, more map[string]any) map[string]any {
		c := someClaims(map[string]any{"groups": []string{group}, "amr": both})
		for k, v := range more {
			c[k] = v
		}
		return c
	}
	t.Run("the same role", func(t *testing.T) {
		pp := rolesPeople(t)
		resp, _ := pp.signIn(as("ops", nil), nil, nil)
		one := cookie(resp, sessionCookie)
		token := pp.cliSignIn(one)
		resp, _ = pp.signIn(as("ops", nil), nil, nil)
		two := cookie(resp, sessionCookie)
		if !pp.can(one) || !pp.can(two) {
			t.Errorf("a second browser with the same role ended the first")
		}
		if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusOK {
			t.Errorf("and its upkeepctl: %d", status)
		}
	})
	t.Run("a higher role", func(t *testing.T) {
		pp := rolesPeople(t)
		resp, _ := pp.signIn(as("ops", nil), nil, nil)
		one := cookie(resp, sessionCookie)
		resp, _ = pp.signIn(as("admins", nil), nil, nil)
		if status, _ := pp.ask("GET", "/api/v1/me", "", nil, one); status != http.StatusUnauthorized {
			t.Errorf("the operator's session goes on beside the admin's: %d", status)
		}
		if _, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie)); !strings.Contains(body, `"role":"admin"`) {
			t.Errorf("me: %s", body)
		}
		pp.expectLog(`msg="ended 1 session of kabs with another role: by the provider's groups, kabs now is an admin"`)
	})
	t.Run("somebody else", func(t *testing.T) {
		pp := rolesPeople(t)
		resp, _ := pp.signIn(as("ops", nil), nil, nil)
		kabs := cookie(resp, sessionCookie)
		pp.signIn(map[string]any{"sub": "u-2", "preferred_username": "kabs", "groups": []string{"former"}, "amr": both}, nil, nil)
		if !pp.can(kabs) {
			t.Errorf("another person with the same name and no role ended kabs's session")
		}
	})
	t.Run("a second factor that is refused", func(t *testing.T) {
		pp := rolesPeople(t)
		resp, _ := pp.signIn(as("ops", nil), nil, nil)
		here := cookie(resp, sessionCookie)
		resp, _ = pp.signIn(as("ops", nil), nil, nil)
		elsewhere := cookie(resp, sessionCookie)
		token := pp.cliSignIn(elsewhere)
		// The provider did not ask for a second factor, and says that they are a viewer now.
		resp, body := pp.signInAs("upkeep-changes", "&second=1", someClaims(map[string]any{"aud": "upkeep-changes", "groups": []string{"staff"}, "amr": []string{"pwd"}}), nil, nil, here)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "your session has ended, as you are a viewer now") {
			t.Errorf("%d %s", resp.StatusCode, body)
		}
		for where, s := range map[string]*http.Cookie{"this browser": here, "another browser": elsewhere} {
			if status, body := pp.ask("POST", pause, `{"reason":"a test"}`, fromThePage, s); status != http.StatusUnauthorized {
				t.Errorf("%s: the operator's session goes on: %d %s", where, status, body)
			}
		}
		if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusUnauthorized {
			t.Errorf("upkeepctl's session goes on: %d", status)
		}
	})
	t.Run("a second factor with another role", func(t *testing.T) {
		pp := rolesPeople(t)
		resp, _ := pp.signIn(someClaims(map[string]any{"amr": []string{"pwd"}}), nil, nil)
		here := cookie(resp, sessionCookie)
		resp, body := pp.signInAs("upkeep-changes", "&second=1", as("admins", map[string]any{"aud": "upkeep-changes"}), nil, nil, here)
		s := cookie(resp, sessionCookie)
		if s == nil {
			t.Fatalf("an operator who is an admin now, with a second factor: %d %s", resp.StatusCode, body)
		}
		if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"role":"admin"`) || !strings.Contains(body, `"changes":true`) {
			t.Errorf("me: %s", body)
		}
	})
	t.Run("the count of sessions", func(t *testing.T) {
		pp := rolesPeople(t)
		for range perPerson {
			pp.signIn(as("ops", nil), nil, nil)
		}
		pp.signIn(as("former", nil), nil, nil)
		pp.srv.in.mu.Lock()
		n := len(pp.srv.in.sessions)
		pp.srv.in.mu.Unlock()
		if n != 0 {
			t.Errorf("%d sessions are kept for somebody without a role", n)
		}
	})
}

// A change counts only if whoever asks for it may still do so when it is done: the body of the request may come much later
// than its head, which is when the server looked.
func TestBodyAfterTheSignOut(t *testing.T) {
	for name, end := range map[string]func(pp *people, s *http.Cookie){
		"signed out":        func(pp *people, s *http.Cookie) { pp.ask("POST", "/sign-out", "", fromThePage, s) },
		"the session's end": func(pp *people, _ *http.Cookie) { pp.wait(sessionFor + time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			pp := rolesPeople(t)
			s := pp.strong("ops")
			body, write := io.Pipe()
			req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/pause", body)
			req.Host = "upkeep.example.com"
			for k, v := range fromThePage {
				req.Header.Set(k, v)
			}
			req.AddCookie(s)
			status := make(chan int, 1)
			go func() {
				resp, err := pp.c.Do(req)
				if err != nil {
					status <- 0
					return
				}
				resp.Body.Close()
				status <- resp.StatusCode
			}()
			pp.expectLog("kabs asks for POST /api/v1/agents/a.example.com/pause") // the server has looked at who asks
			end(pp, s)
			if code, _ := pp.ask("GET", "/api/v1/me", "", nil, s); code != http.StatusUnauthorized {
				t.Fatalf("the session still is: %d", code)
			}
			io.WriteString(write, `{"reason":"a test"}`)
			write.Close()
			if code := <-status; code == http.StatusOK || pp.srv.heldOf("a.example.com").Paused != nil {
				t.Errorf("the agent was paused by somebody who is not signed in any more: %d", code)
			}
			pp.expectLog("POST /api/v1/agents/a.example.com/pause of kabs was not done")
		})
	}
}

// A run's messages stop when their reader has signed out, also while the server is still giving those that it had.
func TestMessagesEndWithTheSession(t *testing.T) {
	pp := rolesPeople(t)
	const n = 6000
	text := strings.Repeat("x", 8<<10)
	msgs := make([]*upkeepv1.RunMsg, n)
	for i := range msgs {
		msgs[i] = &upkeepv1.RunMsg{AtUnixMs: pp.clock().UnixMilli(), Msg: &upkeepv1.RunMsg_Line{Line: &upkeepv1.OutputLine{Command: 1, Text: text}}}
	}
	if _, err := pp.srv.store.Add("a.example.com", "patch-1", 1, msgs, ""); err != nil {
		t.Fatal(err)
	}
	s := pp.strong("staff")
	req, _ := http.NewRequest("GET", pp.base+"/api/v1/agents/a.example.com/runs/patch-1/messages?follow=1", nil)
	req.Host = "upkeep.example.com"
	req.AddCookie(s)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	resp, err := pp.c.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 1<<20)
	if !lines.Scan() {
		t.Fatal(resp.StatusCode, lines.Err())
	}
	pp.ask("POST", "/sign-out", "", fromThePage, s)
	got := 1
	for lines.Scan() {
		got++
	}
	if got == n {
		t.Errorf("all %d messages came, %d MB, though the reader signed out after the first", got, n*len(text)>>20)
	}
}

// Another web page in somebody's browser can do nothing. Sending the browser to /sign-in is a sign-in that nobody asked
// for: a provider that remembers the person sends them straight back, and the new session takes the place of the one
// that they had, with its second factor and with upkeepctl's.
func TestAnotherSiteStartsNoSignIn(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	plain := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
	strong := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "aud": "upkeep-changes", "amr": []string{"pwd", "mfa"}}
	resp, _ := pp.signIn(plain, nil, nil)
	resp, _ = pp.signInAs("upkeep-changes", "&second=1", strong, nil, nil, cookie(resp, sessionCookie))
	s := cookie(resp, sessionCookie)
	token := pp.cliSignIn(s)

	req, err := http.NewRequest("GET", pp.base+"/sign-in?to=/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "upkeep.example.com"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.AddCookie(s) // SameSite=Lax goes along when another site sends the browser here
	r, err := pp.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if !strings.HasPrefix(r.Header.Get("Location"), pp.p.srv.URL+"/auth") {
		return // it is not sent to the provider, so nothing changes
	}
	t.Errorf("another site's link sends somebody who is signed in to the provider: %d", r.StatusCode)

	pp.signInAs("upkeep", "", plain, nil, nil, s) // the provider sends them straight back
	if status, _ := pp.ask("GET", "/api/v1/me", "", bearer(token)); status != http.StatusOK {
		t.Errorf("and upkeepctl is signed out by it: %d", status)
	}
	if status, _ := pp.ask("GET", "/api/v1/me", "", nil, s); status != http.StatusOK {
		t.Errorf("and the session with the second factor has ended: %d", status)
	}
}

// signInAt is a signIn of its own at a provider, and a way to sign in there that has got a code.
func signInAt(t *testing.T, w *world, p *provider, issuer string, client *http.Client) (*signIn, onTheWay, string) {
	in := newSignIn(&SignIn{Issuer: issuer, ClientID: "upkeep", URL: "https://upkeep.example.com", GroupsClaim: "groups",
		Roles: Roles{Operator: []string{"ops"}}}, "s3cret", "", testLog(w), w.clock)
	in.client = client
	o := onTheWay{state: random(), until: w.clock().Add(pendingFor), to: "/"}
	sum := sha256.Sum256([]byte(in.mac("verifier", o.state)))
	p.mu.Lock()
	p.codes["c1"] = grant{nonce: in.mac("nonce", o.state), challenge: base64.RawURLEncoding.EncodeToString(sum[:])}
	p.mu.Unlock()
	return in, o, "c1"
}

// The issuer has to be https://, so what its discovery document names has to be as well: the client's secret, the
// tokens and the keys that they are checked with otherwise pass over the network in the clear.
func TestProviderOnlyWithTLS(t *testing.T) {
	w := newWorld(t, "a.example.com")
	p := newProvider(t)
	plain := httptest.NewServer(p.srv.Config.Handler)
	defer plain.Close()
	var front *httptest.Server
	front = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(rw).Encode(map[string]any{"issuer": front.URL, "authorization_endpoint": front.URL + "/auth",
			"token_endpoint": plain.URL + "/token", "jwks_uri": plain.URL + "/jwks", "userinfo_endpoint": plain.URL + "/userinfo"})
	}))
	defer front.Close()
	in, o, code := signInAt(t, w, p, front.URL, front.Client())
	p.says(w, someClaims(map[string]any{"iss": front.URL}), nil)
	if who, err := in.exchange(context.Background(), code, o); err == nil {
		t.Errorf("%s signed in as %s, with the token and the keys over http://", who.name, who.role)
	}
}

type asksCounted struct {
	http.RoundTripper
	n *atomic.Int32
}

func (c asksCounted) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/token") {
		c.n.Add(1)
	}
	return c.RoundTripper.RoundTrip(r)
}

// A sign-in on its way comes back from the provider once. Coming back again and again with a code that is not one does not
// make the server ask the provider each time.
func TestOneSignInAsksTheProviderOnce(t *testing.T) {
	w := newWorld(t, "a.example.com")
	p := newProvider(t)
	var asked atomic.Int32
	client := p.srv.Client()
	client.Transport = asksCounted{client.Transport, &asked}
	in, o, _ := signInAt(t, w, p, p.srv.URL, client)
	const times = 20
	for range times {
		r := httptest.NewRequest("GET", "/sign-in/done?"+url.Values{"state": {o.state}, "code": {"not-one"}}.Encode(), nil)
		r.AddCookie(&http.Cookie{Name: pendingCookie, Value: in.cookie(o)})
		rec := httptest.NewRecorder()
		in.done(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	if n := asked.Load(); n > 2 { // the library tries two ways to send the client's secret
		t.Errorf("one sign-in, back %d times, made the server ask the provider for a token %d times", times, n)
	}
}

// A discovery document that names an address without TLS is refused as a whole, when the server starts, and the log says which
// address. So is a redirect to one.
func TestProviderNamesAddressWithoutTLS(t *testing.T) {
	w := newWorld(t, "a.example.com")
	p := newProvider(t)
	for _, key := range []string{"authorization_endpoint", "token_endpoint", "jwks_uri", "userinfo_endpoint"} {
		var front *httptest.Server
		front = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			doc := map[string]string{"issuer": front.URL, "authorization_endpoint": front.URL + "/auth", "token_endpoint": front.URL + "/token",
				"jwks_uri": front.URL + "/jwks", "userinfo_endpoint": front.URL + "/userinfo"}
			doc[key] = "http://sso.example.com/" + key
			json.NewEncoder(rw).Encode(doc)
		}))
		defer front.Close()
		in, _, _ := signInAt(t, w, p, front.URL, front.Client())
		in.look(t.Context())
		w.expectLog("nobody can sign in to the web interface for now: its discovery document names " + key + " http://sso.example.com/" + key + ", which is not https")
	}
	away := httptest.NewTLSServer(http.RedirectHandler("http://sso.example.com/doc", http.StatusFound))
	defer away.Close()
	in, _, _ := signInAt(t, w, p, away.URL, away.Client())
	in.look(t.Context())
	w.expectLog("http://sso.example.com/doc is not https")
}

// Only so many sign-ins ask the provider at the same time. One more waits for its turn, and is none the worse for it.
func TestSignInWaitsForItsTurn(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	for range atOnce {
		pp.srv.in.asking <- struct{}{}
	}
	time.AfterFunc(100*time.Millisecond, func() { <-pp.srv.in.asking })
	if resp, body := pp.signIn(someClaims(nil), nil, nil); cookie(resp, sessionCookie) == nil {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if n := len(pp.srv.in.asking); n != atOnce-1 {
		t.Errorf("%d ask the provider, not %d", n, atOnce-1)
	}
}

// What came back from the provider is remembered only so long, and only so much of it.
func TestCameBackIsForgotten(t *testing.T) {
	w := newWorld(t, "a.example.com")
	in := newSignIn(&SignIn{}, "", "", testLog(w), w.clock)
	one := onTheWay{state: "one", until: w.clock().Add(pendingFor)}
	if !in.first(one) || in.first(one) {
		t.Error("a sign-in comes back once")
	}
	for range maxCameBack {
		in.first(onTheWay{state: random(), until: w.clock().Add(pendingFor)})
	}
	if len(in.back) != maxCameBack || len(in.order) != maxCameBack || in.back["one"] {
		t.Errorf("%d and %d are remembered", len(in.back), len(in.order))
	}
	w.wait(pendingFor)
	in.first(onTheWay{state: "two", until: w.clock().Add(pendingFor)})
	if len(in.back) != 1 || len(in.order) != 1 {
		t.Errorf("%d and %d are remembered after %s", len(in.back), len(in.order), pendingFor)
	}
}

// Of a sign-in that came back the server remembers what the browser sent for it, and not the line of cookies that it stood in.
func TestCameBackKeepsLittle(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	in, gone := pp.srv.in, func() context.Context { ctx, cancel := context.WithCancel(t.Context()); cancel(); return ctx }()
	inUse := func() int {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int(m.HeapAlloc)
	}
	const many, line = 2000, 15 << 10
	before := inUse()
	for range many {
		o := onTheWay{state: random(), until: in.now().Add(pendingFor), to: "/"}
		r := httptest.NewRequestWithContext(gone, "GET", "/sign-in/done?code=x&state="+o.state, nil)
		r.Header.Set("Cookie", "a="+strings.Repeat("a", line)+"; "+pendingCookie+"="+in.cookie(o))
		in.done(httptest.NewRecorder(), r)
	}
	if kept := (inUse() - before) / many; len(in.order) != many || kept > line/10 {
		t.Errorf("%d are remembered, with %d bytes for each", len(in.order), kept)
	}
	runtime.KeepAlive(in)
}

// Somebody whom the server knows is waited for no longer than anybody else when they announce a body and do not send it.
func TestBodyThatNeverComes(t *testing.T) {
	defer func(d time.Duration) { bodyWait = d }(bodyWait)
	bodyWait = 200 * time.Millisecond
	pp := rolesPeople(t)
	body, write := io.Pipe()
	defer write.Close()
	req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/pause", body)
	req.Header.Set("Authorization", "Bearer op-token-of-at-least-32-characters")
	resp, err := pp.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	said, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(said), "did not come whole within 200ms") {
		t.Errorf("%d %s", resp.StatusCode, said)
	}
	if status, said := pp.ask("PUT", "/api/v1/schedules", strings.Repeat(" ", apiDocument+1), bearer("op-token-of-at-least-32-characters")); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body that is too long: %d %s", status, said)
	}
}
