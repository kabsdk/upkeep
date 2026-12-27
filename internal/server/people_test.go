package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// provider is an OIDC provider for the tests: it says yes to whoever the test says, as it says.
type provider struct {
	t   *testing.T
	srv *httptest.Server
	key *ecdsa.PrivateKey

	mu    sync.Mutex
	codes map[string]grant // what each code it gave out is for
	// What the next ID token and user info say; a test changes them.
	idClaims, infoClaims map[string]any
	token                func(claims map[string]any) string // makes the ID token, if a test wants another than p.sign's
}

type grant struct{ nonce, challenge string }

func newProvider(t *testing.T) *provider {
	p := &provider{t: t, key: must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader)), codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		u := p.srv.URL
		json.NewEncoder(w).Encode(map[string]any{"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token",
			"jwks_uri": u + "/jwks", "userinfo_endpoint": u + "/userinfo", "id_token_signing_alg_values_supported": []string{"ES256"}})
	})
	// Whoever comes is signed in at once, as somebody who has signed in at the provider before is.
	mux.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := "c" + random()[:12]
		p.mu.Lock()
		p.codes[code] = grant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
		p.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if want := map[string]string{"upkeep": "s3cret", "upkeep-changes": "s3cret-too"}[id]; want == "" || secret != want {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		r.ParseForm()
		p.mu.Lock()
		g, ok := p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		claims := map[string]any{}
		for k, v := range p.idClaims {
			claims[k] = v
		}
		token := p.token
		p.mu.Unlock()
		if token == nil {
			token = p.sign
		}
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		if _, set := claims["nonce"]; !set {
			claims["nonce"] = g.nonce
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + r.Form.Get("code"), "token_type": "Bearer", "expires_in": 300,
			"id_token": token(claims)})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer at-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(p.infoClaims)
	})
	p.srv = httptest.NewTLSServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *provider) sign(claims map[string]any) string {
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: p.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		p.t.Fatal(err)
	}
	raw, err := jwt.Signed(s).Claims(claims).Serialize()
	if err != nil {
		p.t.Fatal(err)
	}
	return raw
}

