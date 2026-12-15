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
	f       *os.File
	pending []byte // read, and not given out yet: the start of a line
	next    int64  // where pending starts
	old     int64  // lines that start before this were there when reading started
}

func openTail(path string, from int64, late bool) (*tail, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if from < 0 || from > fi.Size() {
		f.Close()
		return nil, fmt.Errorf("%s has %d bytes; it can't be read from byte %d", path, fi.Size(), from)
	}
	t := &tail{f: f, next: from}
	if late {
		t.old = fi.Size()
	}
	return t, nil
}

func (t *tail) close() { t.f.Close() }

// read gives out every complete line written so far. A last line without a newline waits for the rest of it, or until
// the command has ended. Lines written meanwhile are for the next read, so that a command which never stops writing
// can't keep the agent from seeing that it has ended.
func (t *tail) read(ctx context.Context, ended bool, out func(Line)) error {
	fi, err := t.f.Stat()
	if err != nil {
		return err
	}
	at := t.next + int64(len(t.pending))
	if fi.Size() < at {
		return fmt.Errorf("%s was cut short while it was read", t.f.Name())
	}
	buf := make([]byte, 32<<10)
	for at < fi.Size() {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := t.f.ReadAt(buf[:min(int64(len(buf)), fi.Size()-at)], at)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%s was cut short while it was read", t.f.Name())
		}
		at += int64(n)
		t.pending = append(t.pending, buf[:n]...)
		t.lines(out)
	}
	if ended && len(t.pending) > 0 {
		t.give(len(t.pending), 0, out)
	}
	return nil
}

func (t *tail) lines(out func(Line)) {
	for {
		i := bytes.IndexByte(t.pending, '\n')
		switch {
		case i >= 0 && i <= maxLine:
			t.give(i, 1, out)
		case len(t.pending) > maxLine:
			t.give(cut(t.pending), 0, out)
		default:
			return
		}
	}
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

// give hands out the first n bytes of pending as a line, and drops them and the newline after them.
func (t *tail) give(n, newline int, out func(Line)) {
	l := Line{Text: string(t.pending[:n]), At: time.Now(), CaughtUp: t.next < t.old}
	t.next += int64(n + newline)
	t.pending = append(t.pending[:0], t.pending[n+newline:]...)
	l.Next = t.next
	out(l)
}
