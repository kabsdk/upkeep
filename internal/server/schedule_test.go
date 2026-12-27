package server

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func lab() known {
	listed := map[string]bool{"a.example.com": true, "b.example.com": true, "c.example.com": true, "d.example.com": true}
	return known{listed: func(a string) bool { return listed[a] }, configs: map[string]*AgentConfig{
		"a.example.com": {Group: "lb", Members: []string{"a.example.com", "b.example.com"},
			Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}, {Name: "backup", Remote: true}}},
		"b.example.com": {Group: "lb", Members: []string{"a.example.com", "b.example.com"},
			Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}, {Name: "backup", Remote: true}}},
		"c.example.com": {Jobs: []JobInfo{{Name: "patch", Remote: true}, {Name: "backup", Remote: true}}},
	}}
}

// A document is refused with every problem at its schedule, and what was left out is filled in: at_once, and
// stop_on_failure by whether the job needs the lease on any of the agents, or one has not said.
func TestCheckSchedules(t *testing.T) {
	k := lab()
	good := []Schedule{
		{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00"},
		{Name: "backup", Job: "backup", Targets: []string{"group:lb", "c.example.com"}, Window: "22:00-02:00", Days: []string{"mon"}},
		{Name: "unknown", Job: "backup", Targets: []string{"d.example.com"}, At: "03:00"},
	}
	out, problems := k.check(good)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for i, want := range []bool{true, false, true} {
		if out[i].AtOnce != 1 || *out[i].StopOnFailure != want {
			t.Errorf("%s: at_once %d, stop_on_failure %v", out[i].Name, out[i].AtOnce, *out[i].StopOnFailure)
		}
	}
	if good[0].StopOnFailure != nil {
		t.Error("check changed what it was given")
	}
	no := false
	bad := []Schedule{
		{Name: "Lb", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"},
		{Name: "x", Job: "patch", Targets: []string{"group:ldap", "e.example.com", "c.example.com", "c.example.com"}, At: "2:00"},
		{Name: "x", Job: "", Targets: nil, At: "02:00", Window: "01:00-02:00", Days: []string{"mon", "monday", "mon"}},
		{Name: "y", Job: "patch", Targets: []string{"group:LB"}, Window: "02:00-02:00", AtOnce: -1, Wait: "a while", StopOnFailure: &no},
		{Name: "z", Job: "patch", Targets: []string{"c.example.com"}, Wait: "25h"},
	}
	_, problems = k.check(bad)
	want := []string{
		`schedule 1 (Lb): name "Lb" is not one`,
		"schedule 2 (x): targets has group ldap, and no agent has said that it is in group ldap",
		"schedule 2 (x): targets has e.example.com, which is not in the Upkeep server's list of machines",
		"schedule 2 (x): targets has c.example.com twice",
		`schedule 2 (x): at is "2:00"`,
		"schedule 3 (x): another schedule has the name x",
		`schedule 3 (x): job "" is not a job's name`,
		"schedule 3 (x): targets has to list from 1 to 500",
		`schedule 3 (x): days has "monday"`,
		`schedule 3 (x): days has "mon"`,
		"schedule 3 (x): it needs either at",
		`schedule 4 (y): targets has "group:LB", which is not a group's name`,
		"schedule 4 (y): window 02:00-02:00 starts when it ends",
		"schedule 4 (y): at_once is -1",
		`schedule 4 (y): wait is "a while"`,
		"schedule 5 (z): it needs either at",
		`schedule 5 (z): wait is "25h"`,
	}
	if len(problems) != len(want) {
		t.Errorf("%d problems, want %d:\n%s", len(problems), len(want), strings.Join(problems, "\n"))
	}
	for i := range min(len(want), len(problems)) {
		if !strings.HasPrefix(problems[i], want[i]) {
			t.Errorf("problem %d: %s\nwant %s...", i+1, problems[i], want[i])
		}
	}

	// Members that do not agree on who is in their group: the group cannot be used.
	k.configs["b.example.com"] = &AgentConfig{Group: "lb", Members: []string{"b.example.com", "a.example.com"}}
	if _, problems := k.check(good[:1]); len(problems) != 1 || !strings.Contains(problems[0], "do not agree on who is in it") {
		t.Errorf("disagreeing members: %v", problems)
	}
}

// A group's agents come in the order of its members, each agent once.
func TestAgents(t *testing.T) {
	got, notes := lab().agents(Schedule{Targets: []string{"c.example.com", "group:lb", "a.example.com", "group:ldap"}})
	if want := []string{"c.example.com", "a.example.com", "b.example.com"}; !slices.Equal(got, want) {
		t.Errorf("agents %v, want %v", got, want)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "group ldap") {
		t.Errorf("notes %v", notes)
	}
}

// When a schedule starts next: on its days, at its time in the server's zone, a window that crosses midnight closing the
// next day, and the days when the clocks change.
func TestNext(t *testing.T) {
	cph, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		t.Skip("no time zones here:", err)
	}
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.ParseInLocation("2006-01-02 15:04", s, cph)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		sc          Schedule
		after       string
		start, till string
	}{
		{Schedule{At: "02:00"}, "2026-12-19 01:00", "2026-12-19 02:00", ""},
		{Schedule{At: "02:00"}, "2026-12-19 02:00", "2026-12-20 02:00", ""}, // not the same minute again
		{Schedule{At: "02:00", Days: []string{"mon", "thu"}}, "2026-12-19 03:00", "2026-12-21 02:00", ""},
		{Schedule{At: "02:00", Days: []string{"sat"}}, "2026-12-19 03:00", "2026-12-26 02:00", ""},
		{Schedule{Window: "22:00-02:00"}, "2026-12-19 21:00", "2026-12-19 22:00", "2026-12-20 02:00"},
		{Schedule{Window: "01:00-05:00", Days: []string{"sun"}}, "2026-12-19 21:00", "2026-12-20 01:00", "2026-12-20 05:00"},
		// 28 March 2027: 02:00-03:00 does not happen in Copenhagen, and 02:30 is right after the gap.
		{Schedule{At: "02:30"}, "2027-03-27 12:00", "2027-03-28 03:00", ""},
		{Schedule{Window: "01:30-02:30"}, "2027-03-27 12:00", "2027-03-28 01:30", "2027-03-28 03:00"},
		{Schedule{Window: "02:10-02:40"}, "2027-03-27 12:00", "2027-03-28 03:00", "2027-03-28 03:00"}, // it is missed
		// 31 October 2027: 02:30 happens twice, and the schedule starts once.
		{Schedule{At: "02:30"}, "2027-10-30 12:00", "2027-10-31 02:30", ""},
	} {
		start, till := c.sc.next(at(c.after), cph)
		if !start.Equal(at(c.start)) {
			t.Errorf("%+v after %s: starts %s, want %s", c.sc, c.after, start.In(cph), c.start)
		}
		if c.till == "" && !till.IsZero() || c.till != "" && !till.Equal(at(c.till)) {
			t.Errorf("%+v after %s: closes %s, want %q", c.sc, c.after, till.In(cph), c.till)
		}
	}
	twice := Schedule{At: "02:30"}
	first, _ := twice.next(at("2027-10-30 12:00"), cph)
	second, _ := twice.next(first, cph)
	if second.Sub(first) < 24*time.Hour {
		t.Errorf("started at %s and again at %s", first, second)
	}
}

