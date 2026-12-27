package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// How somebody uses upkeepctl as themself (decision 54). Signed in to the page, they ask it for a code, and type that into
// upkeepctl sign-in, which gets a session of its own for it: with their name and role, for as long as the page's session has
// left, and it ends with that one. So upkeepctl needs nothing of the provider's, and nobody who is not signed in can make the
// server keep anything.
const codeFor = 2 * time.Minute

// codeLetters are the letters and digits of a code, without those that look like others. 12 of them are 60 bits.
const codeLetters = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// cliCode is a code that upkeepctl can use once, and the page's session that it is from.
type cliCode struct {
	session [32]byte
	until   time.Time
}

// newCode makes a code for the page's session with this key, as 7K2M-0QXR-V9TD, in place of the last one of that session.
func (in *signIn) newCode(session [32]byte) (string, time.Time) {
	b := make([]byte, 12)
	rand.Read(b)
	for i := range b {
		b[i] = codeLetters[b[i]&31]
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	now := in.now()
	for k, c := range in.codes {
		if c.session == session || !now.Before(c.until) {
			delete(in.codes, k)
		}
	}
	until := now.Add(codeFor)
	in.codes[sha256.Sum256(b)] = cliCode{session, until}
	return string(b[:4]) + "-" + string(b[4:8]) + "-" + string(b[8:]), until
}

// readCode is a code as somebody typed it: small letters, spaces and what looks like another are fine.
var readCode = strings.NewReplacer("-", "", " ", "", "O", "0", "I", "1", "L", "1")

// takeCode gives upkeepctl a session for a code, which nobody can use again, and says whose oldest one it ended for that.
func (in *signIn) takeCode(code string) (token string, p person, ended string, ok bool) {
	key := sha256.Sum256([]byte(readCode.Replace(strings.ToUpper(strings.TrimSpace(code)))))
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.codes[key]
	delete(in.codes, key)
	now := in.now()
	if !ok || !now.Before(c.until) {
		return "", person{}, "", false
	}
	p, ok = in.good(c.session)
	if !ok {
		return "", person{}, "", false
	}
	p.made, p.page = now, c.session
	token = random()
	return token, p, in.make(sha256.Sum256([]byte(token)), p), true
}

// endOf ends the sessions of upkeepctl that are from the page's session with this key, or gives them its new key. in.mu is held.
func (in *signIn) endOf(page [32]byte, renewed *[32]byte) {
	for k, p := range in.sessions {
		if p.page != page || p.page == ([32]byte{}) {
			continue
		}
		if delete(in.sessions, k); renewed != nil {
			p.page = *renewed
			in.sessions[k] = p
		}
	}
}

// apiCode gives somebody who is signed in to the page a code for upkeepctl. As upkeepctl can then do all that they can, it
// takes the second factor that a change takes.
func (s *Server) apiCode(w http.ResponseWriter, r *http.Request, who caller) {
	switch {
	case !who.person || who.cli:
		fail(w, http.StatusForbidden, "a code is for somebody who is signed in to the web interface")
		return
	case !s.in.fromPage(r):
		if s.callerSays(who) {
			s.log.Warn("refused "+who.name+" a code for upkeepctl: the request is not from the web interface", "person", who.name, "sub", who.sub, "origin", short(r.Header.Get("Origin")),
				"from", r.RemoteAddr)
		}
		fail(w, http.StatusForbidden, "this does not come from the web interface at "+s.in.cfg.URL+", so it is not done")
		return
	case roles[who.role] > roles["viewer"] && s.in.cfg.SecondFactor != nil && !who.strong:
		reply(w, http.StatusForbidden, map[string]any{"error": "confirm with a second factor first", "second_factor": true})
		return
	}
	if !s.mayAsk(who, "", anyChange) {
		s.tooOften(w, r, who, "changes and codes", anyChange)
		return
	}
	code, until := s.in.newCode(who.session)
	s.log.Info(who.name+" asked for a code to sign in to upkeepctl", "person", who.name, "sub", who.sub, "from", r.RemoteAddr)
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusOK, map[string]any{"code": code, "until": until.UnixMilli(), "session_until": who.until.UnixMilli()})
}

// apiSignIn takes a code from upkeepctl, from anybody who has one.
func (s *Server) apiSignIn(w http.ResponseWriter, r *http.Request) {
	if s.in == nil {
		fail(w, http.StatusNotFound, "nobody can sign in to this Upkeep server: its server.yaml has no people.sign_in. Use an API token")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "the body is not {\"code\": \"...\"}")
		return
	}
	token, p, ended, ok := s.in.takeCode(body.Code)
	if !ok {
		if s.strangerSays() {
			s.log.Warn("refused a sign-in to upkeepctl: its code is not one, or was used, or is too old", "from", r.RemoteAddr)
		}
		fail(w, http.StatusForbidden, "the code is not good: each works once, for two minutes. Get another one in the web interface at "+s.in.cfg.URL)
		return
	}
	s.in.saysEnded(ended)
	s.log.Info(p.name+" signed in to upkeepctl, as "+p.role, "person", p.name, "sub", p.sub, "role", p.role, "from", r.RemoteAddr)
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusOK, map[string]any{"token": token, "name": p.name, "role": p.role, "until": p.until.UnixMilli()})
}

// apiSignOut ends the session of upkeepctl that asks for it.
func (s *Server) apiSignOut(w http.ResponseWriter, r *http.Request, who caller) {
	if !who.cli {
		fail(w, http.StatusBadRequest, "only a sign-in of upkeepctl ends like this")
		return
	}
	s.in.mu.Lock()
	delete(s.in.sessions, who.session)
	s.in.mu.Unlock()
	s.log.Info(who.name+" signed out of upkeepctl", "person", who.name, "sub", who.sub, "from", r.RemoteAddr)
	reply(w, http.StatusOK, map[string]string{"signed_out": who.name})
}
