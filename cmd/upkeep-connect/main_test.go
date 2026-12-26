package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/version"
)

func TestRun(t *testing.T) {
	for _, c := range []struct {
		args           []string
		code           int
		stdout, stderr string
	}{
		{nil, 2, "", "Usage:"},
		{[]string{"version"}, 0, "upkeep-connect " + version.Version + "\n", ""},
		{[]string{"help"}, 0, "Usage:", ""},
		{[]string{"daemon", "now"}, 2, "", "Usage:"},
		{[]string{"connect"}, 2, "", `unknown command "connect"`},
	} {
		var stdout, stderr bytes.Buffer
		code := run(c.args, &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.stdout) || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: %d\n%s\n%s", c.args, code, stdout.String(), stderr.String())
		}
	}
}

type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logs) expect(t *testing.T, says string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(l.String(), says) {
		if time.Now().After(deadline) {
			t.Fatalf("the log does not say %q:\n%s", says, l)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// upkeep-connect waits for the agent's socket, says once why it cannot reach it, and comes back when the agent ends the
// connection, as when it restarts.
func TestServe(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "connect.sock")
	l := &logs{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		serve(ctx, socket, 10*time.Millisecond, slog.New(slog.NewTextHandler(l, nil)))
		close(done)
	}()
	l.expect(t, "cannot reach the agent: dial unix "+socket+": connect: no such file or directory; trying again every 10ms")
	time.Sleep(100 * time.Millisecond)
	if n := strings.Count(l.String(), "cannot reach the agent"); n != 1 {
		t.Fatalf("said %d times:\n%s", n, l)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for range 2 {
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	l.expect(t, `msg="reached the agent"`)
	l.expect(t, `msg="the connection to the agent ended: the agent ended the connection before it sent the settings. It takes only user upkeep-connect, and its journal says why"`)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not end with its context")
	}
}
