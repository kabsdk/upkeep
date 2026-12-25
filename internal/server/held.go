package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// What a person decided about an agent on the server (decision 51): paused, so that the schedules skip it, or
// quarantined, so that the server doesn't take its connection. The store keeps both. A pause may have an end; a quarantine only a
// person ends.

// Held is what holds an agent back.
type Held struct {
	Paused      *Pause  `json:"paused,omitempty"`   // also one that is over, as the clock may go back to before its end
	EndSaid     bool    `json:"end_said,omitempty"` // whether the log and the feed have its end
	Quarantined *Action `json:"quarantined,omitempty"`
}

const heldSchema = `
CREATE TABLE IF NOT EXISTS agent_held (agent TEXT PRIMARY KEY, held TEXT NOT NULL) WITHOUT ROWID;
`

// SaveHeld keeps what holds an agent back.
func (st *SQLStore) SaveHeld(agent string, h Held) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if h == (Held{}) {
		_, err = st.db.Exec(`DELETE FROM agent_held WHERE agent = ?`, agent)
		return err
	}
	_, err = st.db.Exec(`INSERT INTO agent_held (agent, held) VALUES (?, ?) ON CONFLICT (agent) DO UPDATE SET held = excluded.held`, agent, string(data))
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
			return nil, fmt.Errorf("what holds %s back can't be read: %w", short(agent), err)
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
	if h == (Held{}) {
		return h, errors.New("it says nothing that holds an agent back")
	}
	return h, nil
}

