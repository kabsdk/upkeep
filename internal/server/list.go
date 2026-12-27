package server

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/setup"
)

// Whom the server lets in: the agents in the list of machines, each by its name and its key together (decision 82). The server never
// writes it. It looks at it every 30 seconds, so whoever's line is taken out there is out.

// roster is what the list said when the server took it. Nobody changes one: a newer one takes its place.
type roster struct {
	names  []string // of every agent in it, sorted
	agents map[string]machines.Machine
	bad    []machines.Problem // the lines that count for nobody
	odd    []machines.Problem
	data   []byte
	empty  bool // no line of it counts, not even a server's
}

func newRoster(data []byte) *roster {
	l := machines.Read(data)
	return &roster{names: slices.Sorted(maps.Keys(l.Agents)), agents: l.Agents, bad: l.Bad, odd: l.Odd, data: data, empty: l.Empty()}
}

// has says whether an agent is in the list, also without a key.
func (r *roster) has(agent string) bool { _, ok := r.agents[agent]; return ok }

// expected are the agents that can connect.
func (r *roster) expected() []string {
	return slices.DeleteFunc(slices.Clone(r.names), func(a string) bool { return r.agents[a].Key == nil })
}

// wrong are the lines that are not right, for people, or as many as are told one by one.
func (r *roster) wrong() (all []string) {
	for _, p := range slices.Concat(r.bad, r.odd) {
		all = append(all, p.String())
	}
	return few(all)
}

// few are as many lines as people are told one by one, and how many more there are.
func few(all []string) []string {
	if n := len(all) - machines.Most; n > 0 {
		return append(all[:machines.Most:machines.Most], "and "+count(n, "more line"))
	}
	return all
}

// refuses is why the server does not let in whoever has that name and key, or nothing if it does.
func (r *roster) refuses(name string, key keys.Hash) string {
	m, ok := r.agents[name]
	if !ok {
		for _, p := range r.bad {
			if p.Name == name {
				return "its line in the list of machines does not count: " + p.String()
			}
		}
		return "it is not in the list of machines"
	}
	if m.Key == nil {
		return "the list of machines has no key (none) for it"
	}
	if *m.Key != key {
		return "the list of machines has another key for it"
	}
	return ""
}

// refuses is why the server does not let in whoever has that name and key, or nothing if it does. Who has shown a key that is in the list, and is
// quarantined or has a key that is out, hears that on its stream: see admits. s.mu is held.
func (s *Server) refuses(name string, key keys.Hash) string {
	r := s.list.Load()
	if r.empty && s.listed.why != "" {
		return "the Upkeep server cannot use its list of machines, so it knows nobody: " + s.listed.why
	}
	return r.refuses(name, key)
}

// listState is how it is with the file, apart from the roster that came from it.
type listState struct {
	why string // it cannot be used, or nothing if it can
	no  bool   // and that is because it is not there
}

// errChanging says that the list was changed between two looks at it.
var errChanging = errors.New("it is being written right now; the Upkeep server looks at it again within 30 seconds")

// readList reads the list, and says why it cannot be used, if it cannot.
func (s *Server) readList() (*roster, listState) {
	data, err := s.machine.ReadList()
	if err != nil {
		return nil, listState{why: err.Error(), no: errors.Is(err, agentconfig.ErrNotExist)}
	}
	r := newRoster(data)
	if r.empty {
		why := s.machine.List + " has no line that counts"
		if s.Agents() > 0 {
			why += ". To put the last agent out, keep its line, with none in place of the hash"
		}
		return nil, listState{why: why}
	}
	return r, listState{}
}

// lookAtList takes the list if it has changed, and gives why it cannot, if it cannot. Two looks have to see the same, as whoever writes the
// file may be in the middle of that.
func (s *Server) lookAtList() error {
	s.listing.Lock()
	defer s.listing.Unlock()
	return s.look()
}

