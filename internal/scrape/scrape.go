// Package scrape answers Prometheus with the metrics that the agent or the Upkeep server wrote to a file (decision 62).
//
// Whoever breaks into the process that does this has a file that it may read, and nothing else: it is not the agent or the
// server, has a user of its own, cannot open a connection, and gets its port from systemd. So it never talks to the
// agent or the server, and they never wait for it.
package scrape

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kabsdk/upkeep/internal/promtext"
)

// Source is a program's metrics: the file that it writes, and the metric that says whether it still does.
type Source struct {
	Program string // as the log and the metric's help name it
	Path    string
	Up      string
	Socket  string // the unit that opens the port
	User    string // who answers there
}

// Agent is the agent's metrics. The agent makes the directory, which stays while it is stopped: the unit of
// upkeep-metrics has it bound in place, and would not see a new one. Its user's group may read the file.
var Agent = Source{Program: "agent", Path: "/run/upkeep-metrics/metrics", Up: "upkeep_agent_up", Socket: "upkeep-metrics.socket",
	User: "upkeep-metrics"}

// Server is the Upkeep server's.
var Server = Source{Program: "Upkeep server", Path: "/run/upkeep-server/upkeep-server.prom", Up: "upkeep_server_up",
	Socket: "upkeep-server-metrics.socket", User: "upkeep-server-metrics"}

const (
	// maxAge is how old the file may be: its program writes it every 30 seconds.
	maxAge  = 90 * time.Second
	maxSize = 4 << 20
	// maxConns is how many connections may be open. One more ends the oldest: a scrape takes milliseconds, so that one is
	// of somebody who only holds a place.
	maxConns = 256
)

// Run answers on the sockets that systemd gave the process, until ctx ends.
func Run(ctx context.Context, s Source, getenv func(string) string, log *slog.Logger) error {
	ls, err := sockets(getenv)
	if err != nil {
		return fmt.Errorf("%w; %s opens the port and starts this", err, s.Socket)
	}
	if err := alone(); err != nil {
		return fmt.Errorf("cannot refuse itself what it does not need (seccomp): %w", err)
	}
	return serve(ctx, ls, newHandler(s, time.Now, log), log)
}

// firstSocket is the first file that systemd gives a process (sd_listen_fds). Tests have it elsewhere.
var firstSocket = 3

// sockets are the ones that systemd opened for this process.
func sockets(getenv func(string) string) ([]net.Listener, error) {
	n, err := strconv.Atoi(getenv("LISTEN_FDS"))
	if err != nil || n < 1 || getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		return nil, errors.New("systemd gave this process no socket")
	}
	var ls []net.Listener
	for fd := firstSocket; fd < firstSocket+n; fd++ {
		f := os.NewFile(uintptr(fd), "socket "+strconv.Itoa(fd))
		l, err := net.FileListener(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("systemd's socket %d: %w", fd, err)
		}
		ls = append(ls, l)
	}
	return ls, nil
}

func serve(ctx context.Context, ls []net.Listener, h http.Handler, log *slog.Logger) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
		MaxHeaderBytes: 8 << 10, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	srv.SetKeepAlivesEnabled(false) // an idle connection would keep its place
	all := new(crowd)
	ended := make(chan error, len(ls))
	for _, l := range ls {
		go func() { ended <- srv.Serve(&limited{l, all}) }()
	}
	select {
	case err := <-ended:
		srv.Close()
		return err
	case <-ctx.Done():
	}
	last, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if srv.Shutdown(last) != nil {
		srv.Close()
	}
	return nil
}

// crowd is the connections that are open, the oldest first.
type crowd struct {
	mu   sync.Mutex
	open []*guest
}

type limited struct {
	net.Listener
	all *crowd
}

func (l *limited) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	g := &guest{c, l.all}
	l.all.mu.Lock()
	defer l.all.mu.Unlock()
	l.all.open = append(l.all.open, g)
	if len(l.all.open) > maxConns {
		l.all.open[0].Conn.Close()
		l.all.open = slices.Delete(l.all.open, 0, 1)
	}
	return g, nil
}

type guest struct {
	net.Conn
	of *crowd
}

func (g *guest) Close() error {
	g.of.mu.Lock()
	defer g.of.mu.Unlock()
	if i := slices.Index(g.of.open, g); i >= 0 {
		g.of.open = slices.Delete(g.of.open, i, i+1)
	}
	return g.Conn.Close()
}

type handler struct {
	Source
	now func() time.Time
	log *slog.Logger
	mu  sync.Mutex
	why string // there are no metrics, as the log last said it
	// The last answer with metrics, and the file that it is of. All who ask get the same bytes, however slowly they read.
	last []byte
	of   fs.FileInfo
}

func newHandler(s Source, now func() time.Time, log *slog.Logger) *handler {
	return &handler{Source: s, now: now, log: log}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path != "/metrics":
		http.Error(w, "The metrics are at /metrics.", http.StatusNotFound)
		return
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "The metrics can only be read.", http.StatusMethodNotAllowed)
		return
	}
	body := h.metrics()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodGet {
		w.Write(body)
	}
}

// metrics is the file's content and the metric Up. When the file is too old, or cannot be read, that is 0 and all there is:
// what the program said before it stopped is not so any more, and Prometheus must not take it for new.
func (h *handler) metrics() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	err := h.read()
	h.say(err)
	if err != nil {
		h.last, h.of = nil, nil
		return h.up("0")
	}
	return h.last
}

func (h *handler) up(is string) []byte {
	var b promtext.Builder
	b.Gauge(h.Up, fmt.Sprintf("1 if the %s wrote its metrics in the last %.0f seconds, and 0 if it did not: then there are no others here.",
		h.Program, maxAge.Seconds()), " "+is)
	return b.Bytes()
}

// say logs why there are no metrics when that changes, however often somebody asks for them.
func (h *handler) say(err error) {
	why := ""
	if err != nil {
		why = err.Error()
	}
	switch {
	case why == h.why:
	case why != "":
		h.log.Warn(fmt.Sprintf("there are no metrics of the %s: %s", h.Program, why))
	default:
		h.log.Info(fmt.Sprintf("there are metrics of the %s again", h.Program))
	}
	h.why = why
}

// read has last be of the file as it is now.
func (h *handler) read() error {
	// Only its writer can put anything else here. This process must not wait for a pipe, or follow a link, even so.
	fd, err := unix.Open(h.Path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is not there: it has not written it since the machine started", h.Path)
	}
	if err != nil {
		return &os.PathError{Op: "open", Path: h.Path, Err: err}
	}
	f := os.NewFile(uintptr(fd), h.Path)
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a file", h.Path)
	// One from the future is as old as the clock was set back.
	case h.now().Sub(fi.ModTime()).Abs() > maxAge:
		return fmt.Errorf("%s was not written in the last %.0f seconds", h.Path, maxAge.Seconds())
	case fi.Size() > maxSize:
		return fmt.Errorf("%s is larger than %d MiB", h.Path, maxSize>>20)
	case h.of != nil && os.SameFile(h.of, fi) && h.of.ModTime().Equal(fi.ModTime()) && h.of.Size() == fi.Size():
		return nil
	}
	up := h.up("1")
	b := make([]byte, int(fi.Size())+len(up))
	n, err := io.ReadFull(f, b[:fi.Size()])
	if err != nil {
		return fmt.Errorf("%s: %w", h.Path, err)
	}
	copy(b[n:], up)
	h.last, h.of = b, fi
	return nil
}
