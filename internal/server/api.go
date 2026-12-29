package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/setup"
	"github.com/kabsdk/upkeep/internal/text"
	"github.com/kabsdk/upkeep/internal/version"
)

// The people port (decision 19): HTTPS with the server's certificate, never a client certificate, an API token for
// each program that uses it, and the page, which people sign in to with OIDC (signin.go). A session of the page changes
// something only after a second factor (decision 51). The API is JSON:
//
//	GET  /api/v1/me                                       who asks, with which role, and whether they may change anything
//	GET  /api/v1/agents                                   the agents: connected or not, group, what runs now, the last run
//	GET  /api/v1/groups                                   the groups, with their members, as the agents say
//	GET  /api/v1/runs                                     the runs of every agent, the latest first, or those with one ?number=
//	GET  /api/v1/find                                     the latest runs with the text ?q= in their output
//	GET  /api/v1/facts                                    the latest facts of every agent's jobs, to find agents by them
//	GET  /api/v1/agents/{agent}/facts                     the latest facts of an agent's jobs, each with the run that reported it
//	GET  /api/v1/agents/{agent}/jobs/{job}/facts/{key}    what the runs of a job reported as one fact, the latest first
//	GET  /api/v1/agents/{agent}/runs/{run}                a run, and the ones of its job right before it and after it
//	GET  /api/v1/agents/{agent}/runs/{run}/facts          a run's facts, by the step that reported them
//	GET  /api/v1/activity                                 what happened, the latest first: all, or of one ?kind= or ?agent=,
//	                                                      or what ended with a ?result=
//	GET  /api/v1/server                                   the server itself: its version, since when it runs, who it refused
//	GET  /api/v1/agents/{agent}/runs                      an agent's runs, the latest first: of all its jobs together, of
//	                                                      one ?job=, or the latest ?each= of each job
//	POST /api/v1/agents/{agent}/jobs/{job}/run            ask the agent to run a job: {"reason": "..."}
//	POST /api/v1/agents/{agent}/runs/{run}/abort          ask the agent to abort a run: {"reason": "..."}
//	GET  /api/v1/agents/{agent}/runs/{run}/messages       a run's messages, one JSON object a line, from ?from=N, or
//	                                                      the ?last=N; with ?follow=1, also those that come, until the
//	                                                      run ends
//
// What has the latest first goes on with ?before= (see older.go). The schedules have their own part of the API, in
// api_schedules.go. Every action has a reason, for the audit log, which says who asked: the token's name.

// The most of a request's parts that the API reads; the longest a run is followed in one request, and how long one that
// the server does not have yet is waited for; the most runs one token follows at once; how many runs and messages it
// gives at most at once.
const (
	apiHeaders   = 16 << 10
	apiBody      = 8 << 10
	followLimit  = 6 * time.Hour
	unknownRun   = 30 * time.Second
	maxFollows   = 16
	runsLimit    = 200
	allRunsLimit = 300
	msgsPage     = 1000
	msgsWrite    = 50 // so many of a page are written at a time, each time within writeWait
	// The connections that the people port has at once: a browser takes one or a few, a proxy in front one for each request
	// that goes on, and upkeepctl one. See places.
	peoplePlaces = 256
	peopleEach   = 32 // of one token or person, that keep their place
	maxOpen      = 64 // requests that one token or person has open at once, with the runs that they follow
	shortToken   = 32 // an API token shorter than this many characters is never taken
)

// How long the server waits for the body of a request, and for a reader: of somebody who has shown no token and no session, for them
// to take the whole answer, of which the longest is the page's script and the slowest the end of a sign-in; of a caller that it
// knows, for them to take the next messages of a run. Variables for tests.
var (
	bodyWait  = 10 * time.Second
	writeWait = time.Minute
)

// guard is around everything that the people port answers. It says how a browser may treat an answer, which the page's own files
// say in their own way over it, and it gives a request the time limits of somebody whom the server does not know. allow takes
// those off once the caller has shown who they are: a run is followed for hours.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store") // nobody's output or config stays in a browser or a proxy
		limit := http.NewResponseController(w)
		if r.ContentLength != 0 { // only then: with HTTP/1.1, one that passes while a handler runs ends the request
			limit.SetReadDeadline(time.Now().Add(bodyWait))
		}
		limit.SetWriteDeadline(time.Now().Add(writeWait))
		next.ServeHTTP(w, r)
	})
}

// httpSays passes on to the log what Go's HTTP server says, which is mostly of connections that failed. Anybody who reaches the
// port can cause those.
type httpSays struct {
	s  *Server
	at string
}

func (h httpSays) Write(p []byte) (int, error) {
	if h.s.strangerSays() {
		h.s.log.Warn(h.at + ": " + brief(strings.TrimSpace(string(p))))
	}
	return len(p), nil
}

// following counts what each token and person has going now: the runs that they follow, or their requests.
type following struct {
	mu sync.Mutex
	n  map[string]int
}

// start says whether the token may have one more, with most of them at once, and if it may, done is called when it is over.
func (f *following) start(token string, most int) (done func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[token] >= most {
		return nil, false
	}
	if f.n == nil {
		f.n = map[string]int{}
	}
	f.n[token]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.n[token]--; f.n[token] == 0 {
			delete(f.n, token)
		}
	}, true
}

// Msg is one of a run's messages, as the API gives it.
type Msg struct {
	N       uint64 `json:"n"`
	At      int64  `json:"at"` // Unix milliseconds
	Command int32  `json:"command,omitempty"`
	Step    string `json:"step,omitempty"`
	Text    string `json:"text"`
	Bad     bool   `json:"bad,omitempty"`
	Result  string `json:"result,omitempty"`
	By      string `json:"by,omitempty"`
}

