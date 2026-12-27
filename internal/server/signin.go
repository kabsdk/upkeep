package server

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// How people sign in to the page (decision 19): OIDC's authorization code flow, with PKCE, a state and a nonce. The
// provider says who somebody is and which groups they are in, and server.yaml which role those groups give. A session
// is kept in the server's memory, so a restarted server signs everybody out, and it can only look: the API refuses any
// change asked for with one (decision 46) until its person has signed in once more with a second factor (decision 51).
//
// The server keeps nothing for a sign-in on its way, so that nobody can fill its memory by starting them: the browser's
// cookie has the state, when it ends and where on the page it goes back to, under an HMAC with a key that the server
// made when it started, and the nonce and the PKCE verifier are HMACs of the state. The provider takes a code once.
const (
	sessionCookie = "__Host-upkeep"         // the session; __Host- keeps it to this host, on HTTPS, for every path
	pendingCookie = "__Host-upkeep-sign-in" // a sign-in that is on its way, which ties it to this browser
	sessionFor    = 12 * time.Hour
	pendingFor    = 10 * time.Minute
	maxSessions   = 10000
	perPerson     = 20               // sessions of one person; a 21st ends their oldest
	providerWait  = 10 * time.Second // for each request to the provider
	providerSays  = 1 << 20          // the most of an answer from the provider that the server reads
	providerAgain = 10 * time.Second // how long a discovery that failed stands before the server tries again
	atOnce        = 8                // sign-ins that ask the provider at the same time; the others wait for their turn
	maxCameBack   = 10000            // sign-ins that came back from the provider and are remembered, so that none does twice
)

// signIn keeps the sessions.
type signIn struct {
	cfg    *SignIn
	secret string
	second string          // the secret of second_factor's own client, if it has one
	tokens map[string]bool // the names of the API tokens, in lower case
	names  Store           // whose each name is
	// Whether one more line about a sign-in that did not work may go into the log, as anybody can cause those: Server.strangerSays.
	few    func() bool
	log    *slog.Logger
	now    func() time.Time
	client *http.Client // to the provider
	key    []byte       // for the HMACs of sign-ins on their way; made when the server starts

	mu       sync.Mutex
	finding  chan struct{}  // while the discovery document is read: closed when that is over
	provider *oidc.Provider // once its discovery document has been read
	failed   error          // why it could not be read, the last time
	failedAt time.Time
	sessions map[[32]byte]person  // by the SHA-256 of the cookie's value, or of what upkeepctl sends
	codes    map[[32]byte]cliCode // for upkeepctl, by their SHA-256
	back     map[string]bool      // the states of the sign-ins that came back from the provider within pendingFor, and
	order    []onTheWay           // the same, the first first

	asked uint64              // how often the provider was asked who somebody is
	roles map[string]lastRole // what it said, by its ID of them

	asking chan struct{} // has one for each sign-in that asks the provider now
}

// person is somebody signed in: by the provider's subject, which never changes, and the name that the audit log says.
type person struct {
	sub, name, role string
	made, until     time.Time
	strong          bool     // they have used a second factor in this session, so it can change things
	page            [32]byte // for a session of upkeepctl: the page's session that it is from, and ends with
}

func newSignIn(cfg *SignIn, secret, second string, log *slog.Logger, now func() time.Time) *signIn {
	key := make([]byte, 32)
	rand.Read(key)
	return &signIn{cfg: cfg, secret: secret, second: second, few: func() bool { return true }, log: log, now: now, client: &http.Client{Timeout: providerWait}, key: key,
		sessions: map[[32]byte]person{}, codes: map[[32]byte]cliCode{}, back: map[string]bool{}, roles: map[string]lastRole{}, asking: make(chan struct{}, atOnce)}
}

