package server

import (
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
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/link"
)

// The people port (decision 19): HTTPS with the server's certificate, never a client certificate, and an API token for
// each program that uses it. Its API is JSON:
//
//	GET  /api/v1/agents                                   the agents, and whether each is connected
//	GET  /api/v1/agents/{agent}/runs                      an agent's runs, the latest first
//	POST /api/v1/agents/{agent}/jobs/{job}/run            ask the agent to run a job: {"reason": "..."}
//	POST /api/v1/agents/{agent}/runs/{run}/abort          ask the agent to abort a run: {"reason": "..."}
//	GET  /api/v1/agents/{agent}/runs/{run}/messages       a run's messages, one JSON object a line, from ?from=N;
//	                                                      with ?follow=1, also those that come, until the run ends
//
// The schedules have their own part of the API, in api_schedules.go. Every action has a reason, for the audit log, which
// says who asked: the token's name.

// The most of a request's parts that the API reads; the longest a run is followed in one request, and how long one that
// the server doesn't have yet is waited for; the most runs one token follows at once; how many runs and messages it
// gives at most at once.
const (
	apiHeaders  = 16 << 10
	apiBody     = 8 << 10
	followLimit = 6 * time.Hour
	unknownRun  = 30 * time.Second
	maxFollows  = 16
	runsLimit   = 200
	msgsPage    = 1000
)

// following counts the runs that each token follows now.
type following struct {
	mu sync.Mutex
	n  map[string]int
}

// start says whether the token may follow one more, and if it may, done is called when it is over.
func (f *following) start(token string) (done func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[token] >= maxFollows {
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
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

// ServePeople serves the people port on l until ctx ends.
func (s *Server) ServePeople(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agents", s.allow("viewer", s.apiAgents))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs", s.allow("viewer", s.apiRuns))
	mux.HandleFunc("POST /api/v1/agents/{agent}/jobs/{job}/run", s.allow("operator", s.apiRun))
	mux.HandleFunc("POST /api/v1/agents/{agent}/runs/{run}/abort", s.allow("operator", s.apiAbort))
	mux.HandleFunc("GET /api/v1/agents/{agent}/runs/{run}/messages", s.allow("viewer", s.apiMessages))
	s.handleSchedules(mux)
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: apiHeaders,
		BaseContext: func(net.Listener) context.Context { return ctx },
		TLSConfig:   &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{s.cert}},
		ErrorLog:    nil}
	go func() {
		<-ctx.Done()
		hs.Close()
	}()
	err := hs.ServeTLS(l, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type caller struct {
	name string
	role string
}

type handler func(w http.ResponseWriter, r *http.Request, who caller)

// allow takes a request only with a token that the config has, hasn't expired, and has the role or a higher one.
func (s *Server) allow(role string, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, why := s.token(r)
		if why != "" {
			s.log.Warn("the people port refused a request: "+why, "from", r.RemoteAddr, "method", r.Method, "path", r.URL.Path)
			w.Header().Set("WWW-Authenticate", `Bearer realm="upkeep"`)
			fail(w, http.StatusUnauthorized, why)
			return
		}
		if roles[who.role] < roles[role] {
			s.log.Warn(fmt.Sprintf("%s, a %s, may not %s %s", who.name, who.role, r.Method, r.URL.Path), "token", who.name,
				"from", r.RemoteAddr)
			fail(w, http.StatusForbidden, fmt.Sprintf("the token %s is a %s's, and this needs an %s or more", who.name, who.role, role))
			return
		}
		h(w, r, who)
	}
}

