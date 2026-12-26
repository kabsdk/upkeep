package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// The places' own rule, with a listener of 8: at most 4 that have not shown who they are, 2 of one address, and one that has
// shown who it is never goes.
func TestPlaces(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var closed []string
	p := newPlaces(inner, 8, func(from string) { closed = append(closed, from) }, func() {})
	defer p.Close()
	take := func() *placed {
		t.Helper()
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		got, err := p.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return got.(*placed)
	}
	gone := func(c *placed) bool {
		c.Conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, err := c.Conn.Read(make([]byte, 1))
		return errors.Is(err, net.ErrClosed)
	}
	a, b := take(), take()
	a.shown("somebody")
	c := take()
	d := take() // the third of this address that has not shown who it is: b, the oldest of them, goes
	if !gone(b) || gone(a) || gone(c) || gone(d) || len(closed) != 1 {
		t.Fatalf("after four: b gone %v, a gone %v, c gone %v, d gone %v, closed %v", gone(b), gone(a), gone(c), gone(d), closed)
	}
	c.shown("somebody")
	d.shown("somebody")
	for range 5 {
		take().shown("somebody")
	}
	if p.all != 8 || len(p.asking) != 0 {
		t.Fatalf("%d places taken, %d of them asking", p.all, len(p.asking))
	}
	a.Close()
	if p.all != 7 {
		t.Fatalf("%d places taken after one closed", p.all)
	}
}

// One token's connections do not take every place: past so many of them, the oldest of the others goes for whoever comes.
func TestPlacesOfOneCaller(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := newPlaces(inner, 8, func(string) {}, func() { t.Error("a connection waits") })
	p.each = 3
	defer p.Close()
	take := func() *placed {
		t.Helper()
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		got, err := p.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return got.(*placed)
	}
	var one []*placed
	for range 8 {
		c := take()
		c.shown("one")
		c.shown("one") // with its next request
		one = append(one, c)
	}
	var another []*placed
	for range 5 {
		another = append(another, take())
		another[len(another)-1].shown("another")
	}
	for i, c := range one {
		if out := i >= 3; c.gone != out {
			t.Errorf("connection %d of the first: gone is %v", i, c.gone)
		}
	}
	if len(p.extra) != 2 || p.kept["one"] != 3 || p.kept["another"] != 3 || p.all != 8 {
		t.Errorf("%d places taken, %d of them extra, kept: %v", p.all, len(p.extra), p.kept)
	}
	one[0].Close()
	p.extra[0].shown("another") // a place that it may keep is there for the first only
	if one[1].shown("another"); one[1].who != "one" {
		t.Error("a connection changed hands")
	}
	if p.kept["one"] != 2 || len(p.extra) != 2 {
		t.Errorf("after one closed: %d extra, kept: %v", len(p.extra), p.kept)
	}
	another[1].Close() // the one that showed it last keeps its place from then on
	if p.kept["another"] != 3 || len(p.extra) != 1 || another[3].who != "another" || another[4].who != "" {
		t.Errorf("after one of the others closed: %d extra, kept: %v", len(p.extra), p.kept)
	}
	another[4].Close()
	another[2].Close()
	if p.kept["another"] != 2 || len(p.extra) != 0 || p.all != 4 {
		t.Errorf("at the end: %d places taken, %d extra, kept: %v", p.all, len(p.extra), p.kept)
	}
}

