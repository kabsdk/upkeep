package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The lists that have the latest first, and how one goes on in them: an answer says more, and with that as ?before= comes what
// is right after it, none twice and none left out. But in the feed a run that goes on moves when it ends, from its start to its end.

// Where the things of a list are kept. Of what has the same time, the lower of these comes first.
const (
	inEntries = iota
	inRuns
	inChanges
)

// place is where something stands in such a list. No two things have the same one. The zero place is before all.
type place struct {
	at         int64
	of         int
	id         int64  // of an entry or a change: the higher comes first
	agent, run string // of a run: by the alphabet
}

func (p place) String() string {
	if p.of == inRuns {
		return fmt.Sprintf("%d.%d.%s/%s", p.at, p.of, p.agent, p.run)
	}
	return fmt.Sprintf("%d.%d.%d", p.at, p.of, p.id)
}

// The times that parsePlace takes. latestTime is far beyond any that means something, and far from where one cannot count on. One
// before earliestTime, in 2001, is a mistake, such as seconds, 20261217 or 17.2.2026. Only a run may have it, as that goes by its
// machine's clock.
const (
	latestTime   = 1e15
	earliestTime = 1e12
)

// parsePlace reads what String wrote, or a time in Unix milliseconds, which stands for what was before that.
func parsePlace(text string) (place, error) {
	bad := errors.New("before is what an earlier answer said as more, or a time in Unix milliseconds")
	at, rest, exact := strings.Cut(text, ".")
	p := place{of: -1, id: math.MaxInt64}
	var err error
	if p.at, err = strconv.ParseInt(at, 10, 64); err != nil || p.at < 0 || p.at > latestTime || p.at < earliestTime && !strings.HasPrefix(rest, strconv.Itoa(inRuns)+".") {
		return p, bad
	}
	if !exact {
		p.at--
		return p, nil
	}
	of, id, _ := strings.Cut(rest, ".")
	if p.of, err = strconv.Atoi(of); err != nil || p.of < inEntries || p.of > inChanges {
		return p, bad
	}
	if p.of == inRuns {
		p.id = 0
		var ok bool
		if p.agent, p.run, ok = strings.Cut(id, "/"); !ok || !keptName.MatchString(p.run) {
			return p, bad
		}
	} else if p.id, err = strconv.ParseInt(id, 10, 64); err != nil || p.id < 1 {
		return p, bad
	}
	return p, nil
}

// in is the place among the things of one kind after which stand those that are after p.
func (p place) in(of int) place {
	switch {
	case p == place{}:
		return place{at: math.MaxInt64, of: of, id: math.MaxInt64}
	case of == p.of:
		return p
	case of > p.of:
		return place{at: p.at, of: of, id: math.MaxInt64}
	}
	return place{at: p.at - 1, of: of, id: math.MaxInt64}
}

// order says which of two places comes first.
func order(a, b place) int {
	return cmp.Or(cmp.Compare(b.at, a.at), cmp.Compare(a.of, b.of), cmp.Compare(b.id, a.id), cmp.Compare(a.agent, b.agent), cmp.Compare(a.run, b.run))
}

// RunQuery says which runs to give, the latest first.
type RunQuery struct {
	Agent, Job string   // of any, if empty
	Results    []string // how they ended, if any are given
	Number     string   // such as 55, which finds patch-55 and also patch-55.1 (see aside)
	ByEnd      bool     // by when they ended, or began if they go on, and not all by when they began
	After      place    // those that stand after it
	Newer      bool     // those before it instead, the nearest first
	Apart      bool     // none that passed in a schedule's run which has ended (see apart)
	Limit      int
}

// placeOf is where a run stands in the answer.
func (q RunQuery) placeOf(r RunInfo) place {
	at := r.Started
	if q.ByEnd {
		at = cmp.Or(r.Ended, r.Started)
	}
	return place{at: at, of: inRuns, agent: r.Agent, run: r.Run}
}

// runEnd is when a run ended, or began if it goes on, as the index runs_over has it.
const runEnd = `coalesce(nullif(ended, 0), started)`

// notPassed are the runs that did not end well, or go on. apart are those with a line of their own in the feed: one that stands under a schedule's
// run has it back once the agent says that the run blocks it after all. SQLite takes the indexes of these only for the same words, and apart is
// put so that it does not take that one's for notPassed.
const (
	good      = `('succeeded', 'nothing to do', 'reboot pending')`
	notPassed = `result NOT IN ` + good
	apart     = `NOT (under IS NOT NULL AND result IN ` + good + `)`
)

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func anys(all []string) (some []any) {
	for _, x := range all {
		some = append(some, x)
	}
	return some
}

