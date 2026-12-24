package server

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The lists that have the latest first, and how one goes on in them: an answer says more, and with that as ?before= comes what
// is right after it, none twice and none left out.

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

// parsePlace reads what String wrote, or a time in Unix milliseconds, which stands for what was before that.
func parsePlace(text string) (place, error) {
	bad := errors.New("before is what an earlier answer said as more, or a time in Unix milliseconds")
	at, rest, exact := strings.Cut(text, ".")
	p := place{of: -1, id: math.MaxInt64}
	var err error
	if p.at, err = strconv.ParseInt(at, 10, 64); err != nil || p.at < 1 {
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
	} else if p.id, err = strconv.ParseInt(id, 10, 64); err != nil {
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
	Not        []string // agents whose runs to leave out
	ByEnd      bool     // by when they ended, or began if they go on, and not all by when they began
	After      place    // those that stand after it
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

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func anys(all []string) (some []any) {
	for _, x := range all {
		some = append(some, x)
	}
	return some
}

// where is the query's condition in SQL, with its arguments, and the time that it goes by.
func (q RunQuery) where() (at, where string, args []any) {
	at = "started"
	if q.ByEnd {
		at = runEnd
	}
	p := q.After.in(inRuns)
	where, args = at+` <= ? AND (`+at+` < ? OR (agent, run) > (?, ?))`, []any{p.at, p.at, p.agent, p.run}
	and := func(what string, more ...any) { where, args = where+" AND "+what, append(args, more...) }
	if q.Agent != "" {
		and(`agent = ?`, q.Agent)
	}
	if q.Job != "" {
		and(`rtrim(run, '0123456789.') = ?`, q.Job+"-")
	}
	if len(q.Results) > 0 {
		and(`result IN (`+marks(len(q.Results))+`)`, anys(q.Results)...)
	}
	if q.Number != "" {
		and(`substr(run, length(rtrim(run, '0123456789.')) + 1) || '.' LIKE ?`, q.Number+".%")
	}
	if len(q.Not) > 0 {
		and(`agent NOT IN (`+marks(len(q.Not))+`)`, anys(q.Not)...)
	}
	return at, where, args
}

func (q RunQuery) has(r RunInfo) bool {
	number := strings.TrimPrefix(r.Run, jobOf(r.Run)+"-") + "."
	return order(q.After.in(inRuns), q.placeOf(r)) < 0 && (q.Agent == "" || r.Agent == q.Agent) && (q.Job == "" || jobOf(r.Run) == q.Job) &&
		(len(q.Results) == 0 || slices.Contains(q.Results, r.Result)) && (q.Number == "" || strings.HasPrefix(number, q.Number+".")) &&
		!slices.Contains(q.Not, r.Agent)
}

func (st *SQLStore) Runs(q RunQuery) ([]RunInfo, error) {
	at, where, args := q.where()
	rows, err := st.look.Query(`SELECT agent, run, started, ended, result FROM runs WHERE `+where+` ORDER BY `+at+` DESC, agent, run LIMIT ?`, append(args, q.Limit)...)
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

func (st *SQLStore) CountRuns(q RunQuery, until place) (n int, err error) {
	at, where, args := q.where()
	p := until.in(inRuns)
	err = st.look.QueryRow(`SELECT count(*) FROM runs WHERE `+where+` AND (`+at+` > ? OR `+at+` = ? AND (agent, run) <= (?, ?))`,
		append(args, p.at, p.at, p.agent, p.run)...).Scan(&n)
	return n, err
}

func (m *memoryStore) Runs(q RunQuery) ([]RunInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []RunInfo
	for k, msgs := range m.runs {
		if len(msgs) == 0 {
			continue
		}
		r := info(k[1], msgs)
		if r.Agent = k[0]; q.has(r) {
			all = append(all, r)
		}
	}
	slices.SortFunc(all, func(a, b RunInfo) int { return order(q.placeOf(a), q.placeOf(b)) })
	return all[:min(q.Limit, len(all))], nil
}

func (m *memoryStore) CountRuns(q RunQuery, until place) (int, error) {
	q.Limit = math.MaxInt
	all, err := m.Runs(q)
	return len(slices.DeleteFunc(all, func(r RunInfo) bool { return order(q.placeOf(r), until.in(inRuns)) > 0 })), err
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
// fewer only if there are no more, without the runs of the agents not.
type source struct {
	of   int
	open func(after place) func(n int, not []string) ([]item, error)
	// count is how many runs of an agent there are after a place, up to another.
	count func(agent string, after, until place) (int, error)
}

// list is a part of a list, and where it goes on, if it does. LeftOut is how many more of each agent there are between its first and
// its last.
type list struct {
	Items   []item
	LeftOut map[string]int
	More    string
}

// gather puts together what comes after a place, at most limit. Of one agent it takes more than ofOne of a kind only where there is
// room, so that the many of one don't hide that another's failed.
func gather(sources []source, after place, limit, ofOne int) (l list, err error) {
	type reading struct {
		next func(int, []string) ([]item, error)
		has  []item
		end  bool
	}
	from := make([]reading, len(sources))
	for i, s := range sources {
		from[i].next = s.open(after.in(s.of))
	}
	var over []item // beyond ofOne
	var not []string
	n := map[[2]string]int{}
	for len(l.Items) < limit {
		var first *reading
		for i := range from {
			f := &from[i]
			if len(f.has) == 0 && !f.end {
				if f.has, err = f.next(limit, not); err != nil {
					return l, err
				}
				f.end = len(f.has) < limit
			}
			if len(f.has) > 0 && (first == nil || order(f.has[0].place, first.has[0].place) < 0) {
				first = f
			}
		}
		if first == nil {
			break
		}
		it := first.has[0]
		first.has = first.has[1:]
		if who := it.whose(); who[0] != "" {
			if n[who]++; n[who] > ofOne {
				over = append(over, it)
				// There are enough to fill all of the list, so the rest of this agent's needn't be read.
				if it.of == inRuns && len(over) >= limit && !slices.Contains(not, who[0]) {
					not = append(not, who[0])
				}
				continue
			}
		}
		l.Items = append(l.Items, it)
	}
	fill := min(limit-len(l.Items), len(over))
	l.Items = append(l.Items, over[:fill]...)
	slices.SortFunc(l.Items, func(a, b item) int { return order(a.place, b.place) })
	if len(l.Items) == 0 {
		return l, nil
	}
	last := l.Items[len(l.Items)-1].place
	l.LeftOut = map[string]int{}
	for _, it := range over[fill:] {
		if who := it.whose(); order(it.place, last) < 0 && (it.of != inRuns || !slices.Contains(not, who[0])) {
			l.LeftOut[who[0]]++
		}
	}
	for _, s := range sources {
		for _, a := range not {
			if s.of != inRuns {
				continue
			}
			all, err := s.count(a, after, last)
			if err != nil {
				return l, err
			}
			for _, it := range l.Items {
				if it.of == inRuns && it.Run.Agent == a {
					all--
				}
			}
			l.LeftOut[a] += all
		}
		if l.More == "" {
			next, err := s.open(last.in(s.of))(1, nil)
			if err != nil {
				return l, err
			}
			if len(next) > 0 {
				l.More = last.String()
			}
		}
	}
	return l, nil
}

// runsFrom is the runs of a query as a source.
func (s *Server) runsFrom(q RunQuery) source {
	return source{of: inRuns, open: func(after place) func(int, []string) ([]item, error) {
		return func(n int, not []string) (some []item, err error) {
			q := q
			q.After, q.Limit, q.Not = after, n, not
			runs, err := s.store.Runs(q)
			for _, r := range runs {
				after = q.placeOf(r)
				some = append(some, item{place: after, Run: r})
			}
			return some, err
		}
	}, count: func(agent string, after, until place) (int, error) {
		q := q
		q.Agent, q.After = agent, after
		return s.store.CountRuns(q, until)
	}}
}

// results are what ?result= can ask for: how a run ended, an agent's or a schedule's, or that an agent refused to start it.
var results = []string{"succeeded", "nothing to do", "reboot pending", "failed", "blocked", "lost", "deferred", "aborted", "refused", "incomplete", "stopped"}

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