// What a change says it changed.
func TestChanges(t *testing.T) {
	yes, no := true, false
	old := []Schedule{
		{Name: "a", Job: "patch", Targets: []string{"group:lb"}, At: "02:00", AtOnce: 1, StopOnFailure: &yes},
		{Name: "b", Job: "patch", Targets: []string{"c.example.com"}, At: "03:00", AtOnce: 1, StopOnFailure: &yes},
	}
	new := []Schedule{
		{Name: "c", Job: "backup", Targets: []string{"c.example.com"}, Window: "22:00-02:00", AtOnce: 2, Wait: "10m", StopOnFailure: &no},
		{Name: "a", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:30", Days: []string{"mon"}, AtOnce: 1, StopOnFailure: &yes},
	}
	got := changes(old, new)
	want := []string{
		"added c: backup on c.example.com, every day in 22:00-02:00, 2 at once, waiting 10m between two, continues if an agent fails",
		"changed a: targets group:lb → group:lb, c.example.com; days every day → mon; at 02:00 → 02:30",
		"removed b",
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := changes(new, new); len(got) != 0 {
		t.Errorf("no change: %v", got)
	}
}

// The warnings say what the agents will likely refuse, by their own clocks and limits, and save nothing from being saved.
func TestWarnings(t *testing.T) {
	cph, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		t.Skip(err)
	}
	k := lab()
	k.configs["a.example.com"].TimeZone = "Etc/UTC"
	k.configs["a.example.com"].Jobs[0].RemoteWindow = "01:00-05:00"
	k.configs["b.example.com"].TimeZone = "Europe/Copenhagen"
	k.configs["b.example.com"].Jobs[0].RemoteMinInterval = Duration(24 * time.Hour)
	k.configs["c.example.com"].TimeZone = "Europe/Copenhagen"
	k.configs["c.example.com"].Jobs = append(k.configs["c.example.com"].Jobs, JobInfo{Name: "restore"})
	k.configs["c.example.com"].Jobs[1].RemoteWindow = "22:00-01:00"
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, cph)
	warn := func(scs ...Schedule) string {
		return strings.Join(k.warnings(scs, cph, "Europe/Copenhagen", now), "\n")
	}

	// 05:30 in Copenhagen is 04:30 UTC, in a's window; b may run once a week, once in 24 hours being too soon for its limit.
	if w := warn(Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb"}, At: "05:30", Days: []string{"tue"}}); w != "" {
		t.Errorf("warned:\n%s", w)
	}
	w := warn(Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com", "d.example.com"}, At: "06:30"})
	for _, want := range []string{
		"schedule lb: a.example.com refuses patch at 06:30: its remote_limit lets the Upkeep server start it only in 01:00-05:00, " +
			"by the machine's clock, 05:30 in Etc/UTC",
		"schedule lb: b.example.com lets the Upkeep server start patch no sooner than 24h0m0s after its last run began, and the " +
			"schedule starts it every 24h0m0s, so it will refuse some of them",
		"schedule lb: d.example.com has not said what jobs it has yet",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("no %q in:\n%s", want, w)
		}
	}
	if strings.Contains(w, "c.example.com") {
		t.Errorf("warned of c:\n%s", w)
	}

	// A window that crosses midnight, inside the agent's and past it; a job that only root starts; one that is not there.
	if w := warn(Schedule{Name: "b", Job: "backup", Targets: []string{"c.example.com"}, Window: "23:00-01:00"}); w != "" {
		t.Errorf("warned:\n%s", w)
	}
	w = warn(
		Schedule{Name: "b", Job: "backup", Targets: []string{"c.example.com"}, Window: "23:00-01:30"},
		Schedule{Name: "r", Job: "restore", Targets: []string{"c.example.com", "a.example.com", "b.example.com"}, At: "03:00"},
		Schedule{Name: "b2", Job: "backup", Targets: []string{"c.example.com"}, At: "22:30", Days: []string{"sat"}},
	)
	for _, want := range []string{
		"schedule b: c.example.com refuses backup at 23:00-01:30: its remote_limit lets the Upkeep server start it only in 22:00-01:00, " +
			"by the machine's clock\n",
		"schedule r: c.example.com lets only root on the machine start restore (remote: false), and will refuse it",
		"schedule r: a.example.com, b.example.com have no job restore, and will refuse it",
		"schedule b: c.example.com is in schedule b2 too, of the same job",
		"schedule b2: c.example.com is in schedule b too, of the same job",
	} {
		if !strings.Contains(w+"\n", want) {
			t.Errorf("no %q in:\n%s", want, w)
		}
	}

	// A start in the minute that a remote_limit opens, by the agent's clock: 02:00 in Copenhagen is 01:00 UTC for a, and
	// 22:00 for c. A minute later, or a window that opens before it, is no warning.
	w = warn(Schedule{Name: "lb", Job: "patch", Targets: []string{"a.example.com"}, Window: "02:00-04:00"},
		Schedule{Name: "b", Job: "backup", Targets: []string{"c.example.com"}, At: "22:00"})
	for _, want := range []string{
		"schedule lb: a.example.com may refuse patch at 02:00-04:00: its remote_limit opens at 01:00 by the machine's clock in " +
			"Etc/UTC, as the schedule starts, and a clock a moment behind the Upkeep server's is not there yet; start it a minute or more later",
		"schedule b: c.example.com may refuse backup at 22:00: its remote_limit opens at 22:00 by the machine's clock, as",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("no %q in:\n%s", want, w)
		}
	}
	if w := warn(Schedule{Name: "lb", Job: "patch", Targets: []string{"a.example.com"}, Window: "02:01-04:00"},
		Schedule{Name: "b", Job: "backup", Targets: []string{"c.example.com"}, At: "22:30"}); w != "" {
		t.Errorf("warned:\n%s", w)
	}
}