// says sets what the next ID token says, by the world's clock, and what the user info says.
func (p *provider) says(w *world, id, info map[string]any) {
	now := w.clock()
	claims := map[string]any{"iss": p.srv.URL, "sub": "u-1", "aud": "upkeep", "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()}
	for k, v := range id {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idClaims, p.infoClaims = claims, info
}

// people is a server with its people port and a provider to sign in with.
type people struct {
	*world
	p    *provider
	base string
	c    *http.Client
	to   string // where on the page a sign-in goes back to
}

func newPeople(t *testing.T, agents ...string) *people {
	w := newWorld(t, agents...)
	p := newProvider(t)
	w.write("sign-in.secret", []byte("s3cret\n"))
	w.cfg.People = &People{Listen: "127.0.0.1:0", Tokens: []Token{{Name: "ci", Role: "operator", SHA256: hexSum("op-token-of-at-least-32-characters"), Expires: "2999-01-01"},
		{Name: "graphs", Role: "viewer", SHA256: hexSum("viewer-token-of-at-least-32-characters"), Expires: "2999-01-01"}},
		SignIn: &SignIn{Issuer: p.srv.URL, ClientID: "upkeep", ClientSecretFile: w.path("sign-in.secret"), URL: "https://upkeep.example.com",
			GroupsClaim: "groups", Roles: Roles{Viewer: []string{"staff"}, Operator: []string{"ops"}}}}
	srv, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		t.Fatal(err)
	}
	srv.in.client = p.srv.Client()
	w.srv = srv
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- srv.ServePeople(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	pool := x509.NewCertPool()
	pool.AddCert(must(w.own.Certificate()).Leaf)
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: serverName}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &people{world: w, p: p, base: "https://" + l.Addr().String(), c: c, to: "/agents/a.example.com"}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func testLog(w *world) *slog.Logger { return slog.New(slog.NewTextHandler(w.logs, nil)) }

func hexSum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// get asks for path with these cookies, and says what came.
func (pp *people) get(method, path, token string, cookies ...*http.Cookie) (*http.Response, string) {
	pp.t.Helper()
	req, _ := http.NewRequest(method, pp.base+path, nil)
	req.Host = "upkeep.example.com" // as people.sign_in.url says, as a browser has it
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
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
	return resp, html.UnescapeString(string(b)) // the pages' text, as a browser shows it
}

func cookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// signIn goes through a sign-in as a browser does, with what the provider says, and gives what the server answered at
// its end. change may change the request that comes back from the provider.
func (pp *people) signIn(id, info map[string]any, change func(q url.Values, c *http.Cookie)) (*http.Response, string) {
	pp.t.Helper()
	return pp.signInAs("upkeep", "", id, info, change)
}

// signInAs is signIn with the client that the provider is asked for, and with the session that the browser has already;
// with one, it is to confirm with a second factor.
func (pp *people) signInAs(client, second string, id, info map[string]any, change func(q url.Values, c *http.Cookie), had ...*http.Cookie) (*http.Response, string) {
	pp.t.Helper()
	pp.p.says(pp.world, id, info)
	resp, body := pp.get("GET", "/sign-in?to="+url.QueryEscape(pp.to)+second, "", had...)
	if resp.StatusCode != http.StatusFound {
		pp.t.Fatalf("sign-in: %d %s", resp.StatusCode, body)
	}
	to, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(to.String(), pp.p.srv.URL+"/auth?") {
		pp.t.Fatalf("sent to %s", resp.Header.Get("Location"))
	}
	q := to.Query()
	if q.Get("redirect_uri") != "https://upkeep.example.com/sign-in/done" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != client ||
		!strings.Contains(q.Get("scope"), "openid") || q.Get("nonce") == "" || q.Get("state") == "" {
		pp.t.Fatalf("the provider is asked %v", q)
	}
	pending := cookie(resp, pendingCookie)
	if pending == nil || !pending.Secure || !pending.HttpOnly || pending.SameSite != http.SameSiteLaxMode || pending.Path != "/" {
		pp.t.Fatalf("the cookie of the sign-in: %+v", pending)
	}
	code := "c" + q.Get("state")[:8]
	pp.p.mu.Lock()
	pp.p.codes[code] = grant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
	pp.p.mu.Unlock()
	back := url.Values{"code": {code}, "state": {q.Get("state")}}
	if change != nil {
		change(back, pending)
	}
	return pp.get("GET", "/sign-in/done?"+back.Encode(), "", append([]*http.Cookie{pending}, had...)...)
}

// Behind a proxy that gives the server another name than the browser's, a second factor is still asked for as one, after
// the one redirect to the page's own address.
func TestSecondFactorBehindProxy(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	resp, _ := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}, nil, nil)
	at := "/sign-in?second=1&to=/agents"
	for range 2 {
		req, _ := http.NewRequest("GET", pp.base+at, nil)
		req.Host = "upkeep01.internal"
		req.AddCookie(cookie(resp, sessionCookie))
		r, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		u, _ := url.Parse(r.Header.Get("Location"))
		if at = u.RequestURI(); u.Path == "/auth" {
			if id := u.Query().Get("client_id"); id != "upkeep-changes" {
				t.Errorf("the provider is asked by %s", id)
			}
			return
		}
	}
	t.Errorf("sent to %s", at)
}

// Somebody with an API token's name is told apart from it, everywhere that says by whom.
func TestSignInWithTokensName(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	resp, _ := pp.signIn(map[string]any{"preferred_username": "ci", "groups": []string{"ops"}}, nil, nil)
	if _, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie)); !strings.Contains(body, `"name":"ci (signed in)"`) {
		t.Errorf("me: %s", body)
	}
}