// look is lookAtList for who holds listing.
func (s *Server) look() error {
	r, st := s.readList()
	if st == s.listed && (r == nil || bytes.Equal(r.data, s.list.Load().data)) {
		if st.why != "" {
			return errors.New(st.why)
		}
		return nil
	}
	time.Sleep(s.settle)
	if again, st2 := s.readList(); st2 != st || r != nil && !bytes.Equal(again.data, r.data) {
		return errChanging
	}
	was := s.listed
	s.mu.Lock()
	s.listed = st
	s.mu.Unlock()
	if st.why != "" {
		s.log.Error(fmt.Sprintf("the list of machines cannot be used, so %s: %s", pick(s.Agents() > 0, "the Upkeep server goes on with the one it had", nobody), st.why), "file", s.machine.List)
		return errors.New(st.why)
	}
	if was.why != "" {
		s.log.Info("the list of machines can be used now", "file", s.machine.List)
	}
	s.takeList(r)
	return nil
}

// takeList has the server go by another roster: whoever is not in it is out, on the spot.
func (s *Server) takeList(r *roster) {
	old := s.list.Load()
	var known map[string]*AgentConfig
	if slices.ContainsFunc(r.names, func(a string) bool { return !old.has(a) }) {
		var err error
		if known, err = s.store.Configs(); err != nil { // the agents say it again when they connect
			s.log.Warn("cannot read what the new agents in the list said of their configs before", "error", err)
		}
	}
	was := s.takePairs(r)
	s.mu.Lock()
	s.list.Store(r)
	s.fresh = false
	out := map[*agentConn]string{}
	for name, c := range s.conns { // also one whose key is out: the list has another one now, or had
		if why := s.refuses(name, c.key); why != "" {
			out[c] = why
		} else if o := s.outOf(name, c.key); o != nil { // since now: another agent that is quarantined has it in this list
			out[c] = keyIsOut
			s.log.Warn(name+": "+o.Why(s.sched.when), "agent", name)
		}
	}
	for _, a := range r.names {
		if _, heard := s.configs[a]; !heard && !old.has(a) && known[a] != nil {
			s.configs[a] = known[a]
		}
	}
	for a := range s.turnedAway {
		if r.has(a) != old.has(a) {
			delete(s.turnedAway, a)
		}
	}
	places := s.places
	s.mu.Unlock()
	for c, why := range out {
		c.end(fmt.Errorf("%w%s: %s", errPutOut, c.name, why))
	}
	s.sayOdd(r, old)
	if was != nil { // else the server starts, and firstList says it
		s.sayChanges(old, r, was, "")
		s.saveKeys()
	}
	if places != nil {
		places.resize(placesFor(r))
	}
	s.metricsChanged()
}

// nobody is what comes of a list without an agent.
const nobody = "no agent can connect"

// rootHere is who changed the list, as nobody else can.
const rootHere = "root" + onServer

func union[V any](a, b map[string]V) map[string]V {
	all := map[string]V{}
	maps.Copy(all, a)
	maps.Copy(all, b)
	return all
}

// sayChanges says in the log and in the feed what became of each agent. was are the keys that the agents had had until then: the server may
// have been off since, or without a list. It notes no agent without a key, so those are from old, the list before, and seen, which the server
// says at its start, cannot tell whether one that has a key now was there without.
func (s *Server) sayChanges(old, now *roster, was map[string][]Pair, seen string) {
	before := &roster{agents: map[string]machines.Machine{}}
	for a, m := range old.agents {
		if m.Key == nil {
			before.agents[a] = m
		}
	}
	for a, pairs := range was {
		if i := slices.IndexFunc(pairs, func(p Pair) bool { return p.Gone == 0 }); i >= 0 {
			before.agents[a] = machines.Machine{Name: a, Key: &pairs[i].Key}
		}
	}
	for _, a := range slices.Sorted(maps.Keys(union(before.agents, now.agents))) {
		what := change(before, now, a)
		if what == "" {
			continue
		}
		if key := now.agents[a].Key; key != nil {
			if _, had := before.agents[a]; !had && seen != "" {
				what = "gave the agent the key " + key.Short() + " in the list of machines"
			}
			s.mu.Lock()
			others := setup.AsAnothers(a, s.out(*key))
			s.mu.Unlock()
			if i := find(was[a], *key); others != nil && (i < 0 || was[a][i].Out == 0) {
				what += ". A quarantine of " + others.Of + " put that key out on " + s.sched.when(others.At) + ", so the Upkeep server refuses it"
			} else if i >= 0 && was[a][i].Out != 0 {
				what += ". A quarantine put that key out on " + s.sched.when(was[a][i].Out) + ", so the Upkeep server refuses it"
			} else if i >= 0 {
				what += ". It had that key before, until " + s.sched.when(was[a][i].Gone)
			}
		}
		what += seen
		s.log.Info(fmt.Sprintf("%s: %s %s", a, rootHere, what), "agent", a)
		s.toSay(Entry{Kind: actPerson, Text: what, By: rootHere, Agent: a})
	}
}

