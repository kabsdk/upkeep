package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/setup"
)

// What a person decided about an agent on the server (decision 51): paused, whole or only a job of it (decision 95), so that the schedules
// skip that, or quarantined, so that the server does not take its connection. The store keeps both. A pause may have an end; a quarantine
// only a person ends.

// Held is what holds an agent back.
type Held struct {
	Paused      *Pause    `json:"paused,omitempty"`   // also one that is over, as the clock may go back to before its end
	EndSaid     bool      `json:"end_said,omitempty"` // whether the log and the feed have its end
	Jobs        JobPauses `json:"jobs,omitempty"`
	Quarantined *Action   `json:"quarantined,omitempty"`
	// While it is quarantined: the key that the list of machines had for it when that began, or none. That is the one that the machine may have
	// kept, and the only one from before that can be let in again, if a person says so. Empty until the server knows: see knowBefore.
	Before string `json:"before,omitempty"`
}

// JobPauses are the pauses of single jobs on an agent, by job. Copies of a Held share one, so whoever changes it has to clone it first.
type JobPauses map[string]JobPause

// JobPause is one of them.
type JobPause struct {
	Pause
	EndSaid bool `json:"end_said,omitempty"`
}

// at are those that are not over.
func (j JobPauses) at(now time.Time) JobPauses {
	var on JobPauses
	for job, p := range j {
		if p.over(now) {
			continue
		}
		if on == nil {
			on = JobPauses{}
		}
		on[job] = p
	}
	return on
}

// of is the pause of a job, or nil.
func (j JobPauses) of(job string) *Pause {
	if p, ok := j[job]; ok {
		return &p.Pause
	}
	return nil
}

// plain are they as the API gives them.
func (j JobPauses) plain() map[string]Pause {
	if len(j) == 0 {
		return nil
	}
	all := map[string]Pause{}
	for job, p := range j {
		all[job] = p.Pause
	}
	return all
}

// String names all of them, each with who paused it: Activity and the log have no other word of those that ended with the agent's.
func (j JobPauses) String() string {
	var each []string
	for _, job := range slices.Sorted(maps.Keys(j)) {
		each = append(each, job+" (paused by "+j[job].By+")")
	}
	return allOf(each)
}

// nothing says whether h holds nothing back.
func (h Held) nothing() bool { return reflect.DeepEqual(h, Held{}) }

// pauses are all that h has, by job, with the one of the whole agent under "".
func (h Held) pauses() JobPauses {
	all := JobPauses{}
	maps.Copy(all, h.Jobs)
	if h.Paused != nil {
		all[""] = JobPause{*h.Paused, h.EndSaid}
	}
	return all
}

// put gives h a pause of a job, or of the whole agent for the job "".
func (h *Held) put(job string, p JobPause) {
	switch {
	case job == "":
		h.Paused, h.EndSaid = &p.Pause, p.EndSaid
	case h.Jobs == nil:
		h.Jobs = JobPauses{job: p}
	default:
		h.Jobs[job] = p
	}
}

const heldSchema = `
CREATE TABLE IF NOT EXISTS agent_held (agent TEXT PRIMARY KEY, held TEXT NOT NULL) WITHOUT ROWID;
`

// SaveHeld keeps what holds an agent back, and the keys that it has had, both or neither.
func (st *SQLStore) SaveHeld(agent string, h Held, pairs ...Pair) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := errors.Join(saveHeld(tx, agent, h), savePairs(tx, agent, pairs)); err != nil {
		return err
	}
	return tx.Commit()
}

func saveHeld(tx *sql.Tx, agent string, h Held) error {
	if h.nothing() {
		_, err := tx.Exec(`DELETE FROM agent_held WHERE agent = ?`, agent)
		return err
	}
	data, err := json.Marshal(h)
	if err == nil {
		_, err = tx.Exec(`INSERT INTO agent_held (agent, held) VALUES (?, ?) ON CONFLICT (agent) DO UPDATE SET held = excluded.held`, agent, string(data))
	}
	return err
}

// Held is what holds each agent back that something does.
func (st *SQLStore) Held() (map[string]Held, error) {
	rows, err := st.db.Query(`SELECT agent, held FROM agent_held`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]Held{}
	for rows.Next() {
		var agent, data string
		if err := rows.Scan(&agent, &data); err != nil {
			return nil, err
		}
		h, err := heldFrom(data)
		if err != nil {
			return nil, fmt.Errorf("what holds %s back cannot be read: %w", short(agent), err)
		}
		all[agent] = h
	}
	return all, rows.Err()
}

