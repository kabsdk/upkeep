package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Freeze is whole days on which no schedule starts anything by itself, both days included, by the server's clock (decision 75).
type Freeze struct {
	From   string `json:"from"` // such as 2026-12-23
	To     string `json:"to"`
	Reason string `json:"reason"`
}

const (
	maxFreezes    = 100
	maxFreezeDays = 366
)

func (f Freeze) String() string {
	return pick(f.From == f.To, "on "+f.From, "from "+f.From+" to "+f.To)
}

func (f Freeze) sameDays(o Freeze) bool { return f.From == o.From && f.To == o.To }

// form says what is wrong with a freeze by itself, or "".
func (f Freeze) form() string {
	day := func(text string) (time.Time, bool) {
		t, err := time.Parse(time.DateOnly, text)
		return t, err == nil
	}
	from, okFrom := day(f.From)
	to, okTo := day(f.To)
	switch {
	case !okFrom:
		return fmt.Sprintf("from is %q, and has to be its first day, such as 2026-12-23", short(f.From))
	case !okTo:
		return fmt.Sprintf("to is %q, and has to be its last day, such as 2027-01-03", short(f.To))
	case to.Before(from):
		return fmt.Sprintf("its last day, %s, is before its first, %s", f.To, f.From)
	case to.Sub(from) >= maxFreezeDays*24*time.Hour:
		return fmt.Sprintf("it is longer than %d days", maxFreezeDays)
	case f.Reason == "":
		return "it needs a reason, as everybody wonders why nothing starts"
	}
	if why := noReason(f.Reason); why != "" {
		return "its reason: " + why
	}
	return ""
}

// span is a freeze with its first moment, and the first one after it.
type span struct {
	Freeze
	from, until time.Time
}

type spans []span

func spansOf(freezes []Freeze, loc *time.Location) spans {
	midnight := func(day string, after int) time.Time {
		t, _ := time.Parse(time.DateOnly, day)
		y, m, d := t.Date()
		return at(time.Date(y, m, d+after, 12, 0, 0, 0, loc), "00:00")
	}
	var out spans
	for _, f := range freezes {
		out = append(out, span{f, midnight(f.From, 0), midnight(f.To, 1)})
	}
	return out
}

// at is the freeze that t is in, or nil.
func (ss spans) at(t time.Time) *span {
	for i := range ss {
		if !t.Before(ss[i].from) && t.Before(ss[i].until) {
			return &ss[i]
		}
	}
	return nil
}

// freeze is that as the API gives it.
func (ss spans) freeze(t time.Time) *Freeze {
	if f := ss.at(t); f != nil && !t.IsZero() {
		return &f.Freeze
	}
	return nil
}

// after is when the first of them begins after t, or none.
func (ss spans) after(t time.Time) (first time.Time) {
	for _, f := range ss {
		if f.from.After(t) {
			first = sooner(first, f.from)
		}
	}
	return first
}

// open are those that are not over. The document keeps one that is until the next change, as the clock may go back to before its end.
func (ss spans) open(now time.Time) []Freeze {
	out := []Freeze{}
	for _, f := range ss {
		if f.until.After(now) {
			out = append(out, f.Freeze)
		}
	}
	return out
}

// free is t, which is one of a schedule's starts, or the first one after it that is in no freeze and that st does not skip. past is the first
// freeze that it went past.
func (ss spans) free(sc Schedule, st *schedState, t time.Time, loc *time.Location) (_ time.Time, past *Freeze) {
	for !t.IsZero() {
		if f := ss.at(t); f != nil {
			past = cmp.Or(past, &f.Freeze)
			t, _ = sc.next(f.until.Add(-time.Second), loc)
		} else if st.skips(t) {
			t, _ = sc.next(t, loc)
		} else {
			break
		}
	}
	return t, past
}

// checkFreezes says what is wrong with the freezes of a change, or gives them as the document keeps them: without those that are over, which
// it then says. was is what the document has. If the change says nothing of freezes, in is nil: whoever made it does not know of them, and
// would end them.
func checkFreezes(in, was []Freeze, now time.Time, loc *time.Location) (out []Freeze, over, problems []string) {
	out = []Freeze{}
	if in == nil && len(was) > 0 {
		return nil, nil, []string{fmt.Sprintf("the change says nothing of the freezes, and there is one %s (%s): load the web interface again, or update upkeepctl and get the "+
			"schedules again. An empty list of freezes ends them", was[0], was[0].Reason)}
	}
	if len(in) > maxFreezes {
		return nil, nil, []string{fmt.Sprintf("%d freezes, and the Upkeep server keeps at most %d", len(in), maxFreezes)}
	}
	seen := map[[2]string]bool{}
	for i, f := range in {
		f.Reason = strings.TrimSpace(f.Reason)
		why, days := f.form(), [2]string{f.From, f.To}
		switch {
		case len(problems) >= maxProblems:
			return nil, nil, append(problems, "there may be more: put these right first")
		case why == "" && seen[days]:
			why = "another freeze has the same days"
		}
		seen[days] = true
		switch {
		case why != "":
			problems = append(problems, fmt.Sprintf("freeze %d: %s", i+1, why))
		case !spansOf([]Freeze{f}, loc)[0].until.After(now):
			over = append(over, fmt.Sprintf("the freeze %s is over, as it is %s by the Upkeep server's clock, so it is left out", f, now.In(loc).Format(time.DateOnly)))
		default:
			out = append(out, f)
		}
	}
	if len(problems) > 0 {
		return nil, nil, problems
	}
	slices.SortFunc(out, func(a, b Freeze) int { return cmp.Or(strings.Compare(a.From, b.From), strings.Compare(a.To, b.To)) })
	return out, over, nil
}

