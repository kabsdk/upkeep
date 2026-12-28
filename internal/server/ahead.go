package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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
	// runs; may, where the server does not know enough; skipped or refused, and then nothing runs; or no lease: its run starts, and ends
	// at the first step that needs the lease, unless it gets that within a minute.
	Turn string `json:"turn"`
	// What is in the way: unlisted, paused, job paused, quarantined, away, no job, root only, busy, blocked, by hand, lease, window, too soon, many
	// starts, outside, differs or member; and for may: config unknown, state unknown, zone unknown or interval unknown.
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
	held, who := k.s.heldOf(agent).word(job)
	switch {
	case !k.listed(agent):
		return is(turnSkipped, "unlisted", "not in the Upkeep server's list of machines")
	case held != "":
		return is(turnSkipped, held, "%s by %s", pick(held == jobPaused, job+" paused", held), who.By)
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
		return is(turnMay, "config unknown", "config unknown to the Upkeep server%s", k.why(agent))
	case j == nil:
		return is(turnRefused, "no job", "no job %s in the config", job)
	case j.Lease && st != nil && len(st.blocked) > 0:
		return is(turnRefused, "blocked", "blocked by %s", titleOf(st.blocked[0].Run))
	case j.Lease && st != nil && byHand(st.lease):
		return is(turnRefused, "by hand", "root has the lease, to work on the machine by hand")
	case j.Lease && st != nil && st.noLease != "":
		return is(turnRefused, "lease", "no run may have the lease now: %s", st.noLease)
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
			return is(turnRefused, "window", "remote_limit in the config lets the Upkeep server start it only in %s, by the machine's clock%s", rw, there)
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
				return is(turnRefused, "many starts", "the Upkeep server has started as many runs in the last hour as an agent takes")
			default:
				return is(turnRefused, "too soon", "too soon after %s (remote_limit.min_interval in the config: %s)", titleOf(a.run), every)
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
		return is(turnMay, "state unknown", "may be blocked, which the Upkeep server does not know")
	case j.RemoteWindow != "" && zone == nil:
		return is(turnMay, "zone unknown", "may refuse it: remote_limit lets the Upkeep server start it only in %s, and the server does not know the machine's clock", j.RemoteWindow)
	case every.Duration > 0 && !said:
		return is(turnMay, "interval unknown", "may be too soon: remote_limit.min_interval is %s, and the Upkeep server does not know since when, as an agent older than it does not say that", every)
	}
	return t, nil
}