// AgentInfo is an agent, as the API gives it.
type AgentInfo struct {
	Name           string `json:"name"`
	Connected      bool   `json:"connected"`
	ConnectedSince int64  `json:"connected_since,omitempty"` // while it is, in Unix milliseconds
	// The first that is true of those in (*Server).status.
	Status  string   `json:"status"`
	Group   string   `json:"group,omitempty"`   // as the agent last said
	Version string   `json:"version,omitempty"` // the agent's, as its last Hello said
	Running *RunInfo `json:"running,omitempty"` // its latest run, while that has not ended
	// Its last run: of its jobs' last runs that passed (succeeded, nothing to do, reboot pending), failed or were blocked, the
	// newest that did not pass; or else its newest run that ended. An aborted or deferred run does not end a failure's place,
	// and does not stay itself, nor does one in which root could not take the lease or give it back, once root does not have it (decision 92).
	//
	// Where only the agents that have one job are asked for, that job's: the newest run that ended, and the newest that succeeded or had
	// nothing to do. Neither is one of version 0.1.0 that only unblocked the agent. Then Next has only that job, and there is no LastChange or NothingToDo.
	Last        *RunInfo `json:"last,omitempty"`
	LastSuccess *RunInfo `json:"last_success,omitempty"`
	// Then also what became of the reboot that Last left to do, if it ended as reboot pending: "waits", or "done" once the machine has
	// rebooted. Neither while the server does not know.
	LastReboot string `json:"last_reboot,omitempty"`
	// Of its jobs that need the lease (LeaseJobs), the newest run that may have changed the machine, as its agent said; and the newest
	// since that passed and does not count as one, if there is one. Not one of version 0.1.0 that only unblocked the agent.
	LastChange  *RunInfo `json:"last_change,omitempty"`
	NothingToDo *RunInfo `json:"nothing_to_do,omitempty"`
	// For one in a group, when it last ended the group's lease: until then it may have been down.
	LastOut int64 `json:"last_out,omitempty"`
	// While it is lost, since when, in Unix milliseconds: when its stream ended, or when the server started if it has not
	// connected since.
	LostSince int64 `json:"lost_since,omitempty"`
	// While it is lost, that it never was connected, as far as the server knows; then there is no LostSince.
	NeverConnected bool `json:"never_connected,omitempty"`
	// Its key in the list of machines.
	Key *KeyInfo `json:"key,omitempty"`
	// The list of machines has no key for it (none), so it cannot connect.
	NoKey bool `json:"no_key,omitempty"`
	// The last time, within the last hour or so, that somebody said that they are this agent and were not let in.
	Refused *Refusal `json:"refused,omitempty"`
	// While it is down for the reboot that it said it asked for, since when, until its boot_timeout has passed.
	DownSince int64 `json:"down_since,omitempty"`
	// What it said of itself last (decision 47): the runs that blocked it, and how many more there are than it tells; the
	// reboot that its machine needs; its lease in its group.
	// While it is not connected, as it said on its last stream, at SaidAt, if the server has heard it since it started.
	Blocked     []BlockInfo `json:"blocked,omitempty"`
	MoreBlocked int         `json:"more_blocked,omitempty"`
	Reboot      *RebootInfo `json:"reboot,omitempty"`
	Lease       *LeaseInfo  `json:"lease,omitempty"`
	SaidAt      int64       `json:"said_at,omitempty"`
	// While its status is config differs, the group whose members' configs do not all say the same of the group. It may not
	// be the agent's own group: another member's config may name it.
	DiffersIn string `json:"differs_in,omitempty"`
	// Then also whether it is only this agent that differs: it says that it is in that group, and none of the group's members names it.
	Outside bool `json:"outside,omitempty"`
	// While it is connected, why the server does not know what it says of itself, so that its status is only what the
	// server knows.
	StateUnknown string `json:"state_unknown,omitempty"`
	// Why the server cannot read its runs, so that Running, Last, LastSuccess, LastChange, NothingToDo and LastOut may lack one.
	RunsUnknown string `json:"runs_unknown,omitempty"`
	// Who paused it, so that the schedules skip it, and who quarantined it, so that the server refuses it (decision 51).
	Paused      *Pause  `json:"paused,omitempty"`
	Quarantined *Action `json:"quarantined,omitempty"`
	// Its jobs that somebody paused on their own (decision 95). That is no status of the agent.
	PausedJobs map[string]Pause `json:"paused_jobs,omitempty"`
	// When the schedules next start its jobs, the soonest first (decision 49).
	Next      []NextRun `json:"next,omitempty"`
	Jobs      []string  `json:"jobs,omitempty"`       // the names of its jobs, as its config last said
	LeaseJobs []string  `json:"lease_jobs,omitempty"` // of those that need the lease: only their runs count as a change
}

// KeyInfo is an agent's key.
type KeyInfo struct {
	Hash  keys.Hash `json:"hash"`
	Since int64     `json:"since"` // since when the list of machines has it, in Unix milliseconds
	// When a quarantine put it out, if one did. The server refuses it from then on, also once the quarantine has ended.
	Out int64 `json:"out,omitempty"`
	// The agent is quarantined, and had this one when that began. Only this one can be let in again, with same_key.
	Before bool `json:"before,omitempty"`
	// If it is out: the agent's key after it, which counts. Then an old list has been put back.
	Newer *setup.Newer `json:"newer,omitempty"`
	// If it is out because of another agent, which had it too: that one. This one cannot have it back.
	Of string `json:"of,omitempty"`
	// And that one's quarantine goes on, can end as a false alarm, and lets this key in again then.
	First bool `json:"first,omitempty"`
	// With Before: the other agents that the end lets in too, with same_key, as their keys are out only because of this quarantine.
	Also []string `json:"also,omitempty"`
}

// GroupInfo is a group, as its members say in their configs.
type GroupInfo struct {
	Name string `json:"name"`
	// Its members, as most of the agents that say they are in it say, in their order; on a tie, as the first of them in
	// the server's list says.
	Members []string `json:"members"`
	// When its members' configs do not all agree, each of them, with what its config says. They refuse each other the
	// lease until their configs agree.
	Differ []MemberSays `json:"differ,omitempty"`
	// The members for whom its members have different keys in their lists of machines, or some a key and some none. That is among what
	// makes them refuse each other the lease.
	KeysDiffer []string `json:"keys_differ,omitempty"`
	// The agents that say they are in the group, and that none of the others that say so names. They get no lease in it, its schedules
	// leave them out, and what they say counts for nobody else.
	Outside []MemberSays `json:"outside,omitempty"`
}

// MemberSays is what a member's config says of its group: which one it is in, if any, its members, and what they check on
// each other.
type MemberSays struct {
	Agent       string   `json:"agent"`
	Group       string   `json:"group,omitempty"`
	Members     []string `json:"members,omitempty"`
	PeerCheck   []string `json:"peer_check,omitempty"`
	SharedCheck []string `json:"shared_check,omitempty"`
}