// change says what became of an agent from one roster to the next, or nothing.
func change(old, now *roster, agent string) string {
	was, had := old.agents[agent]
	is, has := now.agents[agent]
	switch {
	case !has:
		return "took the agent out of the list of machines"
	case !had && is.Key == nil:
		return "put the agent in the list of machines, without a key"
	case !had:
		return "put the agent in the list of machines, with the key " + is.Key.Short()
	case was.Key == nil && is.Key == nil:
		return ""
	case is.Key == nil:
		return fmt.Sprintf("took the agent's key, %s, out of the list of machines", was.Key.Short())
	case was.Key == nil:
		return fmt.Sprintf("gave the agent its key in the list of machines, %s", is.Key.Short())
	case *was.Key != *is.Key:
		return fmt.Sprintf("gave the agent another key in the list of machines, %s in place of %s", is.Key.Short(), was.Key.Short())
	}
	return ""
}

// sayOdd logs what is wrong with lines of the list that the one before did not have.
func (s *Server) sayOdd(r, old *roster) {
	var all []machines.Problem
	for _, p := range slices.Concat(r.bad, r.odd) {
		if old == nil || !slices.ContainsFunc(slices.Concat(old.bad, old.odd), func(o machines.Problem) bool { return o.Msg == p.Msg && o.Name == p.Name }) {
			all = append(all, p)
		}
	}
	for i, p := range all {
		if i == machines.Most {
			s.log.Warn(fmt.Sprintf("%s has %s that are not right", s.machine.List, count(len(all)-i, "more line")), "file", s.machine.List)
			break
		}
		s.log.Warn(fmt.Sprintf("%s, %s", s.machine.List, p), "file", s.machine.List)
	}
}

// firstList says how it is with the list when the server starts. knows is whether agents were there before: else it is a new server, and
// that it has no list yet is no mistake. held and had are from the database, and count from the same moment on: a look at the list before that
// says nothing, a quarantine is refused, and after it both know what was there.
func (s *Server) firstList(held map[string]Held, had map[string][]Pair, knows bool) {
	s.listing.Lock()
	defer s.listing.Unlock()
	s.mu.Lock()
	s.held, s.pairs, s.outs = held, had, nil
	s.mu.Unlock()
	r := s.list.Load()
	if was := s.takePairs(r); !r.empty && len(was) > 0 {
		s.sayChanges(r, r, was, ". The Upkeep server saw that as it started")
	} else if n := len(r.expected()); n > 0 { // a database that knows of none: nobody can say when they came
		what := fmt.Sprintf("the Upkeep server notes from now on which keys its agents have had, and begins with %s", count(n, "key"))
		s.log.Info(what)
		s.toSay(Entry{Kind: actConnection, Text: what})
	}
	s.saveKeys()
	s.mu.Lock()
	st := s.listed
	s.fresh = st.no && !knows
	s.mu.Unlock()
	switch {
	case st.no && !knows:
		s.log.Info(fmt.Sprintf("there is no %s yet, so %s. An agent's machine prints the command that adds it here when it registers, and later with sudo upkeep-agent key", s.machine.List, nobody))
	case st.why != "":
		s.log.Error(fmt.Sprintf("the list of machines cannot be used, so %s: %s", nobody, st.why), "file", s.machine.List)
	}
	s.sayOdd(s.list.Load(), nil)
}