// heldFrom reads what a row says that holds an agent back. The store has no row for an agent that nothing does.
func heldFrom(data string) (h Held, err error) {
	if err := strictly(data, &h); err != nil {
		return h, err
	}
	if h.nothing() {
		return h, errors.New("it says nothing that holds an agent back")
	}
	return h, nil
}

func (m *memorySchedules) SaveHeld(agent string, h Held, pairs ...Pair) error {
	if len(pairs) > 0 {
		m.SaveKeys(KeyNotes{Pairs: map[string][]Pair{agent: pairs}})
	}
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.held == nil {
		m.held = map[string]Held{}
	}
	m.held[agent] = h
	return nil
}

func (m *memorySchedules) Held() (map[string]Held, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	all := map[string]Held{}
	for a, h := range m.held {
		if !h.nothing() {
			all[a] = h
		}
	}
	return all, nil
}

// heldOf is what holds an agent back now.
func (s *Server) heldOf(agent string) Held {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.held[agent]
	h.Paused, h.Jobs = h.Paused.at(now), h.Jobs.at(now)
	return h
}

// clockWentBack is why a pause holds again whose end the feed had already.
const clockWentBack = "the Upkeep server's clock went back, and "

// endPauses says of the agents' pauses that have come to their end that they have, once, or that they hold again, and when the next one ends.
func (s *Server) endPauses(now time.Time) (next time.Time) {
	// A job's pause is not kept for long after its end: an older server does not start with one.
	gone := func(job string, p JobPause) bool {
		return job != "" && p.EndSaid && now.UnixMilli()-p.Until > (24*time.Hour).Milliseconds()
	}
	s.mu.Lock()
	turned := map[string][]string{} // each agent's jobs
	for a, h := range s.held {
		for job, p := range h.pauses() {
			if p.EndSaid != p.over(now) || gone(job, p) {
				turned[a] = append(turned[a], job)
			}
			if p.Until != 0 && !p.over(now) {
				next = sooner(next, time.UnixMilli(p.Until))
			}
		}
	}
	s.mu.Unlock()
	for _, a := range slices.Sorted(maps.Keys(turned)) {
		say := JobPauses{}
		err := s.hold(a, func(h *Held) error { // which is one write for all of them
			on := h.pauses()
			for _, job := range turned[a] {
				switch p, ok := on[job]; {
				case !ok: // somebody was faster
				case gone(job, p):
					delete(h.Jobs, job)
				case p.EndSaid != p.over(now):
					p.EndSaid = !p.EndSaid
					h.put(job, p)
					say[job] = p
				}
			}
			return nil
		})
		if err != nil {
			continue // it counts all the same, and the next look says so
		}
		for _, job := range slices.Sorted(maps.Keys(say)) {
			s.sayEnd(a, job, say[job], now)
		}
	}
	return next
}

// sayEnd says that the pause of an agent or of a job on it has ended, or that it holds again.
func (s *Server) sayEnd(a, job string, p JobPause, now time.Time) {
	is, what, whose := "paused", "the agent", "its pause"
	if job != "" {
		is, what, whose = jobPaused, job+" on the agent", "the pause of "+job
	}
	if !p.over(now) {
		s.log.Warn(fmt.Sprintf("%s again%s, as %s had it: the Upkeep server's clock went back to before that", isT(a, is, job), s.sched.untilT(p.Until), p.By), "agent", a)
		s.note(Entry{Kind: actAlert, Text: clockWentBack + isT("it", is, job) + " again" + s.sched.untilT(p.Until) + ", as " + p.By + " had it", Agent: a})
		return
	}
	s.log.Info(fmt.Sprintf("%s: %s ended, as %s had said until when", a, whose, p.By), "agent", a, "by", p.By, "reason", p.Reason)
	s.note(Entry{At: p.Until, Kind: actPerson, Text: "had paused " + what + " until now", By: p.By, Reason: p.Reason, Agent: a})
}

// jobPaused is what holds a job back that is paused on an agent, if the agent itself is not, or not for as long.
const jobPaused = "job paused"

