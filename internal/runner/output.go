package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
	"unicode/utf8"
)

// Line is one line a command wrote, to stdout or stderr.
type Line struct {
	Text     string    // without the newline; not always valid UTF-8
	Next     int64     // where in the output the next line starts: what Attach continues from
	At       time.Time // when the agent read it
	CaughtUp bool      // it was written before the agent started reading, so At is later than when that was
}

// maxLine is the longest line; a longer one is given in parts.
const maxLine = 16 << 10

// tail reads a command's output file as it grows.
type tail struct {
	path    string
	all     *output // the run's, with this file as the last one; nil for no limit
	next    int64   // where the next line starts
	late    bool    // what is in the file when it is opened was written before anybody read it
	f       *os.File
	old     int64  // lines that start before this were there when reading started
	missing int64  // bytes that were read once and are gone
	pending []byte // read, and not given out yet: the start of a line
}

func (t *tail) open() error {
	if t.f != nil {
		return nil
	}
	f, err := os.Open(t.path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	t.f = f
	if t.next > fi.Size() {
		// The machine went down before all of it was on the disk. What comes now is new.
		t.missing = t.next - fi.Size()
		t.next = fi.Size()
	}
	if t.late {
		t.old = fi.Size()
	}
	return nil
}

func (t *tail) close() {
	if t.f != nil {
		t.f.Close()
	}
}

// read gives out every complete line written so far. A last line without a newline waits for the rest of it, or until
// the command has ended. Lines written meanwhile are for the next read, so that a command which never stops writing
// cannot keep the agent from seeing that it has ended. What is cut meanwhile is not given out, or a command that writes
// faster than this reads would fill the disk.
func (t *tail) read(ctx context.Context, ended bool, out func(Line)) error {
	if err := t.open(); err != nil {
		return err
	}
	fi, err := t.f.Stat()
	if err != nil {
		return err
	}
	at := t.next + int64(len(t.pending))
	cut := t.all.grown(fi.Size())
	if fi.Size() < at {
		return fmt.Errorf("%s was cut short while it was read", t.path)
	}
	buf := make([]byte, 32<<10)
	for at < fi.Size() {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := fi.Size()
		if at < cut.from {
			end = cut.from
		} else if at < cut.to {
			t.skip(gap{from: at, to: cut.to}, out)
			at = cut.to
			continue
		}
		n, err := t.f.ReadAt(buf[:min(int64(len(buf)), end-at)], at)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%s was cut short while it was read", t.path)
		}
		at += int64(n)
		t.pending = append(t.pending, buf[:n]...)
		t.lines(out)
	}
	if ended && len(t.pending) > 0 {
		t.give(t.pending, 0, out)
		t.pending = nil
	}
	if t.missing > 0 {
		return fmt.Errorf("the last %d bytes that were read of %s did not reach the disk", t.missing, t.path)
	}
	return nil
}

// skip says what was cut, in place of it.
func (t *tail) skip(g gap, out func(Line)) {
	if len(t.pending) > 0 {
		t.give(t.pending, 0, out)
		t.pending = nil
	}
	t.next = g.to
	out(Line{Text: g.note(), Next: t.next, At: time.Now(), CaughtUp: t.next <= t.old})
}

// lines gives out the lines in pending, and keeps the start of the last one.
func (t *tail) lines(out func(Line)) {
	rest := t.pending
	for {
		i := bytes.IndexByte(rest, '\n')
		newline := 1
		if i < 0 && len(rest) <= maxLine {
			break
		}
		if i < 0 || i > maxLine {
			i, newline = cut(rest), 0
		}
		t.give(rest[:i], newline, out)
		rest = rest[i+newline:]
	}
	t.pending = append(t.pending[:0], rest...)
}

// cut is where a line that is too long is split: at maxLine, or a few bytes earlier rather than inside a character.
func cut(b []byte) int {
	for i := maxLine; i > maxLine-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			return i
		}
	}
	return maxLine
}

// give hands out a line, with a newline after it or not.
func (t *tail) give(line []byte, newline int, out func(Line)) {
	l := Line{Text: string(line), At: time.Now(), CaughtUp: t.next < t.old}
	t.next += int64(len(line) + newline)
	l.Next = t.next
	out(l)
}
