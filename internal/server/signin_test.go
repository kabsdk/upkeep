package server

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/promtext"
)

// A browser that came by another name than the page's address is sent there first, once.
func TestSignInMovesToItsAddress(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	req, _ := http.NewRequest("GET", pp.base+"/sign-in?to=/groups", nil)
	resp, err := pp.c.Do(req) // by 127.0.0.1
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://upkeep.example.com/sign-in?moved=1&to=%2Fgroups" ||
		cookie(resp, pendingCookie) != nil {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// A proxy in front may give the server another name than the browser has: then it goes on.
	req, _ = http.NewRequest("GET", pp.base+"/sign-in?to=/groups&moved=1", nil)
	if resp, err = pp.c.Do(req); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), pp.p.srv.URL+"/auth?") || cookie(resp, pendingCookie) == nil {
		t.Fatalf("moved: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, c := range []struct {
		host string
		same bool
	}{{"upkeep.example.com", true}, {"UPKEEP.example.com:443", true}, {"upkeep.example.com:8443", false}, {"127.0.0.1", false}, {"[::1]:443", false}} {
		if got := sameHost(c.host, mustURL(t, "https://upkeep.example.com")); got != c.same {
			t.Errorf("%s: %v", c.host, got)
		}
	}
	if !sameHost("[::1]", mustURL(t, "https://[::1]")) || !sameHost("upkeep.example.com:8443", mustURL(t, "https://upkeep.example.com:8443")) {
		t.Error("by IP or port")
	}
}

// A sign-in goes back only to a route of the page.
func TestSignInRoutes(t *testing.T) {
	for to, good := range map[string]bool{
		"/": true, "/agents": true, "/agents/a.example.com": true, "/agents/a.example.com/runs/patch-4": true, "/groups/lb_1": true,
		"/agents?status=blocked,lost&q=lb%20patch&sort=-ended": true, "/activity?q=ann's%20(so)!*": true, "/agents/a.example.com?tab=activity": true, "/?a//evil.example.com": true,
		"/a?b c": false, "/a?b\r\nX: y": false, "/a?b#c": false, "/a?b?c": false, `/a?"><script>`: false,
		"//evil.example.com": false, `/\evil.example.com`: false, "https://evil.example.com": false, "/a/../../x": false,
		"/./x": false, "/agents/..": false, "/a b": false, "/a#b": false, "/" + strings.Repeat("a", 1000): false,
	} {
		if goodRoute(to) != good {
			t.Errorf("%q: %v", to, !good)
		}
	}
	pp := newPeople(t, "a.example.com")
	pp.to = "/a/../..//evil.example.com"
	resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/#/" {
		t.Errorf("%d %s %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	// With a list's choices, or without them if they are more than fits.
	for to, want := range map[string]string{"/agents?status=lost,down&q=lb%201": "/#/agents?status=lost,down&q=lb%201", "/activity?q=" + strings.Repeat("a", 1000): "/#/activity"} {
		pp.to = to
		if resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil); resp.Header.Get("Location") != want {
			t.Errorf("%d %s %s", resp.StatusCode, resp.Header.Get("Location"), body)
		}
	}
}

// The server keeps nothing for a sign-in on its way, so that starting thousands of them shuts nobody out; one person
// has at most perPerson sessions, and the server at most maxSessions.
func TestSignInLimits(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	for range 2000 {
		if resp, _ := pp.get("GET", "/sign-in", ""); resp.StatusCode != http.StatusFound {
			t.Fatal(resp.StatusCode)
		}
	}
	var first *http.Cookie
	for i := range perPerson + 1 {
		resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil)
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("%d: %d %s", i, resp.StatusCode, body)
		}
		if i == 0 {
			first = cookie(resp, sessionCookie)
		}
		pp.wait(time.Second)
	}
	pp.srv.in.mu.Lock()
	n := len(pp.srv.in.sessions)
	pp.srv.in.mu.Unlock()
	if n != perPerson {
		t.Errorf("%d sessions", n)
	}
	if resp, _ := pp.get("GET", "/api/v1/me", "", first); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the oldest session: %d", resp.StatusCode)
	}
	pp.expectLog(`msg="ended a session of kabs, the oldest`)

	in := newSignIn(&SignIn{}, "", "", testLog(pp.world), pp.clock)
	now := pp.clock()
	for i := range maxSessions {
		in.sessions[[32]byte{byte(i), byte(i >> 8)}] = person{sub: fmt.Sprint("s", i), name: fmt.Sprint("p", i), made: now.Add(time.Duration(i) * time.Second),
			until: now.Add(time.Hour)}
	}
	if ended := in.make([32]byte{9, 9, 9}, person{sub: "new", name: "new", made: now.Add(time.Hour - time.Second), until: now.Add(2 * time.Hour)}); ended != "p0" ||
		len(in.sessions) != maxSessions {
		t.Errorf("full: %q %d", ended, len(in.sessions))
	}
	if _, ok := in.sessions[[32]byte{}]; ok {
		t.Error("the oldest of all is still there")
	}
}