// word is what holds a job on the agent back: that the agent is quarantined, or that it or the job is paused, whichever is so for longer; and
// who did that and until when. Or "".
func (h Held) word(job string) (string, *Pause) {
	j := h.Jobs.of(job)
	switch {
	case h.Quarantined != nil:
		return "quarantined", &Pause{Action: *h.Quarantined}
	case j.outlasts(h.Paused):
		return jobPaused, j
	case h.Paused != nil:
		return "paused", h.Paused
	}
	return "", nil
}

// isT says of an agent what word says of a job on it.
func isT(agent, is, job string) string {
	if is == jobPaused {
		return job + " is paused on " + agent
	}
	return agent + " is " + is
}

// away is why an agent without a stream has none, for a person who asks something of it.
func (s *Server) away(agent string) string {
	if q := s.heldOf(agent).Quarantined; q != nil {
		return fmt.Sprintf("%s is quarantined, by %s on %s: %s. The Upkeep server refuses it until an admin ends that", agent, q.By, s.sched.when(q.At), q.Reason)
	}
	if m, ok := s.list.Load().agents[agent]; ok && m.Key == nil {
		return agent + " has no key (none) in the Upkeep server's list of machines, so it cannot connect"
	}
	return agent + " is not connected to the Upkeep server"
}

// admits refuses an agent that is quarantined, or whose key is out, though the list has it. It is not told by whom and why, or which key would do:
// somebody else may have this one.
func (s *Server) admits(c *agentConn) error {
	s.mu.Lock()
	quarantined, out := s.held[c.name].Quarantined != nil, s.outOf(c.name, c.key)
	s.mu.Unlock()
	if quarantined {
		s.refuseAgent(c.name, c.from, "is quarantined")
		return status.Errorf(codes.PermissionDenied, "%s is quarantined on the Upkeep server, until an admin ends that there", c.name)
	}
	if out != nil {
		s.turnAway(c.name, c.from, out.Why(s.sched.when))
		return status.Errorf(codes.PermissionDenied, "a quarantine on the Upkeep server put this machine's key out, so it needs another one: "+
			"sudo upkeep-agent key --new here, once the agent is stopped")
	}
	return nil
}

// keyIsOut is how a connection with such a key ends. The agent hears it, so it does not say more: see admits. The log does.
const keyIsOut = "a quarantine put its key out"

// errUnsaved is a quarantine that counts, and is not written down yet.
var errUnsaved = errors.New("not written down")

// saveHeld writes down the quarantines that could not be, when it can. watch calls it.
func (s *Server) saveHeld() {
	s.holding.Lock()
	defer s.holding.Unlock()
	s.mu.Lock()
	agents := slices.Sorted(maps.Keys(s.unsaved))
	s.mu.Unlock()
	for _, a := range agents {
		s.mu.Lock()
		h, pairs := s.held[a], s.pairs[a]
		s.mu.Unlock()
		if err := s.store.SaveHeld(a, h, pairs...); err != nil {
			continue
		}
		s.mu.Lock()
		delete(s.unsaved, a)
		s.mu.Unlock()
		s.log.Info(fmt.Sprintf("%s's quarantine is written down now: a restart of the Upkeep server keeps it", a), "agent", a)
		s.noteQuarantine(a, h.Quarantined)
	}
}

// noteQuarantine gives the feed a quarantine that it could not have when somebody asked for it.
func (s *Server) noteQuarantine(agent string, q *Action) {
	s.note(Entry{At: q.At, Kind: actPerson, Text: quarantinedIt, By: q.By, Reason: q.Reason, Agent: agent})
}

// quarantinedIt is what the feed says of whoever quarantined an agent.
const quarantinedIt = "quarantined the agent"

// hold changes what holds an agent back. It is written down before it counts, so a restarted server knows it. Only the start of a
// quarantine counts also when it cannot be, as on a full disk: whoever asks for that has a reason to hurry, and it may be the agent
// that filled the disk. A quarantine puts out every key that the agent has had, as of the moment that it says it began, and none of them is
// let in again but those that change returns as it ends.
func (s *Server) hold(agent string, change func(h *Held) error) error {
	return s.holdAndKeep(agent, func(h *Held) ([]keys.Hash, error) { return nil, change(h) })
}

