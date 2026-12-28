package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/link"
)

// The scheduler runs the schedules (decision 44). Each start asks the schedule's agents for its job, by name, as a person
// can: at most at_once at a time, never two members of one group at once, and with the wait between two. A failure stops
// the run and blocks the schedule, if it is set to (decision 23). It is all timing: what may run, and whether it is safe,
// each agent decides, and the lease keeps a group's members from going down together.

// schedState is what the server keeps of a schedule besides its settings.
type schedState struct {
	// A person's pause, also one that is over, as the clock may go back to before its end.
	Paused  *Pause  `json:"paused,omitempty"`
	EndSaid bool    `json:"end_said,omitempty"` // whether the log and the feed have its end
	Blocked *Block  `json:"blocked,omitempty"`
	Missed  *Missed `json:"missed,omitempty"`  // the last start that it did not make
	Skipped *Skip   `json:"skipped,omitempty"` // the start that a person had it skip, also one that has passed, for the same reason
	Once    *Chosen `json:"once,omitempty"`
	// The number of its last run; the next has the one after it, also after a rename back.
	Runs      int64 `json:"runs"`
	LastStart int64 `json:"last_start,omitempty"`
	Served    int64 `json:"served,omitempty"` // the start that its last run by itself was for: it is not made again when the clock goes back
	// A start before that is not made any more: its days, time or window were set then, or it was dealt with.
	Since int64 `json:"since,omitempty"`
}

// Missed is a start that a schedule did not make, and why.
type Missed struct {
	Start int64  `json:"start"` // Unix milliseconds of the start
	Why   string `json:"why"`
	By    string `json:"by,omitempty"` // who had asked for a run then; none for one of the schedule's own starts
}

