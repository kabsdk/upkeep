package server

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schedule is one of the schedules, as the document has it (decision 44). Days are mon to sun, none meaning every day,
// in the Upkeep server's time zone. It starts at an exact time, or in a window, in which no agent starts after its end.
type Schedule struct {
	Name          string   `json:"name"`
	Job           string   `json:"job"`
	Targets       []string `json:"targets"`           // agents by name, and groups as group:NAME, in their order
	Days          []string `json:"days,omitempty"`    // mon, tue, wed, thu, fri, sat, sun
	At            string   `json:"at,omitempty"`      // HH:MM
	Window        string   `json:"window,omitempty"`  // HH:MM-HH:MM, which may cross midnight
	AtOnce        int      `json:"at_once,omitempty"` // how many agents run at once; 1 if left out
	Wait          string   `json:"wait,omitempty"`    // from one agent's end to the next one's start, such as 10m
	StopOnFailure *bool    `json:"stop_on_failure,omitempty"`
}

// Document is all the schedules, with the revision that the last change made. A change names the revision that it was
// made from, and is refused if the schedules have changed since.
type Document struct {
	Revision  int64      `json:"revision"`
	Schedules []Schedule `json:"schedules"`
	Freezes   []Freeze   `json:"freezes,omitzero"` // nil if whoever made the document does not know of them
}

// Change is one revision of the document: who made it, when, why, and what it changed, a line each.
type Change struct {
	Revision int64    `json:"revision"`
	At       int64    `json:"at"` // Unix milliseconds
	By       string   `json:"by"`
	Reason   string   `json:"reason"`
	What     []string `json:"what"`
}

func (c Change) place() place { return place{at: c.At, of: inChanges, id: c.Revision} }

// What the document may hold.
const (
	maxSchedules = 500
	maxTargets   = 500
	maxProblems  = 20 // that a change is told of at once
	maxAtOnce    = 100
	maxWait      = 24 * time.Hour
	groupPrefix  = "group:"
)

var (
	scheduleName = jobName
	clock        = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	weekdays     = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"} // as time.Weekday counts them
)

// known is what checking a document needs to know: which agents the server has, what each last said of its config, and
// why the server has nothing of an agent's config, when it knows.
type known struct {
	listed  func(agent string) bool
	configs map[string]*AgentConfig
	said    map[string]string
	// Who is quarantined: what such an agent last said of its group counts for nobody (decision 51).
	quarantined map[string]bool
}

// members are group g's members, in their order, or why the server cannot tell. Each member has to say itself that it is
// in the group, with the same members as every other agent whose word on it counts: no agent's word counts for another. One that is
// quarantined says nothing: it is in the group if the others name it, and its turn is skipped.
func (w known) members(g string) ([]string, string) {
	var members []string
	var first string // the agent whose list the others are held to
	in, _ := w.claims(g)
	for _, a := range in {
		c := w.configs[a]
		switch {
		case members == nil:
			members, first = c.Members, a
		case !slices.Equal(c.Members, members):
			return nil, fmt.Sprintf("the members of group %s do not agree on who is in it: %s says %s, and %s says %s", g, first,
				strings.Join(members, ", "), a, strings.Join(c.Members, ", "))
		}
	}
	if members == nil {
		return nil, fmt.Sprintf("no agent has said that it is in group %s", g)
	}
	for _, m := range members {
		switch c := w.configs[m]; {
		case w.quarantined[m]:
		case c == nil && !w.listed(m):
			return nil, fmt.Sprintf("group %s has %s, which is not in the Upkeep server's list of machines", g, m)
		case c == nil:
			return nil, fmt.Sprintf("group %s has %s, and the Upkeep server has nothing of its config%s", g, m, w.why(m))
		case c.Group != g:
			return nil, fmt.Sprintf("%s says that %s is in group %s, and %s says that it is in %s", first, m, g, m,
				pick(c.Group == "", "no group", "group "+c.Group))
		}
	}
	return members, ""
}

