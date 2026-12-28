package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

const viewerToken = "viewer-token-of-at-least-32-characters"

// answerOf is what the API answers to a GET.
func answerOf[T any](pp *people, path string) (v T) {
	pp.t.Helper()
	resp, body := pp.get("GET", "/api/v1"+path, viewerToken)
	if resp.StatusCode != http.StatusOK {
		pp.t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		pp.t.Fatalf("%s: %v %s", path, err, body)
	}
	return v
}

// scheduled gives the server these schedules, as if they had been there when it started.
func (pp *people) scheduled(scs ...Schedule) {
	pp.t.Helper()
	if err := pp.srv.sched.start(pp.t.Context()); err != nil {
		pp.t.Fatal(err)
	}
	pp.srv.sched.mu.Lock()
	pp.srv.sched.doc.Schedules = scs
	pp.srv.sched.mu.Unlock()
}

// What a run would do now has every reason that a turn can end for before the job starts, each once, and says "may" where the server
// does not know. The order of the cases is that of the turns.
func TestNow(t *testing.T) {
	const at = 1_800_000_000_000 // Fri 15 Jan 2027 08:00 UTC
	type agent struct {
		off    bool
		held   Held
		cfg    func(c *AgentConfig)
		st     func(st *agentStatus) // nil if the agent said nothing of itself
		busy   string
		absent bool // not in the server's list
	}
	fine := func(*agentStatus) {}
	job := func(change func(j *JobInfo)) func(*AgentConfig) {
		return func(c *AgentConfig) { change(&c.Jobs[0]) }
	}
	in := func(group string, members ...string) func(*AgentConfig) {
		return func(c *AgentConfig) {
			c.Group = group
			for _, m := range members {
				c.Members = append(c.Members, m+".example.com")
			}
		}
	}
	noLease := job(func(j *JobInfo) { j.Lease = false })
	interval := job(func(j *JobInfo) { j.RemoteMinInterval = Duration(20 * time.Hour) })
	cases := []struct {
		name string
		agent
		want string
	}{
		{"fine", agent{st: fine}, "runs"},
		{"unlisted", agent{st: fine, absent: true}, "skipped, unlisted: not in the Upkeep server's list of machines"},
		{"paused", agent{st: fine, held: Held{Paused: &Pause{Action: Action{By: "ann"}}}}, "skipped, paused: paused by ann"},
		{"quarantined", agent{off: true, held: Held{Paused: &Pause{Action: Action{By: "ann"}}, Quarantined: &Action{By: "bob"}}}, "skipped, quarantined: quarantined by bob"},
		{"lost", agent{off: true, st: fine}, "skipped, away: not connected"},
		{"booting", agent{off: true, st: func(st *agentStatus) { st.rebooting = at - 1000 }}, "skipped, away: not connected: rebooting"},
		{"busy", agent{st: fine, busy: "find-updates-7"}, "refused, busy: busy with find-updates #7 now"},
		{"untold", agent{st: fine, cfg: nil}, "may, config unknown: config unknown to the Upkeep server: it is too long"},
		{"jobless", agent{st: fine, cfg: job(func(j *JobInfo) { j.Name = "backup" })}, "refused, no job: no job patch in the config"},
		{"blocked", agent{st: func(st *agentStatus) { st.blocked = []BlockInfo{{Run: "patch-10"}, {Run: "reboot-2"}} }}, "refused, blocked: blocked by patch #10"},
		{"blocked-no-lease", agent{cfg: noLease, st: func(st *agentStatus) { st.blocked = []BlockInfo{{Run: "patch-10"}} }}, "runs"},
		{"by-hand", agent{st: func(st *agentStatus) { st.lease = &LeaseInfo{Run: "lease-3", Held: true} }}, "refused, by hand: root has the lease, to work on the machine by hand"},
		{"root-only", agent{st: fine, cfg: job(func(j *JobInfo) { j.Remote = false })}, "refused, root only: only root on the machine may start it, by the config (remote: false)"},
		{"window", agent{st: fine, cfg: job(func(j *JobInfo) { j.RemoteWindow = "02:00-05:00" })}, "refused, window: remote_limit in the config lets the Upkeep server start it only in 02:00-05:00, by the machine's clock"},
		{"window-open", agent{st: fine, cfg: job(func(j *JobInfo) { j.RemoteWindow = "08:00-08:30" })}, "runs"},
		{"window-elsewhere", agent{st: fine, cfg: func(c *AgentConfig) { c.TimeZone, c.Jobs[0].RemoteWindow = "Asia/Tokyo", "08:00-08:30" }},
			"refused, window: remote_limit in the config lets the Upkeep server start it only in 08:00-08:30, by the machine's clock in Asia/Tokyo"},
		{"too-soon", agent{cfg: interval, st: func(st *agentStatus) {
			st.again = []again{{"find-updates", "", at + 5}, {"patch", "patch-14", at + 3_600_000}}
		}},
			"refused, too soon: too soon after patch #14 (remote_limit.min_interval in the config: 20h), from +1h0m0s"},
		{"soon-enough", agent{cfg: interval, st: func(st *agentStatus) { st.again = []again{{"patch", "patch-14", at}} }}, "runs"},
		{"many", agent{st: func(st *agentStatus) { st.again = []again{{"patch", "", at + 60_000}} }}, "refused, many starts: the Upkeep server has started as many runs in the last hour as an agent takes, from +1m0s"},
		{"outside", agent{st: fine, cfg: in("web", "web1", "web2")}, "no lease, outside: no lease: left out by the other members of group web"},
		{"web1", agent{st: fine, cfg: in("web", "web1", "web2")}, "runs"},
		{"web2", agent{st: fine, cfg: in("web", "web1", "web2")}, "runs"},
		{"db1", agent{st: fine, cfg: in("db", "db1", "db2")}, "no lease, differs: no lease: the members of group db have different configs"},
		{"db2", agent{st: fine, cfg: in("db", "db1", "db2", "db3")}, "no lease, differs: no lease: the members of group db have different configs"},
		{"db3", agent{st: fine, cfg: in("db", "db1", "db2", "db3")}, "no lease, differs: no lease: the members of group db have different configs"},
		{"lb1", agent{st: fine, cfg: in("lb", "lb1", "lb2")}, "no lease, member: no lease while lb2.example.com is not connected"},
		{"lb2", agent{off: true, st: fine, cfg: in("lb", "lb1", "lb2")}, "skipped, away: not connected"},
		{"ldap1", agent{st: fine, cfg: in("ldap", "ldap1", "ldap2")}, "no lease, member: no lease while ldap2.example.com is blocked"},
		{"ldap2", agent{cfg: in("ldap", "ldap1", "ldap2"), st: func(st *agentStatus) {
			st.blocked, st.lease = []BlockInfo{{Run: "patch-3"}}, &LeaseInfo{Run: "patch-3", Held: true}
		}}, "refused, blocked: blocked by patch #3"},
		{"wrk1", agent{st: fine, cfg: in("wrk", "wrk1", "wrk2")}, "no lease, member: no lease while wrk2.example.com has it, for root to work there by hand"},
		{"wrk2", agent{cfg: in("wrk", "wrk1", "wrk2"), st: func(st *agentStatus) { st.lease = &LeaseInfo{Run: "lease-1", Held: true} }},
			"refused, by hand: root has the lease, to work on the machine by hand"},
		{"k1", agent{st: fine, cfg: in("k", "k1", "k2")}, "no lease, member: no lease while k2.example.com has it for patch #8"},
		{"k2", agent{busy: "patch-8", cfg: in("k", "k1", "k2"), st: func(st *agentStatus) { st.lease = &LeaseInfo{Run: "patch-8", Held: true} }}, "refused, busy: busy with patch #8 now"},
		{"q1", agent{st: fine, cfg: in("q", "q1", "q2")}, "no lease, member: no lease while q2.example.com is quarantined"},
		{"q2", agent{st: fine, cfg: in("q", "q1", "q2"), held: Held{Quarantined: &Action{By: "bob"}}}, "skipped, quarantined: quarantined by bob"},
		{"ask1", agent{st: fine, cfg: in("ask", "ask1", "ask2")}, "runs"}, // root only asks for the lease there
		{"ask2", agent{cfg: in("ask", "ask1", "ask2"), st: func(st *agentStatus) { st.lease = &LeaseInfo{Run: "lease-1"} }}, "refused, by hand: root has the lease, to work on the machine by hand"},
		{"free1", agent{st: fine, cfg: in("free", "free1", "free2")}, "runs"}, // that one is blocked, and gave its lease back
		{"free2", agent{cfg: in("free", "free1", "free2"), st: func(st *agentStatus) { st.blocked = []BlockInfo{{Run: "patch-3"}} }}, "refused, blocked: blocked by patch #3"},
		{"left", agent{st: func(st *agentStatus) { st.noLease = "old1 was taken out of the group" }}, "refused, lease: no run may have the lease now: old1 was taken out of the group"},
		{"left-no-lease", agent{cfg: noLease, st: func(st *agentStatus) { st.noLease = "old1 was taken out of the group" }}, "runs"},
		// Of two reasons, the one that the agent looks at first.
		{"blocked-and-root-only", agent{cfg: job(func(j *JobInfo) { j.Remote = false }), st: func(st *agentStatus) { st.blocked, st.noLease = []BlockInfo{{Run: "patch-10"}}, "x" }}, "refused, blocked: blocked by patch #10"},
		{"left-and-root-only", agent{cfg: job(func(j *JobInfo) { j.Remote = false }), st: func(st *agentStatus) { st.noLease = "x" }}, "refused, lease: no run may have the lease now: x"},
		{"two1", agent{st: fine, cfg: func(c *AgentConfig) {
			in("two", "two1", "two2")(c)
			c.Jobs[0].RemoteWindow = "02:00-05:00"
		}}, "refused, window: remote_limit in the config lets the Upkeep server start it only in 02:00-05:00, by the machine's clock"},
		{"two2", agent{off: true, st: fine, cfg: func(c *AgentConfig) {
			in("two", "two1", "two2")(c)
			c.Jobs[0].RemoteWindow = "02:00-05:00"
		}}, "skipped, away: not connected"},
		{"unusable", agent{st: func(st *agentStatus) {
			st.refused, st.blocked = "a status with a mistake", []BlockInfo{{Run: "patch-3"}}
		}}, "may, state unknown: may be blocked, which the Upkeep server does not know"},
		{"old", agent{}, "may, state unknown: may be blocked, which the Upkeep server does not know"},
		{"old-no-lease", agent{cfg: noLease}, "runs"},
		{"zoneless", agent{st: fine, cfg: func(c *AgentConfig) { c.TimeZone, c.Jobs[0].RemoteWindow = "", "02:00-05:00" }},
			"may, zone unknown: may refuse it: remote_limit lets the Upkeep server start it only in 02:00-05:00, and the server does not know the machine's clock"},
		{"since-when", agent{st: fine, cfg: interval}, "may, interval unknown: may be too soon: remote_limit.min_interval is 20h, and the Upkeep server does not know since when, as an agent older than it does not say that"},
	}
	var listed, targets []string
	for _, c := range cases {
		targets = append(targets, c.name+".example.com")
		if !c.absent {
			listed = append(listed, c.name+".example.com")
		}
	}
	pp := newPeople(t, listed...)
	pp.wait(time.UnixMilli(at).Sub(pp.clock()))
	pp.scheduled(Schedule{Name: "now", Job: "patch", Targets: targets, At: "02:00"}, Schedule{Name: "none", Job: "patch", Targets: []string{"group:gone"}, At: "02:00"})
	pp.srv.zone, pp.srv.held, pp.srv.pairs = "UTC", map[string]Held{}, map[string][]Pair{}
	for _, c := range cases {
		a := c.name + ".example.com"
		cfg := &AgentConfig{TimeZone: "UTC", BootTimeout: Duration(10 * time.Minute), Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}}}
		if c.cfg != nil {
			c.cfg(cfg)
		}
		if c.busy != "" {
			if _, err := pp.srv.store.Add(a, c.busy, 1, []*upkeepv1.RunMsg{event(at, "started", "")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		pp.srv.mu.Lock()
		if pp.srv.configs[a] = cfg; c.name == "untold" {
			delete(pp.srv.configs, a)
			pp.srv.said[a] = "it is too long"
		}
		pp.srv.held[a] = c.held
		if !c.off {
			pp.srv.sessions[a] = &session{name: a}
		}
		if c.st != nil {
			st := &agentStatus{at: at}
			c.st(st)
			pp.srv.statuses[a] = st
		}
		pp.srv.mu.Unlock()
	}
	got, runs := answerOf[NowAnswer](pp, "/schedules/now/now"), 0
	if len(got.Agents) != len(cases) {
		t.Fatalf("%d agents, want %d", len(got.Agents), len(cases))
	}
	for i, c := range cases {
		a := got.Agents[i]
		said := a.Turn
		if a.Why != "" {
			said += ", " + a.Why + ": " + a.Text
		}
		if a.From != 0 {
			said += ", from +" + time.Duration((a.From-at)*1e6).String()
		}
		if a.Agent != c.name+".example.com" || said != c.want {
			t.Errorf("%s: %s, want %s", a.Agent, said, c.want)
		}
		if a.Turn == "runs" {
			runs++
		}
	}
	if got.Runs != runs || got.Job != "patch" || got.At != at || got.AtOnce != 1 || got.TimeZone != "UTC" {
		t.Errorf("%+v, and %d run", got, runs)
	}
	if i := slices.IndexFunc(got.Agents, func(a NowTurn) bool { return a.Agent == "web1.example.com" }); got.Agents[i].Group != "web" {
		t.Errorf("%+v is not in its group", got.Agents[i])
	}
	if none := answerOf[NowAnswer](pp, "/schedules/none/now"); len(none.Agents) != 0 || len(none.Notes) != 1 || !strings.Contains(none.Notes[0], "gone") {
		t.Errorf("a schedule of a group that nobody is in: %+v", none)
	}
	if resp, body := pp.get("GET", "/api/v1/schedules/nope/now", viewerToken); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a schedule that is not there: %d %s", resp.StatusCode, body)
	}
	pp.srv.store = unreadable{pp.srv.store}
	if resp, body := pp.get("GET", "/api/v1/schedules/now/now", viewerToken); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "the disk") {
		t.Errorf("runs that cannot be read: %d %s", resp.StatusCode, body)
	}
}

