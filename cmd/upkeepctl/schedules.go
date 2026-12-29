package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/text"
)

// schedules lists the schedules: each one's job and time, when it starts next, and whether it is paused, blocked or
// running now.
func (c *client) schedules(stdout io.Writer) error {
	var r struct {
		Revision  int64
		TimeZone  string `json:"time_zone"`
		Schedules []server.Schedule
		Freezes   []server.Freeze
		Status    []server.ScheduleStatus
		Warnings  []string
	}
	if err := c.get("/api/v1/schedules", &r); err != nil {
		return err
	}
	loc := zoneOf(r.TimeZone, stdout)
	on := func(ms int64) string { return time.UnixMilli(ms).In(loc).Format("Mon 2006-01-02 15:04") }
	fmt.Fprintf(stdout, "revision %d, times in %s\n", r.Revision, r.TimeZone)
	for _, f := range r.Freezes {
		fmt.Fprintf(stdout, "a freeze %s, on which no schedule starts anything by itself: %s\n", f, f.Reason)
	}
	for i, sc := range r.Schedules {
		when := "at " + sc.At
		if sc.Window != "" {
			when = "in " + sc.Window
		}
		days := "every day"
		if len(sc.Days) > 0 {
			days = strings.Join(sc.Days, ",")
		}
		var now []string
		if i < len(r.Status) {
			st := r.Status[i]
			if st.Going != 0 {
				now = append(now, fmt.Sprintf("schedule %s #%d goes on", sc.Name, st.Going))
			}
			if p := st.Paused; p != nil {
				until := ""
				if p.Until != 0 {
					until = " until " + on(p.Until)
				}
				now = append(now, fmt.Sprintf("paused by %s%s: %s", p.By, until, p.Reason))
			}
			if b := st.Blocked; b != nil {
				var why, agents []string
				for _, f := range b.Failed {
					agents = append(agents, f.Agent)
					why = append(why, f.Agent+": "+f.Why)
				}
				now = append(now, fmt.Sprintf("blocked since schedule %s #%d (%s), until %s succeeds on %s, or resume --anyway", sc.Name, b.Run,
					strings.Join(why, "; "), sc.Job, strings.Join(agents, ", ")))
			}
			if m := st.Missed; m != nil && m.Start > st.LastStart {
				if m.By != "" {
					now = append(now, fmt.Sprintf("did not make the run on %s that %s had asked for: %s", on(m.Start), m.By, m.Why))
				} else {
					now = append(now, fmt.Sprintf("did not start at %s: %s", on(m.Start), m.Why))
				}
			}
			if x := st.Skipped; x != nil {
				now = append(now, fmt.Sprintf("%s skipped, by %s: %s", on(x.Start), x.By, x.Reason))
			}
			if o := st.Once; o != nil {
				once := fmt.Sprintf("runs once on %s, for %s: %s", on(o.Start), o.By, o.Reason)
				if st.OnceOff != "" {
					what := "it"
					if st.OnceOff == "frozen" {
						what = "that day"
					}
					once = fmt.Sprintf("does not make the run on %s that %s asked for, as %s was %s after that", on(o.Start), o.By, what, st.OnceOff)
				}
				now = append(now, once)
			}
			if st.Next != 0 && (st.Paused == nil || st.Paused.Until != 0) && st.Blocked == nil {
				next := "next " + on(st.Next)
				if st.Frozen != nil {
					next += ", after a freeze"
				}
				now = append(now, next)
			}
		}
		fmt.Fprintf(stdout, "%-20s %-14s %-10s %-16s %s\n", sc.Name, sc.Job, days, when, strings.Join(now, "; "))
		fmt.Fprintf(stdout, "%-20s on %s\n", "", strings.Join(sc.Targets, ", "))
	}
	for _, st := range r.Status[min(len(r.Schedules), len(r.Status)):] {
		if st.Removed {
			fmt.Fprintf(stdout, "%-20[1]s removed; schedule %[1]s #%[2]d goes on, as upkeepctl schedule runs %[1]s shows\n", st.Name, st.Going)
		}
	}
	warn(stdout, r.Warnings)
	return nil
}