// claims are the agents that say they are in group g, by name: those whose word on it counts, and those outside it, as none of the
// others that say so names them. So one agent holds up no group that it is not in (decision 44). If nobody names another one, the server
// cannot tell who is outside, and all count.
func (w known) claims(g string) (in, outside []string) {
	var all []string
	named := map[string]bool{} // by another agent than itself
	for _, a := range slices.Sorted(maps.Keys(w.configs)) {
		if c := w.configs[a]; c != nil && c.Group == g && !w.quarantined[a] {
			all = append(all, a)
			for _, m := range c.Members {
				named[m] = named[m] || m != a
			}
		}
	}
	for _, a := range all {
		if named[a] {
			in = append(in, a)
		} else {
			outside = append(outside, a)
		}
	}
	if len(in) == 0 {
		return all, nil
	}
	return in, outside
}

// why is why the server has nothing of an agent's config, after a colon, or nothing if it does not know.
func (w known) why(agent string) string {
	if why := w.said[agent]; why != "" {
		return ": " + why
	}
	return ""
}

// agents are the schedule's agents now, in their order, each once, and what cannot be said of its targets.
func (w known) agents(sc Schedule) (agents []string, notes []string) {
	agents, _, notes = w.turns(sc)
	return agents, notes
}

// turns are the schedule's agents, as agents has them, with the group of each that is in one: no two of a group have their turn at once.
// An agent has the group of the target that it came from, whatever it says itself, as one that is quarantined may have said
// nothing. One that is named by itself has the group in which it counts.
func (w known) turns(sc Schedule) (agents []string, group map[string]string, notes []string) {
	group = map[string]string{}
	seen := map[string]bool{}
	for _, t := range sc.Targets {
		list := []string{t}
		if g, ok := strings.CutPrefix(t, groupPrefix); ok {
			var why string
			if list, why = w.members(g); why != "" {
				notes = append(notes, why)
			}
			for _, a := range list {
				group[a] = cmpOr(group[a], g)
			}
		}
		for _, a := range list {
			if !seen[a] {
				seen[a] = true
				agents = append(agents, a)
			}
		}
	}
	counts := w.counts()
	for _, a := range agents {
		if g := cmpOr(group[a], counts[a]); g != "" {
			group[a] = g
		}
	}
	return agents, group, notes
}

// counts is the group of each agent that is in one: the one that it says it is in, if its word on that counts, or else one that an
// agent whose word counts names it in, if the server has nothing of its own word, or it is quarantined. Members that do not agree are in the group all the same: they may be the same machines.
func (w known) counts() map[string]string {
	groups := map[string]bool{}
	for a, c := range w.configs {
		if c != nil && c.Group != "" && !w.quarantined[a] {
			groups[c.Group] = true
		}
	}
	says, named := map[string]string{}, map[string]string{}
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		in, _ := w.claims(g)
		for _, a := range in {
			says[a] = g
			for _, m := range w.configs[a].Members {
				named[m] = cmpOr(named[m], g)
			}
		}
	}
	// What another says of an agent whose own config the server has counts for nothing: any agent could put any other in its group, and so keep
	// it waiting.
	for m, g := range named {
		if says[m] == "" && (w.quarantined[m] || w.configs[m] == nil) {
			says[m] = g
		}
	}
	return says
}