// first says whether a sign-in on its way comes back from the provider for the first time. Without that, somebody who is not signed
// in could have one sign-in make the server ask the provider without end. The provider takes a code once anyway.
func (in *signIn) first(o onTheWay) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.back[o.state] {
		return false
	}
	for len(in.order) > 0 && (len(in.order) >= maxCameBack || !in.now().Before(in.order[0].until)) {
		delete(in.back, in.order[0].state)
		in.order = in.order[1:]
	}
	o = onTheWay{state: strings.Clone(o.state), until: o.until} // or the whole line of cookies that it was cut from stays too
	in.back[o.state] = true
	in.order = append(in.order, o)
	return true
}

// capped asks only over HTTPS, also where a redirect leads, and reads at most providerSays of each answer, so that a provider
// cannot fill the server's memory or its log.
type capped struct{ http.RoundTripper }

func (c capped) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, fmt.Errorf("%s is not https", short(r.URL.Redacted()))
	}
	resp, err := c.RoundTripper.RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, providerSays), resp.Body}
	}
	return resp, err
}

// http is the client to the provider, with every answer capped.
func (in *signIn) http() *http.Client {
	c := *in.client
	c.Transport = capped{cmp.Or(c.Transport, http.DefaultTransport)}
	return &c
}

// discover reads the provider's discovery document the first time it is needed, so that the server starts, and serves
// agents, while the provider is down. It is read once for all who wait for it; a failure stands for providerAgain, so that visitors cannot
// make the server ask the provider again and again. The reading goes on when they leave: the client has a timeout of its own, and one
// visitor's leaving should not fail it for all.
func (in *signIn) discover(ctx context.Context) (*oidc.Provider, error) {
	in.mu.Lock()
	if in.provider != nil || in.failed != nil && in.now().Sub(in.failedAt) < providerAgain {
		defer in.mu.Unlock()
		return in.provider, in.failed
	}
	if in.finding == nil {
		in.finding = make(chan struct{})
		go in.find()
	}
	found := in.finding
	in.mu.Unlock()
	select {
	case <-found:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.provider, in.failed
}

// find reads the discovery document for discover.
func (in *signIn) find() {
	// The key set that the provider keeps uses the client of this context, and not its end.
	p, err := oidc.NewProvider(oidc.ClientContext(context.Background(), in.http()), in.cfg.Issuer)
	plain := ""
	if err == nil {
		plain = withoutTLS(p)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	close(in.finding)
	in.finding = nil
	if err != nil {
		if mis := (*oidc.IssuerMismatchError)(nil); errors.As(err, &mis) {
			err = fmt.Errorf("people.sign_in.issuer is %s, and the provider names itself %s: they must be the same, to the last slash",
				mis.Provided, short(mis.Discovered))
		} else {
			err = fmt.Errorf("its discovery document, %s/.well-known/openid-configuration, cannot be read: %s",
				strings.TrimSuffix(in.cfg.Issuer, "/"), brief(err.Error()))
		}
	} else if plain != "" {
		err = fmt.Errorf("its discovery document names %s, which is not https: the client's secret, or who somebody is, would pass in the clear. "+
			"Behind a proxy, a provider often has to be told that it is reached by https", plain)
	}
	if err != nil {
		in.failed, in.failedAt = err, in.now()
		return
	}
	in.provider, in.failed = p, nil
}

// withoutTLS is the first address that the provider's discovery document names and that is not https, if there is one: where the
// browser is sent, and where the server asks for the token, the keys and the user info.
func withoutTLS(p *oidc.Provider) string {
	var doc struct {
		Auth  string `json:"authorization_endpoint"`
		Token string `json:"token_endpoint"`
		Keys  string `json:"jwks_uri"`
		Info  string `json:"userinfo_endpoint"`
	}
	p.Claims(&doc) // it has been read as this once already
	for _, at := range []struct{ key, url string }{{"authorization_endpoint", doc.Auth}, {"token_endpoint", doc.Token}, {"jwks_uri", doc.Keys},
		{"userinfo_endpoint", doc.Info}} {
		if u, err := url.Parse(at.url); at.url != "" && (err != nil || u.Scheme != "https") {
			return at.key + " " + short(at.url)
		}
	}
	return ""
}

// look reads the provider's discovery document once when the server starts, and says in its log whether it could,
// without holding up the start.
func (in *signIn) look(ctx context.Context) {
	if _, err := in.discover(ctx); err != nil {
		in.log.Warn("nobody can sign in to the web interface for now: "+err.Error(), "issuer", in.cfg.Issuer)
		return
	}
	in.log.Info("people can sign in to the web interface with the OIDC provider "+in.cfg.Issuer, "issuer", in.cfg.Issuer)
}

// brief is at most 300 bytes of an error, on one line, for the log: a provider's answer may be long.
func brief(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > 300 {
		s = clip(s, 300) + "..."
	}
	return s
}

// oauth is the client at the provider: the sign-in's, or the one that asks for a second factor.
func (in *signIn) oauth(p *oidc.Provider, second bool) *oauth2.Config {
	c := &oauth2.Config{ClientID: in.cfg.ClientID, ClientSecret: in.secret, Endpoint: p.Endpoint(),
		RedirectURL: in.cfg.URL + "/sign-in/done", Scopes: []string{oidc.ScopeOpenID, "profile", "email", "groups"}}
	if two := in.cfg.SecondFactor; second && two.ClientID != "" {
		c.ClientID, c.ClientSecret = two.ClientID, in.second
	}
	return c
}

// twoFactors says whether an ID token's claims say that somebody used a second factor, or else what they do say. The
// config alone does not count: a provider that forgot to ask for one would then let everybody in.
func (in *signIn) twoFactors(claims map[string]any) (bool, string) {
	two := in.cfg.SecondFactor
	if two == nil {
		return false, ""
	}
	if two.ACR != "" {
		acr, _ := claims["acr"].(string)
		return acr == two.ACR, fmt.Sprintf("the ID token's acr is %q, and not %s", short(acr), two.ACR)
	}
	amr, _ := listOf(claims["amr"])
	return slices.Contains(amr, "mfa"), fmt.Sprintf("the ID token's amr is %q, without mfa", short(strings.Join(amr, " ")))
}

// pageRoute is where on the page a sign-in goes back to: a route of the page, such as /agents/app01.example.com, with a list's choices. No part
// starts with a dot, so none is . or .., which the redirect would clean away, and none is empty, as in //host.
var pageRoute = regexp.MustCompile(`^(/[A-Za-z0-9_~@:-][A-Za-z0-9._~@:-]*)*/?(\?[A-Za-z0-9._~!*'()@:%=&,+/-]*)?$`)

// goodRoute says whether to is a route of the page that a sign-in may go back to.
func goodRoute(to string) bool { return len(to) <= 1000 && pageRoute.MatchString(to) }

// mac is the HMAC of what, for the sign-in's use, as text.
func (in *signIn) mac(use, what string) string {
	h := hmac.New(sha256.New, in.key)
	h.Write([]byte(use + "\x00" + what))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// onTheWay is a sign-in on its way, as its cookie has it.
type onTheWay struct {
	state  string
	until  time.Time
	to     string
	second bool // it is to confirm a session with a second factor
}

// cookie is the value of the cookie of a sign-in on its way: state.until.to.which, and their HMAC.
func (in *signIn) cookie(o onTheWay) string {
	which := "1"
	if o.second {
		which = "2"
	}
	v := o.state + "." + strconv.FormatInt(o.until.Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString([]byte(o.to)) + "." + which
	return v + "." + in.mac("pending", v)
}

// fromCookie reads the cookie of a sign-in on its way, if the server made it.
func (in *signIn) fromCookie(v string) (onTheWay, bool) {
	i := strings.LastIndexByte(v, '.')
	if i < 0 || !hmac.Equal([]byte(v[i+1:]), []byte(in.mac("pending", v[:i]))) {
		return onTheWay{}, false
	}
	parts := strings.Split(v[:i], ".")
	if len(parts) != 4 {
		return onTheWay{}, false
	}
	until, err := strconv.ParseInt(parts[1], 10, 64)
	to, err2 := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || err2 != nil {
		return onTheWay{}, false
	}
	return onTheWay{state: parts[0], until: time.Unix(until, 0), to: string(to), second: parts[3] == "2"}, true
}

// start sends the browser to the provider. A browser that came by another name than people.sign_in.url's is sent there
// first, as its cookie has to be there when the provider sends it back. With ?second=1 it is to confirm a session with a
// second factor.
func (in *signIn) start(w http.ResponseWriter, r *http.Request) {
	to := r.URL.Query().Get("to")
	_, _, signedIn := in.session(r)
	second := r.URL.Query().Get("second") == "1" && in.cfg.SecondFactor != nil && signedIn
	if !goodRoute(to) {
		to, _, _ = strings.Cut(to, "?")
	}
	if !goodRoute(to) {
		to = "/"
	}
	// Another site can send the browser here. A provider that remembers its person would send it straight back, and the new session
	// would take the place of the one that there is, with its second factor and with upkeepctl's. So that one goes on.
	if site := r.Header.Get("Sec-Fetch-Site"); signedIn && (site == "cross-site" || site == "same-site") {
		http.Redirect(w, r, "/#"+to, http.StatusFound)
		return
	}
	if u, err := url.Parse(in.cfg.URL); err == nil && !sameHost(r.Host, u) && r.URL.Query().Get("moved") == "" {
		// Once only: a proxy in front may give another name than the browser's, and the cookie is the browser's.
		q := url.Values{"to": {to}, "moved": {"1"}}
		if r.URL.Query().Get("second") == "1" {
			q.Set("second", "1")
		}
		http.Redirect(w, r, in.cfg.URL+"/sign-in?"+q.Encode(), http.StatusFound)
		return
	}
	p, err := in.discover(r.Context())
	if r.Context().Err() != nil { // nobody is there to be told
		return
	}
	if err != nil {
		if in.few() {
			in.log.Warn("cannot sign anybody in: "+err.Error(), "issuer", in.cfg.Issuer)
		}
		say(w, http.StatusBadGateway, "Cannot sign in now", "The Upkeep server cannot use the sign-in provider "+in.cfg.Issuer+
			" now. Its log says why.")
		return
	}
	o := onTheWay{state: random(), until: in.now().Add(pendingFor), to: to, second: second}
	http.SetCookie(w, &http.Cookie{Name: pendingCookie, Value: in.cookie(o), Path: "/", MaxAge: int(pendingFor.Seconds()), Secure: true,
		HttpOnly: true, SameSite: http.SameSiteLaxMode})
	ask := []oauth2.AuthCodeOption{oidc.Nonce(in.mac("nonce", o.state)), oauth2.S256ChallengeOption(in.mac("verifier", o.state))}
	if second && in.cfg.SecondFactor.ACR != "" {
		ask = append(ask, oauth2.SetAuthURLParam("acr_values", in.cfg.SecondFactor.ACR))
	}
	http.Redirect(w, r, in.oauth(p, second).AuthCodeURL(o.state, ask...), http.StatusFound)
}

// sameHost says whether a request's Host is the URL's host, with its port or without the default one.
func sameHost(host string, u *url.URL) bool {
	want := u.Host
	if u.Port() == "" {
		want += ":443"
	}
	if !strings.Contains(strings.TrimPrefix(host, "["), ":") || strings.HasSuffix(host, "]") {
		host += ":443"
	}
	return strings.EqualFold(host, want)
}

// done is where the provider sends the browser back.
func (in *signIn) done(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	http.SetCookie(w, &http.Cookie{Name: pendingCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	title, what := "Not signed in", "The sign-in did not work: "
	refuse := func(why string, args ...any) {
		if in.few() {
			in.log.Warn("refused a sign-in: "+brief(fmt.Sprintf(why, args...)), "from", r.RemoteAddr)
		}
		say(w, http.StatusForbidden, title, what+fmt.Sprintf(why, args...)+".")
	}
	c, err := r.Cookie(pendingCookie)
	if err != nil {
		refuse("it did not start in this browser at %s, or took longer than %d minutes; open the web interface there and sign in again",
			in.cfg.URL, int(pendingFor.Minutes()))
		return
	}
	o, ok := in.fromCookie(c.Value)
	if !ok || o.state != q.Get("state") {
		refuse("it is not the one that this browser started; open the web interface at %s and sign in again", in.cfg.URL)
		return
	}
	if o.second {
		title, what = "No second factor", "Nothing was changed, and your session can still only look: "
	}
	if !in.now().Before(o.until) {
		refuse("it took longer than %d minutes; sign in again", int(pendingFor.Minutes()))
		return
	}
	if e := q.Get("error"); e != "" {
		refuse("the provider said %s", short(strings.TrimSpace(e+" "+q.Get("error_description"))))
		return
	}
	if !in.first(o) {
		refuse("it has come back from the provider once already; sign in again")
		return
	}
	select {
	case in.asking <- struct{}{}:
	case <-time.After(providerWait):
		refuse("the provider is slow to answer, or many sign in at once; try again in a moment")
		return
	case <-r.Context().Done():
		return
	}
	in.mu.Lock()
	in.asked++
	turn := in.asked // an answer that was asked for earlier, and comes later, must not undo what the provider said since
	in.mu.Unlock()
	who, err := func() (signedIn, error) {
		defer func() { <-in.asking }()
		return in.exchange(r.Context(), q.Get("code"), o)
	}()
	if err != nil && r.Context().Err() != nil {
		return
	}
	if err != nil {
		refuse("%v", err)
		return
	}
	who.name = in.nameFor(who.name, who.sub, who.role != "") // the log says by whom, and has to mean one
	was, key, signedIn := in.session(r)
	// What the provider says now goes for every session of this person: one with another role was for groups that they
	// are no longer in. It goes whatever becomes of this sign-in.
	const older = "the provider has said since that you have another role; sign in again"
	in.mu.Lock()
	if in.outdated(who.sub, who.role, turn) {
		in.mu.Unlock()
		refuse(older)
		return
	}
	others, own := in.otherRoles(who.sub, who.role, key)
	in.mu.Unlock()
	if others > 0 {
		now, sessions := "has no role", "sessions"
		if who.role != "" {
			now = "is " + article(who.role)
		}
		if others == 1 {
			sessions = "session"
		}
		in.log.Info(fmt.Sprintf("ended %d %s of %s with another role: by the provider's groups, %s now %s", others, sessions, who.name, who.name, now),
			"person", who.name, "sub", who.sub, "role", who.role, "from", r.RemoteAddr)
	}
	if who.role == "" {
		if in.few() {
			in.log.Warn(fmt.Sprintf("refused a sign-in: %s is in none of the groups that people.sign_in.roles gives a role", who.name),
				"person", who.name, "sub", who.sub, "groups", inGroups(who.groups), "from", r.RemoteAddr)
		}
		say(w, http.StatusForbidden, "No role here", "You are "+who.name+" at the sign-in provider, which says that you are in "+
			inGroups(who.groups)+". None of them gives you a role on this Upkeep server: whoever runs it can add one of them to "+
			"people.sign_in.roles in its server.yaml.")
		return
	}
	if o.second {
		if own && !who.strong {
			what = "Nothing was changed, and your session has ended, as you are " + article(who.role) + " now. Sign in again: "
		}
		switch {
		case !signedIn:
			refuse("your session ended meanwhile; sign in again")
			return
		case was.sub != who.sub:
			refuse("you signed in to the web interface as %s, and with a second factor as %s: sign out, and sign in as one of them", was.name, who.name)
			return
		case !who.strong:
			refuse("the provider did not say that you used a second factor: %s. Whoever runs the provider "+
				"has it ask for one for the client %s", who.not, in.oauth(&oidc.Provider{}, true).ClientID)
			return
		}
	}
	token := random()
	now := in.now()
	p := person{sub: who.sub, name: who.name, role: who.role, made: now, until: now.Add(sessionFor), strong: who.strong}
	in.mu.Lock()
	if in.outdated(who.sub, who.role, turn) {
		in.mu.Unlock()
		refuse(older)
		return
	}
	if _, still := in.sessions[key]; o.second && !still && !own { // its own role's end is no end: the new session has the new role
		in.mu.Unlock()
		refuse("your session ended meanwhile; sign in again")
		return
	}
	fresh := sha256.Sum256([]byte(token))
	if signedIn { // this browser has one session, with a new cookie now
		delete(in.sessions, key)
		if o.second && was.role == who.role { // the same session goes on
			in.endOf(key, &fresh)
		} else { // or upkeepctl could do what this one cannot any more
			in.endOf(key, nil)
		}
	}
	if o.second {
		p.until = was.until
	}
	ended := in.make(fresh, p)
	in.mu.Unlock()
	in.saysEnded(ended)
	with := ""
	if who.strong {
		with = ", with a second factor"
	}
	in.log.Info(fmt.Sprintf("%s signed in to the web interface, as %s%s", who.name, who.role, with), "person", who.name, "sub", who.sub, "role", who.role,
		"second_factor", who.strong, "from", r.RemoteAddr)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", MaxAge: int(p.until.Sub(now).Seconds()), Secure: true,
		HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/#"+o.to, http.StatusFound)
}

// outdated says whether the provider has given somebody another role since it was asked for this one, with in.mu held. If not, this one is the
// last that it said. What it said is kept for as long as an earlier answer may still come.
func (in *signIn) outdated(sub, role string, turn uint64) bool {
	now := in.now()
	maps.DeleteFunc(in.roles, func(_ string, r lastRole) bool { return now.Sub(r.at) > pendingFor })
	if last, ok := in.roles[sub]; ok && last.turn > turn {
		return last.role != role
	}
	in.roles[sub] = lastRole{role, turn, now}
	return false
}

// lastRole is the role that the provider's groups gave somebody the last time, and when it was asked, by a count.
type lastRole struct {
	role string
	turn uint64
	at   time.Time
}

// saysEnded logs that a new session ended an older one, if it did.
func (in *signIn) saysEnded(whose string) {
	if whose != "" {
		in.log.Info(fmt.Sprintf("ended a session of %s, the oldest: they have %d or the Upkeep server has %d", whose, perPerson, maxSessions), "person", whose)
	}
}

// inGroups is the groups that somebody is in, as words.
func inGroups(groups []string) string {
	if len(groups) == 0 {
		return "no group"
	}
	if len(groups) > 20 {
		groups = append(groups[:20:20], "…")
	}
	return "the groups " + strings.Join(groups, ", ")
}

// make keeps a new session, with in.mu held. It ends the person's oldest one if they have perPerson already, or the
// oldest of all if the server has maxSessions, and says whose it ended.
func (in *signIn) make(key [32]byte, p person) (ended string) {
	now := p.made
	maps.DeleteFunc(in.sessions, func(_ [32]byte, s person) bool { return !now.Before(s.until) })
	oldest := func(of func(person) bool) {
		var at [32]byte
		found := false
		for k, s := range in.sessions {
			if of(s) && (p.page == [32]byte{} || k != p.page) && (!found || s.made.Before(in.sessions[at].made)) {
				at, found = k, true
			}
		}
		if found {
			ended = in.sessions[at].name
			delete(in.sessions, at)
			in.endOf(at, nil) // they are no good without it, and would count as the person's
		}
	}
	mine := 0
	for _, s := range in.sessions {
		if s.sub == p.sub {
			mine++
		}
	}
	if mine >= perPerson {
		oldest(func(s person) bool { return s.sub == p.sub })
	} else if len(in.sessions) >= maxSessions {
		oldest(func(person) bool { return true })
	}
	in.sessions[key] = p
	return ended
}

// otherRoles ends the sessions that give this person another role than they have now, upkeepctl's too, and all of them
// when they have none. It says how many, and whether the session with this key was one. in.mu is held.
func (in *signIn) otherRoles(sub, role string, key [32]byte) (ended int, own bool) {
	for k, s := range in.sessions {
		if s.sub == sub && s.role != role {
			delete(in.sessions, k)
			ended++
			own = own || k == key
		}
	}
	return ended, own
}

// signedIn is who the provider says somebody is, and the role that server.yaml gives their groups, if any.
type signedIn struct {
	sub, name, role string
	groups          []string
	strong          bool   // with a second factor
	not             string // why it is not
}

// exchange takes the code for the tokens, checks the ID token, and says who it is for and the role that their groups
// give them, if any.
func (in *signIn) exchange(ctx context.Context, code string, o onTheWay) (signedIn, error) {
	state := o.state
	if code == "" {
		return signedIn{}, errors.New("the provider sent no code")
	}
	prov, err := in.discover(ctx)
	if err != nil {
		return signedIn{}, err
	}
	ctx = oidc.ClientContext(ctx, in.http())
	client := in.oauth(prov, o.second)
	tok, err := client.Exchange(ctx, code, oauth2.VerifierOption(in.mac("verifier", state)))
	if err != nil {
		if re := (*oauth2.RetrieveError)(nil); errors.As(err, &re) && re.ErrorCode != "" {
			return signedIn{}, fmt.Errorf("the provider did not take the code: %s", short(re.ErrorCode))
		}
		return signedIn{}, fmt.Errorf("the provider did not take the code: %s", brief(err.Error()))
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return signedIn{}, errors.New("the provider sent no ID token")
	}
	id, err := prov.Verifier(&oidc.Config{ClientID: client.ClientID, Now: in.now, SupportedSigningAlgs: signedWith}).Verify(ctx, raw)
	if err != nil {
		return signedIn{}, fmt.Errorf("the ID token is not good: %s", brief(err.Error()))
	}
	if !hmac.Equal([]byte(id.Nonce), []byte(in.mac("nonce", state))) {
		return signedIn{}, errors.New("the ID token is for another sign-in")
	}
	var claims map[string]any
	if err := id.Claims(&claims); err != nil {
		return signedIn{}, fmt.Errorf("the ID token's claims cannot be read: %w", err)
	}
	strong, not := in.twoFactors(claims) // by the ID token alone, which the provider signed for this sign-in
	// Some providers, such as Authelia, give only the user info endpoint the groups and the names.
	if _, ok := claims[in.cfg.GroupsClaim]; !ok || nameOf(claims) == "" {
		info, err := prov.UserInfo(ctx, oauth2.StaticTokenSource(tok))
		if err != nil {
			return signedIn{}, fmt.Errorf("the provider's user info cannot be read: %s", brief(err.Error()))
		}
		if info.Subject != id.Subject {
			return signedIn{}, errors.New("the provider's user info is for somebody else than the ID token")
		}
		more := map[string]any{}
		if err := info.Claims(&more); err != nil {
			return signedIn{}, fmt.Errorf("the provider's user info cannot be read: %w", err)
		}
		for k, v := range more {
			if _, ok := claims[k]; !ok {
				claims[k] = v
			}
		}
	}
	if !named(id.Subject, 255) || strings.ContainsFunc(id.Subject, unseen) {
		return signedIn{}, errors.New("the ID token's subject is not printable text of at most 255 bytes")
	}
	who := signedIn{sub: id.Subject, name: nameOf(claims), strong: strong, not: not}
	if who.name == "" {
		who.name = who.sub
	}
	groups, ok := listOf(claims[in.cfg.GroupsClaim])
	if !ok {
		names := slices.Sorted(maps.Keys(claims))
		for i, n := range names {
			names[i] = short(n)
		}
		return signedIn{}, fmt.Errorf("the provider says nothing of %s's groups in the claim %s, only %s; give the client %s the scope "+
			"groups at the provider, or set people.sign_in.groups_claim", who.name, in.cfg.GroupsClaim, strings.Join(names, ", "), client.ClientID)
	}
	for _, g := range groups {
		says := short(g)
		if doubtful(says) { // or it looks like one that server.yaml names, and gives no role
			says = strconv.QuoteToASCII(says)
		}
		who.groups = append(who.groups, says)
	}
	for _, r := range []struct {
		role   string
		groups []string
	}{{"admin", in.cfg.Roles.Admin}, {"operator", in.cfg.Roles.Operator}, {"viewer", in.cfg.Roles.Viewer}} {
		if slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(r.groups, g) }) {
			who.role = r.role
			break
		}
	}
	return who, nil
}

// signedWith are the algorithms that an ID token may be signed with: those with a public key, never none or a shared
// secret.
var signedWith = []string{oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384,
	oidc.PS512, oidc.EdDSA}

// nameOf is somebody's name as the audit log says it: their user name at the provider, or their email address.
func nameOf(claims map[string]any) string {
	for _, k := range []string{"preferred_username", "email"} {
		if s, ok := claims[k].(string); ok && named(s, 255) && !strings.ContainsFunc(s, unseen) {
			if s = strings.Join(strings.Fields(s), " "); s != "" { // nobody sees a space at the end, or two of them
				return short(s)
			}
		}
	}
	return ""
}

// listOf is a claim with a list of strings, or with one string.
func listOf(v any) ([]string, bool) {
	switch v := v.(type) {
	case string:
		return []string{v}, true
	case []any:
		var all []string
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return nil, false
			}
			all = append(all, s)
		}
		return all, true
	}
	return nil, false
}

// fromPage says whether a browser sent the request from the page itself, and no other site did with the person's cookie.
// The cookie is SameSite=Lax, which other sites' requests do not send with a POST or a PUT; this is the second lock. Every
// browser since 2023 says where a request comes from in Sec-Fetch-Site, and all of them say Origin with a POST or a PUT.
func (in *signIn) fromPage(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	from, err := url.Parse(r.Header.Get("Origin"))
	page, err2 := url.Parse(in.cfg.URL)
	return err == nil && err2 == nil && from.Scheme == "https" && from.Host != "" && sameHost(from.Host, page)
}

// out ends the session, unless another site asks for it.
func (in *signIn) out(w http.ResponseWriter, r *http.Request) {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		say(w, http.StatusForbidden, "Not signed out", "Another site asked for it. To sign out, use the web interface.")
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		key := sha256.Sum256([]byte(c.Value))
		in.mu.Lock()
		p, ok := in.good(key)
		if ok = ok && p.page == [32]byte{}; ok {
			delete(in.sessions, key)
			in.endOf(key, nil)
		}
		in.mu.Unlock()
		if ok {
			in.log.Info(p.name+" signed out of the web interface", "person", p.name, "sub", p.sub, "from", r.RemoteAddr)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// session is who the request's session cookie is for, if it has one that is good, and the session's key.
func (in *signIn) session(r *http.Request) (person, [32]byte, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return person{}, [32]byte{}, false
	}
	key := sha256.Sum256([]byte(c.Value))
	p, ok := in.still(key)
	return p, key, ok && p.page == [32]byte{} // what upkeepctl has is not a cookie
}

// still is who the session with this key is for, while it is good.
func (in *signIn) still(key [32]byte) (person, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.good(key)
}

// good is still, with in.mu held. A session of upkeepctl is only as good as the page's session that it is from.
func (in *signIn) good(key [32]byte) (person, bool) {
	p, ok := in.sessions[key]
	if ok && in.now().Before(p.until) {
		if p.page == [32]byte{} {
			return p, true
		}
		if from, still := in.sessions[p.page]; still && in.now().Before(from.until) {
			return p, true
		}
	}
	delete(in.sessions, key)
	return person{}, false
}

// random is 32 random bytes, as text for a URL or a cookie.
func random() string {
	b := make([]byte, 32)
	rand.Read(b) // it never fails: it crashes the program first
	return base64.RawURLEncoding.EncodeToString(b)
}

//go:embed page/said.html
var saidHTML string

var said = template.Must(template.New("said").Parse(saidHTML))

// say answers with a short page that says what happened, for what the browser itself shows.
func say(w http.ResponseWriter, code int, title, text string) {
	pageHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	said.Execute(w, map[string]string{"Title": title, "Text": text})
}