// One token or person asks for so many changes, and so many runs of one agent, and no more: each is a line in the log, and an agent takes only
// so many of everybody. What is over that is not done, and nobody else has less for it.
func TestChangesOfOneCaller(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.begins()
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "other", Role: "operator", SHA256: hexSum("another-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	const one, other = "op-token-of-at-least-32-characters", "another-token-of-at-least-32-characters"
	post := func(token, path string) int {
		t.Helper()
		status, _ := pp.ask("POST", "/api/v1/agents/"+path, `{"reason":"a test"}`, bearer(token))
		return status
	}
	for i := range 22 {
		want := http.StatusServiceUnavailable // nobody is connected
		if i >= 20 {
			want = http.StatusTooManyRequests
		}
		path := "a.example.com/jobs/patch/run"
		if i%2 == 1 {
			path = "a.example.com/runs/patch-1/abort"
		}
		if got := post(one, path); got != want {
			t.Fatalf("%s, number %d: %d", path, i+1, got)
		}
	}
	for _, x := range [][2]string{{one, "b.example.com/jobs/patch/run"}, {other, "a.example.com/jobs/patch/run"}} {
		if got := post(x[0], x[1]); got != http.StatusServiceUnavailable {
			t.Errorf("%s by %s: %d", x[1], x[0], got)
		}
	}
	pp.wait(time.Minute)
	if got := post(one, "a.example.com/jobs/patch/run"); got != http.StatusServiceUnavailable {
		t.Errorf("a minute later: %d", got)
	}
	n := 0
	for ; n < 400 && post(one, "a.example.com/resume") != http.StatusTooManyRequests; n++ {
	}
	if asks := strings.Count(pp.logs.String(), "ci asks for POST"); n < 270 || n > 300 || asks > 420 {
		t.Errorf("%d changes at once, and %d lines of what ci asks for", n, asks)
	}
	if !strings.Contains(pp.logs.String(), "ci may not POST /api/v1/agents/a.example.com/resume now: they have asked for too many changes") {
		t.Error("the log does not say that ci was refused")
	}
	if got := post(other, "a.example.com/resume"); got != http.StatusConflict { // it is not paused
		t.Errorf("another token's: %d", got)
	}
	pp.wait(2 * time.Hour)
	pp.srv.report()
	if len(pp.srv.changes) != 0 {
		t.Errorf("%d are still counted", len(pp.srv.changes))
	}
}

// Whoever has shown nothing does not keep a connection by leaving out the body that they announced.
func TestNobodysBodyThatNeverComes(t *testing.T) {
	defer func(d time.Duration) { bodyWait = d }(bodyWait)
	bodyWait = 300 * time.Millisecond
	pp := rolesPeople(t)
	for _, path := range []string{"/api/v1/sign-in", "/api/v1/agents/a.example.com/pause"} {
		t.Run(path, func(t *testing.T) {
			conn, err := tls.Dial("tcp", strings.TrimPrefix(pp.base, "https://"), &tls.Config{ServerName: serverName, RootCAs: pp.c.Transport.(*http.Transport).TLSClientConfig.RootCAs})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: upkeep.example.com\r\nContent-Length: 20\r\n\r\n", path)
			conn.SetReadDeadline(time.Now().Add(bodyWait + 5*time.Second))
			if _, err := io.Copy(io.Discard, conn); err != nil {
				t.Errorf("after %s the server still waits for the body of somebody it does not know: %v", bodyWait+5*time.Second, err)
			}
		})
	}
}

// Whoever has shown nothing does not keep a connection of the page's own paths either, by a body that never comes.
func TestNobodysBodyOnThePage(t *testing.T) {
	defer func(d time.Duration) { bodyWait = d }(bodyWait)
	bodyWait = 300 * time.Millisecond
	pp := rolesPeople(t)
	for _, path := range []string{"/", "/nothing-here"} {
		t.Run(path, func(t *testing.T) {
			conn, err := tls.Dial("tcp", strings.TrimPrefix(pp.base, "https://"), &tls.Config{ServerName: serverName, RootCAs: pp.c.Transport.(*http.Transport).TLSClientConfig.RootCAs})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: upkeep.example.com\r\nContent-Length: 20\r\n\r\n", path)
			conn.SetReadDeadline(time.Now().Add(bodyWait + 5*time.Second))
			if _, err := io.Copy(io.Discard, conn); err != nil {
				t.Errorf("after %s the server still waits for the body of somebody it does not know: %v", bodyWait+5*time.Second, err)
			}
		})
	}
}

// A follow by somebody who is signed in goes on past both time limits, which are for whoever has shown nothing.
func TestFollowOutlastsTheTimeLimits(t *testing.T) {
	defer func(b, w time.Duration) { bodyWait, writeWait = b, w }(bodyWait, writeWait)
	bodyWait, writeWait = 200*time.Millisecond, 200*time.Millisecond
	for name, http2 := range map[string]bool{"HTTP/1.1": false, "HTTP/2.0": true} {
		t.Run(name, func(t *testing.T) { followOutlasts(t, name, http2) })
	}
}

func followOutlasts(t *testing.T, name string, http2 bool) {
	pp := newPeople(t, "a.example.com")
	pp.c.Transport.(*http.Transport).ForceAttemptHTTP2 = http2
	at := pp.clock().UnixMilli()
	add := func(n uint64, text string) {
		t.Helper()
		ev := &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: text}}}
		if _, err := pp.srv.store.Add("a.example.com", "patch-1", n, []*upkeepv1.RunMsg{ev}, ""); err != nil {
			t.Fatal(err)
		}
		pp.srv.news.tell("a.example.com", "patch-1")
	}
	time.AfterFunc(time.Second, func() { add(1, "started") }) // five times both limits: until then the server has nothing of the run
	resp, _ := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil)
	req, _ := http.NewRequest("GET", pp.base+"/api/v1/agents/a.example.com/runs/patch-1/messages?follow=1", nil)
	req.Host = "upkeep.example.com"
	req.AddCookie(cookie(resp, sessionCookie))
	follow, err := pp.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer follow.Body.Close()
	if follow.Proto != name {
		t.Fatalf("it went over %s", follow.Proto)
	}
	lines := bufio.NewScanner(follow.Body)
	if !lines.Scan() || !strings.Contains(lines.Text(), "started") {
		t.Fatalf("%d %s", follow.StatusCode, lines.Text())
	}
	time.Sleep(time.Second) // five times both limits
	add(2, "more")
	if !lines.Scan() || !strings.Contains(lines.Text(), "more") {
		t.Fatalf("the follow ended with the time limits: %q %v", lines.Text(), lines.Err())
	}
}