// An ID token signed with none, or with the client's secret, is not good.
func TestSignInAlgorithms(t *testing.T) {
	jwt := func(alg string, claims map[string]any, sign func(string) string) string {
		head, _ := json.Marshal(map[string]any{"alg": alg, "typ": "JWT", "kid": "k1"})
		body, _ := json.Marshal(claims)
		s := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
		return s + "." + sign(s)
	}
	for alg, sign := range map[string]func(string) string{
		"none": func(string) string { return "" },
		"HS256": func(s string) string {
			h := hmac.New(sha256.New, []byte("s3cret"))
			h.Write([]byte(s))
			return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
		},
	} {
		t.Run(alg, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			pp.p.mu.Lock()
			pp.p.token = func(claims map[string]any) string { return jwt(alg, claims, sign) }
			pp.p.mu.Unlock()
			resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}, nil, nil)
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "the ID token is not good") || cookie(resp, sessionCookie) != nil {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
		})
	}
}

// A provider that names itself otherwise is said so; one that answers with an error says it in short, and is not asked
// again for a while.
func TestSignInDiscovery(t *testing.T) {
	var asked atomic.Int32
	issuer := ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if strings.HasPrefix(r.URL.Path, "/wrong") {
			json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token",
				"jwks_uri": issuer + "/jwks"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(strings.Repeat("<p>not here</p>\n", 200000)))
	}))
	defer srv.Close()
	issuer = srv.URL + "/wrong"
	w := newWorld(t)
	in := newSignIn(&SignIn{Issuer: srv.URL + "/wrong/"}, "", "", testLog(w), w.clock)
	in.client = srv.Client()
	_, err := in.discover(context.Background())
	if err == nil || err.Error() != "people.sign_in.issuer is "+srv.URL+"/wrong/, and the provider names itself "+srv.URL+"/wrong: "+
		"they must be the same, to the last slash" {
		t.Errorf("another name: %v", err)
	}

	in = newSignIn(&SignIn{Issuer: srv.URL + "/missing"}, "", "", testLog(w), w.clock)
	in.client = srv.Client()
	asked.Store(0)
	_, err = in.discover(context.Background())
	if err == nil || len(err.Error()) > 500 || !strings.Contains(err.Error(), "cannot be read: 404 Not Found") || strings.Contains(err.Error(), "\n") {
		t.Errorf("an error: %v", err)
	}
	if _, again := in.discover(context.Background()); again == nil || asked.Load() != 1 {
		t.Errorf("asked %d times", asked.Load())
	}
	w.wait(providerAgain)
	if in.discover(context.Background()); asked.Load() != 2 {
		t.Errorf("asked %d times, after a while", asked.Load())
	}
}

// While the provider does not answer, one discovery asks it at a time, however many visitors come, and a visitor who
// leaves is not waited for, and does not make the others fail.
func TestSignInDiscoveryOnce(t *testing.T) {
	var asked atomic.Int32
	hold := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		<-hold
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	defer close(hold)
	w := newWorld(t)
	in := newSignIn(&SignIn{Issuer: srv.URL}, "", "", testLog(w), w.clock)
	in.client = srv.Client()
	gone, leave := context.WithCancel(context.Background())
	errs := make(chan error, 50)
	go func() {
		_, err := in.discover(gone) // the first visitor, who leaves
		errs <- err
	}()
	for asked.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	leave()
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Errorf("the one who left: %v", err)
	}
	for range 49 {
		go func() {
			_, err := in.discover(context.Background())
			errs <- err
		}()
	}
	time.Sleep(100 * time.Millisecond)
	hold <- struct{}{} // the provider answers the one request it had
	for range 49 {
		if err := <-errs; err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
			t.Fatalf("%v", err)
		}
	}
	if asked.Load() != 1 {
		t.Errorf("asked %d times", asked.Load())
	}
}