// endedAs is the condition in SQL that something ended with one of these results. "unknown" is each that this server does not know,
// such as a newer agent's.
func endedAs(result string, asked []string) (string, []any) {
	is, args := result+` IN (`+marks(len(asked))+`)`, anys(asked)
	if slices.Contains(asked, "unknown") {
		is, args = `(`+is+` OR `+result+` != '' AND `+result+` NOT IN (`+marks(len(results))+`))`, append(args, anys(results)...)
	}
	return is, args
}

func isResult(asked []string, result string) bool {
	return slices.Contains(asked, result) || result != "" && slices.Contains(asked, "unknown") && !slices.Contains(results, result)
}

// where is the query's condition in SQL, with its arguments, and the time that it goes by.
func (q RunQuery) where() (at, where string, args []any) {
	at = "started"
	if q.ByEnd {
		at = runEnd
	}
	p := q.After.in(inRuns)
	where, args = at+` <= ? AND (`+at+` < ? OR (agent, run) > (?, ?))`, []any{p.at, p.at, p.agent, p.run}
	if q.Newer {
		where = at + ` >= ? AND (` + at + ` > ? OR (agent, run) < (?, ?))`
	}
	and := func(what string, more ...any) { where, args = where+" AND "+what, append(args, more...) }
	if q.Agent != "" {
		and(`agent = ?`, q.Agent)
	}
	if q.Job != "" {
		and(`rtrim(run, '0123456789.') = ?`, q.Job+"-")
	}
	if len(q.Results) > 0 {
		is, more := endedAs("result", q.Results)
		and(is, more...)
		if !slices.ContainsFunc(q.Results, passed) {
			and(notPassed)
		}
	}
	if q.Number != "" {
		and(`substr(run, length(rtrim(run, '0123456789.')) + 1) || '.' LIKE ?`, q.Number+".%")
	}
	if q.Apart {
		and(apart)
	}
	return at, where, args
}

func (q RunQuery) has(r RunInfo) bool {
	number := strings.TrimPrefix(r.Run, jobOf(r.Run)+"-") + "."
	from := order(q.After.in(inRuns), q.placeOf(r))
	return (from < 0 && !q.Newer || from > 0 && q.Newer) && (q.Agent == "" || r.Agent == q.Agent) && (q.Job == "" || jobOf(r.Run) == q.Job) &&
		(len(q.Results) == 0 || isResult(q.Results, r.Result)) && (q.Number == "" || strings.HasPrefix(number, q.Number+".")) &&
		(!q.Apart || !r.under || !passed(r.Result))
}