func (s *Server) holdAndKeep(agent string, change func(h *Held) ([]keys.Hash, error)) error {
	s.holding.Lock() // one change at a time
	defer s.holding.Unlock()
	s.mu.Lock()
	h, pairs, started := s.held[agent], s.pairs[agent], s.held != nil
	s.mu.Unlock()
	if !started {
		return errNotStarted
	}
	was := h.Quarantined
	h.Jobs = maps.Clone(h.Jobs)
	keep, err := change(&h)
	if err != nil {
		return err
	}
	if len(h.Jobs) == 0 {
		h.Jobs = nil
	}
	switch {
	case was == nil && h.Quarantined != nil:
		pairs = putOut(pairs, nil, h.Quarantined.At)
	case was != nil && h.Quarantined == nil:
		pairs, h.Before = putOut(pairs, keep, s.now().UnixMilli()), ""
	}
	err = s.store.SaveHeld(agent, h, pairs...)
	if err != nil && (was != nil || h.Quarantined == nil) {
		return fmt.Errorf("it cannot be written down, so nothing changed: %w", err)
	}
	s.mu.Lock()
	s.held[agent] = h
	s.setPairs(agent, pairs)
	late := s.unsaved[agent]
	if err == nil {
		delete(s.unsaved, agent)
	} else {
		if s.unsaved == nil {
			s.unsaved = map[string]bool{}
		}
		s.unsaved[agent] = true
	}
	var others []*agentConn // which have a key that is out now
	for a, c := range s.conns {
		if o := s.outOf(a, c.key); a != agent && o != nil && o.Of != "" {
			others = append(others, c)
		}
	}
	conn, why := s.conns[agent], ""
	if h.Quarantined != nil {
		why = "quarantined"
	} else if conn != nil { // it may have connected meanwhile, and not begun its stream
		if why = s.refuses(agent, conn.key); why == "" && s.outOf(agent, conn.key) != nil {
			why = keyIsOut
		}
	}
	s.mu.Unlock()
	if why != "" && conn != nil {
		conn.end(errors.New(why))
	}
	for _, c := range others {
		c.end(errors.New(keyIsOut))
	}
	if late && err == nil { // written down with this change, before watch came to it
		s.noteQuarantine(agent, was)
	}
	if err != nil {
		return fmt.Errorf("%w: %s is quarantined now, and the Upkeep server refuses it, but that cannot be written down: %w. Make "+
			"room: the server then writes it down by itself, and its log says so. A restart before that forgets it. So until then take its line out of the list of machines too, and after a restart quarantine it again", errUnsaved, agent, err)
	}
	return nil
}

// knowBefore notes which key each quarantined agent had when that began, where the server could not tell until now, and puts that one out too:
// it came into the list before the server looked at it again, or into one that the server knows nothing of, as after a start on an older
// server's database. r is a list that can be used. holding and mu are held.
func (s *Server) knowBefore(r *roster, now int64) {
	for a, h := range s.held {
		if h.Quarantined == nil || h.Before != "" {
			continue
		}
		at, key := h.Quarantined.At, r.agents[a].Key
		is, _ := withKey(s.pairs[a], key, now)
		h.Before = noKey
		if key != nil {
			if out := is[find(is, *key)].Out; out == 0 || out == at { // else an earlier quarantine did it, and that stays
				h.Before = key.String()
			}
		}
		s.held[a], s.unnoted[a] = h, true
		s.setPairs(a, putOut(is, nil, at))
	}
}

// noKey is what stands for the key of an agent that has none.
const noKey = "none"

// lookAfterQuarantine has the server look at the list at once: a key that is in it already is one from before, not a new one.
func (s *Server) lookAfterQuarantine(agent string) {
	s.listing.Lock()
	defer s.listing.Unlock()
	if err := s.look(); err != nil { // as when it is being written
		s.log.Warn(fmt.Sprintf("%s is quarantined, and the Upkeep server cannot look at the list of machines now. The key that the next one has for it counts as the one from before: %v", agent, err), "agent", agent)
		return
	}
	s.knowNow()
}

// knowNow is knowBefore by the list that the server has looked at just now. listing is held.
func (s *Server) knowNow() {
	s.holding.Lock()
	defer s.holding.Unlock()
	s.mu.Lock()
	s.knowBefore(s.list.Load(), s.now().UnixMilli())
	s.mu.Unlock()
	s.noteKeys()
}