// change asks for a change as the page does, from origin.
func (pp *people) change(origin, site string, s *http.Cookie) (int, string) {
	pp.t.Helper()
	req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/jobs/patch/run", strings.NewReader(`{"reason":"a test"}`))
	req.Host = "upkeep.example.com"
	req.AddCookie(s)
	for k, v := range map[string]string{"Origin": origin, "Sec-Fetch-Site": site} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := pp.c.Do(req)
	if err != nil {
		pp.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A session changes something only after a second factor, which the provider says there was, and only from the page.
func TestSecondFactor(t *testing.T) {
	const page = "https://upkeep.example.com"
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	kabs := func(more map[string]any) map[string]any {
		c := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
		maps.Copy(c, more)
		return c
	}
	two := map[string]any{"aud": "upkeep-changes", "amr": []string{"pwd", "otp", "mfa"}}
	resp, _ := pp.signIn(kabs(map[string]any{"amr": []string{"pwd"}}), nil, nil)
	s := cookie(resp, sessionCookie)
	if code, body := pp.change(page, "same-origin", s); code != http.StatusForbidden || !strings.Contains(body, `"second_factor":true`) {
		t.Fatalf("a change before the second factor: %d %s", code, body)
	}
	if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"changes":false`) || !strings.Contains(body, `"second_factor":true`) {
		t.Errorf("me: %s", body)
	}
	pp.wait(time.Hour)
	// The provider did not ask for one, another person confirms, or nobody is signed in any more: nothing changes.
	refused := func(what, want string, id map[string]any, had ...*http.Cookie) {
		t.Helper()
		if resp, body := pp.signInAs("upkeep-changes", "&second=1", id, nil, nil, had...); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, want) || cookie(resp, sessionCookie) != nil {
			t.Errorf("%s: %d %s", what, resp.StatusCode, body)
		}
		if code, _ := pp.change(page, "same-origin", s); code != http.StatusForbidden {
			t.Errorf("%s: a change after it: %d", what, code)
		}
	}
	refused("only a password", `amr is "pwd", without mfa`, kabs(map[string]any{"aud": "upkeep-changes", "amr": []string{"pwd"}}), s)
	refused("no amr", "without mfa", kabs(map[string]any{"aud": "upkeep-changes"}), s)
	refused("somebody else", "you signed in to the web interface as kabs, and with a second factor as eve", map[string]any{"sub": "u-2", "preferred_username": "eve",
		"groups": []string{"ops"}, "aud": "upkeep-changes", "amr": []string{"mfa"}}, s)
	refused("the first client's token", "ID token is not good", kabs(map[string]any{"amr": []string{"mfa"}}), s)
	// With a second factor it is the same session with a new cookie, and it ends when it would have.
	resp, body := pp.signInAs("upkeep-changes", "&second=1", kabs(two), nil, nil, s)
	strong := cookie(resp, sessionCookie)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/#/agents/a.example.com" || strong == nil || strong.MaxAge != int((sessionFor-time.Hour).Seconds()) {
		t.Fatalf("with a second factor: %d %+v %s", resp.StatusCode, strong, body)
	}
	pp.expectLog(`msg="kabs signed in to the web interface, as operator, with a second factor"`)
	if resp, _ := pp.get("GET", "/api/v1/me", "", s); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the old cookie still works: %d", resp.StatusCode)
	}
	if _, body := pp.get("GET", "/api/v1/me", "", strong); !strings.Contains(body, `"changes":true`) || !strings.Contains(body, `"second_factor":false`) {
		t.Errorf("me: %s", body)
	}
	if code, body := pp.change(page, "same-origin", strong); code != http.StatusServiceUnavailable { // a is not connected: it was asked
		t.Errorf("a change: %d %s", code, body)
	}
	if code, body := pp.change(page, "", strong); code != http.StatusServiceUnavailable { // a browser without Sec-Fetch-Site
		t.Errorf("a change from an older browser: %d %s", code, body)
	}
	for _, x := range [][2]string{{"https://evil.example.com", "cross-site"}, {"https://evil.example.com", ""}, {page, "same-site"}, {"", "same-origin"},
		{"null", ""}, {"http://upkeep.example.com", ""}, {"https://upkeep.example.com:8443", ""}} {
		if code, body := pp.change(x[0], x[1], strong); code != http.StatusForbidden || !strings.Contains(body, "does not come from the web interface") {
			t.Errorf("a change from %q, %q: %d %s", x[0], x[1], code, body)
		}
	}
	pp.expectLog(`msg="kabs asks for POST /api/v1/agents/a.example.com/jobs/patch/run" person=kabs sub=`)
	pp.wait(sessionFor - time.Hour)
	if code, _ := pp.change(page, "same-origin", strong); code != http.StatusUnauthorized {
		t.Errorf("after its end: %d", code)
	}
	// A viewer stays one, and ?second=1 without a session is a plain sign-in.
	resp, _ = pp.signInAs("upkeep", "&second=1", map[string]any{"preferred_username": "bo", "groups": []string{"staff"}, "amr": []string{"mfa"}}, nil, nil)
	if code, body := pp.change(page, "same-origin", cookie(resp, sessionCookie)); code != http.StatusForbidden || !strings.Contains(body, "bo is a viewer") {
		t.Errorf("a viewer's change: %d %s", code, body)
	}
}

// A provider that goes by acr: the server asks for it, and takes nothing else.
func TestSecondFactorByACR(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor = &SecondFactor{ACR: "gold"}
	id := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "acr": "silver", "amr": []string{"mfa"}}
	resp, _ := pp.signIn(id, nil, nil)
	s := cookie(resp, sessionCookie)
	if resp, _ := pp.get("GET", "/sign-in?second=1", "", s); !strings.Contains(resp.Header.Get("Location"), "acr_values=gold") {
		t.Errorf("sent to %s", resp.Header.Get("Location"))
	}
	if resp, body := pp.signInAs("upkeep", "&second=1", id, nil, nil, s); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, `acr is "silver", and not gold`) {
		t.Errorf("silver: %d %s", resp.StatusCode, body)
	}
	id["acr"] = "gold"
	resp, _ = pp.signInAs("upkeep", "&second=1", id, nil, nil, s)
	if _, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie)); !strings.Contains(body, `"changes":true`) {
		t.Errorf("gold: %s", body)
	}
}

func TestSignIn(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"ops", "other"}}, nil, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/#/agents/a.example.com" {
		t.Fatalf("%d %s %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	s := cookie(resp, sessionCookie)
	if s == nil || !s.Secure || !s.HttpOnly || s.SameSite != http.SameSiteLaxMode || s.Path != "/" || s.MaxAge != int(sessionFor.Seconds()) || len(s.Value) < 40 {
		t.Fatalf("the session's cookie: %+v", s)
	}
	pp.expectLog(`msg="kabs signed in to the web interface, as operator"`)
	if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"name":"kabs"`) || !strings.Contains(body, `"role":"operator"`) ||
		!strings.Contains(body, `"via":"sign-in"`) || !strings.Contains(body, `"changes":false`) {
		t.Errorf("me: %s", body)
	}
	if resp, body := pp.get("GET", "/api/v1/agents", "", s); resp.StatusCode != 200 || !strings.Contains(body, `"name":"a.example.com"`) {
		t.Errorf("agents: %d %s", resp.StatusCode, body)
	}
	// A session can only look, whatever the role.
	if code, body := pp.change("https://upkeep.example.com", "same-origin", s); code != http.StatusForbidden || !strings.Contains(body, "whoever is signed in can only look") {
		t.Errorf("a change from the page: %d %s", code, body)
	}
	if resp, _ := pp.get("POST", "/api/v1/schedules/x/pause", "", s); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a pause from the page: %d", resp.StatusCode)
	}
	// A token counts on its own: a wrong one is not made good by a session.
	if resp, _ := pp.get("GET", "/api/v1/agents", "wrong", s); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a wrong token with a session: %d", resp.StatusCode)
	}
	if _, body := pp.get("GET", "/api/v1/me", "op-token-of-at-least-32-characters"); !strings.Contains(body, `"via":"token"`) || !strings.Contains(body, `"changes":true`) {
		t.Errorf("me with a token: %s", body)
	}
	// It ends after sessionFor, and when its holder signs out.
	pp.wait(sessionFor - time.Minute)
	if resp, _ := pp.get("GET", "/api/v1/me", "", s); resp.StatusCode != 200 {
		t.Errorf("before its end: %d", resp.StatusCode)
	}
	pp.wait(2 * time.Minute)
	if resp, _ := pp.get("GET", "/api/v1/me", "", s); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("after its end: %d", resp.StatusCode)
	}
	resp, _ = pp.signIn(map[string]any{"preferred_username": "kabs", "groups": "staff"}, nil, nil)
	s = cookie(resp, sessionCookie)
	if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"role":"viewer"`) {
		t.Errorf("one group as a string: %s", body)
	}
	other, _ := http.NewRequest("POST", pp.base+"/sign-out", nil)
	other.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err := pp.c.Do(other); err != nil || resp.StatusCode != http.StatusForbidden || cookie(resp, sessionCookie) != nil {
		t.Errorf("another site signs somebody out: %v %v", resp, err)
	}
	if resp, _ := pp.get("POST", "/sign-out", "", s); resp.StatusCode != http.StatusSeeOther || cookie(resp, sessionCookie) == nil || cookie(resp, sessionCookie).MaxAge >= 0 {
		t.Errorf("sign out: %d", resp.StatusCode)
	}
	pp.expectLog(`msg="kabs signed out of the web interface"`)
	if resp, _ := pp.get("GET", "/api/v1/me", "", s); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("after signing out: %d", resp.StatusCode)
	}
}

// Somebody whose ID token has no groups or names, as Authelia gives them: the user info has them.
func TestSignInUserInfo(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	resp, body := pp.signIn(nil, map[string]any{"sub": "u-1", "preferred_username": "kabs", "groups": []string{"staff"}}, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if _, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie)); !strings.Contains(body, `"name":"kabs"`) || !strings.Contains(body, `"role":"viewer"`) {
		t.Errorf("me: %s", body)
	}
	// User info for somebody else does not count.
	resp, body = pp.signIn(nil, map[string]any{"sub": "u-2", "preferred_username": "eve", "groups": []string{"ops"}}, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "for somebody else") || cookie(resp, sessionCookie) != nil {
		t.Errorf("user info of another: %d %s", resp.StatusCode, body)
	}
}

func TestSignInRefused(t *testing.T) {
	good := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
	for _, c := range []struct {
		name   string
		id     map[string]any
		change func(q url.Values, c *http.Cookie)
		says   string
	}{
		{"another state", good, func(q url.Values, _ *http.Cookie) { q.Set("state", "x") }, "is not the one that this browser started; open the web interface at https://upkeep.example.com"},
		{"a cookie it did not make", good, func(_ url.Values, c *http.Cookie) { c.Value = "x" }, "is not the one that this browser started"},
		{"a cookie with another place to go back to", good, func(_ url.Values, c *http.Cookie) {
			i := strings.LastIndexByte(c.Value, '.')
			parts := strings.Split(c.Value[:i], ".")
			c.Value = parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString([]byte("/groups")) + c.Value[i:]
		}, "is not the one that this browser started"},
		{"no cookie", good, func(_ url.Values, c *http.Cookie) { c.Name = "other" }, "it did not start in this browser at https://upkeep.example.com, or took longer than 10 minutes"},
		{"the provider says no", good, func(q url.Values, _ *http.Cookie) { q.Del("code"); q.Set("error", "access_denied") }, "the provider said access_denied"},
		{"a code it did not give", good, func(q url.Values, _ *http.Cookie) { q.Set("code", "forged") }, "did not take the code"},
		{"another nonce", map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "nonce": "old"}, nil, "for another sign-in"},
		{"for another client", map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "aud": "grafana"}, nil, "the ID token is not good"},
		{"from another issuer", map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "iss": "https://evil.example.com"}, nil, "the ID token is not good"},
		{"expired", map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "exp": int64(1797508740)}, nil, "the ID token is not good"},
		{"in no group with a role", map[string]any{"preferred_username": "kabs", "groups": []string{"/ops", "Staff"}}, nil,
			"which says that you are in the groups /ops, Staff. None of them gives you a role"},
		{"no groups at all", map[string]any{"preferred_username": "kabs", "groups": 7}, nil,
			"says nothing of kabs's groups in the claim groups, only aud, exp, groups, iat, iss, nonce, preferred_username, sub; give the client upkeep the scope groups"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			resp, body := pp.signIn(c.id, map[string]any{"sub": "u-1"}, c.change)
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, c.says) || cookie(resp, sessionCookie) != nil {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
				t.Errorf("headers: %v", resp.Header)
			}
			pp.expectLog(`msg="refused a sign-in: `)
		})
	}
	// The way back works once: the second is refused.
	pp := newPeople(t, "a.example.com")
	var again url.Values
	var c *http.Cookie
	resp, _ := pp.signIn(good, nil, func(q url.Values, pending *http.Cookie) {
		again, c = url.Values{}, pending
		for k, v := range q {
			again[k] = v
		}
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatal(resp.StatusCode)
	}
	if resp, body := pp.get("GET", "/sign-in/done?"+again.Encode(), "", c); resp.StatusCode != http.StatusForbidden {
		t.Errorf("twice: %d %s", resp.StatusCode, body)
	}
	// A sign-in that took too long.
	resp, body := pp.signIn(good, nil, func(url.Values, *http.Cookie) { pp.wait(pendingFor + time.Second) })
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "took longer than") {
		t.Errorf("too late: %d %s", resp.StatusCode, body)
	}
}

