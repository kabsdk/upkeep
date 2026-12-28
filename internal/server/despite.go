package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// What a person's start only passes if the request names it (decision 94): a pause or a freeze that somebody else may rely on.
const (
	aPause  = "pause"
	aFreeze = "freeze"
)

// Despite is what a request says that its start passes.
type Despite []string

// wrong says what is not known in it, or "".
func (d Despite) wrong() string {
	for _, x := range d {
		if x != aPause && x != aFreeze {
			return fmt.Sprintf("despite: %s is neither pause nor freeze", short(x))
		}
	}
	return ""
}

func (d Despite) has(what string) bool { return slices.Contains(d, what) }

// inTheWay is a start that is not made: why, and what the request would have to name.
type inTheWay struct {
	why  []string
	what Despite
}

func (e inTheWay) Error() string { return strings.Join(e.why, "; ") }

// way is one thing that a start would pass: its name in a request, why it is in the way, and how Activity has it.
type way struct{ what, why, passed string }

// frozenWay is that of a freeze, if there is one.
func frozenWay(f *Freeze) []way {
	if f == nil {
		return nil
	}
	return []way{{aFreeze, fmt.Sprintf("there is a freeze %s: %s", f, f.Reason), "the freeze " + f.String()}}
}

// pass says for the log and Activity what a start passes, ", despite …" or "", or fails with an inTheWay if d does not name all of it.
func (d Despite) pass(ways []way) (passed string, err error) {
	var e inTheWay
	var all []string
	for _, w := range ways {
		all = append(all, w.passed)
		if d.has(w.what) {
			continue
		}
		if e.why = append(e.why, w.why); !e.what.has(w.what) {
			e.what = append(e.what, w.what)
		}
	}
	switch {
	case len(e.what) > 0:
		return "", e
	case len(all) == 0:
		return "", nil
	}
	return ", despite " + strings.Join(all, " and "), nil
}

// failInTheWay answers a start that is not made because of what it would pass, and says so apart from a refusal by the agent.
func failInTheWay(w http.ResponseWriter, err error) bool {
	var e inTheWay
	if !errors.As(err, &e) {
		return false
	}
	reply(w, http.StatusConflict, NotMadeAnswer{Error: e.Error(), Despite: e.what})
	return true
}

// mayStart says whether a person's run of a schedule may be made at t, what it passes, and whether that is a freeze, which then does not end it. A
// blocked schedule makes none: the job's success where it failed ends the block, or somebody ends it without that. Called with s.mu held.
func (s *scheduler) mayStart(sc Schedule, t time.Time, d Despite) (passed string, frozen bool, err error) {
	st := s.state(sc.Name)
	if b := st.Blocked; b != nil {
		return "", false, fmt.Errorf("%w: it is blocked by the failure on %s. %s has to succeed there: sudo upkeep-agent resume if the agent is blocked too, else upkeepctl run AGENT %[3]s. "+
			"Or somebody resumes the schedule anyway: upkeepctl schedule resume %s --anyway", errConflict, failedOn(b), sc.Job, sc.Name)
	}
	var ways []way
	if p := st.Paused.at(s.now()); p.covers(t) {
		ways = append(ways, way{aPause, "it is paused, " + s.pausedT(p), "the pause by " + p.By})
	}
	f := s.frozen.freeze(t)
	if f == nil && d.has(aFreeze) { // the run may reach the one of the next day. Of a later one they know nothing
		f = s.frozen.freeze(t.Add(24 * time.Hour))
	}
	passed, err = d.pass(append(ways, frozenWay(f)...))
	return passed, err == nil && f != nil, err
}

// mayRun says whether a person's start of a job on one agent may be made now, and what it passes. That a schedule is blocked is not in its way: the
// job's success there is what ends that.
func (s *Server) mayRun(agent, job string, d Despite) (passed string, err error) {
	var ways []way
	on := s.heldOf(agent).pauses()
	for _, of := range []string{"", job} {
		if p := on.of(of); p != nil {
			ways = append(ways, way{aPause, isT("it", pick(of == "", "paused", jobPaused), of) + ", " + s.sched.pausedT(p), "the pause " + pick(of == "", "", "of "+of+" ") + "by " + p.By})
		}
	}
	return d.pass(append(ways, frozenWay(s.sched.freezeAt(s.now()))...))
}