// listProblem is why the list cannot be used, for the page, or nothing.
func (s *Server) listProblem() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fresh && s.listed.no {
		return ""
	}
	return s.listed.why
}

func (s *Server) aboutList() AboutList {
	return AboutList{ListProblem: s.listProblem(), ListLines: append(s.list.Load().wrong(), s.putOutInList()...), Refused: s.strangersNow(),
		AlsoQuarantined: s.quarantinedToo()}
}

// QuarantinedToo is the quarantine of an agent that is not in the list, which goes on: an old list would bring the agent back.
type QuarantinedToo struct {
	Name string `json:"name"`
	Action
}

func (s *Server) quarantinedToo() (all []QuarantinedToo) {
	list := s.list.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range slices.Sorted(maps.Keys(s.held)) {
		if q := s.held[a].Quarantined; q != nil && !list.has(a) {
			all = append(all, QuarantinedToo{a, *q})
		}
	}
	return all
}

// Refusal is somebody whom the server did not let in, by the name that they gave. That is not sure to be theirs.
type Refusal struct {
	Name  string `json:"name,omitempty"`
	From  string `json:"from"` // their address
	Why   string `json:"why"`
	At    int64  `json:"at"`    // Unix milliseconds of the last time
	Times int    `json:"times"` // within the last hour or so
}

const (
	refusalKept   = time.Hour
	strangersKept = 20 // whose names are not in the list, as whoever reaches the port can make those up
	turnedKept    = 8  // reasons and addresses for each name in the list, as whoever reaches the port can give that too
)

// noName is where turnedAway has somebody from that address who gave no name. No agent has such a one.
func noName(host string) string { return "from " + host }

// turnAway notes somebody whom the server does not let in, or who does not let the server in and has no name, for the log and for the page.
func (s *Server) turnAway(name, from, why string) {
	host := cmp.Or(addressOnly(from), from)
	at := cmp.Or(name, noName(host))
	now := s.now()
	s.mu.Lock()
	if s.turnedAway == nil {
		s.turnedAway = map[string]Refusal{}
	}
	r := s.turnedAway[at]
	if now.Sub(time.UnixMilli(r.At)) >= refusalKept {
		r = Refusal{}
	}
	s.turnedAway[at] = Refusal{Name: name, From: host, Why: why, At: now.UnixMilli(), Times: r.Times + 1}
	list, strangers, first := s.list.Load(), 0, ""
	known, say := list.has(name), (*turned)(nil)
	if known || name == "" {
		say = s.turned(name, from, why, now)
	}
	for n, r := range s.turnedAway {
		if list.has(n) {
			continue
		}
		if strangers++; first == "" || r.At < s.turnedAway[first].At {
			first = n
		}
	}
	if strangers > strangersKept {
		delete(s.turnedAway, first)
	}
	s.mu.Unlock()
	if name != "" && !known {
		s.refuse(from, inTheName(name, why))
	} else if say != nil {
		s.logTurned(*say)
	}
}

// turned counts a refusal of somebody who came in the name of an agent in the list, or who gave none, and gives what the log is to say of it, or
// nil. Each reason and address is there once, and then once an hour with how often it was since, so agents that try all the time do not hide each
// other. What comes from too many addresses is counted together. s.mu is held.
func (s *Server) turned(name, from, why string, now time.Time) *turned {
	all, most := &s.nameless, strangersKept
	if name != "" {
		all, most = &s.nameOf(name).turned, turnedKept
	}
	if *all == nil {
		*all = map[string]*turned{}
	}
	what := why + " " + hostOf(from)
	if (*all)[what] == nil && len(*all) >= most {
		what = ""
	}
	t := (*all)[what]
	if t == nil {
		t = &turned{agent: name, many: what == ""}
		(*all)[what] = t
	}
	t.times, t.from, t.why = t.times+1, from, why
	return s.sayTurned(t, now)
}