func (m *memorySchedules) SaveHeld(agent string, h Held) error {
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
		if h != (Held{}) {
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
	h.Paused = h.Paused.at(now)
	return h
}

// pausedAgain is what the feed says when a pause holds again whose end it had already.
const pausedAgain = "the server's clock went back, and it is paused again"

// endPauses says of the agents' pauses that have come to their end that they have, once, or that they hold again, and when the next one ends.
func (s *Server) endPauses(now time.Time) (next time.Time) {
	s.mu.Lock()
	var turned []string
	for a, h := range s.held {
		if h.EndSaid != h.Paused.over(now) {
			turned = append(turned, a)
		}
		if p := h.Paused.at(now); p != nil && p.Until != 0 {
			next = sooner(next, time.UnixMilli(p.Until))
		}
	}
	s.mu.Unlock()
	slices.Sort(turned)
	for _, a := range turned {
		var p *Pause
		err := s.hold(a, func(h *Held) error {
			if h.EndSaid == h.Paused.over(now) {
				return errConflict // somebody was faster
			}
			p, h.EndSaid = h.Paused, !h.EndSaid
			return nil
		})
		if err != nil {
			continue // it counts all the same, and the next look says so
		}
		if !p.over(now) {
			s.log.Warn(fmt.Sprintf("%s is paused again%s, as %s had it: the server's clock went back to before that", a, s.sched.untilT(p.Until), p.By), "agent", a)
			s.note(Entry{Kind: actAlert, Text: pausedAgain + s.sched.untilT(p.Until) + ", as " + p.By + " had it", Agent: a})
			continue
		}
		s.log.Info(fmt.Sprintf("%s: its pause ended, as %s had said until when", a, p.By), "agent", a, "by", p.By, "reason", p.Reason)
		s.note(Entry{At: p.Until, Kind: actPerson, Text: "had paused the agent until now", By: p.By, Reason: p.Reason, Agent: a})
	}
	return next
}

// word is what holds the agent back, quarantined before paused, and who did that; or "".
func (h Held) word() (string, *Action) {
	switch {
	case h.Quarantined != nil:
		return "quarantined", h.Quarantined
	case h.Paused != nil:
		return "paused", &h.Paused.Action
	}
	return "", nil
}

// away is why an agent without a stream has none, for a person who asks something of it.
func (s *Server) away(agent string) string {
	if q := s.heldOf(agent).Quarantined; q != nil {
		return fmt.Sprintf("%s is quarantined, by %s on %s: %s. The server refuses it until an admin ends that", agent, q.By, s.sched.when(q.At), q.Reason)
	}
	if m, ok := s.list.Load().agents[agent]; ok && m.Key == nil {
		return agent + " has no key (none) in the server's list of machines, so it can't connect"
	}
	return agent + " isn't connected to the Upkeep server"
}

// admits refuses an agent that is quarantined. It isn't told by whom and why: somebody else may have its key.
func (s *Server) admits(agent string) error {
	if s.heldOf(agent).Quarantined != nil {
		return status.Errorf(codes.PermissionDenied, "%s is quarantined on the Upkeep server, until an admin ends that there", agent)
	}
	return nil
}

// errUnsaved is a quarantine that counts, and isn't written down yet.
var errUnsaved = errors.New("not written down")

// saveHeld writes down the quarantines that couldn't be, when it can. watch calls it.
func (s *Server) saveHeld() {
	s.holding.Lock()
	defer s.holding.Unlock()
	s.mu.Lock()
	agents := slices.Sorted(maps.Keys(s.unsaved))
	s.mu.Unlock()
	for _, a := range agents {
		s.mu.Lock()
		h := s.held[a]
		s.mu.Unlock()
		if err := s.store.SaveHeld(a, h); err != nil {
			continue
		}
		s.mu.Lock()
		delete(s.unsaved, a)
		s.mu.Unlock()
		s.log.Info(fmt.Sprintf("%s's quarantine is written down now: a restart of the server keeps it", a), "agent", a)
		s.noteQuarantine(a, h.Quarantined)
	}
}

// noteQuarantine gives the feed a quarantine that it couldn't have when somebody asked for it.
func (s *Server) noteQuarantine(agent string, q *Action) {
	s.note(Entry{At: q.At, Kind: actPerson, Text: quarantinedIt, By: q.By, Reason: q.Reason, Agent: agent})
}

// quarantinedIt is what the feed says of whoever quarantined an agent.
const quarantinedIt = "quarantined the agent"

// hold changes what holds an agent back. It is written down before it counts, so a restarted server knows it. Only the start of a
// quarantine counts also when it can't be, as on a full disk: whoever asks for that has a reason to hurry, and it may be the agent
// that filled the disk.
func (s *Server) hold(agent string, change func(h *Held) error) error {
	s.holding.Lock() // one change at a time
	defer s.holding.Unlock()
	s.mu.Lock()
	h, started := s.held[agent], s.held != nil
	s.mu.Unlock()
	if !started {
		return errNotStarted
	}
	was := h.Quarantined
	if err := change(&h); err != nil {
		return err
	}
	err := s.store.SaveHeld(agent, h)
	if err != nil && (was != nil || h.Quarantined == nil) {
		return fmt.Errorf("it can't be written down, so nothing changed: %w", err)
	}
	s.mu.Lock()
	s.held[agent] = h
	late := s.unsaved[agent]
	if err == nil {
		delete(s.unsaved, agent)
	} else {
		if s.unsaved == nil {
			s.unsaved = map[string]bool{}
		}
		s.unsaved[agent] = true
	}
	conn := s.conns[agent]
	s.mu.Unlock()
	if h.Quarantined != nil && conn != nil {
		conn.end(errors.New("quarantined"))
	}
	if late && err == nil { // written down with this change, before watch came to it
		s.noteQuarantine(agent, was)
	}
	if err != nil {
		return fmt.Errorf("%w: %s is quarantined now, and the server refuses it, but that can't be written down: %w. A restart of the "+
			"server would forget it. The server writes it down as soon as it can, and its log says when", errUnsaved, agent, err)
	}
	return nil
}

// apiHold pauses an agent or quarantines it, or ends that.
func (s *Server) apiHold(quarantine, begin bool) handler {
	word, done, undone := "paused", "paused the agent", "resumed the agent"
	if quarantine {
		word, done, undone = "quarantined", quarantinedIt, "ended the agent's quarantine"
	}
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		a, ok := s.agent(w, r)
		if !ok {
			return
		}
		var why string
		var until int64
		if begin && !quarantine {
			why, until, ok = s.reasonUntil(w, r)
		} else {
			why, ok = reason(w, r)
		}
		if !ok {
			return
		}
		now := s.now()
		err := s.hold(a, func(h *Held) error {
			is, by := h.Quarantined, Action{At: now.UnixMilli(), By: who.name, Reason: why}
			if !quarantine {
				if is = nil; h.Paused != nil && !h.Paused.over(now) {
					is = &h.Paused.Action
				}
			}
			switch {
			case begin && quarantine && is != nil:
				return fmt.Errorf("%w: %s quarantined it already, on %s: %s", errConflict, is.By, s.sched.when(is.At), is.Reason)
			case begin && is != nil:
				return fmt.Errorf("%w: %s; resume it first to change that", errConflict, s.sched.pausedBy(h.Paused))
			case !begin && is == nil:
				return fmt.Errorf("%w: it isn't %s", errConflict, word)
			case quarantine:
				h.Quarantined = map[bool]*Action{true: &by}[begin]
			case begin:
				h.Paused, h.EndSaid = &Pause{Action: by, Until: until}, false
			default:
				h.Paused, h.EndSaid = nil, false
			}
			return nil
		})
		if errors.Is(err, errUnsaved) { // done, and in the log. The feed has it once it can be written down
			s.log.Warn(fmt.Sprintf("%s: %s %s, which isn't written down yet", a, who.name, done), "agent", a, "by", who.name, "reason", why,
				"error", err)
			fail(w, http.StatusInsufficientStorage, strings.TrimPrefix(err.Error(), errUnsaved.Error()+": "))
			return
		}
		if err != nil {
			schedFail(w, a, err)
			return
		}
		what := done + s.sched.untilT(until)
		if !begin {
			what = undone
		}
		s.log.Info(fmt.Sprintf("%s: %s %s", a, who.name, what), "agent", a, "by", who.name, "reason", why)
		s.note(Entry{Kind: actPerson, Text: what, By: who.name, Reason: why, Agent: a})
		if until != 0 {
			s.sched.look()
		}
		reply(w, http.StatusOK, map[string]bool{word: begin})
	}
}