// PausedAnswer says what a pause of an agent, or of a job on it, or the end of one, has left.
type PausedAnswer struct {
	Paused bool `json:"paused"`
	// For the whole agent: the jobs that are paused on their own too, or whose pauses its resume has ended with it.
	Jobs  map[string]Pause `json:"jobs,omitempty"`
	Agent *Pause           `json:"agent,omitempty"` // for one job: the agent's own pause, which stays
}

// apiPauseAgent has the schedules skip an agent, or only the job on it that the path names, or ends that. No pause ends another one, but for this:
// whoever resumes an agent that is paused resumes all of it, also the jobs that are paused on their own (decision 95).
func (s *Server) apiPauseAgent(begin bool) handler {
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		a, ok := s.agent(w, r)
		if !ok {
			return
		}
		var why string
		var until int64
		if begin {
			why, until, ok = s.reasonUntil(w, r)
		} else {
			why, ok = reason(w, r)
		}
		if !ok {
			return
		}
		job := r.PathValue("job")
		switch c, why := s.configOf(a); {
		case job == "" || !begin && jobName.MatchString(job):
		case begin && c == nil:
			fail(w, http.StatusConflict, noConfig(a, why))
			return
		case !begin || c.job(job) == nil:
			fail(w, http.StatusNotFound, fmt.Sprintf("%s has no job %s", a, short(job)))
			return
		}
		now := s.now()
		var jobs JobPauses // that are paused on their own, for the whole agent
		var agent *Pause   // the agent's own, for a job
		err := s.hold(a, func(h *Held) error {
			on := h.pauses().at(now)
			p := on.of(job)
			if job == "" {
				jobs = h.Jobs.at(now)
			} else {
				agent = on.of("")
			}
			switch {
			case begin && p != nil:
				also := ""
				if len(jobs) > 0 {
					also = ". That resumes " + jobs.String() + " too"
				}
				return fmt.Errorf("%w: %s; resume it first to change that%s", errConflict, s.sched.pausedBy(p), also)
			case begin:
				h.put(job, JobPause{Pause: Pause{Action: Action{At: now.UnixMilli(), By: who.name, Reason: why}, Until: until}})
			case p == nil:
				return fmt.Errorf("%w: %s", errConflict, s.notPaused(a, job, on))
			case job != "":
				delete(h.Jobs, job)
			default:
				h.Paused, h.EndSaid, h.Jobs = nil, false, nil
			}
			return nil
		})
		if err != nil {
			schedFail(w, a, err)
			return
		}
		what := pick(begin, "paused ", "resumed ") + pick(job == "", "the agent", job+" on the agent") + s.sched.untilT(until)
		if !begin && len(jobs) > 0 {
			what += ", and with it " + jobs.String()
		}
		s.log.Info(fmt.Sprintf("%s: %s %s", a, who.name, what), "agent", a, "by", who.name, "reason", why)
		s.note(Entry{Kind: actPerson, Text: what, By: who.name, Reason: why, Agent: a})
		if until != 0 {
			s.sched.look()
		}
		reply(w, http.StatusOK, PausedAnswer{begin, jobs.plain(), agent})
	}
}

// notPaused is why nothing can be resumed there: neither the agent, for the job "", nor the job on it. on are the pauses that there are.
func (s *Server) notPaused(agent, job string, on JobPauses) string {
	why := "it is not paused"
	if job == "" && len(on) > 0 {
		if job = "JOB"; len(on) == 1 {
			job = slices.Collect(maps.Keys(on))[0]
		}
		return why + " itself, only " + on.String() + ". To end that: upkeepctl agent resume " + agent + " --job " + job
	}
	if job != "" {
		why = job + " is not paused on it"
	}
	if p := on.of(""); p != nil {
		return why + ": the whole agent is, " + s.sched.pausedT(p)
	}
	if st := s.statusFor(agent); st != nil && len(st.blocked) > 0 {
		return why + ". The agent is blocked, which only root on that machine can end: sudo upkeep-agent resume"
	}
	return why
}

