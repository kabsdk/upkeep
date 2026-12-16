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
	log := slog.New(&handler{to: &b}).With("agent", "app01.example.com")
	log.Debug("not this")
	log.Warn("step patch failed", "run", "patch-15", "job", "patch", "error", errors.New("line 1\nline 2"))
	want := "UPKEEP_AGENT=app01.example.com\nUPKEEP_RUN=patch-15\nUPKEEP_JOB=patch\n" +
		"UPKEEP_ERROR\n\x0d\x00\x00\x00\x00\x00\x00\x00line 1\nline 2\n" +
		"MESSAGE\n\x2a\x00\x00\x00\x00\x00\x00\x00patch-15: step patch failed: line 1\nline 2\n" +
		"PRIORITY=4\nSYSLOG_IDENTIFIER=upkeep-agent\n"
	if b.String() != want {
		t.Errorf("got  %q\nwant %q", b.String(), want)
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
	log := slog.New(&handler{to: to(path)})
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
	log.Info("nobody hears this, and it doesn't hurt")
}

// Without a journal, as in a terminal, the log goes to stderr.
func TestNoJournal(t *testing.T) {
	var b bytes.Buffer
	Logger(&b, func(string) string { return "" }).Info("ready", "run", "patch-15")
	if !strings.Contains(b.String(), "msg=ready run=patch-15") {
		t.Errorf("%q", b.String())
	}
}