// Now may be outside what the schedule goes by itself; and its run that goes on has to end first.
func TestNowOutside(t *testing.T) {
	day := func(s string) time.Time {
		at, err := time.ParseInLocation("2006-01-02 15:04", s, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	week := []string{"mon", "tue", "wed", "thu", "fri"}
	for _, c := range []struct {
		sc       Schedule
		at, want string
	}{ // 15 January 2027 is a Friday
		{Schedule{At: "02:00"}, "2027-01-16 13:00", ""},
		{Schedule{At: "02:00", Days: week}, "2027-01-15 23:59", ""},
		{Schedule{At: "02:00", Days: week}, "2027-01-16 00:00", "days"},
		{Schedule{Window: "22:00-02:00"}, "2027-01-15 21:59", "window"},
		{Schedule{Window: "22:00-02:00"}, "2027-01-15 22:00", ""},
		{Schedule{Window: "22:00-02:00", Days: week}, "2027-01-16 01:59", ""}, // Friday's
		{Schedule{Window: "22:00-02:00", Days: week}, "2027-01-16 02:00", "window"},
		{Schedule{Window: "22:00-02:00", Days: week}, "2027-01-16 22:00", "days"},
		{Schedule{Window: "22:00-02:00", Days: week}, "2027-01-18 01:00", "days"}, // Monday's begins this evening
		{Schedule{Window: "01:00-05:00", Days: []string{"sun"}}, "2027-01-16 03:00", "days"},
	} {
		if got := c.sc.outside(day(c.at), time.UTC); got != c.want {
			t.Errorf("%s of %v at %s: %q, want %q", c.sc.when(), c.sc.Days, c.at, got, c.want)
		}
	}
	pp := newPeople(t, "a.example.com")
	pp.wait(day("2027-01-16 13:00").Sub(pp.clock()))
	pp.scheduled(Schedule{Name: "week", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00", Days: week, AtOnce: 3})
	pp.srv.sched.loc = time.UTC
	if got := answerOf[NowAnswer](pp, "/schedules/week/now"); got.Outside != "days" || !slices.Equal(got.Days, week) || got.Window != "" || got.AtOnce != 3 || got.Going != 0 || got.Off != "" {
		t.Errorf("%+v", got)
	}
	pp.scheduled(Schedule{Name: "week", Job: "patch", Targets: []string{"a.example.com"}, Window: "02:00-05:00"})
	if got := answerOf[NowAnswer](pp, "/schedules/week/now"); got.Outside != "window" || got.Window != "02:00-05:00" || got.Days != nil {
		t.Errorf("%+v", got)
	}
	for _, c := range []struct {
		st   schedState
		want string
	}{{schedState{Paused: &Pause{Action: Action{By: "ann"}}}, "paused"}, {schedState{Blocked: &Block{}}, "blocked"},
		{schedState{Blocked: &Block{}, Paused: &Pause{Action: Action{By: "ann"}}}, "blocked"}} { // which nobody can pass
		pp.srv.sched.mu.Lock()
		*pp.srv.sched.state("week") = c.st
		pp.srv.sched.mu.Unlock()
		if got := answerOf[NowAnswer](pp, "/schedules/week/now"); got.Off != c.want {
			t.Errorf("%q, want %s", got.Off, c.want)
		}
	}
	pp.srv.sched.mu.Lock()
	pp.srv.sched.going["week"] = &going{run: &SchedRun{Schedule: "week", N: 7}}
	pp.srv.sched.mu.Unlock()
	if got := answerOf[NowAnswer](pp, "/schedules/week/now"); got.Going != 7 {
		t.Errorf("run 7 goes on: %+v", got)
	}
}

// startsOf is each start as TestComing reads it.
func startsOf(got ComingAnswer, loc *time.Location) (said []string) {
	at := func(t int64, form string) string { return time.UnixMilli(t).In(loc).Format(form) }
	for _, c := range got.Starts {
		s := fmt.Sprintf("%s %s: %s on %d", at(c.At, "Mon 15:04"), c.Schedule, c.Job, c.Agents)
		if c.Until != 0 {
			s += " until " + at(c.Until, "15:04")
		}
		if c.Usually != 0 {
			s += fmt.Sprintf(", %dm", c.Usually/60_000)
		}
		if c.Late {
			s += fmt.Sprintf(", late by %dm", c.Most/60_000)
		}
		if c.Off != "" {
			s += ", " + c.Off
		}
		for _, o := range c.Overlaps {
			s += fmt.Sprintf(", with %s of %s", o.Schedule, at(o.At, "15:04"))
			if o.Run != 0 {
				s += fmt.Sprintf(" #%d", o.Run)
			}
			s += ": " + strings.Join(append(o.Agents, o.Groups...), " ")
			if o.MoreAgents+o.MoreGroups > 0 {
				s += fmt.Sprintf(" +%d +%d", o.MoreAgents, o.MoreGroups)
			}
		}
		if c.MoreOverlaps > 0 {
			s += fmt.Sprintf(", and %d more", c.MoreOverlaps)
		}
		said = append(said, s)
	}
	return said
}

// aheadOf is a server with these agents, at a time, whose runs of patch take so many minutes.
func aheadOf(t *testing.T, at time.Time, minutes int64, agents ...string) *people {
	t.Helper()
	pp := newPeople(t, agents...)
	pp.wait(at.Sub(pp.clock()))
	pp.srv.zone, pp.srv.sched.loc = at.Location().String(), at.Location()
	for _, a := range agents {
		if _, err := pp.srv.store.Add(a, "patch-1", 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(1000+minutes*60_000, "ended", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	return pp
}

// A run that goes on counts as what it is: with the agents that still have their turn before them, and for its own next start.
func TestComingWhileItRuns(t *testing.T) {
	at, names := time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), []string{"a.example.com", "b.example.com", "c.example.com"}
	pp := aheadOf(t, at, 60, names...)
	fri := []string{"fri"}
	long := Schedule{Name: "long", Job: "patch", Targets: names[:2], At: "02:00", Days: fri} // 2 hours
	pp.scheduled(long, Schedule{Name: "on-a", Job: "patch", Targets: names[:1], At: "02:10", Days: fri}, Schedule{Name: "on-b", Job: "patch", Targets: names[1:2], At: "03:29", Days: fri},
		Schedule{Name: "after", Job: "patch", Targets: names[1:2], At: "03:30", Days: []string{"sat"}}, Schedule{Name: "other", Job: "patch", Targets: names[2:], At: "02:20", Days: fri})
	pp.srv.sched.mu.Lock()
	since := at.Add(-10 * time.Minute).UnixMilli() // a person started it
	pp.srv.sched.going["long"] = &going{run: &SchedRun{Schedule: "long", N: 7, Started: since, Settings: long, Agents: []Turn{{Agent: names[0], Ended: since + 1}, {Agent: names[1]}}}}
	gone := Schedule{Name: "gone", Job: "patch", Targets: names[2:], At: "09:00"} // somebody has deleted it since
	pp.srv.sched.going["gone"] = &going{run: &SchedRun{Schedule: "gone", N: 3, Started: since, Settings: gone, Agents: []Turn{{Agent: names[2]}}}}
	pp.srv.sched.mu.Unlock()
	want := []string{
		"Fri 02:00 long: patch on 2, 120m, with long of 01:30 #7: ",
		"Fri 02:10 on-a: patch on 1, 60m, with long of 02:00: a.example.com",
		"Fri 02:20 other: patch on 1, 60m, with gone of 01:30 #3: c.example.com",
		"Fri 03:29 on-b: patch on 1, 60m, with long of 01:30 #7: b.example.com, with long of 02:00: b.example.com",
		"Sat 03:30 after: patch on 1, 60m",
	}
	if said := startsOf(answerOf[ComingAnswer](pp, "/schedules/coming"), time.UTC); !slices.Equal(said, want) {
		t.Errorf("\n%s\nwant\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
}

// Where many schedules meet, a start says a few of them and how many more there are. Those that share nothing do not meet, and two on
// members of one group do.
func TestComingMany(t *testing.T) {
	at := time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC)
	var agents []string
	for i := range 8 {
		agents = append(agents, fmt.Sprintf("a%d.example.com", i))
	}
	singles := []string{"s1.example.com", "s2.example.com"}
	pp := aheadOf(t, at, 60, append(slices.Clone(agents), singles...)...)
	pp.srv.mu.Lock()
	for _, a := range agents[:2] {
		pp.srv.configs[a] = &AgentConfig{Group: "lb", Members: agents[:2], Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}}}
	}
	pp.srv.mu.Unlock()
	fri, sat := []string{"fri"}, []string{"sat"}
	scs := []Schedule{{Name: "one", Job: "patch", Targets: agents[:1], At: "02:00", Days: sat}, {Name: "two", Job: "patch", Targets: agents[1:2], At: "02:00", Days: sat},
		{Name: "s1", Job: "patch", Targets: singles[:1], At: "02:00", Days: sat}, {Name: "s2", Job: "patch", Targets: singles[1:], At: "02:00", Days: sat}}
	for i := range 8 {
		scs = append(scs, Schedule{Name: fmt.Sprintf("all%d", i), Job: "patch", Targets: agents, At: "02:00", Days: fri})
	}
	pp.scheduled(scs...)
	said := startsOf(answerOf[ComingAnswer](pp, "/schedules/coming"), time.UTC)
	of := func(n int) (s string) {
		for i := range n {
			s += fmt.Sprintf(", with all%d of 02:00: a0.example.com a1.example.com a2.example.com a3.example.com +4 +0", i)
		}
		return s
	}
	for _, want := range []string{"Fri 02:00 all5: patch on 8, 480m" + of(5), "Fri 02:00 all6: patch on 8, 480m" + of(4) + ", and 2 more", "Fri 02:00 all7: patch on 8, 480m" + of(4) + ", and 3 more",
		"Sat 02:00 two: patch on 1, 60m, with one of 02:00: lb", "Sat 02:00 s1: patch on 1, 60m", "Sat 02:00 s2: patch on 1, 60m"} {
		if !slices.Contains(said, want) {
			t.Errorf("%s is not in\n%s", want, strings.Join(said, "\n"))
		}
	}
	for range cap(pp.srv.ahead) {
		pp.srv.ahead <- struct{}{}
	}
	if resp, body := pp.get("GET", "/api/v1/schedules/coming", viewerToken); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("while others ask: %d %s", resp.StatusCode, body)
	}
}

// Two jobs meet in a group only if both need its lease; and on the same agent always, as that runs one at a time.
func TestComingWithoutTheLease(t *testing.T) {
	at, names, fri := time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), []string{"a.example.com", "b.example.com", "c.example.com"}, []string{"fri"}
	pp := aheadOf(t, at, 60, names...)
	pp.srv.mu.Lock()
	for _, a := range names[:2] {
		pp.srv.configs[a] = &AgentConfig{Group: "lb", Members: names, Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}, {Name: "look", Remote: true}}}
	}
	pp.srv.mu.Unlock()
	pp.scheduled(Schedule{Name: "patch-a", Job: "patch", Targets: names[:1], At: "02:00", Days: fri}, Schedule{Name: "look-b", Job: "look", Targets: names[1:2], At: "02:10", Days: fri},
		Schedule{Name: "look-a", Job: "look", Targets: names[:1], At: "02:20", Days: fri}, Schedule{Name: "patch-b", Job: "patch", Targets: names[1:2], At: "02:20", Days: fri})
	pp.srv.sched.mu.Lock()
	since := at.Add(-5 * time.Minute).UnixMilli()
	for i, job := range []string{"look", "patch"} { // both on c, whose config the server does not know, and which was in the group when they began
		sc := Schedule{Name: job + "-c", Job: job, Targets: names[2:], At: "09:00"}
		pp.srv.sched.going[sc.Name] = &going{run: &SchedRun{Schedule: sc.Name, N: int64(i + 1), Started: since, Settings: sc, Agents: []Turn{{Agent: names[2], Group: "lb"}}}}
	}
	pp.srv.sched.going["look-old"] = &going{run: &SchedRun{Schedule: "look-old", N: 3, Started: since, Settings: Schedule{Job: "look", Targets: names[:1]}, Agents: []Turn{{Agent: names[0], Group: "lb"}}}}
	pp.srv.sched.mu.Unlock()
	for _, job := range []string{"look-9", "look-8"} {
		if _, err := pp.srv.store.Add(names[2], job, 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(1000+3_600_000, "ended", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := pp.srv.store.Add(names[0], job, 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(1000+3_600_000, "ended", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"Fri 02:00 patch-a: patch on 1, 60m, with look-c of 01:35 #1: lb, with look-old of 01:35 #3: a.example.com, with patch-c of 01:35 #2: lb",
		"Fri 02:10 look-b: look on 1",
		"Fri 02:20 look-a: look on 1, 60m, with look-old of 01:35 #3: a.example.com, with patch-a of 02:00: a.example.com",
		"Fri 02:20 patch-b: patch on 1, 60m, with look-c of 01:35 #1: lb, with patch-c of 01:35 #2: lb, with patch-a of 02:00: lb",
	}
	if said := startsOf(answerOf[ComingAnswer](pp, "/schedules/coming"), time.UTC); !slices.Equal(said, want) {
		t.Errorf("\n%s\nwant\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
}

// What nobody needs to wait for: the runs of one job are found by an index, on a connection that only reads, and a server that would take
// too long says so.
func TestComingHoldsNobodyUp(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var plan string
	rows, err := st.db.Query(`EXPLAIN QUERY PLAN SELECT run, started, ended, result FROM runs WHERE agent = ? AND rtrim(run, '0123456789.') = ? || '-' ORDER BY started DESC, run LIMIT ?`, "a", "b", 1)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a, b, c int
		var line string
		if err := rows.Scan(&a, &b, &c, &line); err != nil {
			t.Fatal(err)
		}
		plan += line + "\n"
	}
	if rows.Close(); !strings.Contains(plan, "runs_of_job (agent=? AND") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("the runs of a job are looked for among all:\n%s", plan)
	}
	if _, err := st.Add("a.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(2000, "ended", "succeeded")}, ""); err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.Begin() // somebody writes, and takes long
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if runs, err := st.JobRuns(ctx, "a.example.com", "patch", 10); err != nil || len(runs) != 1 {
		t.Errorf("while somebody writes: %v %v", runs, err)
	}
	pp := aheadOf(t, time.Date(2027, 1, 15, 1, 40, 0, 0, time.UTC), 60, "a.example.com", "b.example.com")
	both, count := []string{"a.example.com", "b.example.com"}, &countRuns{Store: pp.srv.store}
	pp.srv.store = count
	pp.scheduled(Schedule{Name: "one", Job: "patch", Targets: both, At: "02:00"}, Schedule{Name: "two", Job: "patch", Targets: both, At: "03:00"})
	if got := answerOf[ComingAnswer](pp, "/schedules/coming"); len(got.Starts) != 14 || count.n != 2 {
		t.Errorf("%d starts, and the runs of 2 agents were read %d times", len(got.Starts), count.n)
	}
	pp.srv.store = slowRuns{pp.srv.store}
	aheadFor = 50 * time.Millisecond
	defer func() { aheadFor = 10 * time.Second }()
	if resp, body := pp.get("GET", "/api/v1/schedules/coming", viewerToken); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "too long") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

type countRuns struct {
	Store
	n int
}

func (c *countRuns) JobRuns(ctx context.Context, agent, job string, each int) ([]RunInfo, error) {
	c.n++
	return c.Store.JobRuns(ctx, agent, job, each)
}

type slowRuns struct{ Store }

func (slowRuns) JobRuns(ctx context.Context, _, _ string, _ int) ([]RunInfo, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// On the day on which the clocks go forward a window may be shorter, and then too short, or not there at all. A blocked schedule starts
// nothing, and the scheduler's own next start is one of those to come.
func TestComingClocks(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		t.Fatal(err)
	}
	pp := aheadOf(t, time.Date(2027, 3, 26, 12, 0, 0, 0, loc), 70, "a.example.com", "b.example.com") // a Friday
	days := []string{"sat", "sun"}
	pp.scheduled(Schedule{Name: "short", Job: "patch", Targets: []string{"a.example.com", "b.example.com"}, Window: "01:30-03:30", Days: days},
		Schedule{Name: "missed", Job: "patch", Targets: []string{"a.example.com"}, Window: "02:10-02:50", Days: []string{"sun", "mon"}},
		Schedule{Name: "blocked", Job: "patch", Targets: []string{"a.example.com"}, At: "02:20", Days: []string{"sat"}},
		Schedule{Name: "again", Job: "patch", Targets: []string{"b.example.com"}, At: "23:00", Days: []string{"thu"}})
	pp.srv.sched.mu.Lock()
	pp.srv.sched.state("blocked").Blocked = &Block{}
	pp.srv.sched.next["again"] = time.Date(2027, 4, 8, 23, 0, 0, 0, loc) // it made the one of this Thursday before the clock was set back
	pp.srv.sched.mu.Unlock()
	want := []string{
		"Sat 01:30 short: patch on 2 until 03:30, 140m",
		"Sat 02:20 blocked: patch on 1, 70m, blocked",
		"Sun 01:30 short: patch on 2 until 03:30, 140m, late by 140m",
		"Mon 02:10 missed: patch on 1 until 02:50, 70m",
	}
	if said := startsOf(answerOf[ComingAnswer](pp, "/schedules/coming"), loc); !slices.Equal(said, want) {
		t.Errorf("\n%s\nwant\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
}

// The coming starts are those of seven days, by their times, and say which are likely to be late or in each other's way.
func TestComing(t *testing.T) {
	names := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"}
	pp := newPeople(t, names...)
	from := time.Date(2027, 1, 15, 1, 30, 0, 0, time.UTC) // a Friday
	pp.wait(from.Sub(pp.clock()))
	pp.srv.zone, pp.srv.sched.loc = "UTC", time.UTC
	pp.srv.mu.Lock()
	for _, a := range names[:2] {
		pp.srv.configs[a] = &AgentConfig{Group: "lb", Members: names[:2], Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}}}
	}
	pp.srv.mu.Unlock()
	n := 0
	took := func(agent, job string, minutes int64) {
		t.Helper()
		n++
		if _, err := pp.srv.store.Add(agent, fmt.Sprintf("%s-%d", job, n), 1, []*upkeepv1.RunMsg{event(1000, "started", ""), event(1000+minutes*60_000, "ended", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range names {
		took(a, "patch", 40)
		took(a, "check", 1)
	}
	pp.scheduled(
		Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb"}, At: "02:00", Days: []string{"fri", "mon"}},                            // 80 minutes
		Schedule{Name: "late", Job: "patch", Targets: []string{"c.example.com", "d.example.com"}, Window: "03:00-03:30", Days: []string{"sat"}}, // d begins at 03:40
		Schedule{Name: "same", Job: "check", Targets: []string{"b.example.com", "c.example.com"}, At: "03:19", Days: []string{"fri"}},           // lb still has b
		Schedule{Name: "after", Job: "check", Targets: []string{"b.example.com"}, At: "03:20", Days: []string{"fri"}},                           // lb has ended
		Schedule{Name: "of-group", Job: "patch", Targets: []string{"a.example.com"}, At: "02:30", Days: []string{"mon"}},                        // it is of the group, too
		Schedule{Name: "paused", Job: "check", Targets: []string{"a.example.com"}, At: "02:10", Days: []string{"fri"}},                          // it starts nothing
		Schedule{Name: "new", Job: "new", Targets: []string{"d.example.com"}, At: "01:30"},                                                      // it never ran
		Schedule{Name: "with-new", Job: "check", Targets: []string{"d.example.com"}, At: "01:30", Days: []string{"wed"}},                        // at the same minute
		Schedule{Name: "nobody", Job: "patch", Targets: []string{"group:gone"}, At: "04:00", Days: []string{"tue"}},                             //
	)
	pp.srv.sched.mu.Lock()
	pp.srv.sched.state("paused").Paused = &Pause{Action: Action{By: "ann"}}
	pp.srv.sched.mu.Unlock()
	got := answerOf[ComingAnswer](pp, "/schedules/coming")
	said := startsOf(got, time.UTC)
	want := []string{
		"Fri 02:00 lb: patch on 2, 80m",
		"Fri 02:10 paused: check on 1, 1m, paused",
		"Fri 03:19 same: check on 2, 2m, with lb of 02:00: b.example.com",
		"Fri 03:20 after: check on 1, 1m, with same of 03:19: b.example.com",
		"Sat 01:30 new: new on 1",
		"Sat 03:00 late: patch on 2 until 03:30, 80m, late by 80m",
		"Sun 01:30 new: new on 1",
		"Mon 01:30 new: new on 1",
		"Mon 02:00 lb: patch on 2, 80m",
		"Mon 02:30 of-group: patch on 1, 40m, with lb of 02:00: a.example.com",
		"Tue 01:30 new: new on 1",
		"Tue 04:00 nobody: patch on 0",
		"Wed 01:30 new: new on 1",
		"Wed 01:30 with-new: check on 1, 1m, with new of 01:30: d.example.com",
		"Thu 01:30 new: new on 1",
	}
	if !slices.Equal(said, want) || got.Days != 7 || got.TimeZone != "UTC" {
		t.Errorf("%d days in %s:\n%s\nwant\n%s", got.Days, got.TimeZone, strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
	pp.srv.store = noJobRuns{pp.srv.store}
	if resp, body := pp.get("GET", "/api/v1/schedules/coming", viewerToken); resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("runs that cannot be read: %d %s", resp.StatusCode, body)
	}
}

type noJobRuns struct{ Store }

func (noJobRuns) JobRuns(context.Context, string, string, int) ([]RunInfo, error) {
	return nil, fmt.Errorf("the disk")
}