// noLease is why an agent would get no lease in its group now, as a person reads it and as NowTurn's Why, or nothing if it may.
func (k ahead) noLease(agent string, c *AgentConfig) (text, why string) {
	switch {
	case k.outside[agent] != "":
		return fmt.Sprintf("no lease: left out by the other members of group %s", c.Group), "outside"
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
			is = "is not connected"
		case st != nil && st.lease != nil && st.lease.Held && len(st.blocked) > 0:
			is = "is blocked"
		case st != nil && st.lease != nil && st.lease.Held && byHand(st.lease):
			is = "has it, for root to work there by hand"
		case st != nil && st.lease != nil && st.lease.Held: // it says no at once, and who asks for the lease does not wait
			is = "has it for " + titleOf(st.lease.Run)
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
	off, frozen := "", s.sched.frozen.freeze(s.now())
	if st := s.sched.states[name]; st != nil {
		off = pick(st.Blocked != nil, "blocked", offOf(st.Paused.at(s.now()), nil)) // a block keeps a person from a run, whatever they name
	}
	s.sched.mu.Unlock()
	if err != nil {
		schedFail(w, name, err)
		return
	}
	k := ahead{known: s.view(), s: s, now: s.now()}
	k.differs, k.outside = s.apart()
	out := NowAnswer{TimeZone: s.zone, At: k.now.UnixMilli(), Job: sc.Job, AtOnce: max(sc.AtOnce, 1), Going: going, Off: off, Frozen: frozen,
		Outside: sc.outside(k.now, s.sched.loc), Days: sc.Days, Window: sc.Window, Agents: []NowTurn{}}
	agents, group, notes := k.turns(sc)
	out.Notes = notes
	for _, a := range agents {
		t, err := k.turn(r.Context(), a, sc.Job)
		if err != nil {
			fail(w, http.StatusInternalServerError, "the agents' runs cannot be read: "+err.Error())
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

// offOf says why a schedule starts nothing by itself: paused, blocked, or nothing.
func offOf(paused *Pause, blocked *Block) string {
	return pick(paused != nil, "paused", pick(blocked != nil, "blocked", ""))
}

// outside says what of the schedule's own time t is not in: days, or window; or nothing. One that starts at an exact time has only days.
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
	At       int64  `json:"at"`               // Unix milliseconds
	Until    int64  `json:"until,omitempty"`  // when its window closes, or a freeze ends its run before that
	Freeze   bool   `json:"freeze,omitempty"` // that is a freeze
	Agents   int    `json:"agents"`
	Usually  int64  `json:"usually,omitempty"` // how long it takes, in milliseconds, by past runs, if each of its agents has one
	Off      string `json:"off,omitempty"`     // paused, frozen, blocked or skipped: it starts nothing then
	By       string `json:"by,omitempty"`      // who asked for this one, which is not one of the schedule's own
	// By past runs the last agents may not get their turn before the window closes, as the editor warns: and then how long it takes at most.
	Late bool  `json:"late,omitempty"`
	Most int64 `json:"most,omitempty"`
	// The runs that usually still go on then, and have an agent, or a member of a group, that this one has too.
	Overlaps     []Overlap `json:"overlaps,omitempty"`
	MoreOverlaps int       `json:"more_overlaps,omitempty"` // how many more there are
}

// Overlap is a schedule's earlier start, or its run that goes on now, and what it shares with this one. If that is this start's own
// schedule, which has two starts only if a person asked for one of them, the start is missed as long as the run goes on.
type Overlap struct {
	Schedule   string   `json:"schedule"`
	At         int64    `json:"at"`
	Run        int64    `json:"run,omitempty"` // the number of the one that goes on now
	Agents     []string `json:"agents,omitempty"`
	MoreAgents int      `json:"more_agents,omitempty"`
	Groups     []string `json:"groups,omitempty"` // whose lease both need, on agents that are not the same: only one has it at a time
	MoreGroups int      `json:"more_groups,omitempty"`
}

const (
	comingDays = 7
	// How many overlaps of a start, and names in one, the answer has. With all, a hundred schedules of one hour would make 50 MB.
	comingFew = 5
)

// aheadFor is how long the server works on an answer at most.
var aheadFor = 10 * time.Second

// fewOf is the first of L and how many more there are, or all of it if there are no more than comingFew.
func fewOf(L []string) ([]string, int) {
	if len(L) <= comingFew {
		return L, 0
	}
	return L[:comingFew-1], len(L) - comingFew + 1
}

// someOf is these names, or the first of them and how many more there are.
func someOf(L []string) string {
	few, more := fewOf(L)
	if more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(few, ", "), more)
	}
	return allOf(few)
}

// allOf is these names.
func allOf(L []string) string {
	if n := len(L) - 1; n > 0 {
		return strings.Join(L[:n], ", ") + " and " + L[n]
	}
	return strings.Join(L, "")
}

// apiComing gives the starts of the next seven days, the soonest first.
func (s *Server) apiComing(w http.ResponseWriter, r *http.Request, _ caller) {
	select { // it reads runs of each schedule's agents, and anybody who can look may ask
	case s.ahead <- struct{}{}:
		defer func() { <-s.ahead }()
	case <-time.After(findFor):
		fail(w, http.StatusTooManyRequests, "others ask what the schedules do now; try again soon")
		return
	case <-r.Context().Done():
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), aheadFor)
	defer cancel()
	can := func(err error) bool {
		switch {
		case ctx.Err() != nil:
			fail(w, http.StatusServiceUnavailable, "with so many schedules and agents it takes the Upkeep server too long")
		case err != nil:
			fail(w, http.StatusInternalServerError, "the runs cannot be read: "+err.Error())
		}
		return ctx.Err() == nil && err == nil
	}
	doc, status := s.sched.status()
	k, now := s.newPast(ctx), s.now()
	end, frozen := now.AddDate(0, 0, comingDays), spansOf(doc.Freezes, s.sched.loc)
	all := []ComingStart{}
	on := map[string]map[string]string{} // schedule → agent → the group whose lease it needs
	goes, err := s.goingOn(k)
	if !can(err) {
		return
	}
	for i, sc := range doc.Schedules {
		agents, group, _ := k.turns(sc)
		on[sc.Name] = map[string]string{}
		for _, a := range agents {
			on[sc.Name][a] = k.leaseOf(a, group[a], sc.Job)
		}
		usually, most, last, err := k.takes(sc)
		if !can(err) {
			return
		}
		st, from := status[i], now
		if !st.from.IsZero() { // it may have made one after now already, as when the clock was set back
			from = st.from.Add(-time.Second)
		}
		for at, until := sc.next(from, s.sched.loc); !at.IsZero() && at.Before(end); at, until = sc.next(at, s.sched.loc) {
			off := ""
			switch {
			case st.Paused.covers(at):
				off = "paused"
			case frozen.at(at) != nil:
				off = "frozen"
			case st.Blocked != nil:
				off = "blocked"
			case st.Skipped != nil && st.Skipped.Start == at.UnixMilli():
				off = "skipped"
			}
			c := ComingStart{Schedule: sc.Name, Job: sc.Job, At: at.UnixMilli(), Agents: len(agents), Usually: usually, Off: off}
			if !until.IsZero() {
				if !until.After(at) {
					continue // the clocks go forward over the window, and it is missed
				}
				c.Until = until.UnixMilli()
			}
			// Without a window, a freeze counts only if the run may still go on then.
			if f := frozen.after(at); !f.IsZero() && (c.Until > f.UnixMilli() || c.Until == 0 && last >= f.UnixMilli()-c.At) {
				c.Until, c.Freeze = f.UnixMilli(), true
			}
			if c.Until != 0 && last >= c.Until-c.At { // of this day: the clocks may change in it
				c.Late, c.Most = true, most
			}
			all = append(all, c)
		}
		if o := st.Once; o != nil && o.Start < end.UnixMilli() { // after its own ones, as of two at the same time that is made
			all = append(all, ComingStart{Schedule: sc.Name, Job: sc.Job, At: o.Start, Agents: len(agents), Usually: usually, Off: st.OnceOff, By: o.By})
		}
	}
	slices.SortStableFunc(all, func(a, b ComingStart) int { return cmp.Compare(a.At, b.At) })
	both := map[[2]string]*Overlap{} // of two schedules: each pair may meet on every day
	for i := range all {
		c := &all[i]
		if c.Off != "" {
			continue
		}
		if !can(nil) {
			return
		}
		n := 0
		add := func(o *Overlap, schedule string, at, run int64) {
			if o == nil {
				return
			}
			if n++; n <= comingFew {
				o := *o
				o.Schedule, o.At, o.Run = schedule, at, run
				c.Overlaps = append(c.Overlaps, o)
			}
		}
		for _, g := range goes {
			switch {
			case c.At >= g.since+g.usually:
			case g.schedule == c.Schedule:
				add(&Overlap{}, g.schedule, g.since, g.n)
			default:
				add(shared(g.on, on[c.Schedule]), g.schedule, g.since, g.n)
			}
		}
		for _, was := range all[:i] {
			if was.Off != "" || c.At > was.At && c.At >= was.At+was.Usually {
				continue
			}
			if was.Schedule == c.Schedule { // the one that a person asked for, and one of its own
				add(&Overlap{}, was.Schedule, was.At, 0)
				continue
			}
			pair := [2]string{was.Schedule, c.Schedule}
			o, done := both[pair]
			if !done {
				o = shared(on[was.Schedule], on[c.Schedule])
				both[pair] = o
			}
			add(o, was.Schedule, was.At, 0)
		}
		if n > comingFew {
			c.Overlaps, c.MoreOverlaps = c.Overlaps[:comingFew-1], n-comingFew+1
		}
	}
	reply(w, http.StatusOK, ComingAnswer{TimeZone: s.zone, Days: comingDays, Starts: all})
}