// Action is something a person did, with who, when and why.
type Action struct {
	At     int64  `json:"at"` // Unix milliseconds
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// Pause is a person's pause of a schedule or an agent. It ends by itself if it has an end.
type Pause struct {
	Action
	Until int64 `json:"until,omitempty"` // Unix milliseconds
}

// covers says whether a start at t is one that the pause is for. It goes by the start and not by the clock: a start from before the
// end is not made up after it, also when the server was down then.
func (p *Pause) covers(t time.Time) bool {
	return p != nil && (p.Until == 0 || t.UnixMilli() < p.Until)
}

// over says whether the pause has come to its end.
func (p *Pause) over(now time.Time) bool {
	return p != nil && p.Until != 0 && p.Until <= now.UnixMilli()
}

// at is the pause if it is not over by the clock, and else nil.
func (p *Pause) at(now time.Time) *Pause {
	if p.over(now) {
		return nil
	}
	return p
}

// outlasts says whether p holds for longer than o, which may be none.
func (p *Pause) outlasts(o *Pause) bool {
	return p != nil && (o == nil || o.Until != 0 && (p.Until == 0 || p.Until > o.Until))
}

// Planned is what a person said of one start: that the schedule skips it, or that it makes it, though it is not one of its own.
type Planned struct {
	Action
	Start  int64  `json:"start"` // Unix milliseconds
	frozen bool   // of a run that it starts: SchedRun.Frozen
	passed string // and what that passes, for Activity and the log
}

// Skip is a start that a schedule skips.
type Skip struct {
	Planned
	Clock string `json:"clock"` // the same by the server's clock, as the schedule goes by that also when the server's zone changes
}

// Chosen is a run that a person asked for at a time of their own. A pause or a block that was there does not stop it, as they could see that.
// What came later does.
type Chosen struct {
	Planned
	Paused bool `json:"paused,omitempty"` // whether somebody has paused the schedule since, over its time
	Frozen bool `json:"frozen,omitempty"` // whether they named a freeze that there was, that day or the next
	Failed bool `json:"failed,omitempty"` // whether a failure of the schedule's job has blocked it since
}

// Block is why a schedule starts no run: the agents on which its job failed. It goes when the job has succeeded on each,
// in any run, or when a person resumes it anyway.
type Block struct {
	At     int64     `json:"at"`
	Run    int64     `json:"run"` // the schedule's run in which the first one failed
	Failed []Failure `json:"failed"`
}

// Failure is an agent on which a schedule's job failed.
type Failure struct {
	Agent string `json:"agent"`
	Run   string `json:"run,omitempty"` // the agent's run, such as patch-15
	Why   string `json:"why"`
}

// SchedRun is one run of a schedule: the settings it started with, and each agent's turn.
type SchedRun struct {
	Schedule string   `json:"schedule"`
	N        int64    `json:"n"`
	Started  int64    `json:"started"`
	Ended    int64    `json:"ended,omitempty"`
	Result   string   `json:"result,omitempty"` // succeeded, failed, stopped or incomplete, once it has ended
	Summary  string   `json:"summary,omitempty"`
	By       string   `json:"by,omitempty"` // who started it by hand; nobody for a start of the schedule
	Reason   string   `json:"reason,omitempty"`
	Asked    int64    `json:"asked,omitempty"`  // when they asked for it, if it was for a time that they chose
	Frozen   bool     `json:"frozen,omitempty"` // whether they named a freeze that there was, so that none ends it
	From     int64    `json:"from,omitempty"`   // the start that it is for, such as when its window opens
	Until    int64    `json:"until,omitempty"`  // no agent starts after this, when its window closes
	Settings Schedule `json:"settings"`
	Notes    []string `json:"notes,omitempty"` // what it could not say of its targets, such as a group that nobody is in
	Stopped  *Action  `json:"stopped,omitempty"`
	Agents   []Turn   `json:"agents"`
}

// Turn is an agent's turn in a schedule's run.
type Turn struct {
	Agent   string `json:"agent"`
	Group   string `json:"group,omitempty"`
	State   string `json:"state"` // waiting, asking, running, then the run's result, or skipped, refused or lost
	Run     string `json:"run,omitempty"`
	Born    int64  `json:"born,omitempty"` // when Run began, by the agent's clock: another one may take its name
	Note    string `json:"note,omitempty"`
	Started int64  `json:"started,omitempty"`
	Ended   int64  `json:"ended,omitempty"`
}

// A turn's states besides the results of a run.
const (
	turnWaiting = "waiting"
	turnAsking  = "asking"
	turnRunning = "running"
	turnSkipped = "skipped"
	turnRefused = "refused" // the agent said no, such as outside its remote_limit, or blocked
	turnLost    = "lost"    // the server does not know what became of it, which counts as a failure
)

// serversOwn are the words for a turn, and for a schedule's run, that only the server gives. As the result of an agent's run one of them
// would be taken for what the server says: after waiting it would ask the agent again, without end, and no other would get its turn.
var serversOwn = []string{turnWaiting, turnAsking, turnRunning, turnSkipped, turnRefused, "stopped", "incomplete"}

// failed says whether a turn that ended counts as a failure (decision 23): failed, blocked, or lost, as an agent that
// is not back within its boot_timeout. Deferred, refused and aborted do not.
func failed(state string) bool { return state == "failed" || state == "blocked" || state == turnLost }

// passed says whether a turn did what it was for.
func passed(state string) bool {
	return state == "succeeded" || state == "nothing to do" || state == "reboot pending"
}

// How late the server may see an exact time and still start the schedule, and how often a turn whose agent is away looks
// again. A start that it saw later was missed, and is not made up. A timer does not notice that the clock was set, so the
// schedules look at it every clockLook, which is shorter than any window and than lateStart.
const (
	lateStart = time.Minute
	lookAgain = 10 * time.Second
	clockLook = 30 * time.Second
)

// Errors that the API turns into a status.
var (
	errNoSchedule = errors.New("no schedule of that name")
	errConflict   = errors.New("conflict")
	errNotStarted = errors.New("the schedules have not started yet, as the Upkeep server is starting; try again in a moment")
	errShut       = errors.New("the schedule's window is not open") // never leaves the scheduler
)

// fleet is what the scheduler needs of the server: to ask an agent for a job, and to see what became of the run.
type fleet interface {
	// ask asks for the job if may, looked at right before the request goes out, has nothing against it. It says which run it
	// became, and when that began by the agent's clock, or 0 if the agent does not say.
	ask(ctx context.Context, agent, job, by, reason string, may func() error) (run string, born int64, err error)
	connected(agent string) bool
	heldOf(agent string) Held // what a person decided about it, for which the schedules skip it
	view() known
	// follow is a turn with the name that its run has now, as another one may have taken it, and the run's result, "" until it has ended.
	follow(t Turn) (now Turn, result string, err error)
	// unchanged says whether an agent's run ended as failed, its agent said with that end that it did not change the machine, and it began
	// with the config of that hash.
	unchanged(agent, run, config string) bool
	wait(agent, run string) (<-chan struct{}, func())
	// endPauses ends the agents' pauses that have come to their end, and says when the next one does.
	endPauses(now time.Time) (next time.Time)
}

type scheduler struct {
	f    fleet
	st   Store
	log  *slog.Logger
	now  func() time.Time
	loc  *time.Location
	zone string // loc's name, as the agents say theirs
	ctx  context.Context
	wake chan struct{}
	// changed is told when a schedule's state changes, such as a block, so the metrics say it soon. It never waits.
	changed func()

	mu     sync.Mutex
	doc    Document
	frozen spans           // the document's freezes
	thawed map[string]bool // which of them are over, and the log and the feed have it
	states map[string]*schedState
	next   map[string]time.Time // each schedule's next start
	unkept map[string]string    // why a start that is due waits: its run could not be written down
	unmade map[string]string    // the same of the run that a person asked for
	going  map[string]*going    // each schedule's run that goes on
	ends   time.Time            // when the next pause of an agent ends
}

// going is a schedule's run that goes on.
type going struct {
	run    *SchedRun
	halt   string        // why no other agent starts
	poke   chan struct{} // the run has something to look at
	ended  chan turnEnd
	active map[int]int          // turn → slot
	slots  []time.Time          // when each slot may start an agent again
	groups map[string]time.Time // and when each group may
	forget chan struct{}        // closed when a person stops the run again: the server stops waiting for the agents that run
	forgot string               // the note of each turn that it then ends
}

type turnEnd struct {
	i     int
	state string
	note  string
}

func newScheduler(f fleet, st Store, log *slog.Logger, now func() time.Time, loc *time.Location) *scheduler {
	return &scheduler{f: f, st: st, log: log, now: now, loc: loc, wake: make(chan struct{}, 1), doc: Document{Freezes: []Freeze{}}, states: map[string]*schedState{},
		next: map[string]time.Time{}, unkept: map[string]string{}, unmade: map[string]string{}, going: map[string]*going{}, thawed: map[string]bool{}}
}

// start reads what the store has, carries on with the runs that went on when the server stopped, and runs the schedules
// until ctx ends.
func (s *scheduler) start(ctx context.Context) error {
	doc, states, runs, err := s.st.LoadSchedules()
	if err != nil {
		return fmt.Errorf("cannot read the schedules: %w. If the database is broken, put a copy back: sudo upkeep-server restore FILE", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx, s.states = ctx, states
	if doc.Schedules == nil {
		doc.Schedules = []Schedule{}
	}
	s.hold(doc)
	now := s.now()
	for _, sc := range s.doc.Schedules {
		s.sameSkip(sc)
		// The last start before now, if the server did not make it, and has not said so: due() makes it while it is still
		// open, and says why not once it is closed, as when the server was down.
		st := s.state(sc.Name)
		since := st.Since
		if since > now.Add(24*time.Hour).UnixMilli() { // the clock was ahead when it was written, as one that is right now is not so far behind
			since = 0
		}
		last, _ := sc.last(now, s.loc)
		if ms := last.UnixMilli(); !last.IsZero() && ms > st.LastStart && ms != st.Served && ms >= since && (st.Missed == nil || st.Missed.Start != ms) {
			s.next[sc.Name] = last
		} else {
			s.next[sc.Name] = s.after(sc, now)
		}
	}
	for _, r := range runs {
		s.resume(r)
	}
	go s.loop(ctx)
	return nil
}

// sameSkip has a schedule still skip the start that a person meant after the server's zone has changed: the one at that time by its clock.
// Called with s.mu held.
func (s *scheduler) sameSkip(sc Schedule) {
	st := s.state(sc.Name)
	x := st.Skipped
	if x == nil || s.when(x.Start) == x.Clock {
		return
	}
	if x = x.of(sc, s.loc, s.now()); x != nil {
		st.Skipped = x
		s.log.Info(fmt.Sprintf("the Upkeep server's time zone has changed: schedule %s still skips its start at %s", sc.Name, x.Clock), "schedule", sc.Name)
		s.saveState(sc.Name)
	}
}

// of is the skip of the start of sc that is at the same time by the clock in loc. For one that is still to come, it is else the nearest within 12
// hours: the clocks may go forward over it in one of two zones, or sc may be from a copy and have other times. nil is that there is none.
func (x *Skip) of(sc Schedule, loc *time.Location, now time.Time) *Skip {
	const form = "2006-01-02 15:04"
	meant, err := time.Parse(form, x.Clock)
	if err != nil {
		return nil
	}
	var found *Skip
	is := time.UnixMilli(x.Start)
	for t, _ := sc.next(is.Add(-48*time.Hour), loc); !t.IsZero() && t.Before(is.Add(48*time.Hour)); t, _ = sc.next(t, loc) {
		clock := t.Format(form)
		at, _ := time.Parse(form, clock)
		if off := at.Sub(meant).Abs(); off == 0 || off <= 12*time.Hour && x.Start > now.UnixMilli() { // it has one a day
			moved := *x
			moved.Start, moved.Clock = t.UnixMilli(), clock
			found = &moved
		}
	}
	return found
}

// hold makes doc the document. Called with s.mu held.
func (s *scheduler) hold(doc Document) {
	if doc.Freezes == nil {
		doc.Freezes = []Freeze{}
	}
	s.doc, s.frozen = doc, spansOf(doc.Freezes, s.loc)
}

// freezeAt is the freeze that t is in, or nil.
func (s *scheduler) freezeAt(t time.Time) *Freeze {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frozen.freeze(t)
}

// resume carries on with a run that went on when the server stopped: the agents that it had asked are followed to their
// run's end, and count; those it was asking may have started the job, and count as lost; the rest are skipped.
func (s *scheduler) resume(r *SchedRun) {
	g := s.newGoing(r)
	g.halt = "the Upkeep server restarted during the run"
	for i := range r.Agents {
		t := &r.Agents[i]
		switch t.State {
		case turnRunning:
			if t.Born == 0 { // an older server did not note it. No agent has connected yet, so the run of that name is the turn's
				at, err := s.st.BornAt(t.Agent, t.Run)
				if err != nil {
					s.log.Warn(fmt.Sprintf("cannot read when %s's run %s began", t.Agent, t.Run), "agent", t.Agent, "run", t.Run, "error", err)
				}
				t.Born = at
			}
			g.active[i] = len(g.active) % len(g.slots)
			go s.watch(g, i, *t)
		case turnAsking:
			g.active[i] = len(g.active) % len(g.slots)
			g.ended <- turnEnd{i, turnLost, "the Upkeep server restarted while it asked the agent for the job, which it may have started"}
		}
	}
	s.going[r.Schedule] = g
	s.log.Warn(fmt.Sprintf("schedule %s #%d went on when the Upkeep server stopped; it follows the agents that it had asked, and starts no other",
		r.Schedule, r.N), "schedule", r.Schedule, "run", r.N)
	go s.drive(g)
}

// turnOf is the schedule's run, one that goes on, of which an agent's run is a turn, or nil. born is when it began, by the agent's clock.
func (s *scheduler) turnOf(agent, run string, born int64) *TurnOf {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.going {
		if slices.ContainsFunc(g.run.Agents, func(t Turn) bool {
			return t.Agent == agent && t.Run != "" && (t.Run == run && (t.Born == born || t.Born == 0 || born == 0) || strings.HasPrefix(run, t.Run+".") && t.Born == born && born != 0)
		}) {
			return &TurnOf{g.run.Schedule, g.run.N}
		}
	}
	return nil
}

// follows are the runs of an agent whose end a schedule waits for.
func (s *scheduler) follows(agent string) (runs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.going {
		for _, t := range g.run.Agents {
			if t.Agent == agent && t.State == turnRunning && t.Run != "" {
				runs = append(runs, t.Run)
			}
		}
	}
	return runs
}

func (s *scheduler) newGoing(r *SchedRun) *going {
	return &going{run: r, poke: make(chan struct{}, 1), ended: make(chan turnEnd, len(r.Agents)+1), active: map[int]int{},
		slots: make([]time.Time, max(r.Settings.AtOnce, 1)), groups: map[string]time.Time{}, forget: make(chan struct{})}
}

// loop starts each schedule at its time.
func (s *scheduler) loop(ctx context.Context) {
	for {
		s.mu.Lock()
		var first time.Time
		for name, t := range s.next {
			if s.unkept[name] != "" { // it is due, and tried again in a while
				t = s.now().Add(lookAgain)
			}
			first = sooner(first, t)
		}
		for _, sc := range s.doc.Schedules {
			if st := s.states[sc.Name]; st != nil && st.Once != nil {
				t := time.UnixMilli(st.Once.Start)
				if s.unmade[sc.Name] != "" {
					t = s.now().Add(lookAgain)
				}
				first = sooner(first, t)
			}
			if st := s.states[sc.Name]; st != nil && st.Paused != nil && st.Paused.Until != 0 && !st.EndSaid {
				first = sooner(first, time.UnixMilli(st.Paused.Until))
			}
		}
		first = sooner(first, s.ends)
		s.mu.Unlock()
		d := clockLook
		if !first.IsZero() {
			d = min(d, max(first.Sub(s.now()), 0))
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
		s.due()
	}
}

// sooner is the earlier of two times, of which either may be none.
func sooner(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// due starts the schedules whose time has come, and says which pauses have ended.
func (s *scheduler) due() {
	ends := s.f.endPauses(s.now())
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.ends = ends
	s.saysFreezes(now)
	for _, sc := range s.doc.Schedules {
		if st := s.state(sc.Name); st.EndSaid != st.Paused.over(now) {
			s.saysEnd(sc.Name, st, now)
		}
		s.dueOf(sc, now)
		s.dueOnce(sc, now)
	}
}

// saysEnd says that a schedule's pause has come to its end, once, or that it holds again. Called with s.mu held.
func (s *scheduler) saysEnd(name string, st *schedState, now time.Time) {
	p := st.Paused
	st.EndSaid = p.over(now)
	s.saveState(name)
	if !st.EndSaid {
		s.log.Warn(fmt.Sprintf("schedule %s is paused again%s, as %s had it: the Upkeep server's clock went back to before that", name, s.untilT(p.Until), p.By), "schedule", name)
		s.note(Entry{Kind: actAlert, Text: clockWentBack + "it is paused again" + s.untilT(p.Until) + ", as " + p.By + " had it", Schedule: name})
		return
	}
	s.log.Info(fmt.Sprintf("the pause of schedule %s ended, as %s had said until when", name, p.By), "schedule", name, "by", p.By, "reason", p.Reason)
	s.note(Entry{At: p.Until, Kind: actPerson, Text: "had paused the schedule until now", By: p.By, Reason: p.Reason, Schedule: name})
}

// dueOnce starts the run that a person asked for at a time of their own, when that has come. Called with s.mu held.
func (s *scheduler) dueOnce(sc Schedule, now time.Time) {
	st := s.state(sc.Name)
	o := st.Once
	if o == nil || o.Start > now.UnixMilli() {
		delete(s.unmade, sc.Name)
		return
	}
	at, why := time.UnixMilli(o.Start), st.stopsOnce(s.frozen)
	switch g := s.going[sc.Name]; {
	case why != "":
		why = fmt.Sprintf("%s was %s after %s had asked for it", pick(why == "frozen", "that day", "the schedule"), why, o.By)
	case now.Sub(at) > lateStart:
		why = cmpOr(s.unmade[sc.Name], "the Upkeep server was down or busy then, or its clock was set forward")
	case g != nil:
		why = fmt.Sprintf("schedule %s #%d still went on", sc.Name, g.run.N)
	default:
		asked := o.Planned
		asked.frozen = o.Frozen
		_, err := s.begin(sc, &asked, time.Time{}, time.Time{})
		if err != nil && s.unmade[sc.Name] == "" {
			s.unmade[sc.Name] = err.Error()
			s.log.Error(fmt.Sprintf("schedule %s does not start yet: %v", sc.Name, err), "schedule", sc.Name)
		}
		return
	}
	delete(s.unmade, sc.Name)
	st.Once, st.Missed = nil, &Missed{Start: o.Start, Why: why, By: o.By}
	s.log.Warn(fmt.Sprintf("schedule %s did not make the run at %s that %s had asked for: %s", sc.Name, s.when(o.Start), o.By, why), "schedule", sc.Name, "by", o.By)
	s.note(Entry{At: o.Start, Kind: actAlert, Text: fmt.Sprintf("did not make the run that %s had asked for: %s", o.By, why), Schedule: sc.Name})
	s.saveState(sc.Name)
}

// stopsOnce is what keeps the run that a person asked for at a time of their own from being made, with these freezes: paused, blocked or
// frozen, or "".
func (st *schedState) stopsOnce(frozen spans) string {
	switch o := st.Once; {
	case o == nil:
	case o.Paused:
		return "paused"
	case o.Failed && st.Blocked != nil:
		return "blocked"
	case !o.Frozen && frozen.at(time.UnixMilli(o.Start)) != nil:
		return "frozen"
	}
	return ""
}

// skips says whether a person had the schedule skip its start at t.
func (st *schedState) skips(t time.Time) bool {
	return st != nil && st.Skipped != nil && st.Skipped.Start == t.UnixMilli()
}

// dueOf starts a schedule if its time has come. Called with s.mu held.
func (s *scheduler) dueOf(sc Schedule, now time.Time) {
	start := s.next[sc.Name]
	if st := s.state(sc.Name); max(st.Since, st.LastStart) > now.UnixMilli()+1 { // the clock was ahead when it dealt with a start
		st.Since, st.LastStart = min(st.Since, now.UnixMilli()), min(st.LastStart, now.UnixMilli())
		s.saveState(sc.Name)
	}
	if start.IsZero() || start.After(now) {
		delete(s.unkept, sc.Name) // it was changed since
		if n := s.after(sc, now); !start.IsZero() && !n.Equal(start) {
			s.log.Warn(fmt.Sprintf("the Upkeep server's clock went back: schedule %s starts next at %s, and not at %s", sc.Name, s.when(n.UnixMilli()),
				s.when(start.UnixMilli())), "schedule", sc.Name)
			s.next[sc.Name] = n
		}
		return
	}
	var until time.Time
	for {
		_, until = sc.next(start.Add(-time.Second), s.loc)
		n, _ := sc.next(start, s.loc)
		if n.IsZero() || n.After(now) {
			s.next[sc.Name] = n
			break
		}
		if !s.keptBack(sc, start) {
			s.missed(sc, start, "the Upkeep server was down or busy then, or its clock was set forward")
		}
		start = n
	}
	late := now.Sub(start) > lateStart
	if !until.IsZero() {
		late = !now.Before(until)
	}
	st, unkept := s.state(sc.Name), s.unkept[sc.Name]
	delete(s.unkept, sc.Name)
	late = late || s.frozen.at(now) != nil // a freeze began in its window
	switch g := s.going[sc.Name]; {
	case s.keptBack(sc, start):
	case st.Blocked != nil:
		s.missed(sc, start, "it is blocked")
	case !until.IsZero() && !until.After(start):
		s.missed(sc, start, "the clocks went forward over its window")
	case late && unkept != "":
		s.missed(sc, start, unkept)
	case late:
		s.missed(sc, start, "the Upkeep server was down or busy then, or its clock was set forward")
	case g != nil:
		s.missed(sc, start, fmt.Sprintf("schedule %s #%d still goes on", sc.Name, g.run.N))
	default:
		if _, err := s.begin(sc, nil, start, until); err != nil {
			s.unkept[sc.Name], s.next[sc.Name] = err.Error(), start
			if unkept == "" { // else it has said so
				s.log.Error(fmt.Sprintf("schedule %s does not start yet: %v", sc.Name, err), "schedule", sc.Name)
			}
		}
	}
}

// keptBack says whether somebody had a start not be made. That is as meant, so it is no missed one. Called with s.mu held.
func (s *scheduler) keptBack(sc Schedule, start time.Time) bool {
	st, why := s.state(sc.Name), ""
	switch {
	case st.Paused.covers(start):
		why = "it is paused"
	case st.skips(start):
		why = st.Skipped.By + " had it skip that"
	case s.frozen.at(start) != nil:
		f := s.frozen.at(start)
		why = fmt.Sprintf("there is a freeze %s: %s", f, f.Reason)
	default:
		return false
	}
	s.log.Info(fmt.Sprintf("schedule %s did not start at %s: %s", sc.Name, s.when(start.UnixMilli()), why), "schedule", sc.Name)
	st.Since = start.UnixMilli() + 1
	s.saveState(sc.Name)
	return true
}

// will is the schedule's next start that it makes as things are now: after the end of a pause that has one, in no freeze, and not one that is skipped.
// past is the freeze that it goes past, also if that has none of the schedule's starts left. Called with s.mu held.
func (s *scheduler) will(sc Schedule) (t time.Time, past *Freeze) {
	st, on := s.state(sc.Name), s.frozen.freeze(s.now())
	if t = s.next[sc.Name]; t.IsZero() {
		return t, on
	}
	if p := st.Paused; p.covers(t) && p.Until != 0 {
		t, past = s.first(sc, p.Until)
	} else {
		t, past = s.frozen.free(sc, st, t, s.loc)
	}
	return t, cmp.Or(on, past)
}

// first is the schedule's first start from then on that is in no freeze and is not skipped, and the freeze that it goes past. Called with s.mu held.
func (s *scheduler) first(sc Schedule, from int64) (_ time.Time, past *Freeze) {
	t, _ := sc.next(time.UnixMilli(from).Add(-time.Second), s.loc)
	return s.frozen.free(sc, s.state(sc.Name), t, s.loc)
}

// firstFrom is first of a schedule by its name, and the freeze that from is in.
func (s *scheduler) firstFrom(name string, from int64) (_ time.Time, past, in *Freeze, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return time.Time{}, nil, nil, errNotStarted
	}
	sc, err := s.schedule(name)
	if err != nil {
		return time.Time{}, nil, nil, err
	}
	t, past := s.first(sc, from)
	return t, past, s.frozen.freeze(time.UnixMilli(from)), nil
}

// after is a schedule's first start after t that it has not made yet: the clock may have gone back to before one that it has.
// Called with s.mu held.
func (s *scheduler) after(sc Schedule, t time.Time) time.Time {
	n, _ := sc.next(t, s.loc)
	if !n.IsZero() && n.UnixMilli() == s.state(sc.Name).Served {
		n, _ = sc.next(n, s.loc)
	}
	return n
}

// missed says that a schedule did not make a start, and keeps it. Called with s.mu held.
func (s *scheduler) missed(sc Schedule, start time.Time, why string) {
	s.log.Info(fmt.Sprintf("schedule %s did not start at %s: %s", sc.Name, start.In(s.loc).Format("2006-01-02 15:04"), why),
		"schedule", sc.Name)
	st := s.state(sc.Name)
	st.Missed, st.Since = &Missed{Start: start.UnixMilli(), Why: why}, start.UnixMilli()+1
	if st.Blocked == nil { // else somebody has been told
		s.note(Entry{At: start.UnixMilli(), Kind: actAlert, Text: "did not start: " + why, Schedule: sc.Name})
	}
	s.saveState(sc.Name)
}

func (s *scheduler) state(name string) *schedState {
	st := s.states[name]
	if st == nil {
		st = &schedState{}
		s.states[name] = st
	}
	return st
}

// draft is a copy of that, for a change that may not be made. Called with s.mu held.
func (s *scheduler) draft(name string) *schedState {
	var c schedState
	if st := s.states[name]; st != nil {
		c = *st
	}
	return &c
}

// decide writes down what a person changed in a schedule's state, and only then does it count: one that a restarted server
// would not know is not said to be done. Called with s.mu held.
func (s *scheduler) decide(name string, next schedState) error {
	if err := s.st.SaveState(name, &next); err != nil {
		return fmt.Errorf("it cannot be written down, so nothing changed: %w", err)
	}
	*s.state(name) = next
	if s.changed != nil {
		s.changed()
	}
	return nil
}

func (s *scheduler) saveState(name string) {
	if s.changed != nil {
		s.changed()
	}
	if err := s.st.SaveState(name, s.state(name)); err != nil {
		s.log.Warn(fmt.Sprintf("cannot keep the state of schedule %s on the disk; the Upkeep server knows it until it stops", name),
			"schedule", name, "error", err)
	}
}

// note keeps what a person did with a schedule, or what happened to it, for the page's activity feed, beside the journal.
func (s *scheduler) note(e Entry) {
	e.At = cmp.Or(e.At, s.now().UnixMilli())
	if err := s.st.SaveEntry(e); err != nil {
		s.log.Warn("cannot keep what happened for the page Activity: "+err.Error(), "schedule", e.Schedule, "what", e.Text)
	}
}

func (s *scheduler) saveRun(r *SchedRun) {
	if err := s.st.SaveRun(r); err != nil {
		s.log.Warn(fmt.Sprintf("cannot keep schedule %s #%d on the disk", r.Schedule, r.N), "schedule", r.Schedule, "error", err)
	}
}

// begin starts a run of a schedule for its start at from, or the one that a person asked for, which is for none. No agent is asked before the run is on the
// disk: if it cannot be written down, nothing starts, and the error says so. Called with s.mu held.
func (s *scheduler) begin(sc Schedule, asked *Planned, from, until time.Time) (*SchedRun, error) {
	now := s.now()
	st := *s.state(sc.Name)
	by, reason, how, since := "", "", "ran the schedule now", int64(0)
	if asked != nil {
		by, reason, how = asked.By, asked.Reason, how+asked.passed
		if asked.Start != 0 {
			st.Once, how, since = nil, "had asked for this run at this time", asked.At
		}
	}
	st.Runs++
	st.LastStart = now.UnixMilli()
	r := &SchedRun{Schedule: sc.Name, N: st.Runs, Started: now.UnixMilli(), By: by, Reason: reason, Asked: since, Settings: sc, Agents: []Turn{}}
	if asked != nil {
		r.Frozen = asked.frozen
	}
	if !from.IsZero() {
		st.Served, r.From = from.UnixMilli(), from.UnixMilli()
	}
	if !until.IsZero() {
		r.Until = until.UnixMilli()
	}
	k := s.f.view()
	agents, group, notes := k.turns(sc)
	r.Notes = notes
	for _, a := range agents {
		t := Turn{Agent: a, Group: group[a], State: turnWaiting}
		if !k.listed(a) {
			t.State, t.Note = turnSkipped, "it is not in the Upkeep server's list of machines"
		}
		r.Agents = append(r.Agents, t)
	}
	if err := s.st.BeginRun(&st, r); err != nil {
		return nil, fmt.Errorf("its run cannot be written down: %w", err)
	}
	*s.state(sc.Name) = st
	if s.changed != nil {
		s.changed()
	}
	g := s.newGoing(r)
	s.going[sc.Name] = g
	who := "at its time"
	if by != "" {
		who = "by " + by + asked.passed
	}
	s.log.Info(fmt.Sprintf("schedule %s #%d started %s: %s on %d agents", sc.Name, r.N, who, sc.Job, len(r.Agents)),
		"schedule", sc.Name, "run", r.N, "by", by, "reason", reason)
	if by != "" {
		s.note(Entry{Kind: actPerson, Text: how, By: by, Reason: reason, Schedule: sc.Name, N: r.N})
	}
	for _, n := range notes {
		s.log.Warn(fmt.Sprintf("schedule %s #%d: %s", sc.Name, r.N, n), "schedule", sc.Name, "run", r.N)
	}
	go s.drive(g)
	return r, nil
}

// drive starts the run's agents as it may, and ends the run once each has had its turn.
func (s *scheduler) drive(g *going) {
	r, sc := g.run, g.run.Settings
	for {
		s.mu.Lock()
		now, changed := s.now(), false
		shut, over := s.shut(r, now)
		if g.halt == "" && over {
			g.halt = shut
		}
		if g.halt != "" {
			for i := range r.Agents {
				if t := &r.Agents[i]; t.State == turnWaiting {
					t.State, t.Note, changed = turnSkipped, g.halt, true
				}
			}
		}
		var wake time.Time // when a slot, or a group, may start an agent again
		var asks []int
		for shut == "" && len(g.active) < len(g.slots) {
			i, later := s.nextTurn(g, now)
			if i < 0 {
				wake = later
				break
			}
			slot := -1
			for n, free := range g.slots {
				switch {
				case inUse(g, n):
				case !free.After(now):
					slot = n
				case wake.IsZero() || free.Before(wake):
					wake = free
				}
				if slot >= 0 {
					break
				}
			}
			if slot < 0 {
				break
			}
			t := &r.Agents[i]
			if is, who := s.f.heldOf(t.Agent).word(r.Settings.Job); is != "" {
				t.State, t.Note, t.Ended, changed = turnSkipped, isT("it", is, r.Settings.Job)+", by "+who.By, now.UnixMilli(), true
				s.log.Info(fmt.Sprintf("schedule %s #%d skipped %s: %s", sc.Name, r.N, t.Agent, t.Note),
					"schedule", sc.Name, "run", r.N, "agent", t.Agent)
				continue
			}
			if !s.f.connected(t.Agent) {
				t.State, t.Note, t.Ended, changed = turnSkipped, "it is not connected to the Upkeep server", now.UnixMilli(), true
				s.log.Info(fmt.Sprintf("schedule %s #%d skipped %s: it is not connected", sc.Name, r.N, t.Agent),
					"schedule", sc.Name, "run", r.N, "agent", t.Agent)
				continue
			}
			t.State, t.Started = turnAsking, now.UnixMilli()
			g.active[i] = slot
			asks, changed = append(asks, i), true
		}
		waits := s.waiting(g)
		if len(g.active) == 0 && !waits {
			s.finish(g)
			s.mu.Unlock()
			return
		}
		if changed {
			s.saveRun(r)
		}
		for _, i := range asks { // only now: a server that restarts has to find whom it may have asked
			go s.ask(g, i, r.Agents[i].Agent)
		}
		s.mu.Unlock()
		if look := now.Add(clockLook); waits && (wake.IsZero() || look.Before(wake)) {
			wake = look
		}
		if until := time.UnixMilli(r.Until); waits && r.Until != 0 && until.Before(wake) {
			wake = until
		}
		if !s.sleep(g, wake, now) {
			return // the store keeps the run as it was, and the next start of the server carries on with it
		}
	}
}

// sleep waits for a turn's end, a poke, or the time wake if it is set, and says false once the server stops.
func (s *scheduler) sleep(g *going, wake, now time.Time) bool {
	var timer <-chan time.Time
	if !wake.IsZero() {
		t := time.NewTimer(max(wake.Sub(now), 0))
		defer t.Stop()
		timer = t.C
	}
	select {
	case e := <-g.ended:
		s.mu.Lock()
		s.ended(g, e)
		s.mu.Unlock()
	case <-g.poke:
	case <-timer:
	case <-s.ctx.Done():
		return false
	}
	return true
}

func inUse(g *going, slot int) bool {
	for _, n := range g.active {
		if n == slot {
			return true
		}
	}
	return false
}

// shut is SchedRun.shut, and a freeze ends a run as the end of its window does, unless a person said that it passes the freeze. It goes by the clock
// at each turn, as somebody can add a freeze while the run goes on. Called with s.mu held.
func (s *scheduler) shut(r *SchedRun, now time.Time) (why string, over bool) {
	if why, over = r.shut(now); why == "" && !r.Frozen {
		if f := s.frozen.at(now); f != nil {
			return fmt.Sprintf("a freeze began, %s: %s", f, f.Reason), true
		}
	}
	return why, over
}

// shut says why no agent of the run may start at now, if its window is not open, and whether that is for good. Before it opens is
// where a clock that was set back leaves a run that had begun. A window as far off as that is not waited for: the clock was wrong before.
func (r *SchedRun) shut(now time.Time) (why string, over bool) {
	from, until := time.UnixMilli(r.From), time.UnixMilli(r.Until)
	switch {
	case r.Until == 0:
		return "", false
	case !now.Before(until):
		return "the schedule's window closed at " + r.Settings.Window[6:], true
	case r.From != 0 && now.Before(from):
		return "the Upkeep server's clock was set back to before the schedule's window", from.Sub(now) > 24*time.Hour
	}
	return "", false
}

// nextTurn is the first agent that waits and may start now, as no member of its group runs, or has run within the wait
// between two. If none may, it is -1, and when the first group may again.
func (s *scheduler) nextTurn(g *going, now time.Time) (i int, later time.Time) {
	busy := map[string]bool{}
	for i := range g.active {
		if grp := g.run.Agents[i].Group; grp != "" {
			busy[grp] = true
		}
	}
	for i, t := range g.run.Agents {
		if t.State != turnWaiting || busy[t.Group] {
			continue
		}
		free := g.groups[t.Group]
		if !free.After(now) {
			return i, time.Time{}
		}
		if later.IsZero() || free.Before(later) {
			later = free
		}
	}
	return -1, later
}

// waiting says whether an agent still waits for its turn.
func (s *scheduler) waiting(g *going) bool {
	for _, t := range g.run.Agents {
		if t.State == turnWaiting {
			return true
		}
	}
	return false
}

// ask asks an agent for the run's job, and follows the run that it starts.
func (s *scheduler) ask(g *going, i int, agent string) {
	r := g.run
	by := "schedule " + r.Schedule
	reason := fmt.Sprintf("schedule %s #%d", r.Schedule, r.N)
	if r.By != "" {
		by += pick(r.Asked == 0, ", run now by ", ", asked for by ") + r.By
		reason += ": " + r.Reason
	}
	run, born, err := s.f.ask(s.ctx, agent, r.Settings.Job, clip(by, link.MaxBy), clip(reason, link.MaxReason), func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if why, _ := s.shut(r, s.now()); why != "" {
			return errShut
		}
		if is, _ := s.f.heldOf(agent).word(r.Settings.Job); is != "" { // since its turn began: the run looks at it again, and skips it
			return errShut
		}
		return nil
	})
	var refused Refused
	switch {
	case errors.Is(err, errShut): // while the server got to it. It waits again, and the run looks at its window
		g.ended <- turnEnd{i, turnWaiting, ""}
		return
	case errors.As(err, &refused):
		g.ended <- turnEnd{i, turnRefused, refused.Why}
		return
	case errors.Is(err, ErrNotConnected):
		g.ended <- turnEnd{i, turnSkipped, "it is not connected to the Upkeep server"}
		return
	case errors.Is(err, errBusy):
		g.ended <- turnEnd{i, turnSkipped, "it does not take the Upkeep server's messages fast enough, so it was not asked"}
		return
	case s.ctx.Err() != nil:
		return
	case err != nil:
		g.ended <- turnEnd{i, turnLost, "the Upkeep server does not know whether it started the job: " + err.Error()}
		return
	}
	s.mu.Lock()
	t := &r.Agents[i]
	t.State, t.Run, t.Born = turnRunning, run, born
	s.saveRun(r)
	turn := *t
	s.mu.Unlock()
	s.log.Info(fmt.Sprintf("schedule %s #%d started %s on %s", r.Schedule, r.N, run, agent), "schedule", r.Schedule,
		"run", r.N, "agent", agent, "agent_run", run)
	s.watch(g, i, turn)
}

// watch follows an agent's run until it ends. An agent that is away for longer than its boot_timeout while it runs is
// lost: it may not be back from its reboot, or it may be cut off, and the server cannot tell which (decision 44).
func (s *scheduler) watch(g *going, i int, turn Turn) {
	var away time.Time
	agent, bt := turn.Agent, 15*time.Minute // the last one that the server knew, also once the agent has left the list
	for {
		run := turn.Run
		woken, done := s.f.wait(agent, run)
		is, res, err := s.f.follow(turn)
		if err != nil {
			s.log.Warn(fmt.Sprintf("cannot read %s's run %s for a schedule", agent, run), "agent", agent, "run", run, "error", err)
		} else if is.Run != run { // the machine was rebuilt or restored, and has another run of that name
			turn = is
			s.mu.Lock()
			g.run.Agents[i].Run = is.Run
			s.saveRun(g.run)
			s.mu.Unlock()
		}
		if res != "" {
			done()
			g.ended <- turnEnd{i, res, ""}
			return
		}
		now := s.now()
		if c := s.f.view().configs[agent]; c != nil {
			bt = time.Duration(c.BootTimeout)
		}
		switch {
		case s.f.connected(agent):
			away = time.Time{}
		case away.IsZero():
			away = now
		case now.Sub(away) >= bt:
			done()
			g.ended <- turnEnd{i, turnLost, fmt.Sprintf("it has not been connected to the Upkeep server since %s, longer than its "+
				"boot_timeout of %s, while it ran %s: it may not be back from its reboot, or it may be cut off. Its run goes on on "+
				"the machine, and when it succeeds there, the schedule goes on", away.In(s.loc).Format(time.TimeOnly), bt, run)}
			return
		}
		t := time.NewTimer(lookAgain)
		select {
		case <-woken:
		case <-t.C:
		case <-g.forget:
			t.Stop()
			done()
			g.ended <- turnEnd{i, turnLost, g.forgot}
			return
		case <-s.ctx.Done():
			t.Stop()
			done()
			return
		}
		t.Stop()
		done()
	}
}

// ended takes an agent's turn's end. Called with s.mu held.
func (s *scheduler) ended(g *going, e turnEnd) {
	r, sc := g.run, g.run.Settings
	t := &r.Agents[e.i]
	now := s.now()
	if e.state == turnWaiting {
		t.State, t.Started = turnWaiting, 0
		delete(g.active, e.i)
		s.saveRun(r)
		return
	}
	t.State, t.Note, t.Ended = e.state, e.note, now.UnixMilli()
	if slot, ok := g.active[e.i]; ok {
		g.slots[slot] = now // nothing ran: the next may start at once
		if t.Run != "" || t.State == turnLost {
			g.slots[slot] = now.Add(sc.wait())
			if t.Group != "" { // another slot may be free
				g.groups[t.Group] = now.Add(sc.wait())
			}
		}
		delete(g.active, e.i)
	}
	what := fmt.Sprintf("schedule %s #%d: %s", r.Schedule, r.N, t.Agent)
	if t.Run != "" {
		what += " " + t.Run
	}
	what += ": " + t.State
	if t.Note != "" {
		what += ": " + t.Note
	}
	if failed(t.State) {
		s.log.Warn(what, "schedule", r.Schedule, "run", r.N, "agent", t.Agent)
	} else {
		s.log.Info(what, "schedule", r.Schedule, "run", r.N, "agent", t.Agent)
	}
	if failed(t.State) && sc.stops() {
		if g.halt == "" {
			g.halt = t.Agent + " failed"
		}
		why := t.Note
		switch t.State {
		case "failed":
			why = t.Run + " failed"
		case "blocked":
			why = t.Run + " failed, and blocked the agent"
		case turnLost:
			if why == "" { // the agent said so, or began another run of that name
				why = "nobody knows how " + t.Run + " ended: the agent has lost what it kept of it"
			}
		}
		if s.spares(t, sc.Job) {
			// Another failure of this run may have blocked it, and that block stays.
			free, next := "is not blocked, and goes on with its next run", "the schedule is not blocked, and tries again at its next run"
			if st := s.states[r.Schedule]; st != nil && st.Blocked != nil {
				free, next = "is not blocked by this failure", "this failure does not block the schedule"
			}
			t.Note = "the run did not change the machine, so " + next
			s.log.Info(fmt.Sprintf("schedule %s %s: %s failed on %s, and the agent says that the run did not change the machine",
				r.Schedule, free, t.Run, t.Agent), "schedule", r.Schedule, "run", r.N, "agent", t.Agent)
		} else {
			s.block(r, Failure{Agent: t.Agent, Run: t.Run, Why: why})
		}
	}
	s.saveRun(r)
}

// spares says whether a turn that failed leaves its schedule free (decision 92): the job has a step with the lease on that agent, by the
// config that the server has of it, the run began with that config, and the agent said that the run did not change the machine.
// A job without such a step never changes the machine, as the agent counts it, and its failure blocks as before.
func (s *scheduler) spares(t *Turn, job string) bool {
	c := s.f.view().configs[t.Agent]
	j := c.job(job)
	return t.State == "failed" && j != nil && j.Lease && s.f.unchanged(t.Agent, t.Run, c.FileSHA256)
}

// block blocks a schedule after a failure in its run, if the schedule is still there. Called with s.mu held.
func (s *scheduler) block(r *SchedRun, f Failure) {
	if sc, err := s.schedule(r.Schedule); err != nil || sc.Job != r.Settings.Job {
		return // removed, or added again for another job: the failure was for the old one
	}
	st := s.state(r.Schedule)
	if st.Once != nil {
		o := *st.Once
		o.Failed = true
		st.Once = &o
	}
	if st.Blocked == nil {
		st.Blocked = &Block{At: s.now().UnixMilli(), Run: r.N}
		s.log.Warn(fmt.Sprintf("schedule %s is blocked, and starts no run until %s succeeds on %s, or a person resumes it anyway: %s",
			r.Schedule, r.Settings.Job, f.Agent, f.Why), "schedule", r.Schedule, "run", r.N, "agent", f.Agent)
		s.note(Entry{Kind: actAlert, Text: "blocked: " + f.Why, Agent: f.Agent, Run: f.Run, Schedule: r.Schedule, N: r.N})
	}
	if !slices.ContainsFunc(st.Blocked.Failed, func(x Failure) bool { return x.Agent == f.Agent }) {
		st.Blocked.Failed = append(st.Blocked.Failed, f)
	}
	s.saveState(r.Schedule)
}

// finish ends a run once no agent runs or waits. Called with s.mu held.
func (s *scheduler) finish(g *going) {
	r := g.run
	r.Ended = s.now().UnixMilli()
	var ok, bad int
	var others []string
	for _, t := range r.Agents {
		switch {
		case passed(t.State):
			ok++
		case failed(t.State):
			bad++
			others = append(others, t.Agent+" "+t.State)
		default:
			others = append(others, t.Agent+" "+t.State)
		}
	}
	switch {
	case bad > 0:
		r.Result = "failed"
	case r.Stopped != nil:
		r.Result = "stopped"
	case ok == len(r.Agents) && ok > 0 && len(r.Notes) == 0:
		r.Result = "succeeded"
	default:
		r.Result = "incomplete" // also when a target could not be expanded, or there was nobody to ask
	}
	r.Summary = fmt.Sprintf("%d of %d agents passed", ok, len(r.Agents))
	if len(others) > 0 {
		r.Summary += "; " + strings.Join(others, ", ")
	}
	if len(r.Notes) > 0 {
		r.Summary += "; " + strings.Join(r.Notes, "; ")
	}
	delete(s.going, r.Schedule)
	s.saveRun(r)
	s.log.Info(fmt.Sprintf("schedule %s #%d ended: %s: %s", r.Schedule, r.N, r.Result, r.Summary), "schedule", r.Schedule,
		"run", r.N, "result", r.Result)
	s.note(Entry{Kind: actRun, Text: r.Summary, By: r.By, Schedule: r.Schedule, N: r.N, Result: r.Result})
}

// succeeded clears what a job's success on an agent clears: that agent's part of each block of a schedule of the job. One that had nothing
// to do or left a reboot pending does not (decision 23).
//
// The success of a run that began before the one that failed clears nothing: an agent can hand in an end late.
func (s *scheduler) succeeded(agent, job, run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sc := range s.doc.Schedules {
		st := s.states[sc.Name]
		if sc.Job != job || st == nil || st.Blocked == nil {
			continue
		}
		n := len(st.Blocked.Failed)
		st.Blocked.Failed = slices.DeleteFunc(st.Blocked.Failed, func(f Failure) bool {
			if f.Agent != agent {
				return false
			}
			older, err := s.before(agent, run, f.Run)
			if err != nil {
				s.log.Error(fmt.Sprintf("schedule %s stays blocked: %s succeeded on %s, but whether that was after %s failed cannot be read",
					sc.Name, run, agent, f.Run), "schedule", sc.Name, "agent", agent, "agent_run", run, "error", err)
			}
			return err == nil && !older
		})
		if len(st.Blocked.Failed) == n {
			continue
		}
		if len(st.Blocked.Failed) == 0 {
			st.Blocked = nil
			s.log.Info(fmt.Sprintf("schedule %s is no longer blocked: %s succeeded on %s", sc.Name, run, agent), "schedule", sc.Name,
				"agent", agent, "agent_run", run)
			s.note(Entry{Kind: actAlert, Text: "no longer blocked: the job succeeded", Agent: agent, Run: run, Schedule: sc.Name})
		}
		s.saveState(sc.Name)
	}
}

// before says whether an agent's run began before another one of it. Their numbers do not say: a rebuilt machine counts from 1 again.
func (s *scheduler) before(agent, run, other string) (bool, error) {
	a, hasA, errA := s.st.Run(agent, run)
	b, hasB, errB := s.st.Run(agent, other)
	return hasA && hasB && a.Started < b.Started, errors.Join(errA, errB)
}

// put replaces the schedules, if they are still at revision base, and says what changed. With nothing changed, it makes no
// revision. problems says why it cannot.
func (s *scheduler) put(base int64, in []Schedule, freezes []Freeze, by, reason string) (doc Document, what, problems []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return s.doc, nil, nil, errNotStarted
	}
	if base != s.doc.Revision {
		return s.doc, nil, nil, fmt.Errorf("%w: the schedules are at revision %d, and the change was made from %d; read them again",
			errConflict, s.doc.Revision, base)
	}
	k, now := s.f.view(), s.now()
	out, problems := k.check(in)
	frozen, _, wrong := checkFreezes(freezes, s.frozen.open(now), now, s.loc)
	if problems = append(problems, wrong...); len(problems) > 0 {
		return s.doc, nil, problems, nil
	}
	next := Document{Revision: s.doc.Revision + 1, Schedules: out, Freezes: frozen}
	what, unskips, unplans := s.changes(next, now)
	if len(what) == 0 {
		return s.doc, nil, nil, nil
	}
	held := spansOf(frozen, s.loc)
	old, states, unblocked := map[string]Schedule{}, map[string]*schedState{}, map[string]string{}
	for _, sc := range s.doc.Schedules {
		old[sc.Name] = sc
	}
	for _, sc := range out {
		st := s.draft(sc.Name)
		o, had := old[sc.Name]
		if !had || !o.sameTimes(sc) {
			st.Since, states[sc.Name] = now.UnixMilli(), st
		}
		if slices.Contains(unskips, sc.Name) {
			st.Skipped, states[sc.Name] = nil, st
		}
		if slices.Contains(unplans, sc.Name) {
			st.Once, states[sc.Name] = nil, st
		} else if o := st.Once; o != nil && o.Frozen && held.at(time.UnixMilli(o.Start)) == nil && held.at(time.UnixMilli(o.Start).Add(24*time.Hour)) == nil {
			// As in mayStart: of a later one they know nothing.
			known := *o
			known.Frozen = false
			st.Once, states[sc.Name] = &known, st
		}
		if b := st.Blocked; b != nil {
			left, why := k.left(b, o, sc)
			st.Blocked, states[sc.Name] = &Block{At: b.At, Run: b.Run, Failed: left}, st
			if why != "" {
				st.Blocked, unblocked[sc.Name] = nil, why
			}
		}
	}
	for name := range old { // removed: its runs stay, and its numbers go on if it comes back
		if !slices.ContainsFunc(out, func(sc Schedule) bool { return sc.Name == name }) {
			st := s.draft(name)
			st.Paused, st.EndSaid, st.Blocked, st.Missed, st.Skipped, st.Once = nil, false, nil, nil, nil, nil
			states[name] = st
		}
	}
	if err := s.st.SaveDocument(next, Change{Revision: next.Revision, At: now.UnixMilli(), By: by, Reason: reason, What: what}, states); err != nil {
		return s.doc, nil, nil, fmt.Errorf("cannot keep the schedules on the disk, so nothing changed: %w", err)
	}
	s.hold(next)
	for _, g := range s.going { // a freeze may have begun for it
		poke(g)
	}
	for name, st := range states {
		*s.state(name) = *st
	}
	if s.changed != nil {
		s.changed()
	}
	for _, sc := range out {
		if o, had := old[sc.Name]; !had || !o.sameTimes(sc) {
			s.next[sc.Name] = s.after(sc, now)
		}
		if why := unblocked[sc.Name]; why != "" {
			s.log.Info(fmt.Sprintf("schedule %s is no longer blocked: %s", sc.Name, why), "schedule", sc.Name)
		}
		delete(old, sc.Name)
	}
	for name := range old {
		delete(s.next, name)
		if g := s.going[name]; g != nil && g.run.Stopped == nil { // as a person stops it: the agents that run finish
			g.run.Stopped = &Action{At: now.UnixMilli(), By: by, Reason: "the schedule was removed: " + reason}
			g.halt = "the schedule was removed"
			s.saveRun(g.run)
			poke(g)
		}
	}
	s.log.Info(fmt.Sprintf("%s changed the schedules to revision %d: %s", by, next.Revision, strings.Join(what, "; ")), "by", by,
		"reason", reason, "revision", next.Revision)
	s.look()
	return s.doc, what, nil, nil
}

// changes says what a change to next does, a line each. Of unskips it drops the start that somebody had them skip, as with their
// new days or times they have none then, and of unplans the run that somebody asked for, as that was for another job. A freeze does not drop it,
// as it may go again before then. Called with s.mu held.
func (s *scheduler) changes(next Document, now time.Time) (what, unskips, unplans []string) {
	what = append(changes(s.doc.Schedules, next.Schedules), freezeChanges(s.frozen.open(now), next.Freezes)...)
	frozen := spansOf(next.Freezes, s.loc)
	for _, sc := range s.doc.Schedules {
		st := s.states[sc.Name]
		if st == nil || st.Once == nil {
			continue
		}
		run, was, is := fmt.Sprintf("does not make the run on %s, which %s had asked for", s.when(st.Once.Start), st.Once.By), st.stopsOnce(s.frozen), st.stopsOnce(frozen)
		if i := slices.IndexFunc(next.Schedules, func(n Schedule) bool { return n.Name == sc.Name }); i < 0 {
			what = append(what, fmt.Sprintf("removed %s: %s", sc.Name, run))
		} else if next.Schedules[i].Job != sc.Job {
			unplans = append(unplans, sc.Name)
			what = append(what, fmt.Sprintf("changed %s: %s, as its job is another one now", sc.Name, run))
		} else if was == "" && is != "" {
			what = append(what, fmt.Sprintf("changed %s: %s, because of the freeze", sc.Name, run))
		} else if was != "" && is == "" {
			what = append(what, fmt.Sprintf("changed %s: makes the run on %s after all, which %s had asked for", sc.Name, s.when(st.Once.Start), st.Once.By))
		}
	}
	for _, sc := range next.Schedules {
		if g := s.going[sc.Name]; g != nil && !g.run.Frozen && frozen.at(now) != nil {
			var left []string
			for _, t := range g.run.Agents {
				if t.State == turnWaiting {
					left = append(left, t.Agent)
				}
			}
			if len(left) > 0 {
				what = append(what, fmt.Sprintf("changed %[1]s: schedule %[1]s #%[2]d skips %[3]s, because of the freeze", sc.Name, g.run.N, someOf(left)))
			}
		}
		o, err := s.schedule(sc.Name)
		st := s.states[sc.Name]
		if err != nil || st == nil {
			continue
		}
		if x := st.Skipped; x != nil && x.Start > now.UnixMilli() && !o.sameTimes(sc) {
			t := time.UnixMilli(x.Start)
			if n, _ := sc.next(t.Add(-time.Second), s.loc); !n.Equal(t) {
				unskips = append(unskips, sc.Name)
				what = append(what, fmt.Sprintf("changed %s: skips no start any more, as it has none on %s now, which %s had it skip", sc.Name, s.when(x.Start), x.By))
			}
		}
	}
	if len(what) > 0 { // it is no change by itself
		what = append(what, over(s.frozen, now)...)
	}
	return what, unskips, unplans
}

// left are the failures that still block a schedule once a change has made sc of it, which was o, or why none does.
func (w known) left(b *Block, o, sc Schedule) (left []Failure, why string) {
	switch {
	case !sc.stops():
		return nil, "it is set to continue if an agent fails"
	case sc.Job != o.Job:
		return nil, "its job is " + sc.Job + " now"
	}
	agents, _ := w.agents(sc)
	for _, f := range b.Failed {
		if slices.Contains(agents, f.Agent) {
			left = append(left, f)
		}
	}
	if len(left) == 0 {
		return nil, "the agents that failed are not in it any more"
	}
	return left, ""
}

// Trial is what a change of the schedules would do, for whoever is making it: nothing of it is kept.
type Trial struct {
	What     []string `json:"what"`               // as the change would be written down
	Problems []string `json:"problems,omitempty"` // why it would be refused
	Warnings []string `json:"warnings"`           // of the schedule that was asked for
	// The schedule that was asked for, with what was left out filled in; when it would next start, in Unix milliseconds;
	// and why it would not be blocked any more, if it is now.
	Schedule *Schedule `json:"schedule,omitempty"`
	Next     []int64   `json:"next,omitempty"`
	Unblocks string    `json:"unblocks,omitempty"`
	// How long its run usually takes and has taken at most, in milliseconds, by its agents' last runs of the job; 0 if
	// one of them has none.
	Usually int64 `json:"usually,omitempty"`
	AtMost  int64 `json:"at_most,omitempty"`
}

// try says what put would do with the schedules in, and more of the one called name.
func (s *scheduler) try(in []Schedule, freezes []Freeze, name string) Trial {
	k, now := s.f.view(), s.now()
	out, problems := k.check(in)
	t := Trial{What: []string{}, Problems: problems, Warnings: []string{}}
	s.mu.Lock()
	was := s.doc // a change replaces what is in it, and never writes into it
	frozen, over, wrong := checkFreezes(freezes, s.frozen.open(now), now, s.loc)
	if t.Problems = append(t.Problems, wrong...); len(t.Problems) > 0 {
		s.mu.Unlock()
		return t
	}
	what, unskips, unplans := s.changes(Document{Schedules: out, Freezes: frozen}, now)
	var block *Block
	var state schedState
	if st := s.states[name]; st != nil {
		state = *st // what it points to is replaced, and never written into, but for a block
		if st.Blocked != nil {
			block = &Block{Failed: slices.Clone(st.Blocked.Failed)}
		}
	}
	s.mu.Unlock()
	t.What, t.Warnings = append(t.What, what...), append(t.Warnings, over...)
	warnings := k.warnings(out, s.loc, s.zone, now)
	if name == "" {
		t.Warnings = append(t.Warnings, warnings...)
		return t
	}
	i := slices.IndexFunc(out, func(sc Schedule) bool { return sc.Name == name })
	if i < 0 {
		return t
	}
	sc := out[i]
	t.Schedule = &sc
	for _, w := range warnings {
		if rest, ok := strings.CutPrefix(w, "schedule "+name+": "); ok {
			t.Warnings = append(t.Warnings, rest)
		}
	}
	agents, _ := k.agents(sc)
	for _, a := range agents {
		if is, who := s.f.heldOf(a).word(sc.Job); is != "" {
			until := "somebody ends that"
			if who.Until != 0 {
				until = s.when(who.Until)
			}
			if is == jobPaused { // which the agent's name begins too, as the page writes a warning's first word with a capital
				t.Warnings = append(t.Warnings, fmt.Sprintf("%s skips %s until %s: %s paused it there", a, sc.Job, until, who.By))
				continue
			}
			t.Warnings = append(t.Warnings, fmt.Sprintf("%s is %s, by %s, and is skipped until %s", a, is, who.By, until))
		}
	}
	if slices.Contains(unskips, name) {
		t.Warnings = append(t.Warnings, fmt.Sprintf("%s had it skip the start on %s, which it does not have any more, so it skips none", state.Skipped.By, s.when(state.Skipped.Start)))
	}
	if o := slices.IndexFunc(was.Schedules, func(o Schedule) bool { return o.Name == name }); o >= 0 && state.Once != nil {
		if x := state.Once; slices.Contains(unplans, name) {
			t.Warnings = append(t.Warnings, fmt.Sprintf("%s asked for a run on %s, of the job as it was: that is not made then", x.By, s.when(x.Start)))
		} else if !slices.Equal(was.Schedules[o].Targets, sc.Targets) {
			t.Warnings = append(t.Warnings, fmt.Sprintf("%s asked for a run on %s: that runs on these agents then too", x.By, s.when(x.Start)))
		}
	}
	held := spansOf(frozen, s.loc)
	for at, until := sc.next(now, s.loc); !at.IsZero() && len(t.Next) < 4; at, until = sc.next(at, s.loc) {
		if f := held.at(at); f != nil {
			at = f.until.Add(-time.Second)
			continue
		}
		if state.Paused != nil && state.Paused.Until != 0 && state.Paused.covers(at) || state.skips(at) {
			continue
		}
		if until.IsZero() || until.After(at) { // else the clocks go forward over the window, and it is missed
			t.Next = append(t.Next, at.UnixMilli())
		}
	}
	if o := slices.IndexFunc(was.Schedules, func(o Schedule) bool { return o.Name == name }); o >= 0 && block != nil {
		_, t.Unblocks = k.left(block, was.Schedules[o], sc)
	}
	return t
}

// schedule is the schedule of that name now. Called with s.mu held.
func (s *scheduler) schedule(name string) (Schedule, error) {
	for _, sc := range s.doc.Schedules {
		if sc.Name == name {
			return sc, nil
		}
	}
	return Schedule{}, errNoSchedule
}

// pause pauses a schedule, until until if that is not 0, or resumes it. A run that goes on goes on.
func (s *scheduler) pause(name string, pause bool, until int64, by, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return errNotStarted
	}
	if _, err := s.schedule(name); err != nil {
		return err
	}
	st := *s.state(name)
	is := st.Paused.at(s.now())
	text, said := "resumed the schedule", "resumed"
	switch {
	case pause && is != nil:
		return fmt.Errorf("%w: %s; resume it first to change that", errConflict, s.pausedBy(is))
	case !pause && is == nil && st.Blocked != nil:
		return fmt.Errorf("%w: it is not paused; it is blocked by the failure on %s, which resume --anyway ends", errConflict,
			failedOn(st.Blocked))
	case !pause && is == nil:
		return fmt.Errorf("%w: it is not paused", errConflict)
	case pause:
		text, said = "paused the schedule"+s.untilT(until), "paused"
		st.Paused = &Pause{Action: Action{At: s.now().UnixMilli(), By: by, Reason: reason}, Until: until}
	default:
		st.Paused = nil
	}
	st.EndSaid = false
	if st.Once != nil {
		o := *st.Once
		o.Paused = st.Paused != nil && st.Paused.covers(time.UnixMilli(o.Start))
		st.Once = &o
	}
	if err := s.decide(name, st); err != nil {
		return err
	}
	s.log.Info(fmt.Sprintf("%s %s schedule %s%s", by, said, name, pick(pause, s.untilT(until), "")), "schedule", name, "by", by, "reason", reason)
	s.note(Entry{Kind: actPerson, Text: text, By: by, Reason: reason, Schedule: name})
	s.look()
	return nil
}

// look has the loop see at once what changed.
func (s *scheduler) look() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *scheduler) untilT(until int64) string {
	if until == 0 {
		return ""
	}
	return " until " + s.when(until)
}