// check says what is wrong with the schedules that a change would make, each problem at its schedule, and fills in what
// was left out: at_once, and stop_on_failure, which is on if the job needs the lease on any of the schedule's agents, or
// if one has not said what its jobs are (decision 23).
func (w known) check(in []Schedule) ([]Schedule, []string) {
	var problems []string
	say := func(i int, sc Schedule, format string, a ...any) {
		where := fmt.Sprintf("schedule %d", i+1)
		if sc.Name != "" {
			where += " (" + short(sc.Name) + ")"
		}
		problems = append(problems, where+": "+fmt.Sprintf(format, a...))
	}
	if len(in) > maxSchedules {
		return nil, []string{fmt.Sprintf("%d schedules, and the Upkeep server keeps at most %d", len(in), maxSchedules)}
	}
	out := make([]Schedule, 0, len(in))
	names := map[string]bool{}
	for i, sc := range in {
		if len(problems) >= maxProblems {
			return nil, append(problems[:maxProblems:maxProblems], "there may be more: put these right first")
		}
		if names[sc.Name] && scheduleName.MatchString(sc.Name) {
			say(i, sc, "another schedule has the name %s", sc.Name)
		}
		names[sc.Name] = true
		wrong := sc.form(maxProblems-len(problems), func(t string) string {
			if g, ok := strings.CutPrefix(t, groupPrefix); ok {
				if _, why := w.members(g); why != "" {
					return fmt.Sprintf("targets has group %s, and %s", g, why)
				}
			} else if !w.listed(t) {
				return fmt.Sprintf("targets has %s, which is not in the Upkeep server's list of machines; a group is group:NAME", short(t))
			}
			return ""
		})
		for _, p := range wrong {
			say(i, sc, "%s", p)
		}
		if sc.tooMany() {
			continue
		}
		sc.Targets, sc.Days = slices.Clone(sc.Targets), slices.Clone(sc.Days)
		if sc.AtOnce == 0 {
			sc.AtOnce = 1
		}
		if sc.StopOnFailure == nil {
			stop := false
			agents, _ := w.agents(sc)
			for _, a := range agents {
				c := w.configs[a]
				stop = stop || c == nil || c.job(sc.Job) != nil && c.job(sc.Job).Lease
			}
			sc.StopOnFailure = &stop
		}
		out = append(out, sc)
	}
	return out, problems
}

// tooMany says whether the schedule has more targets or days than one may have.
func (sc Schedule) tooMany() bool {
	return len(sc.Targets) > maxTargets || len(sc.Days) > len(weekdays)
}

// form says what is wrong with a schedule by itself, whatever the agents are, and stops looking at targets after most problems.
// target, if there is one, says what is wrong with a target of a good form, or "".
func (sc Schedule) form(most int, target func(string) string) (wrong []string) {
	say := func(format string, a ...any) { wrong = append(wrong, fmt.Sprintf(format, a...)) }
	if sc.tooMany() {
		say("it has %d targets and %d days, and may have at most %d and %d", len(sc.Targets), len(sc.Days), maxTargets, len(weekdays))
		return wrong
	}
	if !scheduleName.MatchString(sc.Name) {
		say("name %q is not one: a lower-case letter, then up to 62 lower-case letters, digits and hyphens", short(sc.Name))
	}
	if !jobName.MatchString(sc.Job) {
		say("job %q is not a job's name, such as patch", short(sc.Job))
	}
	if len(sc.Targets) == 0 {
		say("targets has to list from 1 to %d agents and groups", maxTargets)
	}
	seen := map[string]bool{}
	for _, t := range sc.Targets {
		if len(wrong) >= most {
			break
		}
		if seen[t] {
			say("targets has %s twice", short(t))
		}
		seen[t] = true
		if g, ok := strings.CutPrefix(t, groupPrefix); ok && !groupName.MatchString(g) {
			say("targets has %q, which is not a group's name", short(t))
		} else if target != nil {
			if why := target(t); why != "" {
				say("%s", why)
			}
		}
	}
	days := map[string]bool{}
	for _, d := range sc.Days {
		if !slices.Contains(weekdays, d) || days[d] {
			say("days has %q: each day once, as mon, tue, wed, thu, fri, sat or sun", short(d))
		}
		days[d] = true
	}
	switch {
	case (sc.At == "") == (sc.Window == ""):
		say("it needs either at, an exact time such as 02:00, or window, such as 01:00-05:00")
	case sc.At != "" && !clock.MatchString(sc.At):
		say("at is %q, and has to be a time of day such as 02:00", short(sc.At))
	case sc.Window != "" && !timeWindow.MatchString(sc.Window):
		say("window is %q, and has to be two times of day such as 01:00-05:00", short(sc.Window))
	case sc.Window != "" && sc.Window[:5] == sc.Window[6:]:
		say("window %s starts when it ends", sc.Window)
	}
	if sc.AtOnce < 0 || sc.AtOnce > maxAtOnce {
		say("at_once is %d, and has to be from 1 to %d", sc.AtOnce, maxAtOnce)
	}
	if sc.Wait != "" {
		d, err := time.ParseDuration(sc.Wait)
		if err != nil || d < 0 || d > maxWait {
			say("wait is %q, and has to be a duration of at most %s, such as 10m", short(sc.Wait), maxWait)
		}
	}
	return wrong
}

