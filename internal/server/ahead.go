package server

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/lease"
)

// What the schedules are about to do: what a run of one would do if it started now, and the starts of the next seven days. It is for
// people to look at. Nothing is decided by it, as each agent decides at its turn, by what is true then.

// NowTurn is what an agent's turn would be, if a run of the schedule started now.
type NowTurn struct {
	Agent string `json:"agent"`
	Group string `json:"group,omitempty"`
	// runs; may, where the server doesn't know enough; or why it wouldn't: skipped, refused, or no lease, as it asks for one in vain.
	Turn string `json:"turn"`
	// What is in the way: unlisted, paused, quarantined, away, no job, root only, busy, blocked, by hand, window, too soon, many starts,
	// outside, differs or member; and for may: config unknown, state unknown, zone unknown or interval unknown.
	Why  string `json:"why,omitempty"`
	Text string `json:"text,omitempty"` // that for people, to stand after the names of one agent or of many
	From int64  `json:"from,omitempty"` // for too soon and many starts: until when, in Unix milliseconds, by the machine's clock
}

const (
	turnRuns    = "runs"
	turnMay     = "may"
	turnNoLease = "no lease"
)

// ahead is what the server knows of the agents, for what their turns would be.
type ahead struct {
	known
	s                *Server
	now              time.Time
	differs, outside map[string]string
}

// turn is what an agent's turn would be. The order is the one in which the scheduler and then the agent look.
func (k ahead) turn(ctx context.Context, agent, job string) (t NowTurn, err error) {
	t = NowTurn{Agent: agent, Turn: turnRuns}
	is := func(turn, why, format string, a ...any) (NowTurn, error) {
		t.Turn, t.Why, t.Text = turn, why, fmt.Sprintf(format, a...)
		return t, nil
	}
	c, st := k.configs[agent], k.s.statusFor(agent)
	if st != nil && st.refused != "" {
		st = nil
	}
	j := c.job(job)
	held, who := k.s.heldOf(agent).word()
	switch {
	case !k.listed(agent):
		return is(turnSkipped, "unlisted", "not in the server's list of agents")
	case held != "":
		return is(turnSkipped, held, "%s by %s", held, who.By)
	case !k.s.connected(agent) && k.s.downSince(agent) > 0:
		return is(turnSkipped, "away", "not connected: rebooting")
	case !k.s.connected(agent):
		return is(turnSkipped, "away", "not connected")
	}
	runs, err := k.s.store.Runs(ctx, RunQuery{Agent: agent, Limit: 1})
	switch {
	case err != nil:
		return t, err
	case len(runs) == 1 && runs[0].Result == "":
		return is(turnRefused, "busy", "busy with %s now", titleOf(runs[0].Run))
	case c == nil:
		return is(turnMay, "config unknown", "the server has nothing of the config%s", k.why(agent))
	case j == nil:
		return is(turnRefused, "no job", "no job %s in the config", job)
	case j.Lease && st != nil && len(st.blocked) > 0:
		return is(turnRefused, "blocked", "blocked by %s", titleOf(st.blocked[0].Run))
	case j.Lease && st != nil && byHand(st.lease):
		return is(turnRefused, "by hand", "root has the lease, to work on the machine by hand")
	case !j.Remote:
		return is(turnRefused, "root only", "only root on the machine may start it, by the config (remote: false)")
	}
	zone, _ := time.LoadLocation(c.TimeZone)
	if c.TimeZone == "" {
		zone = nil
	}
	if rw := j.RemoteWindow; rw != "" && zone != nil {
		if at := k.now.In(zone); !covers(rw, at.Hour()*60+at.Minute(), 1) {
			there := ""
			if c.TimeZone != k.s.zone {
				there = " in " + c.TimeZone
			}
			return is(turnRefused, "window", "remote_limit in the config lets the server start it only in %s, by the machine's clock%s", rw, there)
		}
	}
	every, said := agentconfig.Duration{Duration: time.Duration(j.RemoteMinInterval)}, false
	if st != nil {
		for _, a := range st.again {
			if a.job != job {
				continue
			}
			said = true
			switch t.From = a.from; {
			case a.from <= k.now.UnixMilli():
				t.From = 0
			case a.run == "":
				return is(turnRefused, "many starts", "the server has started as many runs in the last hour as an agent takes")
			default:
				return is(turnRefused, "too soon", "too soon after %s: remote_limit.min_interval in the config is %s", titleOf(a.run), every)
			}
		}
	}
	if j.Lease && c.Group != "" {
		if text, why := k.noLease(agent, c); why != "" {
			return is(turnNoLease, why, "%s", text)
		}
	}
	switch {
	case j.Lease && st == nil:
		return is(turnMay, "state unknown", "may be blocked, which the server doesn't know")
	case j.RemoteWindow != "" && zone == nil:
		return is(turnMay, "zone unknown", "may refuse it: remote_limit lets the server start it only in %s, and the server doesn't know the machine's clock", j.RemoteWindow)
	case every.Duration > 0 && !said:
		return is(turnMay, "interval unknown", "may be too soon: remote_limit.min_interval is %s, and the server doesn't know since when", every)
	}
	return t, nil
}