// pausedBy says who paused it already, when, until when and why.
func (s *scheduler) pausedBy(p *Pause) string {
	return fmt.Sprintf("%s paused it already, on %s%s: %s", p.By, s.when(p.At), s.untilT(p.Until), p.Reason)
}

// pausedT is that for whoever is about to pass the pause.
func (s *scheduler) pausedT(p *Pause) string {
	return fmt.Sprintf("by %s on %s%s: %s", p.By, s.when(p.At), s.untilT(p.Until), p.Reason)
}

// skip has the schedule skip its next start, which whoever asks has to name, and unskip has it make that one after all. So two who
// ask at once skip one start and not two.
func (s *scheduler) skip(name string, start int64, by, reason string) error {
	return s.skipOr(name, start, false, by, reason)
}

func (s *scheduler) unskip(name string, start int64, by, reason string) error {
	return s.skipOr(name, start, true, by, reason)
}

func (s *scheduler) skipOr(name string, start int64, undo bool, by, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return errNotStarted
	}
	sc, err := s.schedule(name)
	if err != nil {
		return err
	}
	st, now := *s.state(name), s.now().UnixMilli()
	next, _ := s.will(sc)
	skips := st.Skipped != nil && st.Skipped.Start > now
	text := ""
	switch {
	case start <= now:
		return fmt.Errorf("%w: %s has passed", errConflict, s.when(start))
	case undo && (!skips || st.Skipped.Start != start):
		return fmt.Errorf("%w: it does not skip its start on %s", errConflict, s.when(start))
	case undo:
		text = "undid the skip of the schedule's start on " + s.when(start)
		st.Skipped = nil
	case skips:
		return fmt.Errorf("%w: %s had it skip its start on %s already: %s. It skips one at a time; for more, pause it until a time",
			errConflict, st.Skipped.By, s.when(st.Skipped.Start), st.Skipped.Reason)
	case st.Paused != nil && st.Paused.Until == 0:
		return fmt.Errorf("%w: it is paused, so it starts nothing by itself", errConflict)
	case st.Blocked != nil:
		return fmt.Errorf("%w: it is blocked, so it starts nothing by itself", errConflict)
	case next.UnixMilli() != start:
		return fmt.Errorf("%w: its next start is on %s, and not on %s", errConflict, s.when(next.UnixMilli()), s.when(start))
	default:
		text = "had the schedule skip its start on " + s.when(start)
		st.Skipped = &Skip{Planned{Action: Action{At: now, By: by, Reason: reason}, Start: start}, s.when(start)}
	}
	if err := s.decide(name, st); err != nil {
		return err
	}
	s.log.Info(fmt.Sprintf("%s %s: %s", by, text, name), "schedule", name, "by", by, "reason", reason)
	s.note(Entry{Kind: actPerson, Text: text, By: by, Reason: reason, Schedule: name})
	return nil
}

