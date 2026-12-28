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

// add notes that something is in the way, unless d names it.
func (e *inTheWay) add(d Despite, what, why string) {
	if !d.has(what) {
		e.what, e.why = append(e.what, what), append(e.why, why)
	}
}

// refuses is e as an error, or nil if nothing is in the way.
func (e *inTheWay) refuses() error {
	if len(e.what) == 0 {
		return nil
	}
	return *e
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

// passedT says what a start at t passes, of a pause and a freeze that are there, for the log and Activity: ", despite …", or "".
func passedT(p *Pause, f *Freeze) string {
	var what []string
	if p != nil {
		what = append(what, "the pause by "+p.By)
	}
	if f != nil {
		what = append(what, "the freeze "+f.String())
	}
	if len(what) == 0 {
		return ""
	}
	return ", despite " + strings.Join(what, " and ")
}

// frozenT says that there is a freeze, and what for.
func frozenT(f *Freeze) string { return fmt.Sprintf("there is a freeze %s: %s", f, f.Reason) }

// mayStart says whether a person's run of a schedule may be made at t, and what it passes. A blocked schedule makes none: the job's success where it
// failed ends the block, or somebody ends it without that. Called with s.mu held.
func (s *scheduler) mayStart(sc Schedule, t time.Time, d Despite) (passed string, err error) {
	st := s.state(sc.Name)
	if b := st.Blocked; b != nil {
		return "", fmt.Errorf("%w: it is blocked by the failure on %s, so it starts nothing. %s has to succeed there, or somebody resumes the schedule anyway", errConflict,
			failedOn(b), sc.Job)
	}
	var e inTheWay
	p, f := st.Paused.at(s.now()), s.frozen.freeze(t)
	if !p.covers(t) {
		p = nil
	}
	if p != nil {
		e.add(d, aPause, s.pausedT(p))
	}
	if f != nil {
		e.add(d, aFreeze, frozenT(f))
	}
	return passedT(p, f), e.refuses()
}

// mayRun says whether a person's start of a job on one agent may be made now, and what it passes. That a schedule is blocked is not in its way: the
// job's success there is what ends that.
func (s *Server) mayRun(agent string, d Despite) (passed string, err error) {
	var e inTheWay
	p, f := s.heldOf(agent).Paused, s.sched.freezeAt(s.now())
	if p != nil {
		e.add(d, aPause, s.sched.pausedT(p))
	}
	if f != nil {
		e.add(d, aFreeze, frozenT(f))
	}
	return passedT(p, f), e.refuses()
}
