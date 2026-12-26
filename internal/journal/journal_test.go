package journal

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFields(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(&handler{to: &b, program: "upkeep-agent"}).With("agent", "app01.example.com")
	log.Debug("not this")
	log.Warn("step patch failed", "run", "patch-15", "job", "patch", "error", errors.New("line 1\nline 2"))
	want := "UPKEEP_AGENT=app01.example.com\nUPKEEP_RUN=patch-15\nUPKEEP_JOB=patch\n" +
		"UPKEEP_ERROR\n\x0d\x00\x00\x00\x00\x00\x00\x00line 1\nline 2\n" +
		"MESSAGE=patch-15: step patch failed: line 1; line 2\n" +
		"PRIORITY=4\nSYSLOG_IDENTIFIER=upkeep-agent\n"
	if b.String() != want {
		t.Errorf("got  %q\nwant %q", b.String(), want)
	}
	b.Reset()
	log.Info("ann\nPRIORITY=1\u202e asks for \x1b[2J", "by", "ann\nx") // the message is one line, and the field has what came
	if s := b.String(); !strings.Contains(s, "\nMESSAGE=ann; PRIORITY=1? asks for ?[2J\n") || !strings.Contains(s, "UPKEEP_BY\n\x05\x00\x00\x00\x00\x00\x00\x00ann\nx\n") {
		t.Errorf("%q", s)
	}
	b.Reset()
	slog.New(&handler{to: &b, program: "upkeep-server"}).Info("x")
	if !strings.HasSuffix(b.String(), "SYSLOG_IDENTIFIER=upkeep-server\n") {
		t.Errorf("%q", b.String())
	}

	for level, p := range map[slog.Level]string{slog.LevelInfo: "6", slog.LevelError: "3"} {
		b.Reset()
		log.Log(t.Context(), level, strings.Repeat("x", 2*maxField))
		if s := b.String(); !strings.Contains(s, "\nPRIORITY="+p+"\n") || len(s) > maxField+200 {
			t.Errorf("%s: %d bytes, ending in %q", level, len(s), s[len(s)-60:])
		}
	}
}

// The journal's socket is made again while the agent runs, as when systemd is updated.
func TestSocketMadeAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	log := slog.New(&handler{to: to(path), program: "upkeep-agent"})
	for range 2 {
		conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		log.Info("ready")
		b := make([]byte, 1000)
		if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if n, err := conn.Read(b); err != nil || !strings.Contains(string(b[:n]), "MESSAGE=ready\n") {
			t.Errorf("%q, %v", b[:n], err)
		}
		conn.Close()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	log.Info("nobody hears this, and it does not hurt")
}

// Without a journal, as in a terminal, the log goes to stderr. A service that started while the journal was stopped has
// only NOTIFY_SOCKET.
func TestLogger(t *testing.T) {
	for name, toJournal := range map[string]bool{"": false, "JOURNAL_STREAM": true, "NOTIFY_SOCKET": true} {
		var b bytes.Buffer
		log := Logger(&b, func(n string) string { return map[string]string{name: "set"}[n] }, "upkeep-agent")
		if _, ok := log.Handler().(*handler); ok != toJournal {
			t.Errorf("with %q: %T", name, log.Handler())
		}
		if !toJournal {
			if log.Info("ready", "run", "patch-15"); !strings.Contains(b.String(), "msg=ready run=patch-15") {
				t.Errorf("%q", b.String())
			}
		}
	}
}