// sayTurned is what the log is to say of t now, or nil. s.mu is held.
func (s *Server) sayTurned(t *turned, now time.Time) *turned {
	if t.times == 0 || !t.at.IsZero() && now.Sub(t.at) < refusalKept || !s.hourly.Take(now, refusedMost) {
		return nil
	}
	said := *t
	t.at, t.times = now, 0
	return &said
}

// turnedLeft is what the log has not said yet of these: of each whose hour is over. s.mu is held.
func (s *Server) turnedLeft(of map[string]*turned, now time.Time) (left []turned) {
	for what, t := range of {
		over := now.Sub(t.at) >= refusalKept
		if say := s.sayTurned(t, now); say != nil {
			left = append(left, *say)
		} else if over && t.times == 0 {
			delete(of, what)
		}
	}
	return left
}

// turnedOver is what the log has not said yet of those who came in the name of the agent n, or without a name from its address, as it is there
// itself now. Their hours go on, and this is once an hour too: an agent that connects again and again would fill the log. s.mu is held.
func (s *Server) turnedOver(n *name, from string, now time.Time) (left []turned) {
	if now.Sub(n.over) < refusalKept {
		return nil
	}
	say := func(t *turned) {
		if t.times > 0 && s.hourly.Take(now, refusedMost) {
			left = append(left, *t)
			t.times, n.over = 0, now
		}
	}
	for _, t := range n.turned {
		say(t)
	}
	for _, t := range s.nameless {
		if !t.many && hostOf(t.from) == hostOf(from) {
			say(t)
		}
	}
	return left
}

func (s *Server) logTurned(all ...turned) {
	for _, t := range all {
		where := ""
		if t.many {
			where = " from several addresses"
		}
		if t.agent == "" {
			what := fmt.Sprintf("somebody at %s refused the Upkeep server", t.from)
			if t.times > 1 {
				what = fmt.Sprintf("the Upkeep server was refused %s%s, the last from %s", count(t.times, "more time"), where, t.from)
			}
			s.log.Warn(what, "from", t.from, "error", t.why, "times", t.times)
			continue
		}
		what := "refused a connection from " + t.from
		if t.times > 1 {
			what = fmt.Sprintf("refused %s%s, the last from %s", count(t.times, "more connection"), where, t.from)
		}
		s.log.Warn(what, "from", t.from, "error", inTheName(t.agent, t.why), "agent", t.agent, "times", t.times)
	}
}

func inTheName(name, why string) error { return fmt.Errorf("it says that it is %s, and %s", name, why) }

// refusals are those that are not too long ago, of agents in the list or of names that are not. s.mu is held.
func (s *Server) refusalOf(name string) *Refusal {
	r, ok := s.turnedAway[name]
	if !ok || s.now().Sub(time.UnixMilli(r.At)) >= refusalKept {
		return nil
	}
	return &r
}

// strangersNow are those whom the server did not let in lately and whose names are not in its list, the last first.
func (s *Server) strangersNow() []Refusal {
	list := s.list.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []Refusal
	for n := range s.turnedAway {
		if r := s.refusalOf(n); r != nil && !list.has(n) {
			all = append(all, *r)
		}
	}
	slices.SortFunc(all, func(a, b Refusal) int { return cmp.Or(cmp.Compare(b.At, a.At), strings.Compare(a.Name, b.Name)) })
	return all
}

// Agents is how many the list has now.
func (s *Server) Agents() int { return len(s.list.Load().names) }

// KnowsPath is where root asks what the server knows, which is a setup.Known.
const KnowsPath = "/api/v1/machines"

func (s *Server) apiKnows(w http.ResponseWriter, _ *http.Request, _ caller) {
	r := s.list.Load()
	if r.empty {
		r = nil
	}
	s.mu.Lock()
	is := knownOf(r, s.pairs, s.held)
	s.mu.Unlock()
	reply(w, http.StatusOK, is)
}

// ListPath is where root has the server read its list at once.
const ListPath = "/api/v1/machines/read"

// apiReadList does that, and says how many agents the list has.
func (s *Server) apiReadList(w http.ResponseWriter, _ *http.Request, _ caller) {
	if err := s.lookAtList(); err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	reply(w, http.StatusOK, map[string]int{"agents": s.Agents()})
}