// apiQuarantine has the server refuse an agent.
func (s *Server) apiQuarantine(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := r.PathValue("agent"), true
	if !s.hasHad(a) {
		if a, ok = s.agent(w, r); !ok {
			return
		}
	}
	why, ok := reason(w, r)
	if !ok {
		return
	}
	now := s.now()
	err := s.hold(a, func(h *Held) error {
		if is := h.Quarantined; is != nil {
			return fmt.Errorf("%w: %s quarantined it already, on %s: %s", errConflict, is.By, s.sched.when(is.At), is.Reason)
		}
		h.Quarantined = &Action{At: now.UnixMilli(), By: who.name, Reason: why}
		return nil
	})
	unsaved := errors.Is(err, errUnsaved)
	switch {
	case unsaved: // done, and in the log. The feed has it once it can be written down
		s.log.Warn(fmt.Sprintf("%s: %s %s, which is not written down yet", a, who.name, quarantinedIt), "agent", a, "by", who.name, "reason", why,
			"error", err)
	case err != nil:
		schedFail(w, a, err)
		return
	default:
		s.log.Info(fmt.Sprintf("%s: %s %s", a, who.name, quarantinedIt), "agent", a, "by", who.name, "reason", why)
		s.note(Entry{Kind: actPerson, Text: quarantinedIt, By: who.name, Reason: why, Agent: a})
	}
	s.lookAfterQuarantine(a)
	also := s.cutOff(a, now.UnixMilli())
	if unsaved {
		said := strings.TrimPrefix(err.Error(), errUnsaved.Error()+": ")
		if len(also) > 0 {
			said += ". " + someOf(also) + " had the same key, so the Upkeep server refuses that there too"
		}
		fail(w, http.StatusInsufficientStorage, said)
		return
	}
	is := map[string]any{"quarantined": true}
	if len(also) > 0 {
		is["also"] = also
	}
	reply(w, http.StatusOK, is)
}

// hasHad says whether an agent has ever had a key in the list of machines, or is quarantined. One that has left the list can be quarantined
// too, as an old list would let it in again.
func (s *Server) hasHad(agent string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pairs[agent]) > 0 || s.held[agent].Quarantined != nil
}

// EndedQuarantine is whom the end of a quarantine lets in.
type EndedQuarantine struct {
	Quarantined bool       `json:"quarantined"`      // false
	Key         *keys.Hash `json:"key,omitempty"`    // the one that it lets in
	Since       int64      `json:"since,omitempty"`  // since when the list of machines has it
	NoKey       bool       `json:"no_key,omitempty"` // the list has none for the agent, so nobody can connect as it
	Also        []string   `json:"also,omitempty"`   // the other agents that it lets in too: their keys were out only because of this quarantine, and it was a false alarm
}

// apiEndQuarantine ends a quarantine, by the list as it is at that moment. It lets in the key that is there now, and no other that the agent
// has had. The person may have been shown one before, or none: then key has it, and nothing changes if there is another now. If that is one
// that the agent had when the quarantine began, whoever it was for may have it, and same_key has to say that nobody has. An older one is
// never let in.
func (s *Server) apiEndQuarantine(w http.ResponseWriter, r *http.Request, who caller) {
	a, ok := r.PathValue("agent"), true
	if !s.hasHad(a) {
		if a, ok = s.agent(w, r); !ok {
			return
		}
	}
	var body struct {
		given
		SameKey bool   `json:"same_key"`
		Key     string `json:"key"`
	}
	if !body.read(w, r, &body, `{"reason": "...", "key": "sha256//..."}, where key, which may be none, can be left out, with "same_key": true only if nobody else can have the key from before the quarantine`) {
		return
	}
	s.listing.Lock() // so that it stays as it is until this is done
	defer s.listing.Unlock()
	if s.heldOf(a).Quarantined != nil {
		if err := s.look(); err != nil {
			fail(w, http.StatusConflict, "the quarantine goes on, as the Upkeep server has to look at the list of machines first: "+err.Error())
			return
		}
		s.knowNow()
	}
	var is EndedQuarantine
	err := s.holdAndKeep(a, func(h *Held) ([]keys.Hash, error) {
		if h.Quarantined == nil {
			return nil, fmt.Errorf("%w: it is not quarantined", errConflict)
		}
		key := s.list.Load().agents[a].Key
		s.mu.Lock()
		pairs := s.pairs[a] // nobody writes into it
		var others *setup.PutOut
		var newer *setup.Newer
		if key != nil {
			if others = setup.AsAnothers(a, s.out(*key)); others != nil {
				others.Goes = s.endsFirst(a, *key)
			}
			newer = s.newer(a, *key)
		}
		s.mu.Unlock()
		why, since := s.mayEnd(a, key, pairs, others, newer, *h, body.Key, body.SameKey)
		if why != "" {
			return nil, fmt.Errorf("%w: %s", errConflict, why)
		}
		is = EndedQuarantine{Key: key, Since: since, NoKey: key == nil}
		var keep []keys.Hash
		if key != nil {
			keep = append(keep, *key)
		}
		if body.SameKey {
			var others []keys.Hash
			s.mu.Lock()
			others, is.Also = s.falseAlarm(a, h.Quarantined.At)
			s.mu.Unlock()
			keep = append(keep, others...)
		}
		h.Quarantined = nil
		return keep, nil
	})
	if err != nil {
		schedFail(w, a, err)
		return
	}
	what := "ended the agent's quarantine: "
	switch {
	case is.Key == nil:
		what += "the list of machines has no key for it, and those that it had stay out"
	case body.SameKey:
		what += "it keeps its key, " + is.Key.Short()
		if len(is.Also) > 0 {
			what += ", and " + someOf(is.Also) + " may connect again too"
		}
	default:
		what += "its key is " + is.Key.Short() + ", and those that it had before stay out"
	}
	s.log.Info(fmt.Sprintf("%s: %s %s", a, who.name, what), "agent", a, "by", who.name, "reason", body.Reason)
	s.note(Entry{Kind: actPerson, Text: what, By: who.name, Reason: body.Reason, Agent: a})
	reply(w, http.StatusOK, is)
}

