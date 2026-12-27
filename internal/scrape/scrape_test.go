package scrape

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	upText   = "# HELP upkeep_agent_up 1 if the agent wrote its metrics in the last 90 seconds, and 0 if it did not: then there are no others here.\n# TYPE upkeep_agent_up gauge\nupkeep_agent_up "
	someText = "upkeep_agent_info{agent=\"web01.example.com\"} 1\n"
)

// source is a file of metrics as the agent wrote it now.
func source(t *testing.T) Source {
	t.Helper()
	s := Agent
	s.Path = filepath.Join(t.TempDir(), "metrics")
	if err := os.WriteFile(s.Path, []byte(someText), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestAnswers(t *testing.T) {
	h := newHandler(source(t), time.Now, quiet())
	for _, c := range []struct {
		method, path string
		code         int
		body         string
	}{
		{"GET", "/metrics", 200, someText + upText + "1\n"},
		{"GET", "/metrics?name[]=x", 200, someText + upText + "1\n"},
		{"HEAD", "/metrics", 200, ""},
		{"POST", "/metrics", 405, "The metrics can only be read.\n"},
		{"DELETE", "/metrics", 405, "The metrics can only be read.\n"},
		{"GET", "/", 404, "The metrics are at /metrics.\n"},
		{"GET", "/metrics/", 404, "The metrics are at /metrics.\n"},
		{"GET", "/../../etc/passwd", 404, "The metrics are at /metrics.\n"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != c.code || w.Body.String() != c.body {
			t.Errorf("%s %s: %d %q", c.method, c.path, w.Code, w.Body)
		}
		if c.code == 200 {
			if got := w.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
				t.Errorf("%s: type %q", c.path, got)
			}
			if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(someText+upText)+2) {
				t.Errorf("%s: length %q", c.path, got)
			}
		}
	}
}

// make alerts-test checks with promtool what Prometheus gets, from files with samples of what the agent and the server write.
func TestAnswerSamples(t *testing.T) {
	for name, s := range map[string]Source{"UPKEEP_METRICS_SAMPLE": Agent, "UPKEEP_SERVER_METRICS_SAMPLE": Server} {
		if s.Path = os.Getenv(name); s.Path == "" {
			continue
		}
		answer := newHandler(s, time.Now, quiet()).metrics()
		if err := os.WriteFile(s.Path, answer, 0o600); err != nil || !bytes.HasSuffix(answer, []byte("_up 1\n")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whatever is wrong with the file, the answer is that the agent is not up, and nothing that it said before.
func TestNotUp(t *testing.T) {
	now := time.Now()
	aged := func(age time.Duration) func(*testing.T, string) {
		return func(t *testing.T, p string) {
			if err := os.Chtimes(p, now, now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
	}
	replace := func(with func(p string) error) func(*testing.T, string) {
		return func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := with(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name string
		do   func(*testing.T, string)
		why  string // empty: up
	}{
		{"new", aged(0), ""},
		{"89 seconds old", aged(89 * time.Second), ""},
		{"91 seconds old", aged(91 * time.Second), "was not written in the last 90 seconds"},
		{"the clock was set back a little", aged(-80 * time.Second), ""},
		{"the clock was set back", aged(-time.Hour), "was not written in the last 90 seconds"},
		{"missing", replace(func(string) error { return nil }), "is not there: it has not written it since the machine started"},
		{"a link", replace(func(p string) error {
			if err := os.WriteFile(p+".other", []byte("secret 1\n"), 0o600); err != nil {
				return err
			}
			return os.Symlink(p+".other", p)
		}), "too many levels of symbolic links"},
		{"a pipe", replace(func(p string) error { return syscall.Mkfifo(p, 0o600) }), "is not a file"},
		{"a directory", replace(func(p string) error { return os.Mkdir(p, 0o700) }), "is not a file"},
		{"too large", func(t *testing.T, p string) {
			if err := os.Truncate(p, maxSize+1); err != nil {
				t.Fatal(err)
			}
		}, "is larger than 4 MiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := source(t)
			c.do(t, s.Path)
			var log bytes.Buffer
			h := newHandler(s, func() time.Time { return now }, slog.New(slog.NewTextHandler(&log, nil)))
			want := someText + upText + "1\n"
			if c.why != "" {
				want = upText + "0\n"
			}
			for range 3 {
				if got := string(h.metrics()); got != want {
					t.Errorf("got %q", got)
				}
			}
			if c.why == "" {
				if log.Len() > 0 {
					t.Errorf("logged %s", &log)
				}
				return
			}
			if n := strings.Count(log.String(), "there are no metrics of the agent"); n != 1 || !strings.Contains(log.String(), c.why) {
				t.Errorf("logged %d times:\n%s", n, &log)
			}
			os.RemoveAll(s.Path)
			if err := os.WriteFile(s.Path, []byte(someText), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(s.Path, now, now); err != nil {
				t.Fatal(err)
			}
			if got := string(h.metrics()); got != someText+upText+"1\n" || !strings.Contains(log.String(), "there are metrics of the agent again") {
				t.Errorf("once it is well: %q\n%s", got, &log)
			}
		})
	}
}

// start serves on two ports of this machine as Run does.
func start(t *testing.T, s Source) (addresses []string, stop func() error) {
	t.Helper()
	var ls []net.Listener
	for range 2 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ls, addresses = append(ls, l), append(addresses, l.Addr().String())
	}
	ctx, end := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ls, newHandler(s, time.Now, quiet()), quiet()) }()
	stop = sync.OnceValue(func() error { end(); return <-done })
	t.Cleanup(func() { stop() })
	return addresses, stop
}

// Those who only hold a connection keep nobody out: the oldest of them makes room, and the others lose theirs after the
// time for a request.
func TestSlowClients(t *testing.T) {
	addresses, stop := start(t, source(t))
	began := time.Now()
	var held []net.Conn
	for range maxConns + 20 {
		c, err := net.Dial("tcp", addresses[0])
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprint(c, "GET /metrics HTTP/1.1\r\nHost: x\r\n") // and never the end of it
		held = append(held, c)
	}
	client := http.Client{Timeout: 3 * time.Second}
	for _, a := range addresses {
		r, err := client.Get("http://" + a + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(r.Body); r.StatusCode != 200 || !strings.HasSuffix(string(b), " 1\n") || !r.Close {
			t.Errorf("%s: %d %q, close %t", a, r.StatusCode, b, r.Close)
		}
		r.Body.Close()
	}
	ended := func(c net.Conn) time.Duration {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.ReadAll(c); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("a request that never ends keeps its connection")
		}
		return time.Since(began)
	}
	if took := ended(held[0]); took > 3*time.Second {
		t.Errorf("the oldest made room after %s", took)
	}
	if took := ended(held[len(held)-1]); took < 3*time.Second {
		t.Errorf("the newest had to go after %s", took)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}

// All get the same bytes, and those of a new file at once, also when it is as large and as old as the one before.
func TestOneCopy(t *testing.T) {
	s := source(t)
	h := newHandler(s, time.Now, quiet())
	was := h.metrics()
	if again := h.metrics(); &again[0] != &was[0] {
		t.Error("the file was read again")
	}
	fi, err := os.Stat(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(someText, "web01", "web02", 1)
	if err := errors.Join(os.WriteFile(s.Path+".new", []byte(other), 0o600), os.Chtimes(s.Path+".new", fi.ModTime(), fi.ModTime()),
		os.Rename(s.Path+".new", s.Path)); err != nil {
		t.Fatal(err)
	}
	if got := string(h.metrics()); got != other+upText+"1\n" {
		t.Errorf("got %q", got)
	}
}

// A request with more headers than anybody needs is refused.
func TestLargeRequest(t *testing.T) {
	addresses, _ := start(t, source(t))
	c, err := net.Dial("tcp", addresses[0])
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /metrics HTTP/1.1\r\nHost: x\r\nX-Y: %s\r\n\r\n", strings.Repeat("a", 64<<10))
	r, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("status %d", r.StatusCode)
	}
}

// The sockets are those that systemd says are for this process.
func TestSockets(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f, err := l.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd())) // sockets closes the one that it is given
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	defer func(was int) { firstSocket = was }(firstSocket)
	firstSocket = fd
	env := func(pid, fds string) func(string) string {
		return func(name string) string { return map[string]string{"LISTEN_PID": pid, "LISTEN_FDS": fds}[name] }
	}
	me := strconv.Itoa(os.Getpid())
	for _, e := range []func(string) string{env("", ""), env("1", "1"), env(me, ""), env(me, "0"), env(me, "x")} {
		if err := Run(t.Context(), Agent, e, quiet()); err == nil ||
			err.Error() != "systemd gave this process no socket; upkeep-metrics.socket opens the port and starts this" {
			t.Errorf("%v", err)
		}
	}
	ls, err := sockets(env(me, "1"))
	if err != nil || len(ls) != 1 || ls[0].Addr().String() != l.Addr().String() {
		t.Fatalf("%v, %v", ls, err)
	}
	ls[0].Close()
}
