// Package journal writes the agent's log to the systemd journal (decision 20), with fields that can be searched for:
//
//	journalctl -t upkeep-agent UPKEEP_JOB=patch UPKEEP_RESULT=failed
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
)

const (
	socket     = "/run/systemd/journal/socket"
	identifier = "upkeep-agent"
	maxField   = 16 << 10 // an entry has to fit in a datagram
)

// Logger writes to the journal if systemd has connected stderr to it, as it does for a service, and else to stderr.
func Logger(stderr io.Writer, getenv func(string) string) *slog.Logger {
	if getenv("JOURNAL_STREAM") != "" {
		return slog.New(&handler{to: to(socket)})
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
// unless it is asked for more, so the run and the error are in that too.
type handler struct {
	to    io.Writer // one Write is one entry
	attrs []slog.Attr
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &handler{h.to, append(h.attrs[:len(h.attrs):len(h.attrs)], attrs...)}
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
	field(fields, "MESSAGE", message)
	field(fields, "PRIORITY", priority(r.Level))
	field(fields, "SYSLOG_IDENTIFIER", identifier)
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