func TestGapAndCovers(t *testing.T) {
	for days, want := range map[string]time.Duration{"": 24 * time.Hour, "tue": 7 * 24 * time.Hour, "mon,thu": 3 * 24 * time.Hour,
		"sun,sat": 24 * time.Hour, "mon,fri": 3 * 24 * time.Hour} {
		sc := Schedule{}
		if days != "" {
			sc.Days = strings.Split(days, ",")
		}
		if got := sc.gap(); got != want {
			t.Errorf("%s: %s, not %s", days, got, want)
		}
	}
	for _, c := range []struct {
		window    string
		m, length int
		want      bool
	}{
		{"01:00-05:00", 60, 1, true}, {"01:00-05:00", 299, 1, true}, {"01:00-05:00", 300, 1, false}, {"01:00-05:00", 59, 1, false},
		{"22:00-06:00", 23 * 60, 120, true}, {"22:00-06:00", 21 * 60, 120, false}, {"22:00-06:00", 5 * 60, 60, true},
		{"22:00-06:00", 5 * 60, 61, false}, {"04:00-02:00", 60, 240, false}, {"04:00-02:00", 23 * 60, 180, true},
	} {
		if got := covers(c.window, c.m, c.length); got != c.want {
			t.Errorf("covers(%s, %d, %d) = %v", c.window, c.m, c.length, got)
		}
	}
}

