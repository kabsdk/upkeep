package jobs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Facts are what a run's scripts reported: before the first step that needs the lease, and from then on (decision 22).
// The last value of a key in each counts. A job without such a step has only After. Upkeep shows them and never acts on
// them.
type Facts struct {
	Before map[string]Fact `json:"before,omitempty"`
	After  map[string]Fact `json:"after,omitempty"`
	// Why some were not kept. A script that reports nonsense has not failed: only exit codes count.
	Dropped string `json:"dropped,omitempty"`
}

// Fact is a value that a step reported.
type Fact struct {
	Value string    `json:"value"`
	Step  string    `json:"step"`
	At    time.Time `json:"at"`
}

const (
	maxFacts     = 64        // keys in a run
	maxFactValue = 256       // bytes
	maxFactsFile = 128 << 10 // more than 64 of the longest lines, with room for keys that are written again
)

var factKey = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

// report keeps the facts in a command's file, if it wrote one.
func (r *Run) report(path string, now time.Time) {
	// The script made the file, so it can be anything. Opening a pipe must not wait for somebody to write to it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var data []byte
	if err == nil {
		defer f.Close()
		var fi fs.FileInfo
		if fi, err = f.Stat(); err == nil && !fi.Mode().IsRegular() {
			err = fmt.Errorf("%s is not a file", path)
		}
	}
	if err == nil {
		data, err = io.ReadAll(io.LimitReader(f, maxFactsFile+1))
	}
	if err != nil {
		r.dropped(fmt.Sprintf("command %02d: %v", r.Command, err))
		return
	}
	if len(data) > maxFactsFile {
		data = data[:bytes.LastIndexByte(data[:maxFactsFile], '\n')+1]
		r.dropped(fmt.Sprintf("command %02d: its facts are longer than %d KiB, and the rest was not read", r.Command, maxFactsFile>>10))
	}
	n := 0
	for line := range strings.Lines(string(data)) {
		n++
		if line = strings.TrimRight(line, "\r\n"); strings.TrimSpace(line) == "" {
			continue
		}
		if why := r.keep(line, now); why != "" {
			r.dropped(fmt.Sprintf("command %02d, line %d: %s", r.Command, n, why))
		}
	}
}

// keep takes in one line, or says why it does not.
func (r *Run) keep(line string, now time.Time) string {
	key, value, ok := strings.Cut(line, "=")
	switch {
	case !ok:
		return "a fact is key=value"
	case !factKey.MatchString(key):
		return "a key is a lower-case letter, then up to 63 lower-case letters, digits, _ and ."
	case len(value) > maxFactValue:
		return fmt.Sprintf("%s is longer than %d bytes", key, maxFactValue)
	case !utf8.ValidString(value) || strings.ContainsFunc(value, func(c rune) bool { return !unicode.IsPrint(c) && c != '\t' }):
		return key + " is not plain text"
	}
	_, before := r.Facts.Before[key]
	_, after := r.Facts.After[key]
	if !before && !after && r.Facts.keys() >= maxFacts {
		return fmt.Sprintf("%s is one too many: a run has at most %d", key, maxFacts)
	}
	into := &r.Facts.After
	if r.Phase == Forward && r.Step < r.Plan.LeaseFrom {
		into = &r.Facts.Before
	}
	if *into == nil {
		*into = map[string]Fact{}
	}
	(*into)[key] = Fact{Value: value, Step: r.Plan.Steps[r.Step].Name, At: now}
	return ""
}

func (f Facts) keys() int {
	n := len(f.Before)
	for k := range f.After {
		if _, ok := f.Before[k]; !ok {
			n++
		}
	}
	return n
}

// dropped notes the first reason only: a check that is tried for an hour would give the same one each time.
func (r *Run) dropped(why string) {
	if r.Facts.Dropped == "" {
		r.Facts.Dropped = why
	}
}

// told is a fact that a step has reported since an earlier look at the run.
type told struct {
	step string
	FactNews
}

// since are the facts that were reported after was: those that are new, or that a step reported again with another value.
// The same value again is not news: a check that is tried for an hour would give the same each time.
func (f Facts) since(was Facts) []told {
	var all []told
	for _, side := range []struct {
		now, was map[string]Fact
		before   bool
	}{{f.Before, was.Before, true}, {f.After, was.After, false}} {
		for _, k := range slices.Sorted(maps.Keys(side.now)) {
			n := side.now[k]
			if w, ok := side.was[k]; !ok || w.Value != n.Value || w.Step != n.Step {
				all = append(all, told{n.Step, FactNews{Key: k, Value: n.Value, Before: side.before}})
			}
		}
	}
	return all
}

// maxFactsText is how long a line of facts in the job log may get, in bytes; the run has them all.
const maxFactsText = 1 << 10

// showFacts are facts for a person to read, as many as fit on a line.
func showFacts(facts []FactNews) string {
	var b strings.Builder
	for i, f := range facts {
		one := f.Key + "=" + f.Value
		if i > 0 {
			one = ", " + one
			if b.Len()+len(one) > maxFactsText {
				fmt.Fprintf(&b, ", and %d more", len(facts)-i)
				break
			}
		}
		b.WriteString(one)
	}
	return b.String()
}
