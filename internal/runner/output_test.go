package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// outFile is an output file that a test writes to while it is read.
type outFile struct {
	t    *testing.T
	path string
}

func newOut(t *testing.T, text string) outFile {
	o := outFile{t, filepath.Join(t.TempDir(), "01.out")}
	o.write(text)
	return o
}

func (o outFile) write(text string) {
	o.t.Helper()
	f, err := os.OpenFile(o.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		o.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		o.t.Fatal(err)
	}
}

func (o outFile) tail(from int64, late bool) *tail {
	o.t.Helper()
	t, err := openTail(o.path, from, late)
	if err != nil {
		o.t.Fatal(err)
	}
	o.t.Cleanup(t.close)
	return t
}

// read gives the lines of one read.
func read(t *testing.T, tl *tail, ended bool) (lines []Line) {
	t.Helper()
	if err := tl.read(t.Context(), ended, func(l Line) { lines = append(lines, l) }); err != nil {
		t.Fatal(err)
	}
	return lines
}

func texts(lines []Line) []string {
	s := []string{}
	for _, l := range lines {
		s = append(s, l.Text)
	}
	return s
}

func TestTailGrows(t *testing.T) {
	o := newOut(t, "")
	tl := o.tail(0, false)
	for _, step := range []struct {
		write string
		ended bool
		want  []string
	}{
		{"", false, []string{}},
		{"one\ntw", false, []string{"one"}}, // the start of a line waits for its end
		{"", false, []string{}},
		{"o\n\nthree", false, []string{"two", ""}},
		{"", true, []string{"three"}}, // unless there is nothing more to come
		{"", true, []string{}},
	} {
		o.write(step.write)
		if got := texts(read(t, tl, step.ended)); !slices.Equal(got, step.want) {
			t.Errorf("after %q: %q, want %q", step.write, got, step.want)
		}
	}
}

// Next is where reading goes on, after any line: nothing is lost, and nothing comes twice.
func TestTailGoesOn(t *testing.T) {
	text := "one\n\ntwo æøå\r\n" + strings.Repeat("x", 3*maxLine) + "\nlast"
	o := newOut(t, text)
	all := read(t, o.tail(0, true), true)
	for i, l := range all {
		rest := read(t, o.tail(l.Next, true), true)
		if !slices.Equal(texts(rest), texts(all[i+1:])) {
			t.Errorf("from %d, after line %d: %d lines, want %d", l.Next, i, len(rest), len(all)-i-1)
		}
	}
	if end := all[len(all)-1].Next; end != int64(len(text)) {
		t.Errorf("the last Next is %d, want %d", end, len(text))
	}
}

func TestTailLongLine(t *testing.T) {
	long := strings.Repeat("a", maxLine-1) + strings.Repeat("æ", maxLine) // a character across the first cut
	o := newOut(t, long+"\n"+strings.Repeat("b", maxLine)+"\n")
	tl := o.tail(0, false)
	got := texts(read(t, tl, false))
	if n := len(got); n != 4 || got[n-1] != strings.Repeat("b", maxLine) || strings.Join(got[:n-1], "") != long {
		t.Fatalf("%d parts", len(got))
	}
	for i, s := range got {
		if len(s) > maxLine || !utf8.ValidString(s) {
			t.Errorf("part %d has %d bytes, valid: %v", i, len(s), utf8.ValidString(s))
		}
	}
	// Without a newline it doesn't wait forever, and neither does what isn't text.
	o.write(strings.Repeat("\x80", maxLine+1))
	if got := read(t, tl, false); len(got) != 1 || len(got[0].Text) != maxLine {
		t.Errorf("%d lines", len(got))
	}
}

func TestTailCaughtUp(t *testing.T) {
	o := newOut(t, "one\ntwo\nthr")
	late := o.tail(4, true)
	o.write("ee\nfour\n")
	var got []bool
	for _, l := range read(t, late, true) {
		got = append(got, l.CaughtUp)
	}
	if !slices.Equal(got, []bool{true, true, false}) { // two, three (its start was there) and four
		t.Errorf("caught up: %v", got)
	}
	if l := read(t, o.tail(0, false), true); len(l) != 4 || l[0].CaughtUp {
		t.Errorf("followed from the start: %+v", l)
	}
}

func TestTailRefuses(t *testing.T) {
	o := newOut(t, "one\n")
	for _, from := range []int64{-1, 5} {
		if _, err := openTail(o.path, from, true); err == nil || !strings.Contains(err.Error(), "it can't be read from byte") {
			t.Errorf("from %d: %v", from, err)
		}
	}
	tl := o.tail(0, false)
	read(t, tl, false)
	if err := os.Truncate(o.path, 1); err != nil {
		t.Fatal(err)
	}
	if err := tl.read(t.Context(), true, func(Line) {}); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Errorf("a file that got shorter: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := newOut(t, "x\n").tail(0, false).read(ctx, true, func(Line) {}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
