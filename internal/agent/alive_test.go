package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// systemd hears that the agent goes on only as long as each look comes back: one that waits for a lock for ever says nothing more, and
// systemd ends the agent.
func TestAliveOnlyWhileTheLocksAreFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	heard := func(within time.Duration) string {
		b := make([]byte, 100)
		l.SetReadDeadline(time.Now().Add(within))
		n, _ := l.Read(b)
		return string(b[:n])
	}
	env := map[string]string{"NOTIFY_SOCKET": path, "WATCHDOG_USEC": "80000"}
	free, stuck := make(chan struct{}, 3), make(chan struct{})
	for range 3 {
		free <- struct{}{}
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	defer close(stuck)
	go alive(ctx, func(k string) string { return env[k] }, func() {
		select {
		case <-free:
		default:
			<-stuck
		}
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for i := range 3 {
		if got := heard(10 * time.Second); got != "WATCHDOG=1" {
			t.Fatalf("%d: heard %q", i+1, got)
		}
	}
	if got := heard(300 * time.Millisecond); got != "" {
		t.Errorf("it stands still, and says %q", got)
	}
	alive(ctx, func(string) string { return "" }, func() { t.Error("no WatchdogSec=, and it looks") }, nil)
}