// Every answer of the people port says how a browser may treat it: the page's, the API's, and the errors of both.
func TestHeadersOnEveryAnswer(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	for _, c := range []struct {
		what, method, path, token string
		code                      int
	}{
		{"the page", "GET", "/", "", 200},
		{"the API", "GET", "/api/v1/agents", "op-token-of-at-least-32-characters", 200},
		{"the API without a sign-in", "GET", "/api/v1/agents", "", 401},
		{"the API's own not found", "GET", "/api/v1/agents/x.example.com/runs", "op-token-of-at-least-32-characters", 404},
		{"a sign-out, which sends the browser on", "POST", "/sign-out", "", 303},
		{"a path that is not there", "GET", "/other", "", 404},
		{"a method that is not there", "DELETE", "/api/v1/agents", "op-token-of-at-least-32-characters", 405},
	} {
		t.Run(c.what, func(t *testing.T) {
			resp, _ := pp.get(c.method, c.path, c.token)
			if resp.StatusCode != c.code {
				t.Fatalf("%d, not %d", resp.StatusCode, c.code)
			}
			if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Error("no X-Content-Type-Options")
			}
			if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
				t.Error("no Content-Security-Policy")
			}
			if strings.HasPrefix(c.path, "/api/") && resp.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("the browser may keep it: Cache-Control %q", resp.Header.Get("Cache-Control"))
			}
		})
	}
}

// Somebody who writes the client's secret itself where its file's path belongs is told so, without the secret: the
// server's log and check-config's output have the error. A token in sha256 is treated like that already.
func TestSecretInPlaceOfItsFile(t *testing.T) {
	const secret = "not-a-path-but-the-secret"
	for name, more := range map[string]string{
		"sign-in":       "    client_secret_file: " + secret + "\n",
		"second factor": "    second_factor: {client_id: b, client_secret_file: " + secret + "}\n",
		"token":         "  tokens: [{name: ci, role: viewer, expires: \"2999-01-01\", sha256: " + secret + "}]\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseConfig([]byte(withSignIn + more))
			if err == nil {
				t.Fatal("taken")
			}
			if strings.Contains(err.Error(), secret) {
				t.Error("the error has the secret in it")
			}
		})
	}
}

// The log says why somebody asked for a job, also when the agent did not answer and may have started it.
func TestReasonOfAnUnansweredRequest(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	f, cut := pp.fake("a.example.com", false)
	over := make(chan error, 1)
	go func() { over <- pp.srv.Session(f) }()
	f.give(t, hello("a.example.com"))
	f.next(t) // the Welcome
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	req, _ := http.NewRequestWithContext(ctx, "POST", pp.base+"/api/v1/agents/a.example.com/jobs/patch/run", strings.NewReader(`{"reason":"the-reason-given"}`))
	req.Header.Set("Authorization", "Bearer op-token-of-at-least-32-characters")
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		if resp, err := pp.c.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	for f.next(t).GetRequest() == nil { // the agent has it
	}
	leave()
	<-asked
	kept := false
	for range 100 { // until the server has given up too
		if all, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 10}); len(all) == 1 && all[0].Reason == "the-reason-given" {
			kept = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !kept {
		t.Error("the feed does not have it either")
	}
	cut()
	<-over
	if l := pp.logs.String(); !strings.Contains(l, "ci asks for POST") {
		t.Errorf("the log does not say who asked:\n%s", l)
	} else if !strings.Contains(l, "the-reason-given") {
		t.Errorf("the log does not say why:\n%s", l)
	}
}

// noState is a store that cannot keep a schedule's state, as on a full disk.
type noState struct{ Store }

func (noState) SaveState(string, *schedState) error { return errors.New("the disk is full") }