// The page, its files and their headers; and without people.sign_in, nobody can sign in.
func TestPage(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	for path, kind := range map[string]string{"/": "text/html", "/page.js": "text/javascript", "/page.css": "text/css",
		"/manrope.woff2": "font/woff2", "/manrope-LICENSE.txt": "text/plain"} {
		resp, body := pp.get("GET", path, "")
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), kind) || len(body) < 100 {
			t.Errorf("%s: %d %s", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "font-src 'self'") || strings.Contains(csp, "unsafe") || !strings.Contains(csp, "frame-ancestors 'none'") ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", path, resp.Header)
		}
	}
	if resp, _ := pp.get("GET", "/other", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("another path: %d", resp.StatusCode)
	}
	if resp, _ := pp.get("GET", "/", ""); resp.Header.Get("Strict-Transport-Security") != "" {
		t.Errorf("HSTS, which would hold for every port of the name, for whoever opened the page: %v", resp.Header)
	}
	// A browser that has not signed in is not in the log; a session that is not good is. The page hears that it can sign in.
	if resp, body := pp.get("GET", "/api/v1/me", ""); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, `"sign_in":true`) {
		t.Errorf("me: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(pp.logs.String(), "refused a request") {
		t.Errorf("logged: %s", pp.logs)
	}
	pp.get("GET", "/api/v1/me", "", &http.Cookie{Name: sessionCookie, Value: "forged"})
	pp.expectLog(`msg="the people port refused a request from 127.0.0.1:`)
	pp.expectLog(`: not signed in`)

	w := newWorld(t, "a.example.com")
	w.cfg.People = &People{Listen: "127.0.0.1:0"}
	srv, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	srv.handlePage(mux)
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/sign-in", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "no\npeople.sign_in") && !strings.Contains(rec.Body.String(), "people.sign_in") {
		t.Errorf("without sign-in: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `href="/page.css"`) {
		t.Errorf("a relative address in said.html, which is served under /sign-in/ too: %s", rec.Body)
	}
	// Without a sign-in, the page hears that nobody can, and a request without a token is in the log, as before the page.
	rec = httptest.NewRecorder()
	srv.allow("viewer", srv.apiMe)(rec, httptest.NewRequest("GET", "/api/v1/me", nil))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"sign_in":false`) {
		t.Errorf("without sign-in: %d %s", rec.Code, rec.Body)
	}
	w.expectLog(`msg="the people port refused a request from 192.0.2.1:1234: no API token`)
}