// token is who sent the request, by its API token, or why nobody is.
func (s *Server) token(r *http.Request) (caller, string) {
	if s.cfg.People == nil {
		return caller{}, "the server has no tokens"
	}
	auth := r.Header.Get("Authorization")
	secret, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || secret == "" {
		return caller{}, "no API token: send Authorization: Bearer and the token"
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
	if found == nil {
		return caller{}, "an API token that the server doesn't have"
	}
	end, _ := time.Parse(time.DateOnly, found.Expires)
	if !s.now().Before(end) {
		return caller{}, fmt.Sprintf("the API token %s expired on %s", found.Name, found.Expires)
	}
	return caller{found.Name, found.Role}, ""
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
	if !s.agents[a] {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s isn't in the Upkeep server's list of agents", short(a)))
		return "", false
	}
	return a, true
}

// reason is the reason a request gives for an action, which it must.
func reason(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Reason string `json:"reason"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, apiBody))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "the body isn't {\"reason\": \"...\"}: "+err.Error())
		return "", false
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" || len(body.Reason) > link.MaxReason {
		fail(w, http.StatusBadRequest, fmt.Sprintf("every action needs a reason, for the audit log, of at most %d bytes", link.MaxReason))
		return "", false
	}
	return body.Reason, true
}

func (s *Server) apiAgents(w http.ResponseWriter, _ *http.Request, _ caller) {
	all := []AgentInfo{}
	for _, a := range s.cfg.Agents {
		all = append(all, AgentInfo{Name: a, Connected: s.session(a) != nil})
	}
	slices.SortFunc(all, func(a, b AgentInfo) int { return strings.Compare(a.Name, b.Name) })
	reply(w, http.StatusOK, map[string]any{"agents": all})
}

func (s *Server) apiRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	runs, err := s.store.Runs(a, runsLimit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the runs can't be read: "+err.Error())
		return
	}
	if runs == nil {
		runs = []RunInfo{}
	}
	reply(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) apiRun(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	why, ok := reason(w, r)
	if !ok {
		return
	}
	run, err := s.Ask(r.Context(), a, r.PathValue("job"), who.name, why)
	var refused Refused
	switch {
	case errors.As(err, &refused):
		fail(w, http.StatusConflict, refused.Why)
	case errors.Is(err, ErrNotConnected):
		fail(w, http.StatusServiceUnavailable, a+" isn't connected to the Upkeep server")
	case err != nil:
		fail(w, http.StatusBadGateway, err.Error())
	default:
		reply(w, http.StatusCreated, map[string]string{"run": run})
	}
}

func (s *Server) apiAbort(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	if !runName.MatchString(r.PathValue("run")) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s isn't a run's name, such as patch-15", short(r.PathValue("run"))))
		return
	}
	why, ok := reason(w, r)
	if !ok {
		return
	}
	switch err := s.AbortRun(a, r.PathValue("run"), who.name, why); {
	case errors.Is(err, ErrNotConnected):
		fail(w, http.StatusServiceUnavailable, a+" isn't connected to the Upkeep server")
	case err != nil:
		fail(w, http.StatusBadRequest, err.Error())
	default:
		reply(w, http.StatusAccepted, map[string]string{"asked": "the run's messages say whether it was aborted"})
	}
}

// apiMessages writes a run's messages, one JSON object a line, and with follow those that come, until the run has
// ended, the caller goes, or followLimit. A run that the server doesn't have is waited for a little, as its first
// messages may still be on their way.
func (s *Server) apiMessages(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	run := r.PathValue("run")
	if !runName.MatchString(run) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s isn't a run's name, such as patch-15", short(run)))
		return
	}
	from, err := strconv.ParseUint(cmp.Or(r.URL.Query().Get("from"), "1"), 10, 64)
	if err != nil || from == 0 {
		fail(w, http.StatusBadRequest, "from is a message's number, from 1")
		return
	}
	follow := r.URL.Query().Get("follow") == "1"
	if follow {
		done, ok := s.following.start(who.name)
		if !ok {
			fail(w, http.StatusTooManyRequests, fmt.Sprintf("the token %s follows %d runs already", who.name, maxFollows))
			return
		}
		defer done()
	}
	ctx, cancel := context.WithTimeout(r.Context(), followLimit)
	defer cancel()
	failed := func(err error) {
		s.log.Warn(fmt.Sprintf("can't read %s's run %s", a, run), "agent", a, "run", run, "error", err)
	}
	enc := json.NewEncoder(w)
	flusher, _ := w.(http.Flusher)
	wrote := false
	for since := s.now(); ; {
		woken, done := s.news.wait(a, run) // before the reads, so that nothing stored in between is missed
		info, found, err := s.store.Run(a, run)
		ended := info.Result != "" // before the messages, so that they have its end
		for err == nil && found {
			var page []Numbered
			if page, err = s.store.Messages(a, run, from, msgsPage); err != nil || len(page) == 0 {
				break
			}
			if !wrote {
				w.Header().Set("Content-Type", "application/x-ndjson")
				wrote = true
			}
			for _, m := range page {
				enc.Encode(asMsg(m))
			}
			from = page[len(page)-1].N + 1
		}
		switch {
		case err != nil && !wrote:
			done()
			failed(err)
			fail(w, http.StatusInternalServerError, "the server can't read the run: "+err.Error())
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
			flusher.Flush()
		}
		if found && (!follow || ended) {
			done()
			return
		}
		wait := time.NewTimer(unknownRun)
		select {
		case <-woken:
		case <-wait.C: // to see again whether a run that the server doesn't have has come
		case <-ctx.Done():
		}
		wait.Stop()
		done()
		if ctx.Err() != nil {
			return
		}
	}
}

func asMsg(m Numbered) Msg {
	e, l := m.Msg.GetEvent(), m.Msg.GetLine()
	return Msg{N: m.N, At: m.Msg.GetAtUnixMs(), Command: l.GetCommand(), Step: e.GetStep(), Text: e.GetText() + l.GetText(),
		Bad: e.GetBad(), Result: e.GetResult(), By: e.GetBy()}
}