// ServePeople serves the people port on l until ctx ends.
func (s *Server) ServePeople(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	s.handlePage(mux)
	mux.HandleFunc("POST /api/v1/sign-in", s.apiSignIn)
	mux.HandleFunc("POST /api/v1/sign-in/code", s.allow("viewer", s.apiCode))
	mux.HandleFunc("POST /api/v1/sign-out", s.allow("viewer", s.apiSignOut))
	s.handleAPI(mux)
	hs := s.httpServer(ctx, mux, peoplesPort)
	hs.ConnContext = func(ctx context.Context, c net.Conn) context.Context { // so that allow finds the connection's place
		if t, ok := c.(*tls.Conn); ok {
			if p, ok := t.NetConn().(*placed); ok {
				return context.WithValue(p.ofIt(ctx), placeKey{}, p)
			}
		}
		return ctx
	}
	hs.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: s.peopleCertificate}
	places := newPlaces(l, s.peopleMost, func(from string) {
		if s.strangerSays() {
			s.log.Warn(peoplesPort+" closed a connection from "+from+": "+errPlace.Error(), "from", from)
		}
	}, func() { s.waits(peoplePort) })
	places.each, l = peopleEach, places
	if s.in != nil {
		go s.in.look(ctx)
	}
	return unlessClosed(hs.ServeTLS(l, "", ""))
}

// handleAPI adds what the people port and root's socket both answer.
func (s *Server) handleAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/me", s.allow("viewer", s.apiMe))
	mux.HandleFunc("GET /api/v1/groups", s.allow("viewer", s.apiGroups))
	mux.HandleFunc("GET /api/v1/agents", s.allow("viewer", s.apiAgents))
	mux.HandleFunc("GET /api/v1/runs", s.allow("viewer", s.apiAllRuns))
	mux.HandleFunc("GET /api/v1/find", s.allow("viewer", s.apiFind))
	mux.HandleFunc("GET /api/v1/facts", s.allow("viewer", s.apiFacts))
	mux.HandleFunc("GET /api/v1/agents/{agent}/facts", s.allow("viewer", s.apiAgentFacts))
	mux.HandleFunc("GET /api/v1/agents/{agent}/jobs/{job}/facts/{key}", s.allow("viewer", s.apiFactRuns))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}/facts", s.allow("viewer", s.apiRunFacts))
	mux.HandleFunc("GET /api/v1/activity", s.allow("viewer", s.apiActivity))
	mux.HandleFunc("GET /api/v1/server", s.allow("viewer", s.apiServer))
	mux.HandleFunc("GET /api/v1/time", s.allow("viewer", s.apiTime))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs", s.allow("viewer", s.apiRuns))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}", s.allow("viewer", s.apiOneRun))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}/config", s.allow("viewer", s.apiRunConfig))
	mux.HandleFunc("POST /api/v1/agents/{agent}/jobs/{job}/run", s.allow("operator", s.apiRun))
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/abort", s.allow("operator", s.apiAbort))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}/messages", s.allow("viewer", s.apiMessages))
	s.handleSchedules(mux)
}

// peoplesPort is what the log calls the people port.
const peoplesPort = "the people port"

// httpServer answers with mux until ctx ends. at is what the log calls the place.
func (s *Server) httpServer(ctx context.Context, mux *http.ServeMux, at string) *http.Server {
	hs := &http.Server{Handler: guard(mux), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: apiHeaders,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    log.New(httpSays{s, at}, "", 0), Protocols: new(http.Protocols)}
	hs.Protocols.SetHTTP1(true) // and not HTTP/2, which has many requests on one connection: places counts connections (decision 90)
	context.AfterFunc(ctx, func() { hs.Close() })
	return hs
}

// unlessClosed is the error of an HTTP server, or nil if it was closed.
func unlessClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type caller struct {
	name    string
	role    string
	root    bool      // on the server's machine
	person  bool      // signed in, to the page or to upkeepctl, and not with an API token
	cli     bool      // signed in to upkeepctl
	sub     string    // who at the provider, if signed in
	session [32]byte  // the session's key, if signed in
	strong  bool      // that session has had a second factor
	until   time.Time // when the token or the session ends, and not set for root
}

// kind is what the log calls the caller.
func (c caller) kind() string {
	switch {
	case c.root:
		return "root"
	case c.person:
		return "person"
	}
	return "token"
}

// at is where the caller asks.
func (c caller) at() string {
	if c.root {
		return rootsSocket
	}
	return peoplesPort
}

// log says who asks for a change, before it is done or refused.
func (c caller) log(l *slog.Logger, r *http.Request) {
	with := []any{c.kind(), c.name}
	if c.person {
		with = append(with, "sub", c.sub)
	}
	if c.cli {
		with = append(with, "with", "upkeepctl")
	}
	l.Info(fmt.Sprintf("%s asks for %s %s", c.name, r.Method, r.URL.EscapedPath()), append(with, "from", r.RemoteAddr)...)
}

// key is whose follows the caller's are counted with.
func (c caller) key() string {
	if c.person {
		return "page:" + c.sub
	}
	return c.kind() + ":" + c.name
}

// stillGood says whether the caller's token or session still is: a session ends when its person signs out.
func (s *Server) stillGood(c caller) bool {
	if c.root {
		return true
	}
	if !s.now().Before(c.until) {
		return false
	}
	if c.person {
		_, ok := s.in.still(c.session)
		return ok
	}
	return true
}

// caller is who a session is for, by its key.
func (p person) caller(key [32]byte) caller {
	return caller{name: p.name, role: p.role, person: true, cli: p.page != [32]byte{}, sub: p.sub, session: key, strong: p.strong, until: p.until}
}

type handler func(w http.ResponseWriter, r *http.Request, who caller)