// A run followed with a session ends when its person signs out.
func TestFollowEndsWithTheSession(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	at := pp.clock().UnixMilli()
	ev := &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "started"}}}
	if _, err := pp.srv.store.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{ev}, ""); err != nil {
		t.Fatal(err)
	}
	resp, _ := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"staff"}}, nil, nil)
	s := cookie(resp, sessionCookie)
	req, _ := http.NewRequest("GET", pp.base+"/api/v1/agents/a.example.com/runs/patch-1/messages?follow=1", nil)
	req.Host = "upkeep.example.com"
	req.AddCookie(s)
	follow, err := pp.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer follow.Body.Close()
	lines := bufio.NewScanner(follow.Body)
	if !lines.Scan() || !strings.Contains(lines.Text(), "started") {
		t.Fatalf("%d %s", follow.StatusCode, lines.Text())
	}
	pp.get("POST", "/sign-out", "", s)
	ev = &upkeepv1.RunMsg{AtUnixMs: at + 1, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "more"}}}
	if _, err := pp.srv.store.Add("a.example.com", "patch-1", 2, []*upkeepv1.RunMsg{ev}, ""); err != nil {
		t.Fatal(err)
	}
	pp.srv.news.tell("a.example.com", "patch-1")
	ended := make(chan bool)
	go func() { ended <- !lines.Scan() }()
	select {
	case e := <-ended:
		if !e {
			t.Errorf("after signing out: %s", lines.Text())
		}
	case <-time.After(5 * time.Second):
		t.Error("the follow goes on after signing out")
	}
}

// The people port shows people.tls's certificate, and the one that replaces it, and keeps it when the new files are bad.
// Without a certificate of its own the people port shows the server's key: the kind that Upkeep's programs know, or the other one to a program
// that cannot check that.
func TestPeopleKey(t *testing.T) {
	w := newWorld(t, "a.example.com")
	srv, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		can  []tls.SignatureScheme
		want any
	}{
		"Upkeep's own, or a new browser": {[]tls.SignatureScheme{tls.ECDSAWithP384AndSHA384, tls.MLDSA87}, (*mldsa.PublicKey)(nil)},
		"an older program":               {[]tls.SignatureScheme{tls.ECDSAWithP256AndSHA256, tls.ECDSAWithP384AndSHA384, tls.PSSWithSHA256}, (*ecdsa.PublicKey)(nil)},
	} {
		got, err := srv.peopleCertificate(&tls.ClientHelloInfo{SupportedVersions: []uint16{tls.VersionTLS13}, SignatureSchemes: c.can,
			SupportedCurves: []tls.CurveID{tls.X25519, tls.CurveP384}})
		if err != nil || reflect.TypeOf(got.Leaf.PublicKey) != reflect.TypeOf(c.want) {
			t.Errorf("%s: %T, %v", name, got.Leaf.PublicKey, err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- srv.ServePeople(ctx, l) }()
	defer func() {
		cancel()
		<-done
	}()
	for v, ok := range map[uint16]bool{tls.VersionTLS12: false, tls.VersionTLS13: true} {
		conn, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: v, InsecureSkipVerify: true})
		if (err == nil) != ok {
			t.Errorf("%s: %v", tls.VersionName(v), err)
		}
		if err == nil {
			conn.Close()
		}
	}
}