// wait is the schedule's wait between two agents.
func (sc Schedule) wait() time.Duration {
	d, _ := time.ParseDuration(sc.Wait)
	return d
}

// open is how long the schedule's window is, or 0 without one.
func (sc Schedule) open() time.Duration {
	if sc.Window == "" {
		return 0
	}
	from, _ := time.Parse("15:04", sc.Window[:5])
	to, _ := time.Parse("15:04", sc.Window[6:])
	return (to.Sub(from) + 24*time.Hour) % (24 * time.Hour)
}

// on says whether the schedule runs on a day.
func (sc Schedule) on(d time.Weekday) bool {
	return len(sc.Days) == 0 || slices.Contains(sc.Days, weekdays[d])
}

// next is the schedule's first start after t, in loc, and for a window when it closes. A time that a day does not have, as
// when the clocks go forward, is the end of the gap, so a window inside it is empty; a time that a day has twice is taken once.
func (sc Schedule) next(t time.Time, loc *time.Location) (start, until time.Time) {
	from, to := sc.At, ""
	if sc.Window != "" {
		from, to = sc.Window[:5], sc.Window[6:]
	}
	t = t.In(loc)
	y, m, d := t.Date()
	for i := -1; i <= 8; i++ {
		day := time.Date(y, m, d+i, 12, 0, 0, 0, loc)
		if !sc.on(day.Weekday()) {
			continue
		}
		start = at(day, from)
		if !start.After(t) {
			continue
		}
		if to != "" {
			until = at(day, to)
			if to <= from {
				until = at(day.AddDate(0, 0, 1), to)
			}
		}
		return start, until
	}
	return time.Time{}, time.Time{} // no day: check refuses that
}

// last is the schedule's latest start at or before t, in loc, and for a window when it closes, or nothing if it has
// none within the week before, which only a schedule without a day does not.
func (sc Schedule) last(t time.Time, loc *time.Location) (start, until time.Time) {
	from := sc.At
	if sc.Window != "" {
		from = sc.Window[:5]
	}
	t = t.In(loc)
	y, m, d := t.Date()
	for i := 0; i >= -7; i-- {
		day := time.Date(y, m, d+i, 12, 0, 0, 0, loc)
		if !sc.on(day.Weekday()) {
			continue
		}
		if start, until = sc.next(at(day, from).Add(-time.Second), loc); !start.After(t) {
			return start, until
		}
	}
	return time.Time{}, time.Time{}
}

// at is the time of day hh:mm on day's date, or the end of the gap that the clocks jump over, if it lies in that.
func at(day time.Time, hhmm string) time.Time {
	h, _ := strconv.Atoi(hhmm[:2])
	m, _ := strconv.Atoi(hhmm[3:])
	y, mo, d := day.Date()
	t := time.Date(y, mo, d, h, m, 0, 0, day.Location())
	was := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute
	is := time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
	switch from, to := t.ZoneBounds(); { // Go goes by the zone before the gap or the one after it, and does not say which
	case is == was:
		return t
	case t.Day() == d && is > was || t.Day() != d && t.After(day): // it is after the gap
		return from
	default:
		return to
	}
}