// noLease is why an agent would get no lease in its group now, as a person reads it and as NowTurn's Why, or nothing if it may.
func (k ahead) noLease(agent string, c *AgentConfig) (text, why string) {
	switch {
	case k.outside[agent] != "":
		return fmt.Sprintf("no lease: no other member of group %s names it", c.Group), "outside"
	case k.differs[agent] != "":
		return fmt.Sprintf("no lease: the members of group %s have different configs", c.Group), "differs"
	}
	for _, m := range c.Members {
		st, is := k.s.statusFor(m), ""
		switch {
		case m == agent:
		case k.quarantined[m]:
			is = "is quarantined"
		case !k.s.connected(m):
			is = "isn't connected"
		case st != nil && st.lease != nil && st.lease.Held && len(st.blocked) > 0:
			is = "is blocked"
		case st != nil && byHand(st.lease) && st.lease.Held:
			is = "has it, for root to work there by hand"
		}
		if is != "" {
			return fmt.Sprintf("no lease while %s %s", m, is), "member"
		}
	}
	return "", ""
}

// titleOf is a run as a person reads it: patch #15 for patch-15.
func titleOf(run string) string {
	job := jobOf(run)
	return job + " #" + strings.TrimPrefix(run[len(job):], "-")
}

// byHand says whether an agent's lease is one that root took, or asks for, to work on the machine.
func byHand(l *LeaseInfo) bool { return l != nil && jobOf(l.Run) == lease.JobByHand }

// apart are the agents in a group whose members' configs differ, and those outside the group that they say they are in, each with that group.
func (s *Server) apart() (differs, outside map[string]string) {
	differs, outside = map[string]string{}, map[string]string{}
	for _, g := range s.groups() {
		for _, m := range g.Differ {
			differs[m.Agent] = g.Name
		}
		for _, m := range g.Outside {
			outside[m.Agent] = g.Name
		}
	}
	return differs, outside
}

// apiNow says what a run of the schedule would do if somebody started it now.
func (s *Server) apiNow(w http.ResponseWriter, r *http.Request, _ caller) {
	name := r.PathValue("name")
	s.sched.mu.Lock()
	sc, err := s.sched.schedule(name)
	if s.sched.ctx == nil {
		err = errNotStarted
	}
	var going int64
	if g := s.sched.going[name]; g != nil {
		going = g.run.N
	}
	s.sched.mu.Unlock()
	if err != nil {
		schedFail(w, name, err)
		return
	}
	k := ahead{known: s.view(), s: s, now: s.now()}
	k.differs, k.outside = s.apart()
	out := NowAnswer{TimeZone: s.zone, At: k.now.UnixMilli(), Job: sc.Job, AtOnce: max(sc.AtOnce, 1), Going: going, Outside: sc.outside(k.now, s.sched.loc),
		Agents: []NowTurn{}}
	agents, group, notes := k.turns(sc)
	out.Notes = notes
	for _, a := range agents {
		t, err := k.turn(r.Context(), a, sc.Job)
		if err != nil {
			fail(w, http.StatusInternalServerError, "the agents' runs can't be read: "+err.Error())
			return
		}
		t.Group = group[a]
		if t.Turn == turnRuns {
			out.Runs++
		}
		out.Agents = append(out.Agents, t)
	}
	reply(w, http.StatusOK, out)
}

// outside says what of the schedule's own time t isn't in: days, or window; or nothing. One that starts at an exact time has only days.
func (sc Schedule) outside(t time.Time, loc *time.Location) string {
	in := func(sc Schedule) bool {
		start, until := sc.last(t, loc)
		return !start.IsZero() && t.Before(until)
	}
	if sc.Window == "" {
		return pick(sc.on(t.In(loc).Weekday()), "", "days")
	}
	daily := sc
	daily.Days = nil
	switch {
	case in(sc):
		return ""
	case in(daily):
		return "days"
	}
	return "window"
}