// A group is its members only when each says itself that it is in it, with the same members: one agent's word counts for
// no other.
func TestMembersAgree(t *testing.T) {
	k := lab()
	k.configs["d.example.com"] = &AgentConfig{Group: "web", Members: []string{"d.example.com", "a.example.com"}}
	if _, why := k.members("web"); why != "d.example.com says that a.example.com is in group web, and a.example.com says that "+
		"it is in group lb" {
		t.Errorf("web: %q", why)
	}
	k.configs["d.example.com"] = &AgentConfig{Group: "web", Members: []string{"d.example.com", "e.example.com"}}
	k.said = map[string]string{"e.example.com": "its version, v0.9, does not say what its config is"}
	was := k.listed
	k.listed = func(a string) bool { return a == "e.example.com" || was(a) }
	if _, why := k.members("web"); why != "group web has e.example.com, and the Upkeep server has nothing of its config: its version, "+
		"v0.9, does not say what its config is" {
		t.Errorf("web: %q", why)
	}
	if _, problems := k.check([]Schedule{{Name: "web", Job: "patch", Targets: []string{"group:web"}, At: "02:00"}}); len(problems) != 1 ||
		!strings.Contains(problems[0], "targets has group web, and group web has e.example.com") {
		t.Errorf("problems: %q", problems)
	}
	if m, why := k.members("lb"); why != "" || len(m) != 2 {
		t.Errorf("lb: %v %q", m, why)
	}
}