// plan has the schedule start a run once at a time that a person chose, and unplan has it not do that after all.
func (s *scheduler) plan(name string, start int64, by, reason string, despite ...string) error {
	return s.planOr(name, start, false, by, reason, despite)
}

func (s *scheduler) unplan(name string, start int64, by, reason string) error {
	return s.planOr(name, start, true, by, reason, nil)
}

func (s *scheduler) planOr(name string, start int64, undo bool, by, reason string, despite Despite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return errNotStarted
	}
	sc, err := s.schedule(name)
	if err != nil {
		return err
	}
	st := *s.state(name)
	text := ""
	switch {
	case undo && (st.Once == nil || st.Once.Start != start):
		return fmt.Errorf("%w: nobody asked for a run of it on %s, or somebody undid that", errConflict, s.when(start))
	case undo:
		text = "undid the schedule's run on " + s.when(start)
		st.Once = nil
	case st.Once != nil:
		return fmt.Errorf("%w: %s asked for a run of it on %s already: %s. It takes one at a time; undo that first", errConflict, st.Once.By,
			s.when(st.Once.Start), st.Once.Reason)
	default:
		passed, frozen, err := s.mayStart(sc, time.UnixMilli(start), despite)
		if err != nil {
			return err
		}
		text = "asked for a run of the schedule on " + s.when(start) + passed
		st.Once = &Chosen{Planned: Planned{Action: Action{At: s.now().UnixMilli(), By: by, Reason: reason}, Start: start}, Frozen: frozen}
	}
	if err := s.decide(name, st); err != nil {
		return err
	}
	s.log.Info(fmt.Sprintf("%s %s: %s", by, text, name), "schedule", name, "by", by, "reason", reason)
	s.note(Entry{Kind: actPerson, Text: text, By: by, Reason: reason, Schedule: name})
	s.look()
	return nil
}