// A pause that cannot be written down is not said to be done, as it is for an agent's: the next start of the server would not
// know it.
func TestPauseThatCannotBeKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		w := newSched(t, newFleet(), db)
		sc := nightly()
		w.put("admin", sc)
		w.s.mu.Lock()
		w.s.st = noState{db}
		w.s.mu.Unlock()
		said := w.s.pause(sc.Name, true, 0, "kabs", "a freeze")
		if st := w.status(sc.Name); said == nil || !strings.Contains(said.Error(), "so nothing changed: the disk is full") || st.Paused != nil {
			t.Errorf("a pause on a full disk: %v, and the schedule has %+v", said, st.Paused)
		}
		w.s.mu.Lock()
		w.s.state(sc.Name).Blocked = &Block{Run: 1}
		w.s.mu.Unlock()
		if err := w.s.resumeAnyway(sc.Name, "kabs", "it is well"); err == nil || w.status(sc.Name).Blocked == nil {
			t.Errorf("the end of a block on a full disk: %v", err)
		}
		w.stop()
		synctest.Wait()
		w = newSched(t, newFleet(), db)
		if st := w.status(sc.Name); said == nil && st.Paused == nil {
			t.Error("the pause was said to be done, and the restarted server does not have it")
		}
		w.stop()
		synctest.Wait()
	})
}

// Strangers who hold as many connections to the page as they can do not keep out somebody with a token. Theirs go, the oldest
// first, and the one that has shown who it is stays.
func TestStrangersKeepNobodyOut(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer("op-token-of-at-least-32-characters")); status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	at := strings.TrimPrefix(pp.base, "https://")
	for range peoplePlaces + 10 {
		c, err := net.Dial("tcp", at)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	other := &http.Client{Transport: pp.c.Transport.(*http.Transport).Clone(), Timeout: 5 * time.Second}
	for name, c := range map[string]*http.Client{"the one that was there": pp.c, "a new one": other} {
		req, _ := http.NewRequest("GET", pp.base+"/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer op-token-of-at-least-32-characters")
		req = req.WithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
			if c == pp.c && !i.Reused {
				t.Error("the connection that had shown who it is has gone")
			}
		}}))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
	}
	pp.expectLog("the people port closed a connection from 127.0.0.1: it had not shown who it is yet")
	pp.srv.report()
	pp.expectLog("the people port refused somebody who has shown no token and no session")
}

// A token that could be guessed is never taken, also when the config has its hash: the config cannot tell.
func TestShortToken(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	short, long := strings.Repeat("x", shortToken-1), strings.Repeat("x", shortToken)
	for _, s := range []string{short, long} {
		pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: fmt.Sprintf("t%d", len(s)), Role: "admin", SHA256: hexSum(s), Expires: "2999-01-01"})
	}
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer(short)); status != http.StatusUnauthorized || !strings.Contains(body, "make one with upkeepctl token") {
		t.Errorf("a short one: %d %s", status, body)
	}
	pp.expectLog("an API token of fewer than 32 characters")
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer(long)); status != http.StatusOK {
		t.Errorf("a long one: %d %s", status, body)
	}
}

// One token or person has only so many requests open at once, and another is not held up by that.
func TestOpenRequests(t *testing.T) {
	pp := rolesPeople(t)
	for range maxOpen {
		if _, ok := pp.srv.requests.start("token:ci", maxOpen); !ok {
			t.Fatal("refused")
		}
	}
	if status, body := pp.ask("GET", "/api/v1/me", "", bearer("op-token-of-at-least-32-characters")); status != http.StatusTooManyRequests || !strings.Contains(body, "ci has 64 requests open") {
		t.Errorf("one more: %d %s", status, body)
	}
	for range maxOpen + 1 { // each one's place is given back
		if status, body := pp.ask("GET", "/api/v1/me", "", bearer("admin-token-of-at-least-32-characters")); status != http.StatusOK {
			t.Fatalf("another token: %d %s", status, body)
		}
	}
}

// A megabyte of empty schedules is refused after as many as the server keeps, and does not become fifty megabytes first.
func TestDocumentsMemory(t *testing.T) {
	text := `{"schedules":[` + strings.Repeat(`{},`, apiDocument/3-10) + `{}]}`
	var body struct {
		Schedules scheduleList `json:"schedules"`
	}
	req, _ := http.NewRequest("POST", "/", strings.NewReader(text))
	if err := oneObject(req.Body, apiDocument, &body); err == nil || !strings.Contains(err.Error(), "more than 500 schedules") {
		t.Errorf("%d schedules, %v", len(body.Schedules), err)
	}
	if mb := cap(body.Schedules) * int(unsafe.Sizeof(Schedule{})) >> 20; mb > 1 {
		t.Errorf("a request of 1 MB is %d MB of schedules", mb)
	}
	for text, want := range map[string]string{`{"schedules":[{"nme":"x"}]}`: `unknown field "nme"`, `{"schedules":{}}`: "are not a list", `{"schedules":null}`: ""} {
		body.Schedules = nil
		req, _ := http.NewRequest("POST", "/", strings.NewReader(text))
		if err := oneObject(req.Body, apiDocument, &body); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) || body.Schedules != nil && want == "" {
			t.Errorf("%s: %v, %v", text, body.Schedules, err)
		}
	}
}