// The list of agents says what each runs and ran last; the groups are as their members say.
func TestAgentsAndGroups(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com", "c.example.com")
	at := pp.clock().UnixMilli()
	ev := func(n int, text, result string) *upkeepv1.RunMsg {
		return &upkeepv1.RunMsg{AtUnixMs: at + int64(n), Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: text, Result: result}}}
	}
	for _, x := range []struct {
		agent, run string
		msgs       []*upkeepv1.RunMsg
	}{
		{"a.example.com", "patch-1", []*upkeepv1.RunMsg{ev(0, "started", ""), ev(1, "failed", "failed")}},
		{"a.example.com", "find-updates-4", []*upkeepv1.RunMsg{ev(2, "started", ""), ev(3, "done", "succeeded")}}, // does not hide the failure
		{"a.example.com", "patch-5", []*upkeepv1.RunMsg{ev(3, "started", ""), ev(3, "aborted", "aborted")}},       // is not a pass
		{"a.example.com", "patch-2", []*upkeepv1.RunMsg{ev(4, "started", "")}},
		{"b.example.com", "patch-7", []*upkeepv1.RunMsg{ev(0, "started", ""), ev(1, "failed", "failed")}},
		{"b.example.com", "patch-8", []*upkeepv1.RunMsg{ev(2, "started", ""), ev(3, "done", "succeeded")}}, // passes: the failure goes
		{"b.example.com", "find-updates-9", []*upkeepv1.RunMsg{ev(4, "started", ""), ev(5, "done", "nothing to do")}},
		{"c.example.com", "patch-2", []*upkeepv1.RunMsg{ev(-2, "started", ""), ev(-1, "failed", "failed")}},
		{"c.example.com", "patch-3", []*upkeepv1.RunMsg{ev(0, "started", ""), ev(1, "done", "reboot pending")}}, // it got past the failure
		{"c.example.com", "reboot-1", []*upkeepv1.RunMsg{ev(2, "started", ""), ev(3, "aborted", "aborted")}},    // the newest of all
	} {
		if _, err := pp.srv.store.Add(x.agent, x.run, 1, x.msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	pp.srv.mu.Lock()
	pp.srv.configs["a.example.com"] = &AgentConfig{Group: "lb", Members: []string{"a.example.com", "b.example.com"}, Version: "1.2"}
	pp.srv.configs["b.example.com"] = &AgentConfig{Group: "lb", Members: []string{"a.example.com", "b.example.com"}}
	pp.srv.sessions["a.example.com"] = &session{name: "a.example.com"}
	pp.srv.gone["b.example.com"] = went{at: pp.clock().Add(-time.Hour)}
	pp.srv.mu.Unlock()
	var got struct{ Agents []AgentInfo }
	_, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
	if err := json.Unmarshal([]byte(body), &got); err != nil || len(got.Agents) != 3 {
		t.Fatalf("%v %s", err, body)
	}
	a, b, c := got.Agents[0], got.Agents[1], got.Agents[2]
	if a.Status != "running" || a.Running == nil || a.Running.Run != "patch-2" || a.Last == nil || a.Last.Run != "patch-1" || a.Last.Result != "failed" ||
		a.Last.Job != "patch" || a.Group != "lb" || a.Version != "1.2" {
		t.Errorf("a: %+v", a)
	}
	if b.Status != "lost" || b.Running != nil || b.Last == nil || b.Last.Run != "find-updates-9" || b.LostSince != pp.clock().Add(-time.Hour).UnixMilli() {
		t.Errorf("b: %+v", b)
	}
	if c.Status != "lost" || c.Last == nil || c.Last.Run != "reboot-1" || c.Last.Job != "reboot" || c.Group != "" || c.LostSince != pp.srv.started.UnixMilli() {
		t.Errorf("c: %+v", c)
	}
	if _, body := pp.get("GET", "/api/v1/groups", "op-token-of-at-least-32-characters"); body != `{"groups":[{"name":"lb","members":["a.example.com","b.example.com"]}]}`+"\n" {
		t.Errorf("groups that agree: %s", body)
	}
}

// When the members' configs do not agree, every member is named with what its config says: most of them make the
// group's members, and one that a config names and that says it is in no group counts.
func TestGroupsDiffer(t *testing.T) {
	agents := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"}
	abc := []string{"a.example.com", "b.example.com", "c.example.com"}
	cba := []string{"c.example.com", "b.example.com", "a.example.com"}
	for _, c := range []struct {
		name string
		said map[string]*AgentConfig
		want string
	}{
		{"the first is the odd one", map[string]*AgentConfig{"a.example.com": {Group: "g", Members: cba}, "b.example.com": {Group: "g", Members: abc},
			"c.example.com": {Group: "g", Members: abc}},
			`[{"name":"g","members":["a.example.com","b.example.com","c.example.com"],"differ":[` +
				`{"agent":"a.example.com","group":"g","members":["c.example.com","b.example.com","a.example.com"]},` +
				`{"agent":"b.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]},` +
				`{"agent":"c.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]}]}]`},
		{"a member in no group", map[string]*AgentConfig{"a.example.com": {Group: "g", Members: abc}, "b.example.com": {Group: "g", Members: abc},
			"c.example.com": {}, "d.example.com": {Group: "h", Members: []string{"d.example.com"}}},
			`[{"name":"g","members":["a.example.com","b.example.com","c.example.com"],"differ":[` +
				`{"agent":"a.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]},` +
				`{"agent":"b.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]},` +
				`{"agent":"c.example.com"}]},{"name":"h","members":["d.example.com"]}]`},
		{"a member that has not said", map[string]*AgentConfig{"a.example.com": {Group: "g", Members: abc}, "b.example.com": {Group: "g", Members: abc}},
			`[{"name":"g","members":["a.example.com","b.example.com","c.example.com"]}]`},
		{"their checks differ", map[string]*AgentConfig{"a.example.com": {Group: "g", Members: abc}, "b.example.com": {Group: "g", Members: abc, PeerCheck: []string{"/up {peer}"}},
			"c.example.com": {Group: "g", Members: abc, File: "jobs: {}"}}, // an older agent, which says nothing of them, is not the odd one
			`[{"name":"g","members":["a.example.com","b.example.com","c.example.com"],"differ":[` +
				`{"agent":"a.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]},` +
				`{"agent":"b.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"],"peer_check":["/up {peer}"]},` +
				`{"agent":"c.example.com","group":"g","members":["a.example.com","b.example.com","c.example.com"]}]}]`},
		{"an older agent says nothing of its checks", map[string]*AgentConfig{"a.example.com": {Group: "g", Members: abc}, "b.example.com": {Group: "g", Members: abc, PeerCheck: []string{"/up {peer}"}}},
			`[{"name":"g","members":["a.example.com","b.example.com","c.example.com"]}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _ := json.Marshal(groupsOf(agents, c.said))
			if string(got) != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// The client's secret is read as the server's key is, and has to be one line.
func TestSignInSecret(t *testing.T) {
	for _, c := range []struct {
		name  string
		write func(w *world)
		says  string
	}{
		{"missing", func(*world) {}, "people.sign_in.client_secret_file: "},
		{"others may read it", func(w *world) {
			w.write("sign-in.secret", []byte("s3cret\n"))
			if err := os.Chmod(w.path("sign-in.secret"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "people.sign_in.client_secret_file: "},
		{"empty", func(w *world) { w.write("sign-in.secret", []byte("\n")) }, "it is not the client's secret on one line"},
		{"two lines", func(w *world) { w.write("sign-in.secret", []byte("a\nb\n")) }, "it is not the client's secret on one line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a.example.com")
			w.cfg.People = &People{Listen: "127.0.0.1:0", SignIn: &SignIn{Issuer: "https://auth.example.com", ClientID: "upkeep",
				ClientSecretFile: w.path("sign-in.secret"), URL: "https://upkeep.example.com", GroupsClaim: "groups", Roles: Roles{Viewer: []string{"staff"}}}}
			c.write(w)
			_, err := New(w.cfg, w.machine(), w.clock, testLog(w))
			if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("%v", err)
			}
		})
	}
}