// ahead is the time that a person means by a text such as 2026-12-30 08:00, on the server's clock, if it is still to come. A time that a
// day has twice is the second one, so that nothing starts sooner than meant.
func (s *scheduler) ahead(text string) (int64, error) {
	const form = "2006-01-02 15:04"
	now := s.now()
	like := now.In(s.loc).AddDate(0, 0, 1).Format(form)
	t, err := time.Parse(form, text)
	if err != nil || t.Format(form) != text { // such as 8:00, which Parse takes
		return 0, fmt.Errorf("%s is not a time such as %s, by the Upkeep server's clock, %s", short(text), like, s.zone)
	}
	var at time.Time
	for _, near := range []time.Duration{-24 * time.Hour, 24 * time.Hour} { // the clocks may change on that day
		_, offset := t.Add(near).In(s.loc).Zone()
		if u := t.Add(-time.Duration(offset) * time.Second); u.In(s.loc).Format(form) == text && u.After(at) {
			at = u
		}
	}
	switch {
	case at.IsZero():
		return 0, fmt.Errorf("the Upkeep server's clock has no %s, as it goes forward then", text)
	case !at.After(now):
		return 0, fmt.Errorf("%s has passed, by the Upkeep server's clock, %s", text, s.zone)
	case at.After(now.AddDate(1, 0, 0)):
		return 0, fmt.Errorf("%s is more than a year from now", text)
	}
	return at.UnixMilli(), nil
}

