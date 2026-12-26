package jobs

import (
	"bytes"
	"encoding/json"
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

// Facts are what a run's scripts reported. A fact belongs to the step that reported it, and the last value of a key in a step counts
// (decision 84). Upkeep shows them and never acts on them.
type Facts struct {
	All []Fact // in no order that counts, but each keeps its place
	// Why some were not kept. A script that reports nonsense has not failed: only exit codes count.
	Dropped string
}

// Fact is a value that a step reported.
type Fact struct {
	Step, Key, Value string
	At               time.Time
}

// factsFile are a run's facts in run.json, as 0.1.0 writes and reads them, so that one can go back to it: it refuses a field that it
// does not know, and then the run blocks the machine. 0.1.0 put them in two groups by their keys. Now all are in After, each key with
// its step in front of it: "patch/updates.pending".
type factsFile struct {
	Before  map[string]factInFile `json:"before,omitempty"`
	After   map[string]factInFile `json:"after,omitempty"`
	Dropped string                `json:"dropped,omitempty"`
}

type factInFile struct {
	Value string    `json:"value"`
	Step  string    `json:"step"`
	At    time.Time `json:"at"`
}

// MarshalJSON writes them in that way.
func (f Facts) MarshalJSON() ([]byte, error) {
	is := factsFile{Dropped: f.Dropped, After: map[string]factInFile{}}
	for _, one := range f.All {
		is.After[one.Step+"/"+one.Key] = factInFile{one.Value, one.Step, one.At}
	}
	return json.Marshal(is)
}

// UnmarshalJSON reads them, also from a run of 0.1.0.
func (f *Facts) UnmarshalJSON(b []byte) error {
	var is factsFile
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // as durable.ReadJSON
	if err := d.Decode(&is); err != nil {
		return err
	}
	*f = Facts{Dropped: is.Dropped}
	for _, group := range []map[string]factInFile{is.Before, is.After} {
		for _, k := range slices.Sorted(maps.Keys(group)) {
			one := group[k]
			f.set(Fact{Step: one.Step, Key: k[strings.LastIndexByte(k, '/')+1:], Value: one.Value, At: one.At})
		}
	}
	return nil
}

// at is the place in All of what a step reported as key, or -1.
func (f *Facts) at(step, key string) int {
	return slices.IndexFunc(f.All, func(is Fact) bool { return is.Step == step && is.Key == key })
}

func (f *Facts) set(one Fact) {
	if i := f.at(one.Step, one.Key); i >= 0 {
		f.All[i] = one
	} else {
		f.All = append(f.All, one)
	}
}

const (
	maxFacts     = 128       // of a run
	maxFactValue = 256       // bytes
	maxFactsFile = 128 << 10 // more than 128 of the longest lines, with room for keys that are written again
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
	is := Fact{Step: r.Plan.Steps[r.Step].Name, Key: key, Value: value, At: now}
	if len(r.Facts.All) < maxFacts || r.Facts.at(is.Step, key) >= 0 {
		r.Facts.set(is)
		return ""
	}
	// The run's last value of a key stands for the run, so it takes the place of an older one.
	old := -1
	for i, f := range r.Facts.All {
		if f.Key == key && (old < 0 || f.At.Before(r.Facts.All[old].At)) {
			old = i
		}
	}
	if old < 0 {
		return fmt.Sprintf("%s is one too many: a run has at most %d facts", key, maxFacts)
	}
	step := r.Facts.All[old].Step
	r.Facts.All[old] = is
	return fmt.Sprintf("%s takes the place of what step %s reported as it: a run has at most %d facts", key, step, maxFacts)
}

// dropped notes the first reason only: a check that is tried for an hour would give the same one each time.
func (r *Run) dropped(why string) {
	if r.Facts.Dropped == "" {
		r.Facts.Dropped = why
	}
}

// since are the facts that were reported after was: those that are new, or that a step reported again with another value.
// The same value again is not news: a check that is tried for an hour would give the same each time.
func (f Facts) since(was Facts) []Fact {
	var all []Fact
	for i, is := range f.All {
		if i >= len(was.All) || was.All[i].Value != is.Value || was.All[i].Step != is.Step {
			all = append(all, is)
		}
	}
	return all
}

// maxFactsText is how long a line of facts in the job log may get, in bytes; the run has them all.
const maxFactsText = 1 << 10

// showFacts are facts for a person to read, as many as fit on a line.
func showFacts(facts []Fact) string {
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
