package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// What a person decided about an agent on the server (decision 51): paused, so that the schedules skip it, or
// quarantined, so that the server doesn't take its connection. Only a person ends either, and the store keeps both.

// Held is what holds an agent back.
type Held struct {
	Paused      *Action `json:"paused,omitempty"`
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[agent]
}

// word is what holds the agent back, quarantined before paused, and who did that; or "".
func (h Held) word() (string, *Action) {
	switch {
	case h.Quarantined != nil:
		return "quarantined", h.Quarantined
	case h.Paused != nil:
		return "paused", h.Paused
	}
	return "", nil
}

// away is why an agent without a stream has none, for a person who asks something of it.
func (s *Server) away(agent string) string {
	if q := s.heldOf(agent).Quarantined; q != nil {
		return fmt.Sprintf("%s is quarantined, by %s on %s: %s. The server refuses it until an admin ends that", agent, q.By, s.sched.when(q.At), q.Reason)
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
		h := s.heldOf(a)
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
	sess := s.sessions[agent]
	s.mu.Unlock()
	if h.Quarantined != nil && sess != nil {
		sess.end(errors.New("quarantined"))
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
		why, ok := reason(w, r)
		if !ok {
			return
		}
		err := s.hold(a, func(h *Held) error {
			x := &h.Paused
			if quarantine {
				x = &h.Quarantined
			}
			switch {
			case begin && *x != nil:
				return fmt.Errorf("%w: %s %s it already, on %s: %s", errConflict, (*x).By, word, s.sched.when((*x).At), (*x).Reason)
			case !begin && *x == nil:
				return fmt.Errorf("%w: it isn't %s", errConflict, word)
			case begin:
				*x = &Action{At: s.now().UnixMilli(), By: who.name, Reason: why}
			default:
				*x = nil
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
		what := done
		if !begin {
			what = undone
		}
		s.log.Info(fmt.Sprintf("%s: %s %s", a, who.name, what), "agent", a, "by", who.name, "reason", why)
		s.note(Entry{Kind: actPerson, Text: what, By: who.name, Reason: why, Agent: a})
		reply(w, http.StatusOK, map[string]bool{word: begin})
	}
}
