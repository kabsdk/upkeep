package server

import (
	"cmp"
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

// open are those that aren't over. The document keeps one that is until the next change, as the clock may go back to before its end.
func (ss spans) open(now time.Time) []Freeze {
	out := []Freeze{}
	for _, f := range ss {
		if f.until.After(now) {
			out = append(out, f.Freeze)
		}
	}
	return out
}

// free is t, which is one of a schedule's starts, or the first one after it that is in no freeze and that st doesn't skip. past is the first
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
// it then says. was is what the document has. If the change says nothing of freezes, in is nil: whoever made it doesn't know of them, and
// would end them.
func checkFreezes(in, was []Freeze, now time.Time, loc *time.Location) (out []Freeze, over, problems []string) {
	out = []Freeze{}
	if in == nil && len(was) > 0 {
		return nil, nil, []string{fmt.Sprintf("the change says nothing of the freezes, and there is one %s (%s): load the page again, or update upkeepctl and get the "+
			"schedules again. An empty list of freezes ends them", was[0], was[0].Reason)}
	}
	if len(in) > maxFreezes {
		return nil, nil, []string{fmt.Sprintf("%d freezes, and the server keeps at most %d", len(in), maxFreezes)}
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
			over = append(over, fmt.Sprintf("the freeze %s is over, so it is left out", f))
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
	return what
}