// allow takes a request only with a token that the config has, has not expired, and has the role or a higher one; from root's socket;
// or with a session of the page of somebody with the role. To change something with a session, its person has to have used a second
// factor in it, and the request has to come from the page itself (decision 51).
func (s *Server) allow(role string, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, why := s.who(r)
		if why != "" {
			// A browser that has not signed in to the page is not news.
			if _, err := r.Cookie(sessionCookie); (err == nil || r.Header.Get("Authorization") != "" || s.in == nil) && s.strangerSays() {
				s.log.Warn("the people port refused a request from "+r.RemoteAddr+": "+why, "from", r.RemoteAddr, "method", r.Method, "path", r.URL.Path)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="upkeep"`)
			reply(w, http.StatusUnauthorized, map[string]any{"error": why, "sign_in": s.in != nil}) // the page says whether anybody can
			return
		}
		if p := placeOf(r.Context()); p != nil {
			p.shown(who.key()) // its connection keeps its place from now on
		}
		http.NewResponseController(w).SetWriteDeadline(time.Time{}) // guard's, for somebody whom the server does not know
		if roles[who.role] < roles[role] {
			if s.callerSays(who) {
				s.log.Warn(fmt.Sprintf("%s, %s, may not %s %s", who.name, article(who.role), r.Method, r.URL.EscapedPath()), who.kind(), who.name,
					"from", r.RemoteAddr)
			}
			whose := "the token " + who.name + " is " + article(who.role) + "'s"
			if who.person {
				whose = who.name + " is " + article(who.role)
			}
			needs := article(role)
			if role != "admin" {
				needs += " or more"
			}
			fail(w, http.StatusForbidden, whose+", and this needs "+needs)
			return
		}
		if who.person && roles[role] > roles["viewer"] {
			refuse := func(why string, more map[string]any) {
				if s.callerSays(who) {
					s.log.Warn(fmt.Sprintf("%s may not %s %s: %s", who.name, r.Method, r.URL.EscapedPath(), why), "person", who.name, "from", r.RemoteAddr)
				}
				reply(w, http.StatusForbidden, more)
			}
			switch {
			case !who.cli && !s.in.fromPage(r):
				refuse("the request is not from the web interface", map[string]any{"error": "this does not come from the web interface at " + s.in.cfg.URL + ", so it is not done"})
				return
			case s.in.cfg.SecondFactor == nil:
				refuse("it can only look", map[string]any{"error": "whoever is signed in can only look on this Upkeep server, as its server.yaml has no " +
					"people.sign_in.second_factor. To change anything, use upkeepctl with an API token, after upkeepctl sign-out"})
				return
			case !who.strong:
				refuse("it needs a second factor first", map[string]any{"error": "confirm with a second factor first", "second_factor": true})
				return
			}
		}
		done, ok := s.requests.start(who.key(), maxOpen)
		if !ok {
			fail(w, http.StatusTooManyRequests, fmt.Sprintf("%s has %d requests open already; try again when one has its answer", who.name, maxOpen))
			return
		}
		defer done()
		if roles[role] > roles["viewer"] { // who it is, whole: what is done says only the name
			if !s.mayAsk(who, "", anyChange) {
				s.tooOften(w, r, who, "changes", anyChange)
				return
			}
			who.log(s.log, r)
		}
		if r.ContentLength != 0 && !s.body(w, r, who) {
			return
		}
		h(w, r, who)
	}
}

// who is who sent the request, or why nobody is.
func (s *Server) who(r *http.Request) (caller, string) {
	if fromRoot(r) {
		return rootsCaller(r), ""
	}
	if s.in != nil && r.Header.Get("Authorization") == "" {
		if p, key, ok := s.in.session(r); ok {
			return p.caller(key), ""
		}
		return caller{}, "not signed in: sign in to the web interface, or send Authorization: Bearer and an API token"
	}
	return s.token(r)
}

// tooOften answers somebody who asks for more than they may.
func (s *Server) tooOften(w http.ResponseWriter, r *http.Request, who caller, what string, most rate) {
	if s.callerSays(who) {
		s.log.Warn(fmt.Sprintf("%s may not %s %s now: they have asked for too many %s", who.name, r.Method, r.URL.EscapedPath(), what), who.kind(), who.name,
			"from", r.RemoteAddr)
	}
	w.Header().Set("Retry-After", "60")
	fail(w, http.StatusTooManyRequests, fmt.Sprintf("nothing was done: %s may ask for %.0f %s at once, and then %.0f a minute. Try again in a minute", who.name,
		most.atOnce, what, most.aMinute))
}

// body reads the request's body for the handler, within bodyWait, and looks once more whether the caller may still ask: the body
// may come long after the head, which is when they were looked at. Otherwise a change that was held open would be done under the
// name of somebody who has signed out. It answers if the request goes no further.
func (s *Server) body(w http.ResponseWriter, r *http.Request, who caller) bool {
	// Not http.Server's ReadTimeout, which would end a run that is followed too; and it is taken off again for the same reason.
	limit := http.NewResponseController(w)
	limit.SetReadDeadline(time.Now().Add(bodyWait))
	all, err := io.ReadAll(io.LimitReader(r.Body, apiDocument+1))
	if err != nil {
		fail(w, http.StatusRequestTimeout, fmt.Sprintf("the request's body did not come whole within %s", bodyWait))
		return false
	}
	if len(all) > apiDocument {
		fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the request's body is longer than %d bytes", apiDocument))
		return false
	}
	limit.SetReadDeadline(time.Time{})
	r.Body = io.NopCloser(bytes.NewReader(all))
	if !s.stillGood(who) {
		s.log.Warn(fmt.Sprintf("%s %s of %s was not done: their token or sign-in ended before the whole request was here", r.Method, r.URL.Path, who.name),
			who.kind(), who.name, "from", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", `Bearer realm="upkeep"`)
		reply(w, http.StatusUnauthorized, map[string]any{"error": "your token or sign-in ended before the whole request was here, so nothing was done",
			"sign_in": s.in != nil})
		return false
	}
	return true
}

// article is a role with its article.
func article(role string) string {
	if role == "viewer" {
		return "a viewer"
	}
	return "an " + role
}

// token is who sent the request, by its API token, or why nobody is.
func (s *Server) token(r *http.Request) (caller, string) {
	if s.cfg.People == nil {
		return caller{}, "the Upkeep server has no tokens"
	}
	auth := r.Header.Get("Authorization")
	secret, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || secret == "" {
		return caller{}, "no API token: send Authorization: Bearer and the token"
	}
	if len(secret) < shortToken { // the config has only its hash, so this is where it shows
		return caller{}, fmt.Sprintf("an API token of fewer than %d characters, which could be guessed and is never taken: make one with upkeepctl token",
			shortToken)
	}
	sum := sha256.Sum256([]byte(secret))
	var found *Token
	for i := range s.cfg.People.Tokens {
		t := &s.cfg.People.Tokens[i]
		want, err := hex.DecodeString(t.SHA256)
		if err == nil && subtle.ConstantTimeCompare(sum[:], want) == 1 {
			found = t
		}
	}
	if found == nil && s.in != nil {
		if p, ok := s.in.still(sum); ok && p.page != [32]byte{} {
			return p.caller(sum), ""
		}
	}
	if found == nil {
		return caller{}, "an API token that the Upkeep server does not have, or a sign-in to upkeepctl that has ended"
	}
	end, _ := time.Parse(time.DateOnly, found.Expires)
	if !s.now().Before(end) {
		return caller{}, fmt.Sprintf("the API token %s expired on %s", found.Name, found.Expires)
	}
	return caller{name: found.Name, role: found.Role, until: end}, ""
}

func fail(w http.ResponseWriter, code int, why string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": why})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// agent is the request's agent, if the server's list has it.
func (s *Server) agent(w http.ResponseWriter, r *http.Request) (string, bool) {
	a := r.PathValue("agent")
	if !s.list.Load().has(a) {
		why := fmt.Sprintf("%s is not in the Upkeep server's list of machines", short(a))
		if q := s.heldOf(a).Quarantined; q != nil {
			why += fmt.Sprintf(". It is quarantined, by %s on %s: %s", q.By, s.sched.when(q.At), q.Reason)
		}
		fail(w, http.StatusNotFound, why)
		return "", false
	}
	return a, true
}

// reason is the reason a request gives for an action, which it must.
func reason(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct{ given }
	ok := body.read(w, r, &body, `{"reason": "..."}`)
	return body.Reason, ok
}

// given is the reason in a request, which every action has, whatever else is beside it.
type given struct {
	Reason string `json:"reason"`
}

// read reads the request into body, of which g is a part, and answers if it is not as it has to be.
func (g *given) read(w http.ResponseWriter, r *http.Request, body any, form string) bool {
	if err := oneObject(r.Body, apiBody, body); err != nil {
		fail(w, http.StatusBadRequest, "the body is not "+form+": "+err.Error())
		return false
	}
	g.Reason = strings.TrimSpace(g.Reason)
	if why := noReason(g.Reason); why != "" {
		fail(w, http.StatusBadRequest, why)
		return false
	}
	return true
}

// clockText is a time in a request, by the server's clock, which may be left out. An empty one is refused: it is a script whose variable is
// empty, which meant a time, and not now or without an end.
type clockText string

func (t *clockText) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" {
		return errors.New("a time in it is empty: leave it out if you mean none")
	}
	*t = clockText(s)
	return nil
}

// reasonUntil is the reason in a request, and the end that it gives, or 0 for none.
func (s *Server) reasonUntil(w http.ResponseWriter, r *http.Request) (why string, until int64, ok bool) {
	var body struct {
		given
		Until clockText `json:"until"`
	}
	if !body.read(w, r, &body, `{"reason": "...", "until": "2026-12-30 08:00"}, where until may be left out`) {
		return "", 0, false
	}
	if body.Until != "" {
		var err error
		if until, err = s.sched.ahead(string(body.Until)); err != nil {
			fail(w, http.StatusBadRequest, "until: "+err.Error())
			return "", 0, false
		}
	}
	return body.Reason, until, true
}

// noReason says why this cannot be the reason of an action, or "". It is one line of text: everybody reads it beside other entries,
// and none of it may look like another one.
func noReason(why string) string {
	if why == "" || len(why) > link.MaxReason {
		return fmt.Sprintf("every action needs a reason, for the audit log, of at most %d bytes", link.MaxReason)
	}
	for i, c := range []rune(why) {
		switch {
		case text.Shown(c):
		case c == '\n' || c == '\r':
			return fmt.Sprintf("a reason is one line of text, and this one has a line break after %q", string([]rune(why)[max(0, i-20):i]))
		default:
			return fmt.Sprintf("a reason is one line of text, and this one has a character that cannot be shown, %U, after %q; leave it out", c,
				string([]rune(why)[max(0, i-20):i]))
		}
	}
	return ""
}

func (s *Server) apiMe(w http.ResponseWriter, _ *http.Request, who caller) {
	me := MeAnswer{Name: who.name, Role: who.role, Via: who.kind()}
	if who.cli {
		me.Via = "upkeepctl"
	} else if who.person {
		me.Via = "sign-in"
	}
	if !who.until.IsZero() {
		me.Until = who.until.UnixMilli()
	}
	may := roles[who.role] >= roles["operator"]
	me.Changes, me.SecondFactor = may && (!who.person || who.strong), may && who.person && !who.strong && s.in.cfg.SecondFactor != nil
	reply(w, http.StatusOK, me)
}

// stays are the results that stay an agent's last run until its job passes, so that a later run of another job does not
// hide them (the spec's UI, Agents); passes are those that end that, as the scheduler counts them. Another, such as
// aborted or deferred, does neither: nothing broke (decision 92).
var (
	stays  = map[string]bool{"failed": true, "blocked": true}
	passes = []string{"succeeded", "nothing to do", "reboot pending"}
	// As UpkeepNoSuccess counts them: once the machine has rebooted, nobody has checked it after that.
	successes = []string{"succeeded", "nothing to do"}
)

// last fills in the agent's last run: of each job's last run that passed or stays, the newest that stays; or else the newest that ended.
// One in which root could not take the lease or give it back does not count once the agent says that root does not have it: nobody has
// anything to do then.
func (s *Server) last(info *AgentInfo) error {
	st := s.statusFor(info.Name)
	past := func(r RunInfo) bool {
		return jobOf(r.Run) == lease.JobByHand && stays[r.Result] && st != nil && st.refused == "" && !byHand(st.lease)
	}
	decided, err := s.store.LastRuns(info.Name, append(slices.Collect(maps.Keys(stays)), passes...)...)
	for _, r := range decided {
		if l := info.Last; stays[r.Result] && !past(r) && (l == nil || r.Started > l.Started) {
			info.Last = &r
		}
	}
	var lasts []RunInfo
	if err == nil && info.Last == nil {
		lasts, err = s.store.LastRuns(info.Name)
	}
	for _, r := range lasts {
		if l := info.Last; !past(r) && (l == nil || r.Started > l.Started) {
			info.Last = &r
		}
	}
	return err
}

// ofJob fills in what goes for one of the agent's jobs only.
func (s *Server) ofJob(info *AgentInfo, job string) (err error) {
	info.Next = slices.DeleteFunc(info.Next, func(n NextRun) bool { return n.Job != job })
	if info.Last, err = s.store.Newest(info.Name, job); err == nil {
		info.LastSuccess, err = s.store.Newest(info.Name, job, successes...)
	}
	return err
}

// lastReboot is what became of the reboot that a run left to do, by what the agent has said of itself since. The agent names only the run
// that asked for a reboot first, so any reboot that waited when this run ended is this run's too.
func (s *Server) lastReboot(agent string, r *RunInfo) string {
	st := s.statusFor(agent)
	switch {
	case r == nil || r.Result != "reboot pending" || st == nil || st.refused != "":
		return ""
	case st.reboot != nil && st.reboot.Since <= r.Ended:
		return "waits"
	case st.at > r.Ended:
		return "done"
	}
	return "" // the run's end came before the report that says it
}

// jobAsked is the job that ?job= names, or "". false after it has refused what is not a job's name.
func jobAsked(w http.ResponseWriter, r *http.Request) (string, bool) {
	job := r.URL.Query().Get("job")
	if job != "" && !jobName.MatchString(job) {
		fail(w, http.StatusBadRequest, fmt.Sprintf("%s is not a job's name", short(strconv.Quote(job))))
		return "", false
	}
	return job, true
}

func (s *Server) apiAgents(w http.ResponseWriter, r *http.Request, _ caller) {
	job, ok := jobAsked(w, r)
	if !ok {
		return
	}
	of := AgentsAnswer{Agents: []AgentInfo{}, Job: job, AboutList: s.aboutList()}
	differs, outside := s.apart()
	next := s.sched.nextRuns()
	for _, a := range s.list.Load().names {
		if c, _ := s.configOf(a); of.Job != "" && c == nil {
			of.Unknown = append(of.Unknown, a)
			continue
		} else if of.Job != "" && c.job(of.Job) == nil {
			of.Without = append(of.Without, a)
			continue
		}
		info := AgentInfo{Name: a, Status: "online", Next: next[a]}
		if sess := s.session(a); sess != nil {
			info.Connected, info.ConnectedSince = true, sess.since.UnixMilli()
		}
		if c, _ := s.configOf(a); c != nil {
			info.Group, info.Version = c.Group, c.Version
			for _, j := range c.Jobs {
				info.Jobs = append(info.Jobs, j.Name)
				if j.Lease {
					info.LeaseJobs = append(info.LeaseJobs, j.Name)
				}
			}
		}
		latest, err := s.store.Runs(r.Context(), RunQuery{Agent: a, Limit: 1})
		if err == nil && len(latest) == 1 && latest[0].Result == "" {
			latest[0].Agent = a
			err = s.store.Detail(latest)
			r := latest[0]
			r.Agent, r.Job = "", jobOf(r.Run)
			info.Running = &r
		}
		switch {
		case err != nil:
		case of.Job != "":
			err = s.ofJob(&info, of.Job)
		default:
			if err = s.last(&info); err == nil && len(info.LeaseJobs) > 0 {
				info.LastChange, info.NothingToDo, err = s.store.LastChange(a, info.LeaseJobs)
			}
		}
		for _, r := range []*RunInfo{info.Last, info.LastSuccess, info.LastChange, info.NothingToDo} {
			if r != nil {
				r.Job = jobOf(r.Run)
			}
		}
		if err == nil && info.Group != "" {
			info.LastOut, err = s.store.LastOut(a)
		}
		if r.Context().Err() != nil {
			return // whoever asked is gone
		}
		if err != nil {
			s.log.Warn(fmt.Sprintf("cannot read %s's runs", a), "agent", a, "error", err)
			info.RunsUnknown = "the Upkeep server cannot read them from its database; its journal says why"
		}
		s.status(&info, cmpOr(differs[a], outside[a]))
		if of.Job != "" {
			info.LastReboot = s.lastReboot(a, info.Last)
		}
		info.Outside = info.DiffersIn != "" && differs[a] == ""
		if c, _ := s.configOf(a); info.Status == "lost" && c == nil && len(latest) == 0 && err == nil && !s.wasHere(a) {
			info.NeverConnected, info.LostSince = true, 0
		}
		of.Agents = append(of.Agents, info)
	}
	slices.SortFunc(of.Agents, func(a, b AgentInfo) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(of.Without)
	slices.Sort(of.Unknown)
	reply(w, http.StatusOK, of)
}

func (s *Server) apiGroups(w http.ResponseWriter, _ *http.Request, _ caller) {
	reply(w, http.StatusOK, GroupsAnswer{s.groups()})
}

// groups are the groups that the agents' configs say.
func (s *Server) groups() []GroupInfo {
	k := s.view()
	said := map[string]*AgentConfig{}
	for _, a := range s.list.Load().names {
		if c := k.configs[a]; c != nil && !k.quarantined[a] { // what a quarantined agent last said counts for no group
			said[a] = c
		}
	}
	return groupsOf(s.list.Load().names, said)
}

// says is what an agent's config says of its group.
func (c *AgentConfig) says(agent string) MemberSays {
	return MemberSays{agent, c.Group, c.Members, c.PeerCheck, c.SharedCheck}
}

// groupsOf are the groups that the agents' configs say, sorted by name. agents is the server's list, in its order.
func groupsOf(agents []string, said map[string]*AgentConfig) []GroupInfo {
	in := map[string][]string{} // each group's agents whose word on it counts, in the list's order
	out := map[string][]MemberSays{}
	var names []string
	for _, a := range agents {
		c := said[a]
		if c == nil || c.Group == "" || slices.Contains(names, c.Group) {
			continue
		}
		names = append(names, c.Group)
		counts, outside := known{configs: said}.claims(c.Group)
		for _, b := range agents {
			if slices.Contains(counts, b) {
				in[c.Group] = append(in[c.Group], b)
			}
		}
		for _, b := range outside {
			out[c.Group] = append(out[c.Group], said[b].says(b))
		}
	}
	slices.Sort(names)
	all := []GroupInfo{}
	for _, name := range names {
		g := GroupInfo{Name: name, Outside: out[name]}
		best := 0
		for _, a := range in[name] {
			n := 0
			for _, b := range in[name] {
				if slices.Equal(said[a].Members, said[b].Members) {
					n++
				}
			}
			if n > best {
				g.Members, best = slices.Clone(said[a].Members), n
			}
		}
		// Every member that a config names counts: one whose own config says no group, or another, has no lease with them.
		named := slices.Clone(in[name])
		for _, a := range in[name] {
			for _, m := range said[a].Members {
				if !slices.Contains(named, m) {
					named = append(named, m)
				}
			}
		}
		differ := false
		var checks *AgentConfig // the first that says what they check on each other: an older agent does not
		var says []MemberSays
		for _, a := range named {
			c := said[a]
			if c == nil {
				continue // it has not said what its config is: the page shows it as lost
			}
			says = append(says, c.says(a))
			if c.Group != name || !slices.Equal(c.Members, g.Members) {
				differ = true
			}
			if c.File == "" && c.PeerCheck == nil && c.SharedCheck == nil {
				continue
			}
			if checks == nil {
				checks = c
			}
			if !slices.Equal(c.PeerCheck, checks.PeerCheck) || !slices.Equal(c.SharedCheck, checks.SharedCheck) {
				differ = true
			}
		}
		if g.KeysDiffer = keysDiffer(in[name], said); differ || len(g.KeysDiffer) > 0 {
			g.Differ = says
		}
		all = append(all, g)
	}
	return all
}

// keysDiffer are the members of whose key these agents do not all say the same. One that is older does not say any.
func keysDiffer(agents []string, said map[string]*AgentConfig) (all []string) {
	keys := map[string]string{}
	for _, a := range agents {
		c := said[a]
		if c == nil || len(c.MemberKeys) != len(c.Members) {
			continue
		}
		for i, m := range c.Members {
			if k, ok := keys[m]; ok && k != c.MemberKeys[i] && !slices.Contains(all, m) {
				all = append(all, m)
			} else if !ok {
				keys[m] = c.MemberKeys[i]
			}
		}
	}
	return all
}

func (s *Server) apiRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	job, ok := jobAsked(w, r)
	if !ok {
		return
	}
	each := r.URL.Query().Get("each")
	n, bad := strconv.Atoi(cmp.Or(each, strconv.Itoa(runsLimit)))
	if bad != nil || n < 1 || n > runsLimit {
		fail(w, http.StatusBadRequest, fmt.Sprintf("each is how many runs of each job to give, from 1 to %d", runsLimit))
		return
	}
	if each == "" {
		s.replyRuns(w, r, RunQuery{Agent: a, Job: job}, runsLimit, math.MaxInt)
		return
	}
	for _, x := range []string{"before", "result", "number"} {
		if r.URL.Query().Has(x) {
			fail(w, http.StatusBadRequest, "each gives the latest runs of each job, so it does not go with "+x)
			return
		}
	}
	runs, err := s.store.JobRuns(r.Context(), a, job, n)
	for i := range runs {
		runs[i].Agent = a
	}
	if err == nil {
		err = s.store.Detail(runs)
	}
	s.gives(w, RunsAnswer{Runs: runs}, err)
}

// lateTurn is the schedule's run of which a run was a turn, if its agent told of it only after that one had ended, or nil.
func (s *Server) lateTurn(r RunInfo) (*TurnOf, error) {
	name, ok := strings.CutPrefix(r.By, throughServer+"schedule ")
	if !ok {
		return nil, nil
	}
	name, _, _ = strings.Cut(name, ",") // , run now by ann
	runs, err := s.store.SchedRuns(name, 0, schedRuns)
	for _, x := range runs {
		if slices.ContainsFunc(x.Agents, func(t Turn) bool { return t.Agent == r.Agent && t.Run == r.Run }) {
			return &TurnOf{name, x.N}, err
		}
	}
	return nil, err
}

// apiOneRun gives a run, and the ones beside it, so that one can go from run to run however old they are.
func (s *Server) apiOneRun(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	name := r.PathValue("run")
	run, found, err := s.store.Run(a, name)
	if err == nil && !found {
		fail(w, http.StatusNotFound, fmt.Sprintf("the Upkeep server has no run %s of %s", short(name), a))
		return
	}
	run.Agent, run.Job = a, jobOf(name)
	q := RunQuery{Agent: a, Job: run.Job, After: RunQuery{}.placeOf(run), Limit: 1}
	is, beside := []RunInfo{run}, [2]string{}
	if err == nil {
		err = s.store.Detail(is)
	}
	for i := range beside {
		if q.Newer = i == 1; err == nil {
			var next []RunInfo
			if next, err = s.store.Runs(r.Context(), q); len(next) > 0 {
				beside[i] = next[0].Run
			}
		}
	}
	var born int64
	if err == nil {
		born, err = s.store.BornAt(a, name)
	}
	in := s.sched.turnOf(a, name, born)
	if in == nil && err == nil {
		in, err = s.store.TurnOf(a, name)
	}
	if in == nil && err == nil {
		in, err = s.lateTurn(is[0])
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "the run cannot be read: "+err.Error())
		return
	}
	reply(w, http.StatusOK, RunAnswer{is[0], beside[0], beside[1], in})
}

// apiAllRuns gives the runs of every agent, to find one: without their steps, which one agent's runs have.
func (s *Server) apiAllRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	s.replyRuns(w, r, RunQuery{}, allRunsLimit, allRunsLimit/2)
}

// replyRuns gives a query's runs, of one agent at most ofOne in 24 hours, and those of one agent with what Detail knows of them.
func (s *Server) replyRuns(w http.ResponseWriter, r *http.Request, q RunQuery, limit, ofOne int) {
	after, only, ok := paged(w, r.URL.Query())
	if !ok {
		return
	}
	q.Results, q.Number = only, r.URL.Query().Get("number")
	if q.Number != "" && !runNumber.MatchString(q.Number) {
		fail(w, http.StatusBadRequest, "number is a run's, such as 55")
		return
	}
	l, err := gather([]source{s.runsFrom(r.Context(), q)}, after, limit, ofOne)
	runs := []RunInfo{}
	for _, it := range l.Items {
		runs = append(runs, it.Run)
	}
	if err == nil && q.Agent != "" {
		err = s.store.Detail(runs)
	}
	s.gives(w, RunsAnswer{runs, l.More, l.LeftOut}, err)
}

func (s *Server) gives(w http.ResponseWriter, a RunsAnswer, err error) {
	if err != nil {
		fail(w, http.StatusInternalServerError, "the runs cannot be read: "+err.Error())
		return
	}
	for i := range a.Runs {
		a.Runs[i].Job = jobOf(a.Runs[i].Run)
	}
	a.Runs = append([]RunInfo{}, a.Runs...)
	reply(w, http.StatusOK, a)
}

// apiServer says what the server is, for the page.
func (s *Server) apiServer(w http.ResponseWriter, _ *http.Request, _ caller) {
	doc, _ := s.sched.status()
	var until int64
	s.mu.Lock()
	if s.people != nil {
		until = s.people.cert.Leaf.NotAfter.UnixMilli()
	}
	connected := len(s.sessions)
	s.mu.Unlock()
	reply(w, http.StatusOK, ServerAnswer{Name: s.cfg.Name, Version: version.Version, Started: s.started.UnixMilli(), TimeZone: s.zone,
		Agents: s.Agents(), Connected: connected, PeopleCertificateUntil: until, Schedules: len(doc.Schedules), Revision: doc.Revision,
		AboutList: s.aboutList()})
}

func (s *Server) apiRun(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	var body struct {
		given
		Despite Despite `json:"despite"`
	}
	if !body.read(w, r, &body, `{"reason": "...", "despite": ["pause", "freeze"]}, where despite may be left out`) {
		return
	}
	why, job := body.Reason, r.PathValue("job")
	if wrong := body.Despite.wrong(); wrong != "" {
		fail(w, http.StatusBadRequest, wrong)
		return
	}
	if !jobName.MatchString(job) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s is not a job's name, such as patch", short(job)))
		return
	}
	if !s.mayAsk(who, a, ofOneRun) {
		s.tooOften(w, r, who, "runs and aborts on one agent", ofOneRun)
		return
	}
	passed := ""
	run, _, err := s.ask(r.Context(), a, job, who.name, why, func() (err error) { // right before the agent is asked: it may have been paused since
		passed, err = s.mayRun(a, job, body.Despite)
		return err
	})
	asked := func(what, result string) {
		if passed != "" {
			s.log.Info(fmt.Sprintf("%s: %s asked for %s%s", a, who.name, job, passed), "agent", a, "job", job, "by", who.name, "reason", why)
		}
		s.note(Entry{Kind: actPerson, Text: what, By: who.name, Reason: why, Agent: a, Run: run, Result: result})
	}
	var refused Refused
	switch {
	case failInTheWay(w, err):
	case errors.As(err, &refused):
		asked("asked for "+job+passed+", which the agent refused: "+refused.Why, "refused")
		fail(w, http.StatusConflict, refused.Why)
	case errors.Is(err, ErrNotConnected):
		fail(w, http.StatusServiceUnavailable, s.away(a))
	case err != nil:
		s.log.Warn(fmt.Sprintf("asked %s for %s, for %s, and it may not have started: %v", a, job, who.name, err), "agent", a, "job", job,
			"by", who.name, "reason", why)
		asked("asked for "+job+passed+", and it may not have started: "+err.Error(), "")
		fail(w, http.StatusBadGateway, err.Error())
	default:
		asked("asked for a run"+passed, "")
		reply(w, http.StatusCreated, AskedAnswer{run, s.sched.freezeAt(s.now())})
	}
}

func (s *Server) apiAbort(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	if !runName.MatchString(r.PathValue("run")) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s is not a run's name, such as patch-15", short(r.PathValue("run"))))
		return
	}
	why, ok := reason(w, r)
	if !ok {
		return
	}
	if !s.mayAsk(who, a, ofOneRun) {
		s.tooOften(w, r, who, "runs and aborts on one agent", ofOneRun)
		return
	}
	switch err := s.AbortRun(a, r.PathValue("run"), who.name, why); {
	case errors.Is(err, ErrNotConnected):
		fail(w, http.StatusServiceUnavailable, s.away(a))
	case err != nil:
		fail(w, http.StatusBadRequest, err.Error())
	default:
		s.note(Entry{Kind: actPerson, Text: "asked to abort a run", By: who.name, Reason: why, Agent: a, Run: r.PathValue("run")})
		reply(w, http.StatusAccepted, map[string]string{"asked": "the run's messages say whether it was aborted"})
	}
}

// apiMessages writes a run's messages, one JSON object a line, and with follow those that come, until the run has
// ended, the caller goes, or followLimit. A run that the server does not have is waited for a little, as its first
// messages may still be on their way.
func (s *Server) apiMessages(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	run := r.PathValue("run")
	if !keptName.MatchString(run) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s is not a run's name, such as patch-15", short(run)))
		return
	}
	from, err := strconv.ParseUint(cmp.Or(r.URL.Query().Get("from"), "1"), 10, 64)
	if err != nil || from == 0 {
		fail(w, http.StatusBadRequest, "from is a message's number, from 1")
		return
	}
	last, err := strconv.ParseUint(cmp.Or(r.URL.Query().Get("last"), "0"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "last is how many of the run's last messages to give")
		return
	}
	follow := r.URL.Query().Get("follow") == "1"
	if follow {
		done, ok := s.following.start(who.key(), maxFollows)
		if !ok {
			fail(w, http.StatusTooManyRequests, fmt.Sprintf("%s follows %d runs already", who.name, maxFollows))
			return
		}
		defer done()
	}
	ctx, cancel := context.WithTimeout(r.Context(), followLimit)
	defer cancel()
	failed := func(err error) {
		s.log.Warn(fmt.Sprintf("cannot read %s's run %s", a, run), "agent", a, "run", run, "error", err)
	}
	enc := json.NewEncoder(w)
	flusher, _ := w.(http.Flusher)
	limit := http.NewResponseController(w)
	wrote := false
	for since := s.now(); ; {
		woken, done := s.news.wait(a, run) // before the reads, so that nothing stored in between is missed
		info, found, err := s.store.Run(a, run)
		ended := info.Result != "" // before the messages, so that they have its end
		if last > 0 && err == nil && found {
			if info.n > last {
				from = max(from, info.n-last+1)
			}
			last = 0
		}
		for err == nil && found {
			if ctx.Err() != nil || !s.stillGood(who) {
				done()
				return
			}
			var page []Numbered
			if page, err = s.store.Messages(a, run, from, msgsPage); err != nil || len(page) == 0 {
				break
			}
			if !wrote {
				w.Header().Set("Content-Type", "application/x-ndjson")
				wrote = true
			}
			for some := range slices.Chunk(page, msgsWrite) {
				limit.SetWriteDeadline(time.Now().Add(writeWait))
				for _, m := range some {
					msg := asMsg(m)
					if m.N == 1 && msg.By != "" { // the agent's word, and Detail has what the server knows
						runs := []RunInfo{{Agent: a, Run: run}}
						if err := s.store.Detail(runs); err != nil {
							s.log.Warn(fmt.Sprintf("cannot read who asked for %s's %s", a, run), "agent", a, "run", run, "error", err)
							msg.By = agentSays + msg.By
						} else {
							msg.By = runs[0].By
						}
					}
					if enc.Encode(msg) != nil { // the reader has gone, or does not read
						done()
						return
					}
				}
			}
			from = page[len(page)-1].N + 1
		}
		switch {
		case err != nil && !wrote:
			done()
			failed(err)
			fail(w, http.StatusInternalServerError, "the Upkeep server cannot read the run: "+err.Error())
			return
		case err != nil:
			done()
			failed(err)
			return
		case !found && (!follow || s.now().Sub(since) >= unknownRun):
			done()
			fail(w, http.StatusNotFound, fmt.Sprintf("the Upkeep server has no run %s of %s", run, a))
			return
		}
		if found && !wrote {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			wrote = true
		}
		if wrote && flusher != nil {
			limit.SetWriteDeadline(time.Now().Add(writeWait))
			flusher.Flush()
			limit.SetWriteDeadline(time.Time{}) // the answer may end much later, without another message
		}
		if found && (!follow || ended) {
			done()
			return
		}
		wait := time.NewTimer(unknownRun)
		select {
		case <-woken:
		case <-wait.C: // to see again whether a run that the server does not have has come, and whether the caller may still
		case <-ctx.Done():
		}
		wait.Stop()
		done()
		if ctx.Err() != nil || !s.stillGood(who) { // signed out, or the token or the session ended: within unknownRun
			return
		}
	}
}

func asMsg(m Numbered) Msg {
	e, l := m.Msg.GetEvent(), m.Msg.GetLine()
	return Msg{N: m.N, At: m.Msg.GetAtUnixMs(), Command: l.GetCommand(), Step: e.GetStep(), Text: e.GetText() + l.GetText(),
		Bad: e.GetBad(), Result: e.GetResult(), By: e.GetBy()}
}