// ComingStart is one of the starts that the schedules have ahead.
type ComingStart struct {
	Schedule string `json:"schedule"`
	Job      string `json:"job"`
	At       int64  `json:"at"`              // Unix milliseconds
	Until    int64  `json:"until,omitempty"` // when its window closes
	Agents   int    `json:"agents"`
	Usually  int64  `json:"usually,omitempty"` // how long it takes, in milliseconds, by past runs, if each of its agents has one
	Off      string `json:"off,omitempty"`     // paused or blocked: it starts nothing then
	// By past runs the last agents may not get their turn before the window closes, as the editor warns.
	Late bool `json:"late,omitempty"`
	// The schedules whose run usually still goes on then, and has an agent, or a member of a group, that this one has too.
	Overlaps []Overlap `json:"overlaps,omitempty"`
}

// Overlap is a schedule's earlier start, and what it shares with this one.
type Overlap struct {
	Schedule string   `json:"schedule"`
	At       int64    `json:"at"`
	Agents   []string `json:"agents,omitempty"`
	Groups   []string `json:"groups,omitempty"` // of agents that aren't the same: one of a group runs at a time
}

const comingDays = 7

// apiComing gives the starts of the next seven days, the soonest first.
func (s *Server) apiComing(w http.ResponseWriter, r *http.Request, _ caller) {
	select { // it reads runs of each schedule's agents, and anybody who can look may ask
	case s.trying <- struct{}{}:
		defer func() { <-s.trying }()
	case <-time.After(findFor):
		fail(w, http.StatusTooManyRequests, "others ask what the schedules do now; try again soon")
		return
	case <-r.Context().Done():
		return
	}
	doc, status := s.sched.status()
	k, now := s.view(), s.now()
	end := now.AddDate(0, 0, comingDays)
	all := []ComingStart{}
	on := map[string]map[string]string{} // schedule → agent → its group
	for i, sc := range doc.Schedules {
		if r.Context().Err() != nil {
			return
		}
		agents, group, _ := k.turns(sc)
		on[sc.Name] = map[string]string{}
		for _, a := range agents {
			on[sc.Name][a] = group[a]
		}
		usually, _, late, err := s.takes(sc)
		if err != nil {
			fail(w, http.StatusInternalServerError, "the runs can't be read: "+err.Error())
			return
		}
		off := pick(status[i].Paused != nil, "paused", pick(status[i].Blocked != nil, "blocked", ""))
		from := now
		if status[i].Next > 0 { // it may have made one after now already, as when the clock was set back
			from = time.UnixMilli(status[i].Next).Add(-time.Second)
		}
		for at, until := sc.next(from, s.sched.loc); !at.IsZero() && at.Before(end); at, until = sc.next(at, s.sched.loc) {
			c := ComingStart{Schedule: sc.Name, Job: sc.Job, At: at.UnixMilli(), Agents: len(agents), Usually: usually, Off: off, Late: late}
			if !until.IsZero() {
				if !until.After(at) {
					continue // the clocks go forward over the window, and it is missed
				}
				c.Until = until.UnixMilli()
			}
			all = append(all, c)
		}
	}
	slices.SortStableFunc(all, func(a, b ComingStart) int { return cmp.Compare(a.At, b.At) })
	for i := range all {
		for _, was := range all[:i] {
			if was.Schedule == all[i].Schedule || was.Off != "" || all[i].Off != "" || all[i].At > was.At && all[i].At >= was.At+was.Usually {
				continue
			}
			if o := shared(was, on[was.Schedule], on[all[i].Schedule]); o != nil {
				all[i].Overlaps = append(all[i].Overlaps, *o)
			}
		}
	}
	reply(w, http.StatusOK, ComingAnswer{TimeZone: s.zone, Days: comingDays, Starts: all})
}

// shared is what the agents of two schedules have in common, by the earlier one's start, or nil.
func shared(was ComingStart, a, b map[string]string) *Overlap {
	o := Overlap{Schedule: was.Schedule, At: was.At}
	groups := map[string]bool{}
	for _, g := range a {
		groups[g] = g != ""
	}
	for agent, g := range b {
		if _, both := a[agent]; both {
			o.Agents = append(o.Agents, agent)
		} else if groups[g] && !slices.Contains(o.Groups, g) {
			o.Groups = append(o.Groups, g)
		}
	}
	if o.Agents == nil && o.Groups == nil {
		return nil
	}
	slices.Sort(o.Agents)
	slices.Sort(o.Groups)
	return &o
}