// mayEnd is why the quarantine that h has cannot end now, or nothing, and since when the list has key for the agent. shown is the key that the
// person was shown, or none, and same that they say that nobody else can have the one from before. others is what is known of key if another
// agent's quarantine put it out, which Goes if ending that one first may help, and newer the one that belongs there in place of key.
func (s *Server) mayEnd(agent string, key *keys.Hash, pairs []Pair, others *setup.PutOut, newer *setup.Newer, h Held, shown string, same bool) (why string, since int64) {
	before := h.Before
	var p Pair
	is, has := noKey, "has no key for it"
	if key != nil {
		if i := find(pairs, *key); i >= 0 {
			p = pairs[i]
		}
		is, has = key.String(), fmt.Sprintf("%s, since %s", key.Short(), s.sched.when(p.Since))
	}
	const next = "he machine needs another key%s, and its new line has to be in the list. The guide has the steps, under \"Somebody has broken into a machine\""
	switch {
	case shown != "" && shown != is && key == nil:
		return "the list of machines has no key for it any more. Look again", 0
	case shown == noKey && shown != is:
		return "the list of machines has a key for it now: " + has + ". Look again", 0
	case shown != "" && shown != is:
		return "the list of machines has another key for it now than the one that you were shown: " + has + ". Look again", 0
	case newer != nil && !(same && is == before):
		return fmt.Sprintf("the list of machines has an old key for %s again, %s. Until %s it had %s: put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one",
			agent, has, s.sched.when(newer.Until), newer.Key.Short()), 0
	case others != nil:
		stays := "It stays out"
		if others.Goes {
			stays = "If that was a false alarm too, end that one first, with the same key. Else it stays out"
		}
		return fmt.Sprintf("the list of machines has a key for %s, %s, that a quarantine of %s put out on %s. "+stays+". Put in the line that sudo upkeep-agent key prints on that machine. If that has the same key, t"+next, agent, has, others.Of, s.sched.when(others.At), ""), 0
	case p.Out != 0 && is != before:
		return fmt.Sprintf("the list of machines has an old key for %s, %s. It stays out. If the machine is gone for good, take its line out. Else t"+next, agent, has, ""), 0
	case p.Out != 0 && !same && p.Since > h.Quarantined.At:
		return fmt.Sprintf("the list of machines has a key for %s, %s, after the quarantine had begun. It counts as the one from before: whoever may have taken it would be "+
			"let in again. T"+next, agent, has, " first"), 0
	case p.Out != 0 && !same:
		return fmt.Sprintf("the list of machines still has the key that %s had before the quarantine: %s. Whoever may have taken it would be let in again. T"+next,
			agent, has, " first"), 0
	case same && p.Out == 0 && key != nil:
		return "the list of machines has another key for it than before the quarantine: " + has + ". So it cannot be ended with the same key", 0
	case same && key == nil:
		return "the list of machines " + has + ". So it cannot be ended with the same key", 0
	}
	return "", p.Since
}