// goingRun is a schedule's run that goes on now, with the agents that have not ended in it, and how long it usually takes.
type goingRun struct {
	schedule          string
	n, since, usually int64
	on                map[string]string // agent → the group whose lease it needs
}

func (s *Server) goingOn(k *past) (all []goingRun, err error) {
	settings := []Schedule{}
	s.sched.mu.Lock()
	for _, name := range slices.Sorted(maps.Keys(s.sched.going)) {
		run := s.sched.going[name].run
		g := goingRun{schedule: name, n: run.N, since: run.Started, on: map[string]string{}}
		for _, t := range run.Agents {
			if t.Ended == 0 {
				g.on[t.Agent] = k.leaseOf(t.Agent, t.Group, run.Settings.Job)
			}
		}
		all, settings = append(all, g), append(settings, run.Settings)
	}
	s.sched.mu.Unlock()
	for i := range all {
		if err == nil {
			all[i].usually, _, _, err = k.takes(settings[i])
		}
	}
	return all, err
}

// leaseOf is the agent's group, if the job needs its lease there, as far as the server knows.
func (k known) leaseOf(agent, group, job string) string {
	if j := k.configs[agent].job(job); j != nil && !j.Lease {
		return ""
	}
	return group
}

// shared is what the agents of two runs have in common, or nil.
func shared(a, b map[string]string) *Overlap {
	var o Overlap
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
	o.Agents, o.MoreAgents = fewOf(o.Agents)
	o.Groups, o.MoreGroups = fewOf(o.Groups)
	return &o
}