// stops says whether a failure stops the schedule's run and blocks it. check fills the switch in; one that is not there, in
// what the store kept, stops it.
func (sc Schedule) stops() bool { return sc.StopOnFailure == nil || *sc.StopOnFailure }

// changes says what a change from old to new does, a line each, in the order of the new document, then what it removes.
func changes(old, new []Schedule) []string {
	var what []string
	was := map[string]Schedule{}
	for _, sc := range old {
		was[sc.Name] = sc
	}
	for _, sc := range new {
		o, ok := was[sc.Name]
		if !ok {
			what = append(what, "added "+sc.Name+": "+describe(sc))
			continue
		}
		delete(was, sc.Name)
		var parts []string
		field := func(name, a, b string) {
			if a != b {
				parts = append(parts, fmt.Sprintf("%s %s → %s", name, cmpOr(a, "none"), cmpOr(b, "none")))
			}
		}
		field("job", o.Job, sc.Job)
		field("targets", strings.Join(o.Targets, ", "), strings.Join(sc.Targets, ", "))
		field("days", days(o), days(sc))
		field("at", o.At, sc.At)
		field("window", o.Window, sc.Window)
		field("at_once", strconv.Itoa(o.AtOnce), strconv.Itoa(sc.AtOnce))
		field("wait", o.Wait, sc.Wait)
		field("stop_on_failure", strconv.FormatBool(o.stops()), strconv.FormatBool(sc.stops()))
		if len(parts) > 0 {
			what = append(what, "changed "+sc.Name+": "+strings.Join(parts, "; "))
		}
	}
	for _, sc := range old {
		if _, gone := was[sc.Name]; gone {
			what = append(what, "removed "+sc.Name)
		}
	}
	return what
}

// describe is a schedule in a few words: patch on group:lbint, every day at 02:01.
func describe(sc Schedule) string {
	when := "at " + sc.At
	if sc.Window != "" {
		when = "in " + sc.Window
	}
	s := fmt.Sprintf("%s on %s, %s %s", sc.Job, strings.Join(sc.Targets, ", "), days(sc), when)
	if sc.AtOnce > 1 {
		s += fmt.Sprintf(", %d at once", sc.AtOnce)
	}
	if sc.Wait != "" {
		s += ", waiting " + sc.Wait + " between two"
	}
	if !sc.stops() {
		s += ", continues if an agent fails"
	}
	return s
}

func days(sc Schedule) string {
	if len(sc.Days) == 0 {
		return "every day"
	}
	return strings.Join(sc.Days, ", ")
}

