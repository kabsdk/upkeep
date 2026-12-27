// Package journal writes the log of Upkeep's programs to the systemd journal (decision 20), with fields that can be
// searched for:
//
//	journalctl -t upkeep-agent _UID=0 UPKEEP_JOB=patch UPKEEP_RESULT=failed
//
// upkeep-server and upkeep-connect write under their own names.
//
// Any user may write to the journal, with any field. Only the ones that start with _ are the journal's own: _UID=0 leaves
// out what others wrote.
package journal

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/text"
)

const (
	socket   = "/run/systemd/journal/socket"
	maxField = 16 << 10 // an entry has to fit in a datagram
)

// Logger writes to the journal if systemd started the program, and else to stderr. While the journal is stopped, systemd
// cannot connect stderr to it, and does not set JOURNAL_STREAM. But the journal will be back. program is the entries'
// SYSLOG_IDENTIFIER: upkeep-agent, upkeep-connect or upkeep-server.
func Logger(stderr io.Writer, getenv func(string) string, program string) *slog.Logger {
	if getenv("JOURNAL_STREAM") != "" || getenv("NOTIFY_SOCKET") != "" {
		return slog.New(&handler{to: to(socket), program: program})
	}
	return slog.New(slog.NewTextHandler(stderr, nil))
}

// to is the journal's socket. Every entry connects anew: a job may update systemd, which makes the socket again.
type to string

func (path to) Write(entry []byte) (int, error) {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: string(path), Net: "unixgram"})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// A run waits for this, and goes on without it if the journal hangs.
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	return conn.Write(entry)
}

// handler gives every attribute of a record a field of its own: run is UPKEEP_RUN. journalctl shows only the message
// unless it is asked for more, so the run and the error are in that too. The message is always one line, so that none looks like
// two.
type handler struct {
	to      io.Writer // one Write is one entry
	program string
	attrs   []slog.Attr
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &handler{h.to, h.program, append(h.attrs[:len(h.attrs):len(h.attrs)], attrs...)}
}

// WithGroup changes nothing: a field's name is the attribute's.
func (h *handler) WithGroup(string) slog.Handler { return h }

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	message, fields := r.Message, new(bytes.Buffer)
	each := func(a slog.Attr) bool {
		v := a.Value.Resolve().String()
		switch a.Key {
		case "run":
			message = v + ": " + message
		case "error":
			message += ": " + v
		}
		field(fields, "UPKEEP_"+strings.ToUpper(a.Key), v)
		return true
	}
	for _, a := range h.attrs {
		each(a)
	}
	r.Attrs(each)
	// Names, paths and reasons in it are what somebody typed, or another machine said. The fields have them as they came.
	message = text.Entry(message)
	field(fields, "MESSAGE", message)
	field(fields, "PRIORITY", priority(r.Level))
	field(fields, "SYSLOG_IDENTIFIER", h.program)
	_, err := h.to.Write(fields.Bytes())
	if err != nil { // systemd sends this to the journal too, only without the fields
		fmt.Fprintln(os.Stderr, message)
	}
	return err
}

// field adds a field as the journal reads it. One with several lines has its length in front.
func field(b *bytes.Buffer, name, value string) {
	if len(value) > maxField {
		value = value[:maxField] + "…"
	}
	if !strings.ContainsRune(value, '\n') {
		fmt.Fprintf(b, "%s=%s\n", name, value)
		return
	}
	b.WriteString(name + "\n")
	_ = binary.Write(b, binary.LittleEndian, uint64(len(value)))
	b.WriteString(value + "\n")
}

func priority(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "3"
	case l >= slog.LevelWarn:
		return "4"
	}
	return "6"
}

// Few lets the first lines of one kind from one source into the log each minute, and counts the rest. It is for lines
// that somebody outside can cause without end, such as a refused request: without it they would push out the lines that
// say who did what, as the journal takes only so many lines of a service in a time and keeps only so much. A line that
// says what was done never goes through one. Whoever uses it holds a lock of their own.
type Few struct {
	since  time.Time
	n      int
	unsaid int
}

// Take says whether one more line may go into the log now. The first most in a minute may, and the rest are counted.
func (f *Few) Take(now time.Time, most int) bool {
	if now.Sub(f.since) >= time.Minute || now.Before(f.since) {
		f.since, f.n = now, 0
	}
	f.n++
	if f.n > most {
		f.unsaid++
		return false
	}
	return true
}

// Unsaid is how many lines were counted and not logged since it was last asked.
func (f *Few) Unsaid() int {
	n := f.unsaid
	f.unsaid = 0
	return n
}

// Since is when the minute began in which it last counted a line.
func (f *Few) Since() time.Time { return f.since }