// resumeAnyway ends a schedule's block without the job's success, because a person says so.
func (s *scheduler) resumeAnyway(name, by, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return errNotStarted
	}
	if _, err := s.schedule(name); err != nil {
		return err
	}
	st := *s.state(name)
	switch {
	case st.Blocked == nil && st.Paused.at(s.now()) != nil:
		return fmt.Errorf("%w: it is not blocked; it is paused, which resume without --anyway ends", errConflict)
	case st.Blocked == nil:
		return fmt.Errorf("%w: it is not blocked", errConflict)
	}
	agents := failedOn(st.Blocked)
	st.Blocked = nil
	if err := s.decide(name, st); err != nil {
		return err
	}
	s.log.Info(fmt.Sprintf("%s resumed schedule %s anyway, which the failure on %s had blocked", by, name, agents),
		"schedule", name, "by", by, "reason", reason)
	s.note(Entry{Kind: actPerson, Text: "resumed the schedule anyway, blocked by " + agents, By: by, Reason: reason, Schedule: name})
	return nil
}

// blockedSchedule is a blocked schedule and an agent that its job failed on, as the metrics say it.
type blockedSchedule struct {
	schedule, job, agent string
	since                time.Time
}

// blocked is each schedule that a failure blocks now, in the document's order, once for each agent that it waits for.
func (s *scheduler) blocked() []blockedSchedule {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []blockedSchedule
	for _, sc := range s.doc.Schedules {
		st := s.states[sc.Name]
		if st == nil || st.Blocked == nil {
			continue
		}
		since := time.UnixMilli(st.Blocked.At)
		for _, f := range st.Blocked.Failed {
			out = append(out, blockedSchedule{sc.Name, sc.Job, f.Agent, since})
		}
		if len(st.Blocked.Failed) == 0 { // never so: a block ends with its last agent
			out = append(out, blockedSchedule{sc.Name, sc.Job, "", since})
		}
	}
	return out
}