func TestPeopleCertificate(t *testing.T) {
	w := newWorld(t, "a.example.com")
	from := -time.Hour
	issue := func(days int) *x509.Certificate {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(int64(days) + 1000), Subject: pkix.Name{CommonName: "upkeep.example.com"},
			DNSNames: []string{"upkeep.example.com"}, NotBefore: w.clock().Add(from), NotAfter: w.clock().Add(time.Duration(days) * 24 * time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		kder, _ := x509.MarshalECPrivateKey(key)
		w.write("people.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		w.write("people.key", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}))
		changed(w, "people.pem", "people.key")
		c, _ := x509.ParseCertificate(der)
		return c
	}
	first := issue(10)
	w.cfg.People = &People{Listen: "127.0.0.1:0", TLS: &PeopleTLS{Cert: w.path("people.pem"), Key: w.path("people.key")},
		SignIn: &SignIn{Issuer: "https://auth.example.com", ClientID: "upkeep", ClientSecretFile: w.path("sign-in.secret"), URL: "https://upkeep.example.com",
			GroupsClaim: "groups", Roles: Roles{Viewer: []string{"staff"}}}}
	w.write("sign-in.secret", []byte("s3cret\n"))
	srv, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- srv.ServePeople(ctx, l) }()
	defer func() {
		cancel()
		<-done
	}()
	shown := func() *x509.Certificate {
		t.Helper()
		c, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{InsecureSkipVerify: true}) // which certificate it shows is what this looks at
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0]
	}
	if !shown().Equal(first) {
		t.Fatal("not people.tls's certificate")
	}
	if !strings.Contains(string(srv.metrics()), `upkeep_server_people_certificate_expiry_timestamp_seconds{server="upkeep.example.com"} `+promtext.Seconds(first.NotAfter)) {
		t.Errorf("metrics: %s", srv.metrics())
	}
	renewed := issue(90)
	srv.lookPeople() // as every 30 seconds
	if !shown().Equal(renewed) {
		t.Error("the renewed certificate is not shown")
	}
	w.expectLog(`msg="read the people port's certificate again; it is good until`)
	// One that is good only from a minute later is taken when its time comes, without another change to the files.
	from = time.Minute
	soon := issue(60)
	srv.lookPeople() // as every 30 seconds
	if !shown().Equal(renewed) {
		t.Error("a certificate that is not good yet replaced the one it had")
	}
	w.expectLog(`msg="people.tls changed to a certificate that is good only from`)
	w.wait(2 * time.Minute)
	srv.lookPeople() // as every 30 seconds
	if !shown().Equal(soon) {
		t.Error("the certificate is not taken when its time comes")
	}
	from = -time.Hour
	renewed = soon
	w.write("people.key", []byte("not a key\n"))
	changed(w, "people.key")
	srv.lookPeople() // as every 30 seconds
	if !shown().Equal(renewed) {
		t.Error("a bad key replaced the certificate")
	}
	w.expectLog(`msg="people.tls changed, and cannot be used; the people port goes on with the certificate it had" key=people.tls.key`)

	// check-config says when it is not for the page's address, or is near its end, and refuses one that has expired.
	issue(10)
	w.cfg.People.SignIn.URL = "https://page.example.com"
	_, warnings := Check(w.cfg, w.files(), w.clock())
	if !strings.Contains(strings.Join(warnings, "\n"), "is not for page.example.com") || !strings.Contains(strings.Join(warnings, "\n"), "people.tls.cert: "+w.path("people.pem")+" expires on") {
		t.Errorf("warnings: %v", warnings)
	}
	// One that has expired is a warning, and the server starts with it all the same: only browsers use it.
	issue(-1)
	problems, warnings := Check(w.cfg, w.files(), w.clock())
	if len(problems) != 0 || !strings.Contains(strings.Join(warnings, "\n"), "people.tls.cert: "+w.path("people.pem")+": it expired on") {
		t.Errorf("problems: %v; warnings: %v", problems, warnings)
	}
	if _, err := New(w.cfg, w.machine(), w.clock, testLog(w)); err != nil {
		t.Errorf("an expired people.tls: %v", err)
	}
	w.expectLog(`level=ERROR msg="people.tls.cert: it expired on`)
	// The page's address at another port than people.listen's is a warning: a proxy in front may have it there. On this machine alone
	// there has to be one.
	issue(10)
	for _, c := range []struct{ listen, url, want string }{
		{":9443", "https://upkeep.example.com", "people.sign_in.url's port is 443, and the Upkeep server has the web interface on 9443"},
		{"192.0.2.10:9443", "https://upkeep.example.com:8444", "people.sign_in.url's port is 8444, and the Upkeep server has the web interface on 9443"},
		{":9443", "https://upkeep.example.com:9443", ""},
		{":443", "https://upkeep.example.com", ""},
		{"127.0.0.1:9443", "https://upkeep.example.com", ""},
		{"[::1]:9443", "https://upkeep.example.com", ""},
	} {
		w.cfg.People.Listen, w.cfg.People.SignIn.URL = c.listen, c.url
		_, warnings := Check(w.cfg, w.files(), w.clock())
		if got := strings.Join(warnings, "\n"); c.want == "" && strings.Contains(got, "people.sign_in.url") || !strings.Contains(got, c.want) {
			t.Errorf("%s, and the page at %s: %q, want %q", c.listen, c.url, got, c.want)
		}
	}
}

// changed gives files a time of their own: two writes within a few milliseconds may have the same, as the kernel's
// clock for files is coarse, and the server looks at the time and the size.
func changed(w *world, names ...string) {
	w.t.Helper()
	for _, n := range names {
		at := time.Now().Add(time.Duration(fileChanges.Add(1)) * time.Second)
		if err := os.Chtimes(w.path(n), time.Time{}, at); err != nil {
			w.t.Fatal(err)
		}
	}
}

var fileChanges atomic.Int64

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