// zoneOf is the server's time zone, by its name, or this machine's if this one cannot load it, which it then says.
func zoneOf(name string, stdout io.Writer) *time.Location {
	if loc, err := time.LoadLocation(name); err == nil && name != "" {
		return loc
	}
	here, _ := time.Now().Zone()
	fmt.Fprintf(stdout, "the Upkeep server's time zone is %q, which this machine cannot load: times are shown in its own, %s\n", name, here)
	return time.Local
}

// warn writes the server's warnings of the schedules, if it has any.
func warn(stdout io.Writer, warnings []string) {
	if len(warnings) > 0 {
		fmt.Fprintln(stdout, "warnings:")
	}
	for _, w := range warnings {
		fmt.Fprintln(stdout, "  "+w)
	}
}

// getSchedules writes the document, as JSON to change and put back.
func (c *client) getSchedules(stdout io.Writer) error {
	var doc server.Document
	if err := c.get("/api/v1/schedules", &doc); err != nil {
		return err
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

// schedulesFile is the schedules as upkeepctl schedules get writes them.
type schedulesFile struct {
	Revision  *int64            `json:"revision"`
	Schedules []json.RawMessage `json:"schedules"`
	Freezes   []json.RawMessage `json:"freezes"` // nil in one of an older version: the server says whether that will do
}

// body is the document for the server, and with. Freezes are left out if the file does not have them, as an older server refuses what it does not know.
func (f schedulesFile) body(with map[string]any) io.Reader {
	with["schedules"] = f.Schedules
	if f.Freezes != nil {
		with["freezes"] = f.Freezes
	}
	b, _ := json.Marshal(with)
	return bytes.NewReader(b)
}

func readSchedules(file string) (doc schedulesFile, err error) {
	var data []byte
	if file == "-" {
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return doc, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return doc, fmt.Errorf("%s is not a schedules document, as upkeepctl schedules get writes it: %w", file, err)
	}
	if doc.Revision == nil || doc.Schedules == nil {
		return doc, fmt.Errorf("%s has no revision or no schedules: start from upkeepctl schedules get", file)
	}
	return doc, nil
}

// checkSchedules says what putting a file back would change, or what is wrong with it.
func (c *client) checkSchedules(file string, stdout io.Writer) error {
	doc, err := readSchedules(file)
	if err != nil {
		return err
	}
	var is struct{ Revision int64 }
	if err := c.get("/api/v1/schedules", &is); err != nil {
		return err
	}
	if is.Revision != *doc.Revision {
		return fmt.Errorf("%s is from revision %d, and the schedules are at %d now: somebody changed them, and it would be refused. Start again from "+
			"upkeepctl schedules get", file, *doc.Revision, is.Revision)
	}
	resp, err := c.do(http.MethodPost, "/api/v1/schedules/check", doc.body(map[string]any{}))
	if err := olderFor("freezes", "freezes", err); err != nil {
		return err
	}
	defer resp.Body.Close()
	var r server.Trial
	if err := decode(resp.Body, &r); err != nil {
		return err
	}
	if len(r.Problems) > 0 {
		return fmt.Errorf("it would be refused:\n  %s", strings.Join(r.Problems, "\n  "))
	}
	if len(r.What) == 0 {
		fmt.Fprintln(stdout, "it would change nothing")
	}
	for _, x := range r.What {
		fmt.Fprintln(stdout, " ", x)
	}
	warn(stdout, r.Warnings)
	return nil
}

// putSchedules puts back a document from a file, which names the revision it was made from, and says what changed.
func (c *client) putSchedules(file, why string, stdout io.Writer) error {
	if strings.TrimSpace(why) == "" {
		return errors.New("--reason is needed: every action says why, for the audit log")
	}
	doc, err := readSchedules(file)
	if err != nil {
		return err
	}
	resp, err := c.do(http.MethodPut, "/api/v1/schedules", doc.body(map[string]any{"revision": *doc.Revision, "reason": why}))
	if err := olderFor("freezes", "freezes", err); err != nil {
		return err
	}
	defer resp.Body.Close()
	var r struct {
		Revision int64
		What     []string
		Warnings []string
	}
	if err := decode(resp.Body, &r); err != nil {
		return err
	}
	if len(r.What) == 0 {
		fmt.Fprintf(stdout, "nothing changed: the schedules are still at revision %d\n", r.Revision)
	} else {
		fmt.Fprintf(stdout, "revision %d:\n", r.Revision)
	}
	for _, w := range r.What {
		fmt.Fprintln(stdout, "  "+w)
	}
	warn(stdout, r.Warnings)
	return nil
}

// changes writes who changed the schedules, when, why and what.
func (c *client) changes(which url.Values, stdout, stderr io.Writer) error {
	var r server.ChangesAnswer
	none := "there are no changes" + with(which)
	if _, err := time.Parse(time.DateOnly, which.Get("before")); err == nil { // a day by the server's clock, as the times below
		var now server.ServerAnswer
		if err := c.get("/api/v1/server", &now); err != nil {
			return err
		}
		from(which, zoneOf(now.TimeZone, io.Discard))
	}
	if err := c.get("/api/v1/schedules/changes?"+which.Encode(), &r); err != nil {
		return err
	}
	for _, ch := range r.Changes {
		if !isBefore(ch.At, which) {
			return errOlder
		}
	}
	defer goesOn(len(r.Changes), r.More, none, stderr)
	loc := zoneOf(r.TimeZone, stdout)
	for _, ch := range r.Changes {
		fmt.Fprintf(stdout, "revision %d, %s, by %s: %s\n", ch.Revision, time.UnixMilli(ch.At).In(loc).Format("2006-01-02 15:04"), ch.By,
			ch.Reason)
		for _, w := range ch.What {
			fmt.Fprintln(stdout, "  "+w)
		}
	}
	return nil
}

// schedRuns writes a schedule's runs, the latest first, each agent's turn below its run.
func (c *client) schedRuns(name string, which url.Values, stdout, stderr io.Writer) error {
	var r server.SchedRunsAnswer
	if err := c.get("/api/v1/schedules/"+url.PathEscape(name)+"/runs?"+which.Encode(), &r); err != nil {
		return err
	}
	for _, run := range r.Runs {
		if !isBefore(int64(run.N), which) {
			return errOlder
		}
	}
	defer goesOn(len(r.Runs), r.More, name+" has no runs"+with(which), stderr)
	loc := zoneOf(r.TimeZone, stdout)
	for _, run := range r.Runs {
		result := run.Result
		if result == "" {
			result = "goes on"
		}
		who := "at its time"
		if run.By != "" {
			asked := ""
			if run.Asked != 0 {
				asked = ", asked for on " + time.UnixMilli(run.Asked).In(loc).Format("2006-01-02 15:04")
			}
			if run.Frozen {
				asked += ", also in a freeze"
			}
			who = fmt.Sprintf("by %s%s: %s", run.By, asked, run.Reason)
		}
		fmt.Fprintf(stdout, "#%-5d %s  %-10s %s\n", run.N, time.UnixMilli(run.Started).In(loc).Format(time.DateTime), result, who)
		if run.Summary != "" {
			fmt.Fprintln(stdout, "       "+run.Summary)
		}
		for _, n := range run.Notes {
			fmt.Fprintln(stdout, "       "+n)
		}
		for _, t := range run.Agents {
			line := fmt.Sprintf("       %-40s %-14s %s", t.Agent, t.State, t.Run)
			if t.Note != "" {
				line += "  " + t.Note
			}
			fmt.Fprintln(stdout, strings.TrimRight(line, " "))
		}
	}
	return nil
}

// ahead gets what the schedules are about to do. A server that has no such path answers without saying what is wrong.
func (c *client) ahead(path string, v any) error {
	return tooOld(c.get(path, v), "say what the schedules are about to do")
}

// tooOld says that the server is too old to do something, if err is the answer of one that does not know the path.
func tooOld(err error, do string) error {
	if err != nil && err.Error() == "404 "+http.StatusText(http.StatusNotFound) {
		return fmt.Errorf("the Upkeep server is older than this upkeepctl and cannot %s: update the server", do)
	}
	return err
}

// schedNow writes what a run of the schedule would do now: how many agents would run it, then why which would not or may not, and who would.
func (c *client) schedNow(name string, stdout io.Writer) error {
	var r server.NowAnswer
	if err := c.ahead("/api/v1/schedules/"+url.PathEscape(name)+"/now", &r); err != nil {
		return err
	}
	if r.Going != 0 {
		fmt.Fprintf(stdout, "schedule %s #%d goes on: a start is refused until that has ended\n", name, r.Going)
		return nil
	}
	loc := zoneOf(r.TimeZone, stdout)
	fmt.Fprintf(stdout, "as it is now, schedule %s runs %s on %d of %d agents, %d at a time; each decides at its turn\n", name, r.Job, r.Runs, len(r.Agents), r.AtOnce)
	if r.Outside != "" {
		its := r.Window
		if r.Outside == "days" {
			its = strings.TrimSpace(strings.Join(r.Days, ",") + " " + r.Window)
		}
		fmt.Fprintf(stdout, "now is outside its %s, %s: a run that a person starts runs all the same\n", r.Outside, its)
	}
	switch r.Off {
	case "blocked":
		fmt.Fprintln(stdout, "the schedule is blocked, so nobody starts a run of it: upkeepctl schedules says by what")
	case "paused":
		fmt.Fprintln(stdout, "the schedule is paused: a run that a person starts needs --despite-pause")
	}
	if f := r.Frozen; f != nil && r.Off != "blocked" {
		fmt.Fprintf(stdout, "there is a freeze %s (%s): a run that a person starts needs --despite-freeze\n", f, f.Reason)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(stdout, "it leaves out a group: %s\n", n)
	}
	if slices.ContainsFunc(r.Agents, func(t server.NowTurn) bool { return t.Turn == "no lease" }) {
		fmt.Fprintln(stdout, "a run that gets no lease does its first steps, up to the one that needs it, and goes on if it comes within a minute")
	}
	last := map[string]int{"runs": 1} // the few that have a reason would get lost between the many
	slices.SortStableFunc(r.Agents, func(a, b server.NowTurn) int {
		return cmp.Or(last[a.Turn]-last[b.Turn], strings.Compare(a.Turn, b.Turn))
	})
	for _, t := range r.Agents {
		line := fmt.Sprintf("%-40s %-9s %s", t.Agent, t.Turn, t.Text)
		if t.From != 0 {
			line += ", until " + time.UnixMilli(t.From).In(loc).Format("Mon 2006-01-02 15:04")
		}
		fmt.Fprintln(stdout, strings.TrimRight(line, " "))
	}
	return nil
}

// coming writes the starts of the next days, and below each what is in its way.
func (c *client) coming(stdout io.Writer) error {
	var r server.ComingAnswer
	if err := c.ahead("/api/v1/schedules/coming", &r); err != nil {
		return err
	}
	loc := zoneOf(r.TimeZone, stdout)
	fmt.Fprintf(stdout, "the next %d days, times in %s\n", r.Days, r.TimeZone)
	at := func(t int64) string { return time.UnixMilli(t).In(loc).Format("Mon 2006-01-02 15:04") }
	list := func(names []string, more int) string {
		if more > 0 {
			names = append(slices.Clone(names), fmt.Sprintf("%d more", more))
		}
		return strings.Join(names, ", ")
	}
	for _, s := range r.Starts {
		takes := "how long it takes is not known"
		if s.Usually != 0 {
			takes = "usually takes " + (time.Duration(s.Usually) * time.Millisecond).Round(time.Second).String()
		}
		fmt.Fprintf(stdout, "%s  %-20s %-14s on %d agents, %s\n", at(s.At), s.Schedule, s.Job, s.Agents, takes)
		if s.By != "" {
			fmt.Fprintf(stdout, "  %s asked for this one\n", s.By)
		}
		switch s.Off {
		case "":
		case "skipped":
			fmt.Fprintln(stdout, "  starts nothing: somebody had the schedule skip it")
		case "frozen":
			fmt.Fprintln(stdout, "  starts nothing: it is in a freeze")
		default:
			fmt.Fprintf(stdout, "  starts nothing: the schedule is %s\n", s.Off)
		}
		ends := "its window closes"
		if s.Freeze {
			ends = "a freeze begins"
			fmt.Fprintf(stdout, "  a freeze begins %s: agents that wait then are skipped\n", at(s.Until))
		}
		if s.Late {
			fmt.Fprintf(stdout, "  it has taken up to %s, so the last agents may not get their turn before %s, %s\n", (time.Duration(s.Most) * time.Millisecond).Round(time.Second), ends, at(s.Until))
		}
		for _, o := range s.Overlaps {
			switch {
			case o.Schedule == s.Schedule && o.Run == 0:
				fmt.Fprintf(stdout, "  its run of %s usually still goes on then, and this start is missed as long as it does\n", at(o.At))
				continue
			case o.Schedule == s.Schedule:
				fmt.Fprintf(stdout, "  schedule %s #%d usually still goes on then, and this start is missed as long as it does\n", o.Schedule, o.Run)
				continue
			}
			when := "usually still goes on then"
			if o.Run != 0 {
				when = fmt.Sprintf("#%d goes on now, and usually still does then", o.Run)
			} else if o.At == s.At {
				when = "starts at the same time"
			}
			var on []string
			if len(o.Agents) > 0 {
				on = append(on, "also on "+list(o.Agents, o.MoreAgents)+", which refuses it while that runs there")
			}
			if len(o.Groups) > 0 {
				on = append(on, "on others of group "+list(o.Groups, o.MoreGroups)+": deferred while one of them has the lease")
			}
			fmt.Fprintf(stdout, "  schedule %s %s, %s\n", o.Schedule, when, strings.Join(on, "; and "))
		}
		if s.MoreOverlaps > 0 {
			fmt.Fprintf(stdout, "  and %d more overlaps\n", s.MoreOverlaps)
		}
	}
	if len(r.Starts) == 0 {
		fmt.Fprintln(stdout, "no schedule starts anything")
	}
	return nil
}

// inFreeze says to whoever started something which freeze it passes.
func inFreeze(f *server.Freeze, stdout io.Writer) {
	if f != nil {
		fmt.Fprintf(stdout, "it runs despite the freeze %s: %s\n", f, f.Reason)
	}
}

// olderFor says that the server is older than this upkeepctl if it does not know a field that this one sends, or a path.
func olderFor(what, field string, err error) error {
	if err != nil && (err.Error() == "404 "+http.StatusText(http.StatusNotFound) || strings.Contains(err.Error(), fmt.Sprintf("json: unknown field %q", field))) {
		return fmt.Errorf("the Upkeep server is older than this upkeepctl and does not know %s: update the server", what)
	}
	return err
}

// of is what the server says of one schedule now, and how to write a time by the server's clock.
func (c *client) of(name string) (server.ScheduleStatus, func(int64) string, error) {
	var r server.SchedulesAnswer
	if err := c.get("/api/v1/schedules", &r); err != nil {
		return server.ScheduleStatus{}, nil, err
	}
	loc := zoneOf(r.TimeZone, io.Discard)
	on := func(ms int64) string { return time.UnixMilli(ms).In(loc).Format("Mon 2006-01-02 15:04") }
	for _, st := range r.Status {
		if st.Name == name && !st.Removed {
			return st, on, nil
		}
	}
	return server.ScheduleStatus{}, on, fmt.Errorf("there is no schedule %s", name)
}

// schedRun starts a run of a schedule now, or has the server start it once at a time, or not do that after all.
func (c *client) schedRun(name, at, why string, undo bool, despite server.Despite, stdout io.Writer) error {
	path := "/api/v1/schedules/" + url.PathEscape(name) + "/run"
	var r server.StartedAnswer
	switch {
	case undo:
		st, on, err := c.of(name)
		if err != nil {
			return err
		}
		if st.Once == nil {
			return fmt.Errorf("nobody has asked for a run of schedule %s at a time of their own", name)
		}
		if err := c.postWith(path+"/undo", why, map[string]any{"start": st.Once.Start}, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "schedule %s does not make the run on %s any more that %s had asked for\n", name, on(st.Once.Start), st.Once.By)
	case at != "":
		if err := olderFor("--at", "at", c.postDespite(path, why, map[string]any{"at": at}, despite, &r)); err != nil {
			return fmt.Errorf("schedule %s does not start at %s: %w", name, at, err)
		}
		fmt.Fprintf(stdout, "schedule %s starts once at %s, by the Upkeep server's clock, whatever its days and window are; --undo takes that back\n", name, at)
	default:
		if err := c.postDespite(path, why, nil, despite, &r); err != nil {
			return fmt.Errorf("schedule %s did not start: %w", name, err)
		}
		fmt.Fprintf(stdout, "schedule %s #%d started; upkeepctl schedule runs %s shows it\n", name, r.Run, name)
	}
	inFreeze(r.Frozen, stdout)
	return nil
}

// schedSkip has a schedule skip its next start, or make it after all. The request names the start, so nobody skips another one than they were told.
func (c *client) schedSkip(name, why string, undo bool, stdout io.Writer) error {
	path := "/api/v1/schedules/" + url.PathEscape(name) + "/skip"
	st, on, err := c.of(name)
	if err != nil {
		return err
	}
	start := st.Next
	if undo {
		if st.Skipped == nil {
			return fmt.Errorf("schedule %s skips no start", name)
		}
		path, start = path+"/undo", st.Skipped.Start
	}
	if err := olderFor("schedule skip", "", c.postWith(path, why, map[string]any{"start": start}, nil)); err != nil {
		return err
	}
	if undo {
		fmt.Fprintf(stdout, "schedule %s does not skip its start on %s any more\n", name, on(start))
		return nil
	}
	then := ""
	if st, on, err := c.of(name); err == nil && st.Next != 0 {
		then = ", and starts next on " + on(st.Next)
	}
	fmt.Fprintf(stdout, "schedule %s skips its start on %s%s\n", name, on(start), then)
	return nil
}

// notMade is what schedule pause says of a run that somebody asked for, if the pause keeps that from being made.
func notMade(st server.ScheduleStatus, on func(int64) string) string {
	if st.Once == nil || st.OnceOff != "paused" {
		return ""
	}
	return fmt.Sprintf("; the run on %s that %s asked for is not made", on(st.Once.Start), st.Once.By)
}

func (c *client) schedPause(name, until, why string, stdout io.Writer) error {
	path := "/api/v1/schedules/" + url.PathEscape(name) + "/pause"
	if until == "" {
		if err := c.post(path, why, nil); err != nil {
			return err
		}
		not := ""
		if st, on, err := c.of(name); err == nil {
			not = notMade(st, on)
		}
		fmt.Fprintf(stdout, "paused schedule %s; a run that goes on finishes%s\n", name, not)
		return nil
	}
	if err := olderFor("--until", "until", c.postWith(path, why, map[string]any{"until": until}, nil)); err != nil {
		return err
	}
	then := ""
	if st, on, err := c.of(name); err == nil {
		then = notMade(st, on)
		if st.Next != 0 && st.Blocked == nil {
			then += "; by itself it starts next on " + on(st.Next)
		}
	}
	fmt.Fprintf(stdout, "paused schedule %s until %s, by the Upkeep server's clock; a run that goes on finishes%s\n", name, until, then)
	return nil
}

// schedule does what a person does to one schedule: stop, stop-waiting, resume.
func (c *client) schedule(what string, args []string, why string, anyway bool, stdout io.Writer) error {
	base := "/api/v1/schedules/" + url.PathEscape(args[0])
	switch {
	case what == "stop", what == "stop-waiting":
		n, err := strconv.ParseInt(strings.TrimPrefix(args[1], "#"), 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a run's number", args[1])
		}
		var r struct{ Stopped string }
		if err := c.post(fmt.Sprintf("%s/runs/%d/%s", base, n, what), why, &r); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "schedule %s #%d: %s\n", args[0], n, r.Stopped)
	case what == "resume" && anyway:
		if err := c.post(base+"/resume-anyway", why, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "schedule %s is not blocked any more\n", args[0])
	case what == "resume":
		if err := c.post(base+"/resume", why, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "resumed schedule %s\n", args[0])
	}
	return nil
}

// config writes what an agent said of its config.
func (c *client) config(agent string, stdout io.Writer) error {
	var cfg server.AgentConfig
	if err := c.get("/api/v1/agents/"+url.PathEscape(agent)+"/config", &cfg); err != nil {
		return err
	}
	group := "no group"
	if cfg.Group != "" {
		members := slices.Clone(cfg.Members)
		for i, key := range cfg.MemberKeys[:min(len(cfg.MemberKeys), len(members))] { // as its own list has them
			if h, err := keys.ParseHash(key); err == nil {
				key = h.Short()
			}
			members[i] += " (" + key + ")"
		}
		group = "group " + cfg.Group + ": " + strings.Join(members, ", ")
	}
	fmt.Fprintf(stdout, "%s, version %s, boot_timeout %s, time zone %s\n%s\n", agent, cfg.Version, time.Duration(cfg.BootTimeout),
		cfg.TimeZone, group)
	for _, j := range cfg.Jobs {
		var parts []string
		if !j.Remote {
			parts = append(parts, "only root on the machine starts it")
		}
		if j.Lease {
			parts = append(parts, "needs the lease")
		}
		if j.Reboot {
			parts = append(parts, "reboots")
		}
		if j.RemoteWindow != "" {
			parts = append(parts, "the Upkeep server may start it in "+j.RemoteWindow)
		}
		if j.RemoteMinInterval > 0 {
			parts = append(parts, "at most once in "+time.Duration(j.RemoteMinInterval).String())
		}
		fmt.Fprintf(stdout, "  %-20s %s\n", j.Name, strings.Join(parts, "; "))
	}
	return nil
}

// runConfig writes the config file that a run began with.
func (c *client) runConfig(agent, run string, stdout io.Writer) error {
	resp, err := c.do(http.MethodGet, "/api/v1/agents/"+url.PathEscape(agent)+"/runs/"+url.PathEscape(run)+"/config", nil)
	if err != nil {
		return tooOld(err, "say which config a run began with")
	}
	defer resp.Body.Close()
	var r server.RunConfigAnswer
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil { // not decode, which would make one line of it
		return err
	}
	if r.File == "" {
		its := ""
		if r.SHA256 != "" {
			its = "; its SHA-256 is " + r.SHA256
		}
		return errors.New(text.Line(fmt.Sprintf("the config that %s on %s began with cannot be shown: %s%s", run, agent, r.Why, its)))
	}
	for line := range strings.Lines(r.File) {
		fmt.Fprintln(stdout, text.Line(strings.TrimSuffix(line, "\n")))
	}
	return nil
}