// failedOn names the agents that a block is for.
func failedOn(b *Block) string {
	var agents []string
	for _, f := range b.Failed {
		agents = append(agents, f.Agent)
	}
	return strings.Join(agents, ", ")
}

// runNow starts a run of a schedule at once, outside its days and window, as a person asks for it. Not while one goes on or the schedule is
// blocked, and despite a pause or a freeze only if they say so.
func (s *scheduler) runNow(name, by, reason string, despite ...string) (*SchedRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return nil, errNotStarted
	}
	sc, err := s.schedule(name)
	if err != nil {
		return nil, err
	}
	if g := s.going[name]; g != nil {
		return nil, fmt.Errorf("%w: schedule %s #%d still goes on", errConflict, name, g.run.N)
	}
	passed, frozen, err := s.mayStart(sc, s.now(), despite)
	if err != nil {
		return nil, err
	}
	return s.begin(sc, &Planned{Action: Action{By: by, Reason: reason}, frozen: frozen, passed: passed}, time.Time{}, time.Time{})
}

// stop stops a schedule's run: the agents that run finish, and no other starts. With forget, of a run that is stopped, the
// server waits no more for the agents that run, as when one never says that its run has ended: each is lost, which counts
// as a failure, and its run goes on on the machine. It says what it did.
func (s *scheduler) stop(name string, n int64, forget bool, by, reason string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return "", errNotStarted
	}
	g := s.going[name]
	switch {
	case g == nil || g.run.N != n:
		if _, err := s.schedule(name); err != nil && g == nil {
			return "", err
		}
		return "", fmt.Errorf("%w: schedule %s #%d does not go on", errConflict, name, n)
	case forget && g.run.Stopped == nil:
		return "", fmt.Errorf("%w: schedule %s #%d is not stopped, so more of its agents may still start; stop it first", errConflict, name, n)
	case !forget && g.run.Stopped != nil:
		return "", fmt.Errorf("%w: %s stopped it already, on %s, and the agents that run finish. To count those as lost now, stop waiting for them",
			errConflict, g.run.Stopped.By, s.when(g.run.Stopped.At))
	case !forget:
		g.run.Stopped = &Action{At: s.now().UnixMilli(), By: by, Reason: reason}
		if g.halt == "" {
			g.halt = "stopped by " + by
		}
		s.saveRun(g.run)
		s.log.Info(fmt.Sprintf("%s stopped schedule %s #%d", by, name, n), "schedule", name, "run", n, "by", by, "reason", reason)
		s.note(Entry{Kind: actPerson, Text: "stopped the run", By: by, Reason: reason, Schedule: name, N: n})
		poke(g)
		return "the agents that run finish, and no other starts", nil
	case g.forgot != "":
		return "", fmt.Errorf("%w: %s stopped waiting for its agents already", errConflict, g.run.Stopped.By)
	}
	var running []string
	for i := range g.active {
		running = append(running, g.run.Agents[i].Agent)
	}
	slices.Sort(running)
	g.forgot = fmt.Sprintf("%s stopped waiting for it: its run goes on on the machine, and when it succeeds there, the "+
		"schedule goes on", by)
	close(g.forget)
	s.log.Warn(fmt.Sprintf("%s stopped waiting for %s in schedule %s #%d; each is lost", by, strings.Join(running, ", "), name, n),
		"schedule", name, "run", n, "by", by, "reason", reason)
	s.note(Entry{Kind: actPerson, Text: "stopped waiting for " + pick(len(running) == 0, "its agents", strings.Join(running, ", ")), By: by,
		Reason: reason, Schedule: name, N: n})
	return fmt.Sprintf("the Upkeep server no longer waits for %s: each is lost, which counts as a failure, and its run goes on on the "+
		"machine", pick(len(running) == 0, "the agents that it asks", strings.Join(running, ", "))), nil
}