func (st *SQLStore) Runs(ctx context.Context, q RunQuery) ([]RunInfo, error) {
	at, where, args := q.where()
	order := at + ` DESC, agent, run`
	if q.Newer {
		order = at + `, agent DESC, run DESC`
	}
	rows, err := st.look.QueryContext(ctx, `SELECT agent, run, started, ended, result FROM runs WHERE `+where+` ORDER BY `+order+` LIMIT ?`, append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []RunInfo
	for rows.Next() {
		var r RunInfo
		if err := rows.Scan(&r.Agent, &r.Run, &r.Started, &r.Ended, &r.Result); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

func (m *memoryStore) Runs(_ context.Context, q RunQuery) ([]RunInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []RunInfo
	for k, msgs := range m.runs {
		if len(msgs) == 0 {
			continue
		}
		r := info(k[1], msgs)
		r.under = m.under[k]
		if r.Agent = k[0]; q.has(r) {
			all = append(all, r)
		}
	}
	slices.SortFunc(all, func(a, b RunInfo) int { return order(q.placeOf(a), q.placeOf(b)) })
	if q.Newer {
		slices.Reverse(all)
	}
	return all[:min(q.Limit, len(all))], nil
}

// EntryQuery says which of the entries that SaveEntry kept to give, the latest first.
type EntryQuery struct {
	Kinds   []string // any, if empty
	Agent   string   // any, if empty
	Results []string // any, if empty
	After   place    // those that stand after it
	Limit   int
}

// item is a thing in a list: an entry of the feed, or a run.
type item struct {
	place
	Entry Entry
	Run   RunInfo
}

// whose is the agent and the kind of a thing of which an agent can have so many that they hide everybody else's.
func (it item) whose() [2]string {
	switch {
	case it.of == inRuns:
		return [2]string{it.Run.Agent, actRun}
	case it.Entry.Kind == actConnection && it.Entry.Agent != "":
		return [2]string{it.Entry.Agent, actConnection}
	}
	return [2]string{}
}

// source is one of the places that a list comes from. open begins after a place there, and gives a function for the next n or more,
// fewer only if there are no more.
type source struct {
	of   int
	open func(after place) func(n int) ([]item, error)
}

// readMost is after how many things that it leaves out an answer ends, whatever it has by then: an agent can have very many in a day.
const readMost = 20_000

// list is a part of a list, and where it goes on, if it does. LeftOut is how many more of each agent there are between its first and
// its last.
type list struct {
	Items   []item
	LeftOut map[string]int
	More    string
}

// gather puts together what comes after a place, at most limit. Of one agent it takes at most ofOne of a kind in 24 hours, so that
// the many of one do not hide that another's failed, and an agent that does not do so many is all there. What it leaves out at the very
// end comes after all, as there is nothing behind it to hide. The hours count back from the first thing, and not by the calendar: around
// midnight an agent would have two shares.
func gather(sources []source, after place, limit, ofOne int) (l list, err error) {
	type reading struct {
		next func(int) ([]item, error)
		has  []item
		end  bool
	}
	type share struct {
		whose [2]string
		day   int64 // before the first thing
	}
	from := make([]reading, len(sources))
	for i, s := range sources {
		from[i].next = s.open(after.in(s.of))
	}
	l.LeftOut = map[string]int{}
	n, over, since := map[share]int{}, []item{}, map[string]int{} // over: the first of those left out since the last that is in it
	leftOut := func() {
		for a, n := range since {
			l.LeftOut[a] += n
		}
		clear(since)
	}
	newest := int64(0)
	for read := 1; len(l.Items) < limit; read++ {
		var first *reading
		for i := range from {
			f := &from[i]
			if len(f.has) == 0 && !f.end {
				if f.has, err = f.next(limit); err != nil {
					return l, err
				}
				f.end = len(f.has) < limit
			}
			if len(f.has) > 0 && (first == nil || order(f.has[0].place, first.has[0].place) < 0) {
				first = f
			}
		}
		if first == nil {
			l.Items = append(l.Items, over[:min(limit-len(l.Items), len(over))]...)
			break
		}
		it := first.has[0]
		first.has = first.has[1:]
		if read == 1 {
			newest = it.at
		}
		who := share{it.whose(), (newest - it.at) / (24 * time.Hour).Milliseconds()}
		if n[who]++; who.whose[0] != "" && n[who] > ofOne {
			since[who.whose[0]]++
			if read >= readMost {
				leftOut()
				l.More = it.String()
				return l, nil
			}
			if len(over) < limit {
				over = append(over, it)
			}
			continue
		}
		leftOut()
		l.Items, over = append(l.Items, it), over[:0]
	}
	if len(l.Items) == 0 {
		return l, nil
	}
	last := l.Items[len(l.Items)-1].place
	for _, s := range sources {
		next, err := s.open(last.in(s.of))(1)
		if err != nil {
			return l, err
		}
		if len(next) > 0 {
			l.More = last.String()
			break
		}
	}
	return l, nil
}

// runsFrom is the runs of a query as a source.
func (s *Server) runsFrom(ctx context.Context, q RunQuery) source {
	return source{inRuns, func(after place) func(int) ([]item, error) {
		return func(n int) (some []item, err error) {
			q := q
			q.After, q.Limit = after, n
			runs, err := s.store.Runs(ctx, q)
			for _, r := range runs {
				after = q.placeOf(r)
				some = append(some, item{place: after, Run: r})
			}
			return some, err
		}
	}}
}

// results are what ?result= can ask for: how a run ended, an agent's or a schedule's, or that an agent refused to start it.
var results = []string{"succeeded", "nothing to do", "reboot pending", "failed", "blocked", "lost", "deferred", "aborted", "refused", "incomplete", "stopped", "unknown"}

// paged reads ?before= and ?result=, with commas between, and says what is wrong with them.
func paged(w http.ResponseWriter, q url.Values) (after place, only []string, ok bool) {
	if x := q.Get("result"); x != "" {
		only = strings.Split(x, ",")
	}
	for _, r := range only {
		if !slices.Contains(results, r) {
			fail(w, http.StatusBadRequest, "result is one or more of "+strings.Join(results, ", ")+", with commas between them")
			return after, nil, false
		}
	}
	if x := q.Get("before"); x != "" {
		var err error
		if after, err = parsePlace(x); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return after, nil, false
		}
	}
	return after, only, true
}