// pick is a if cond holds, else b.
func pick(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func cmpOr(s, or string) string {
	if s == "" {
		return or
	}
	return s
}

// warnings says what in the schedules will likely not go as meant, by what the agents last said of their configs, a line
// each. It changes nothing: a config can change after the schedule is saved, and each agent decides at its turn. loc and
// zone are the server's time zone.
func (w known) warnings(scs []Schedule, loc *time.Location, zone string, now time.Time) []string {
	var out []string
	byJob := map[string]map[string][]string{}     // job → agent → the schedules that have it
	zones := map[string]*time.Location{zone: loc} // each read once: a zone is a file on the disk
	in := func(tz string) *time.Location {
		if l, ok := zones[tz]; ok {
			return l
		}
		l, err := time.LoadLocation(tz)
		if err != nil {
			l = nil // the server cannot tell what the agent's clock says
		}
		zones[tz] = l
		return l
	}
	for _, sc := range scs {
		agents, notes := w.agents(sc)
		say := func(format string, a ...any) { out = append(out, "schedule "+sc.Name+": "+fmt.Sprintf(format, a...)) }
		for _, n := range notes {
			say("%s, so its run skips the group", n)
		}
		for _, t := range sc.Targets {
			if g, ok := strings.CutPrefix(t, groupPrefix); ok {
				if _, outside := w.claims(g); len(outside) > 0 {
					say("%s %s in group %s, and none of its members names %s, so the schedule leaves %[4]s out", strings.Join(outside, ", "),
						pick(len(outside) == 1, "says that it is", "say that they are"), g, pick(len(outside) == 1, "it", "them"))
				}
			}
		}
		var silent, without, local []string
		start, until := sc.next(now, loc)
		for _, a := range agents {
			if byJob[sc.Job] == nil {
				byJob[sc.Job] = map[string][]string{}
			}
			byJob[sc.Job][a] = append(byJob[sc.Job][a], sc.Name)
			c := w.configs[a]
			j := c.job(sc.Job)
			switch {
			case !w.listed(a):
				continue // the run says so; check refuses it as a target
			case c == nil && w.said[a] != "":
				say("the Upkeep server has nothing of %s's config: %s", a, w.said[a])
				continue
			case c == nil:
				silent = append(silent, a)
				continue
			case j == nil:
				without = append(without, a)
				continue
			case !j.Remote:
				local = append(local, a)
				continue
			}
			if j.RemoteWindow != "" && !start.IsZero() {
				if why := outsideWindow(j.RemoteWindow, c.TimeZone, in(c.TimeZone), start, until, loc); why != "" {
					say("%s refuses %s at %s: %s", a, sc.Job, sc.when(), why)
				} else if opensAt(j.RemoteWindow, c.TimeZone, in(c.TimeZone), start) {
					there := ""
					if in(c.TimeZone) != loc {
						there = " in " + c.TimeZone
					}
					say("%s may refuse %s at %s: its remote_limit opens at %s by the machine's clock%s, as the schedule starts, "+
						"and a clock a moment behind the Upkeep server's is not there yet; start it a minute or more later", a, sc.Job,
						sc.when(), j.RemoteWindow[:5], there)
				}
			}
			// The next start of an exact time may come a moment sooner after the last one than the time between them.
			mi, gap, span := time.Duration(j.RemoteMinInterval), sc.gap(), sc.span(start, until)
			if mi > 0 && (mi > gap-span || span == 0 && mi >= gap) {
				say("%s lets the Upkeep server start %s no sooner than %s after its last run began, and the schedule starts it every "+
					"%s%s, so it will refuse some of them", a, sc.Job, mi, gap, sc.within())
			}
		}
		if len(silent) > 0 {
			say("%s %s said what jobs %s yet, as %s connected to this Upkeep server", strings.Join(silent, ", "),
				pick(len(silent) == 1, "has not", "have not"), pick(len(silent) == 1, "it has", "they have"),
				pick(len(silent) == 1, "it has not", "they have not"))
		}
		if len(without) > 0 {
			say("%s %s no job %s, and will refuse it", strings.Join(without, ", "), pick(len(without) == 1, "has", "have"), sc.Job)
		}
		if len(local) > 0 {
			say("%s %s only root on the machine start %s (remote: false), and will refuse it", strings.Join(local, ", "),
				pick(len(local) == 1, "lets", "let"), sc.Job)
		}
	}
	for _, sc := range scs {
		agents, _ := w.agents(sc)
		var twice []string
		others := map[string]bool{}
		for _, a := range agents {
			if names := byJob[sc.Job][a]; len(names) > 1 {
				twice = append(twice, a)
				for _, n := range names {
					if n != sc.Name {
						others[n] = true
					}
				}
			}
		}
		if len(twice) > 0 {
			out = append(out, fmt.Sprintf("schedule %s: %s %s in schedule %s too, of the same job", sc.Name, strings.Join(twice, ", "),
				pick(len(twice) == 1, "is", "are"), strings.Join(slices.Sorted(maps.Keys(others)), ", ")))
		}
	}
	return out
}

// sameTimes says whether both start at the same times on the same days.
func (sc Schedule) sameTimes(o Schedule) bool {
	return sc.At == o.At && sc.Window == o.Window && slices.Equal(sc.Days, o.Days)
}

// when is the schedule's time, as at or as its window.
func (sc Schedule) when() string { return pick(sc.Window == "", sc.At, sc.Window) }

func (sc Schedule) within() string {
	return pick(sc.Window == "", "", ", within a window of "+sc.Window)
}

// gap is the shortest time between two of the schedule's starts.
func (sc Schedule) gap() time.Duration {
	if len(sc.Days) == 0 {
		return 24 * time.Hour
	}
	var on []int
	for i, d := range weekdays {
		if slices.Contains(sc.Days, d) {
			on = append(on, i)
		}
	}
	gap := 7
	for i, d := range on {
		next := on[(i+1)%len(on)]
		if next <= d {
			next += 7
		}
		gap = min(gap, next-d)
	}
	return time.Duration(gap) * 24 * time.Hour
}

// span is how long the agents of a run may start for: its window, or nothing for an exact time.
func (sc Schedule) span(start, until time.Time) time.Duration {
	if until.IsZero() {
		return 0
	}
	return until.Sub(start)
}

// outsideWindow says why an agent with this remote window, in its time zone tz, which is at, refuses a turn that starts
// at start, or until until, or nothing if it does not, or if the server cannot tell, as it does not know that zone. loc is
// the server's.
func outsideWindow(rw, tz string, at *time.Location, start, until time.Time, loc *time.Location) string {
	if tz == "" || at == nil {
		return ""
	}
	if until.IsZero() {
		until = start.Add(time.Minute)
	}
	inside := true
	for t := start.In(at); inside && t.Before(until); { // piece by piece, as the agent's clock may go forward or back in between
		end := until
		if _, change := t.ZoneBounds(); !change.IsZero() && change.Before(until) {
			end = change.In(at)
		}
		inside = covers(rw, t.Hour()*60+t.Minute(), int(end.Sub(t)/time.Minute))
		t = end.In(at)
	}
	if inside {
		return ""
	}
	there := ""
	if at != loc {
		there = fmt.Sprintf(", %s in %s", start.In(at).Format("15:04"), tz)
	}
	return fmt.Sprintf("its remote_limit lets the Upkeep server start it only in %s, by the machine's clock%s", rw, there)
}

// opensAt says whether an agent's remote window, in its time zone tz, which is at, opens in the very minute that a turn
// starts. The server starts on the second, and the agent goes by the minute on its own clock: if that is a moment behind,
// it is still the minute before, and the agent refuses. False if the server cannot tell, as it does not know that zone.
func opensAt(rw, tz string, at *time.Location, start time.Time) bool {
	if tz == "" || at == nil {
		return false
	}
	t := start.In(at).Add(-time.Minute)
	return !covers(rw, t.Hour()*60+t.Minute(), 1)
}

// covers says whether a window such as 22:00-06:00 has each minute from m, minutes into the day, for length minutes.
func covers(window string, m, length int) bool {
	f, t := minute(window[:5]), minute(window[6:])
	have := [][2]int{{f, t}}
	if t <= f {
		have = [][2]int{{f, 24 * 60}, {0, t}}
	}
	want := [][2]int{{m, m + length}}
	if m+length > 24*60 {
		want = [][2]int{{m, 24 * 60}, {0, m + length - 24*60}}
	}
	for _, x := range want {
		if !slices.ContainsFunc(have, func(h [2]int) bool { return h[0] <= x[0] && x[1] <= h[1] }) {
			return false
		}
	}
	return true
}

func minute(hhmm string) int {
	h, _ := strconv.Atoi(hhmm[:2])
	m, _ := strconv.Atoi(hhmm[3:])
	return h*60 + m
}