func poke(g *going) {
	select {
	case g.poke <- struct{}{}:
	default:
	}
}

func (s *scheduler) when(ms int64) string {
	return time.UnixMilli(ms).In(s.loc).Format("2006-01-02 15:04")
}

// warnings says what in the schedules will likely not go as meant, by what the agents last said of their configs.
func (s *scheduler) warnings() []string {
	s.mu.Lock()
	scs := s.doc.Schedules // a change replaces it, and never writes into it
	s.mu.Unlock()
	if w := s.f.view().warnings(scs, s.loc, s.zone, s.now()); w != nil {
		return w
	}
	return []string{}
}

// ScheduleStatus is what goes on with a schedule now.
type ScheduleStatus struct {
	Name    string  `json:"name"`
	Removed bool    `json:"removed,omitempty"` // a schedule that is no longer in the document, whose run goes on
	Paused  *Pause  `json:"paused,omitempty"`
	Blocked *Block  `json:"blocked,omitempty"`
	Missed  *Missed `json:"missed,omitempty"` // the last start that it did not make
	Frozen  *Freeze `json:"frozen,omitempty"` // the freeze that there is now, or else the one that holds back what would be its next start
	// Unix milliseconds of its next start, after the end of a pause that has one, in no freeze, and not one that is skipped.
	Next int64 `json:"next,omitempty"`
	// The start that a person had it skip, while that is still to come.
	Skipped *Planned `json:"skipped,omitempty"`
	Once    *Planned `json:"once,omitempty"` // the run that a person asked for at a time of their own
	// Why Once will not be made, as things are now: the schedule was paused, blocked or frozen after that.
	OnceOff string `json:"once_off,omitempty"`
	Going   int64  `json:"going,omitempty"` // the number of its run that goes on
	// Since when that goes on.
	GoingSince int64 `json:"going_since,omitempty"`
	Runs       int64 `json:"runs"` // the number of its last run
	LastStart  int64 `json:"last_start,omitempty"`
	// Its latest run that has ended, as the API gives it.
	Last *LastSchedRun `json:"last,omitempty"`

	from time.Time // its next start whatever is in its way
}

// LastSchedRun is how a schedule's latest run ended.
type LastSchedRun struct {
	N       int64  `json:"n"`
	Ended   int64  `json:"ended"`
	Result  string `json:"result"`
	Summary string `json:"summary"`
	// The agents on which the job did not pass, in the run's order: skipped and refused ones are here too.
	NotPassed []NotPassed `json:"not_passed,omitempty"`
}

// NotPassed is an agent on which a schedule's job did not pass, and how its turn ended, as Turn.State says it.
type NotPassed struct {
	Agent string `json:"agent"`
	State string `json:"state"`
}

func lastOf(r *SchedRun) *LastSchedRun {
	l := &LastSchedRun{N: r.N, Ended: r.Ended, Result: r.Result, Summary: r.Summary}
	for _, t := range r.Agents {
		if !passed(t.State) {
			l.NotPassed = append(l.NotPassed, NotPassed{t.Agent, t.State})
		}
	}
	return l
}

// status is the document, and what goes on with each schedule.
func (s *scheduler) status() (Document, []ScheduleStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := []ScheduleStatus{}
	for _, sc := range s.doc.Schedules {
		st := s.state(sc.Name)
		// A pause and a missed start are replaced, never written into; a block is, so the caller has a copy.
		v := ScheduleStatus{Name: sc.Name, Paused: st.Paused.at(s.now()), Missed: st.Missed, OnceOff: st.stopsOnce(s.frozen), Runs: st.Runs, LastStart: st.LastStart, from: s.next[sc.Name]}
		if st.Once != nil {
			v.Once = &st.Once.Planned
		}
		if x := st.Skipped; x != nil && x.Start > s.now().UnixMilli() {
			v.Skipped = &x.Planned
		}
		if b := st.Blocked; b != nil {
			v.Blocked = &Block{At: b.At, Run: b.Run, Failed: slices.Clone(b.Failed)}
		}
		var t time.Time
		if t, v.Frozen = s.will(sc); !t.IsZero() {
			v.Next = t.UnixMilli()
		}
		if g := s.going[sc.Name]; g != nil {
			v.Going, v.GoingSince = g.run.N, g.run.Started
		}
		all = append(all, v)
	}
	for _, name := range slices.Sorted(maps.Keys(s.going)) { // after the document's, so that the two still line up
		if _, err := s.schedule(name); err != nil {
			all = append(all, ScheduleStatus{Name: name, Removed: true, Going: s.going[name].run.N, GoingSince: s.going[name].run.Started,
				Runs: s.going[name].run.N})
		}
	}
	doc := s.doc
	doc.Freezes = s.frozen.open(s.now())
	return doc, all
}

// NextRun is when a schedule next starts one of an agent's jobs, or why it does not (decision 49).
type NextRun struct {
	Schedule string `json:"schedule"`
	Job      string `json:"job"`
	Lease    bool   `json:"lease,omitempty"`  // the job needs the lease on this agent: it can take the machine down
	At       int64  `json:"at,omitempty"`     // Unix milliseconds of the schedule's next start
	Frozen   bool   `json:"frozen,omitempty"` // that is after a freeze, which there is now or in which it has one too
	Off      string `json:"off,omitempty"`    // paused or blocked, while the schedule starts nothing; or job paused, on this agent; or agent paused or agent quarantined
	Waits    int64  `json:"waits,omitempty"`  // the schedule's run that goes on, in which the agent waits for its turn
}

// nextRuns are each agent's next runs by the schedules, the soonest first, and those of schedules that are off last.
func (s *scheduler) nextRuns() map[string][]NextRun {
	k := s.f.view()
	s.mu.Lock()
	defer s.mu.Unlock()
	all := map[string][]NextRun{}
	lease := func(agent, job string) bool {
		j := k.configs[agent].job(job)
		return j != nil && j.Lease
	}
	waits := map[[2]string]int64{} // schedule and agent → the run in which the agent waits for its turn
	for name, g := range s.going {
		for _, t := range g.run.Agents {
			if t.State == turnWaiting {
				waits[[2]string{name, t.Agent}] = g.run.N
			}
		}
	}
	for _, sc := range s.doc.Schedules {
		st, g := s.states[sc.Name], s.going[sc.Name]
		agents, _ := k.agents(sc)
		will, willPast := s.will(sc)
		if g != nil { // a run keeps the job and the agents that it began with, whatever the schedule says since
			for _, t := range g.run.Agents {
				job := g.run.Settings.Job
				is, _ := s.f.heldOf(t.Agent).word(job)
				if t.State != turnWaiting || job == sc.Job && slices.Contains(agents, t.Agent) {
					continue
				}
				delete(waits, [2]string{sc.Name, t.Agent})
				if is == "" {
					all[t.Agent] = append(all[t.Agent], NextRun{Schedule: sc.Name, Job: job, Lease: lease(t.Agent, job), Waits: g.run.N})
				}
			}
		}
		for _, a := range agents {
			n := NextRun{Schedule: sc.Name, Job: sc.Job, Lease: lease(a, sc.Job), Waits: waits[[2]string{sc.Name, a}]}
			is, p := s.f.heldOf(a).word(sc.Job)
			t, past := will, willPast
			if p != nil && p.Until != 0 { // in a run that goes on it has its turn if that comes after the pause
				if is = ""; p.covers(t) {
					t, past = s.first(sc, p.Until)
					past = cmp.Or(s.frozen.freeze(s.now()), past)
				}
			}
			once := st != nil && st.Once != nil && st.stopsOnce(s.frozen) == "" && !p.covers(time.UnixMilli(st.Once.Start))
			switch {
			case is != "":
				n.Off, n.Waits = pick(is == jobPaused, is, "agent "+is), 0
			case st != nil && st.Blocked != nil:
				n.Off = "blocked"
			case st != nil && st.Paused != nil && st.Paused.Until == 0:
				n.Off = "paused"
			case !t.IsZero():
				n.At, n.Frozen = t.UnixMilli(), past != nil
			}
			if once && is == "" && (n.At == 0 || st.Once.Start < n.At) {
				n.At, n.Off, n.Frozen = st.Once.Start, "", false
			}
			all[a] = append(all[a], n)
		}
	}
	rank := func(n NextRun) int64 {
		switch {
		case n.Waits > 0:
			return 0
		case n.At == 0:
			return math.MaxInt64
		}
		return n.At
	}
	for _, l := range all {
		slices.SortStableFunc(l, func(a, b NextRun) int { return cmp.Compare(rank(a), rank(b)) })
	}
	return all
}

// clip cuts s to at most n bytes, at a character's start.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n]
}
