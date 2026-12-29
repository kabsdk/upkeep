package agent

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// The agent's report of its own state to the Upkeep server (decision 47): what upkeep-agent status says of the runs that blocked
// it, the reboot that the machine needs and the lease, and that it has asked for the machine's reboot. It goes to
// upkeep-connect after each event of a run and every 30 seconds, when it has changed, also while the stream is down:
// upkeep-connect keeps the last one, and sends it after each Welcome.

// reportEvery is how often the agent looks whether its state has changed when no run tells it.
const reportEvery = 30 * time.Second

// reporter makes the report, and passes it on. It is a jobs.Watcher, for the event that says the machine reboots.
type reporter struct {
	state func() jobs.State
	post  func(link.Msg) bool
	poke  chan struct{}
	// Why the members cannot all be asked for the lease, or empty: a key is missing.
	noLease string

	mu        sync.Mutex
	rebooting *rebooting   // the reboot that the agent asked for, in a run going on
	last      *link.Status // the report as it is now; nil until the first one
	sent      *link.Status // the last one that upkeep-connect took
}

// rebooting is when the agent asked for the machine's reboot, and in which run.
type rebooting struct {
	run runner.RunID
	at  time.Time
}

func newReporter(state func() jobs.State, noLease string, post func(link.Msg) bool) *reporter {
	return &reporter{state: state, noLease: noLease, post: post, poke: make(chan struct{}, 1)}
}

// run reports until ctx ends.
func (r *reporter) run(ctx context.Context) {
	t := time.NewTicker(reportEvery)
	defer t.Stop()
	for {
		r.report()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.poke:
		}
	}
}

// changed asks for a report soon. It never waits.
func (r *reporter) changed() {
	select {
	case r.poke <- struct{}{}:
	default:
	}
}

// again has the report sent again, as to an upkeep-connect that has just connected.
func (r *reporter) again() {
	r.mu.Lock()
	r.sent = nil
	r.mu.Unlock()
	r.changed()
}

// report makes the report, and sends it if it changed or was not taken.
func (r *reporter) report() {
	st := r.state()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = r.build(st)
	r.send()
}

// send sends the last report, unless upkeep-connect has it. With r.mu.
func (r *reporter) send() {
	if r.last == nil || reflect.DeepEqual(r.last, r.sent) {
		return
	}
	s := *r.last
	if r.post(link.Msg{Status: &s}) {
		r.sent = r.last
	}
}

// build is the report of st. With r.mu.
func (r *reporter) build(st jobs.State) *link.Status {
	s := new(link.Status)
	for i, b := range st.Blocked {
		if i == link.MaxBlocked {
			s.MoreBlocked = len(st.Blocked) - i
			break
		}
		then := ""
		if b.Forget != "" { // the web interface knows what to do about any other
			then = brief(b.Then())
		}
		s.Blocked = append(s.Blocked, link.Blocked{Run: b.Run.String(), Step: b.Step, Why: brief(b.Why), Since: ms(b.Since), Then: then})
	}
	if p := st.Reboot; p != nil {
		s.Reboot = &link.Reboot{Run: p.Run.String(), Step: p.Step, Since: ms(p.Since)}
	}
	// A single has its lease at once, and holds nobody up: only a group's says anything, and one that root took before the machine
	// left its group: until root gives it back, no job that needs the lease runs here.
	if l := st.Lease; l != nil && l.Mine != nil && (l.Group != "" || l.Mine.ByHand()) {
		s.Lease = &link.LeaseState{Run: l.Mine.Run.String(), Held: l.Held, Since: ms(l.Mine.Since), Waits: brief(l.Waits), Checks: string(l.Checks)}
	}
	if b := r.rebooting; b != nil {
		s.Rebooting = ms(b.at)
	}
	if s.NoLease = brief(st.NoLease); s.NoLease == "" && st.Lease != nil { // a single asks nobody
		s.NoLease = brief(r.noLease)
	}
	if len(st.Again) <= link.MaxConfigJobs { // else the server knows none of its jobs
		for _, a := range st.Again {
			w := link.Again{Job: a.Job, From: ms(a.From)}
			if a.Run != (runner.RunID{}) {
				w.Run = a.Run.String()
			}
			s.Again = append(s.Again, w)
		}
	}
	return s
}

// ms is a time for the report, in Unix milliseconds, or 0 for one that is not known: the server takes none before 1970.
func ms(t time.Time) int64 { return max(t.UnixMilli(), 0) }

// Event notes the reboot that the agent asks for, and sends the report that says so at once, before the machine goes
// down: the engine asks systemd only after this. Any other event of that run says that the machine did not go down.
func (r *reporter) Event(v jobs.Event) {
	r.mu.Lock()
	switch {
	case v.Reboots:
		if r.rebooting == nil || r.rebooting.run != v.Run {
			r.rebooting = &rebooting{run: v.Run, at: v.At}
		}
		if r.last != nil {
			s := *r.last
			s.Rebooting = ms(r.rebooting.at)
			r.last = &s
			r.send()
		}
	case r.rebooting != nil && r.rebooting.run == v.Run:
		r.rebooting = nil
	}
	r.mu.Unlock()
	r.changed()
}

// Output is nothing to the report.
func (r *reporter) Output(runner.RunID, int, runner.Line) {}

// brief is text of the agent's own for the report: what cannot be printed as '?', in at most link.MaxStatusText bytes.
func brief(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= link.MaxStatusText {
		return s
	}
	return strings.ToValidUTF8(s[:link.MaxStatusText-3], "") + "..."
}