// over says which freezes of old a change leaves out because they are over. The clock may be ahead, and then somebody has to add them again.
func over(old spans, now time.Time) (what []string) {
	for _, f := range old {
		if !f.until.After(now) {
			what = append(what, fmt.Sprintf("unfroze %s, as that is over: %s", f.days(), f.Reason))
		}
	}
	return what
}

// kept are the days of old that stay frozen, though a change removes it: by the freezes of now, and each day once.
func kept(old, now []Freeze) (days []Freeze) {
	for _, f := range old {
		if slices.ContainsFunc(now, f.sameDays) {
			continue
		}
		for _, n := range now {
			if both := (Freeze{From: max(f.From, n.From), To: min(f.To, n.To)}); both.From <= both.To {
				days = append(days, both)
			}
		}
	}
	slices.SortFunc(days, func(a, b Freeze) int { return strings.Compare(a.From, b.From) })
	next := func(day string) string {
		t, _ := time.Parse(time.DateOnly, day)
		return t.AddDate(0, 0, 1).Format(time.DateOnly)
	}
	one := days[:0]
	for _, d := range days {
		if n := len(one); n > 0 && d.From <= next(one[n-1].To) {
			one[n-1].To = max(one[n-1].To, d.To)
		} else {
			one = append(one, d)
		}
	}
	return one
}

// days are its days after a verb.
func (f Freeze) days() string { return pick(f.From == f.To, f.From, f.From+" to "+f.To) }

// freezeChanges says what a change of the freezes does, a line each. The second word is a day, as the page finds a schedule's lines by its
// name there.
func freezeChanges(old, new []Freeze) (what []string) {
	for _, f := range new {
		if i := slices.IndexFunc(old, f.sameDays); i < 0 {
			what = append(what, fmt.Sprintf("froze %s: %s", f.days(), f.Reason))
		} else if old[i].Reason != f.Reason {
			what = append(what, fmt.Sprintf("changed %s: %s → %s", f.days(), old[i].Reason, f.Reason))
		}
	}
	for _, f := range old {
		if !slices.ContainsFunc(new, f.sameDays) {
			what = append(what, fmt.Sprintf("unfroze %s: %s", f.days(), f.Reason))
		}
	}
	for _, d := range kept(old, new) {
		what = append(what, fmt.Sprintf("kept %s frozen, as another freeze has these days", d.days()))
	}
	return what
}

// saysFreezes says of each freeze that is over that it is, once, or that it holds again. The feed knows whether a server before this one has
// said it. Called with s.mu held.
func (s *scheduler) saysFreezes(now time.Time) {
	for _, f := range s.frozen {
		over, said := !f.until.After(now), s.thawed[f.String()]
		switch {
		case over == said:
			continue
		case !over:
			delete(s.thawed, f.String())
			s.log.Warn(fmt.Sprintf("the freeze %s holds again: the Upkeep server's clock went back to before its end", f), "reason", f.Reason)
			continue
		}
		s.thawed[f.String()] = true
		e := Entry{At: f.until.UnixMilli(), Kind: actPerson, By: "somebody", Text: "had frozen " + f.days() + ", until now", Reason: f.Reason}
		if s.froze(&e, f.Freeze) {
			continue
		}
		s.log.Info(fmt.Sprintf("the freeze %s is over", f), "reason", f.Reason)
		s.note(e)
	}
}

// froze fills in who froze these days, and says whether the feed has the entry already.
func (s *scheduler) froze(e *Entry, f Freeze) (has bool) {
	ctx := context.Background()
	if all, err := s.st.Entries(ctx, EntryQuery{Kinds: []string{e.Kind}, After: place{at: e.At + 1, of: inEntries}, Limit: feedLimit}); err == nil {
		has = slices.ContainsFunc(all, func(o Entry) bool { return o.At == e.At && o.Text == e.Text })
	}
	for after := (place{at: e.At, of: inChanges}); !has; {
		all, err := s.st.Changes(ctx, after, feedLimit)
		for _, c := range all {
			if after = c.place(); slices.ContainsFunc(c.What, func(w string) bool { return strings.HasPrefix(w, "froze "+f.days()+": ") }) {
				e.By = c.By
				return false
			}
		}
		if err != nil || len(all) < feedLimit {
			return false
		}
	}
	return has
}
