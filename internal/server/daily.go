package server

import (
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// What the server keeps of one agent in a day (decision 52). Without a bound, one agent that somebody else controls fills the
// server's disk in hours. An agent with its config as it comes never meets it: 512 MiB are 24 runs that each write all that
// runs.max_output lets them, 5 MB, in lines of 60 characters, and a third of it is left. Variables for tests.
var (
	dayBytes   int64 = 512 << 20
	dayRuns          = 10_000 // a job that runs each minute has 1,440
	dayConfigs       = 20     // new versions of its config: of more, only the runs' hashes
)

const (
	// aDay is how long what an agent has used counts, from its first message. The server counts in memory: a restart begins anew.
	aDay = 24 * time.Hour
	// rowBytes is what a message takes on the disk beyond its own size: its agent, its run, its number and the time.
	rowBytes = 100
	// notKept begins the note in place of what is not kept. knowsNotKept is how a stored one is known: that of 0.1.0 goes on in other words.
	notKept      = knowsNotKept + " not kept: "
	knowsNotKept = "what came here is"
)

// day is what an agent has used since a time.
type day struct {
	since time.Time
	bytes int64
	runs  int
	// The new versions of its config, and whether Activity has said that one which older runs began with is gone.
	configs int
	dropped bool
	full    bool            // it had more than dayBytes: until the day is over, only how its runs end is kept
	noted   map[string]bool // the runs that have a note of that
}

// dayOf is the agent's day. s.mu is held.
func (s *Server) dayOf(agent string) *day {
	d := s.days[agent]
	if d == nil || s.now().Sub(d.since) >= aDay {
		if s.days == nil {
			s.days = map[string]*day{}
		}
		d = &day{since: s.now(), noted: map[string]bool{}}
		s.days[agent] = d
	}
	return d
}

// mayBegin says why the server takes no new run of the agent, or nil. The agent keeps the run, and sends it again.
func (s *Server) mayBegin(agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.dayOf(agent); d.runs >= dayRuns {
		return fmt.Errorf("the agent began %d runs since %s, so the Upkeep server takes no new one until %s", d.runs,
			s.sched.when(d.since.UnixMilli()), s.sched.when(d.since.Add(aDay).UnixMilli()))
	}
	return nil
}

// keep stores a run's messages, those that the agent's day still has room for. Of the others, which are acknowledged all the
// same, it stores only how a run ended.
func (s *Server) keep(agent string, r *upkeepv1.RunMsgs) (uint64, error) {
	info, found, err := s.store.Run(agent, r.GetRun())
	if err != nil {
		return 0, err
	}
	config := configHash(r.GetConfigSha256())
	have, last := info.n, r.GetFirst()-1+uint64(len(r.GetMsgs()))
	if r.GetFirst() > have+1 || last <= have { // after a gap nothing is stored, and what the server has already costs nothing
		return s.store.Add(agent, r.GetRun(), r.GetFirst(), r.GetMsgs(), config)
	}
	msgs := append([]*upkeepv1.RunMsg{}, r.GetMsgs()...)
	var used int64
	began := 0
	if !found {
		began = 1
	}
	s.mu.Lock()
	d := s.dayOf(agent)
	was := d.full
	result := info.Result
	for i := have + 1 - r.GetFirst(); i < uint64(len(msgs)); i++ {
		m := msgs[i]
		as := m.GetEvent().GetResult()
		ending := ends(result, as)
		if ending {
			result = as
		}
		if r.GetFirst()+i > maxRunMsgs && !ending { // Add does not keep it either
			continue
		}
		size := int64(proto.Size(m)) + rowBytes
		if d.full = d.full || d.bytes+used+size > dayBytes; !d.full || ending {
			used += size
			continue
		}
		// What it says of the lease is kept, a row for each run: the schedules and the page go by when an agent was last out.
		e := &upkeepv1.RunEvent{Lease: m.GetEvent().GetLease()}
		if r.GetFirst()+i == 1 { // who asked for the run is in the record whatever else is not
			e.By = m.GetEvent().GetBy()
		}
		if !d.noted[r.GetRun()] && len(d.noted) < dayRuns {
			d.noted[r.GetRun()] = true
			e.Text = notKept + fmt.Sprintf("the Upkeep server keeps %d MiB of an agent's output a day, and after that only how its runs "+
				"end. The run's folder on the machine has it", dayBytes>>20)
		}
		msgs[i] = &upkeepv1.RunMsg{AtUnixMs: m.GetAtUnixMs(), Msg: &upkeepv1.RunMsg_Event{Event: e}}
	}
	d.bytes += used
	d.runs += began
	since, until := s.sched.when(d.since.UnixMilli()), s.sched.when(d.since.Add(aDay).UnixMilli())
	say := d.full && !was
	s.mu.Unlock()
	if say {
		what := fmt.Sprintf("it has sent more than %d MiB of output since %s: until %s the Upkeep server keeps only how its runs end. See which job writes that much: "+
			"a script of it may be in a loop", dayBytes>>20, since, until)
		s.log.Warn(agent+": "+what, "agent", agent, "run", r.GetRun())
		s.noteConnection(Entry{Agent: agent, Text: what})
	}
	upto, err := s.store.Add(agent, r.GetRun(), r.GetFirst(), msgs, config)
	if err != nil { // the agent sends it again, which is not more
		s.mu.Lock()
		d.bytes -= used
		d.runs -= began
		s.mu.Unlock()
	}
	return upto, err
}

// saysNothing says whether a message has nothing to show. It is counted, and takes no row.
func saysNothing(m *upkeepv1.RunMsg) bool {
	e := m.GetEvent()
	return m.GetLine() == nil && e.GetText() == "" && e.GetStep() == "" && e.GetResult() == ""
}

// noteOfNotKept says whether a stored message is the server's own note, and not what the agent sent.
func noteOfNotKept(command int32, step, text string) bool {
	return command == 0 && step == "" && strings.HasPrefix(text, knowsNotKept)
}
