package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Request is what root on the machine asks of the agent, as one line of JSON. Job and Member are the only things in it
// that anybody typed: one names a job of the config, the other a machine whose lease this one noted.
type Request struct {
	Do     string `json:"do"`
	Job    string `json:"job,omitempty"`
	Member string `json:"member,omitempty"`
	// The job may reboot the machine whatever the reboot limit says, this once.
	IgnoreLimit bool `json:"ignore_reboot_limit,omitempty"`
}

// What a Request may say to do.
const (
	DoRun     = "run"
	DoAbort   = "abort"
	DoUnblock = "unblock"
	DoWatch   = "watch"
	DoStatus  = "status"
	DoTake    = "take" // the lease, to work on the machine by hand
	DoRelease = "release"
	DoForget  = "forget" // a lease that this machine said yes to, of a member that is gone (decision 43)
)

var verbs = []string{DoRun, DoAbort, DoUnblock, DoWatch, DoStatus, DoTake, DoRelease, DoForget}

const (
	maxRequest  = 4 << 10
	requestTime = 5 * time.Second // for a request to come in
)

// listen makes the local socket, for root alone. The engine's lock says that no other agent uses the old one.
func listen(path string) (*net.UnixListener, error) { return listenFor(path, 0o600, -1) }

// engine is what the server asks of a jobs.Engine.
type engine interface {
	Start(job, by string, ignoreLimit bool, there func() bool) (runner.RunID, error)
	Current() (runner.RunID, bool)
	Abort(ctx context.Context, run runner.RunID, by string) error
	Unblock(by string, there func() bool) (runner.RunID, error)
	Take(by string, there func() bool) (runner.RunID, error)
	Release(by string, there func() bool) (runner.RunID, error)
	Forget(member, by string) (string, error)
	Status() (jobs.Status, error)
}

// server answers on the local socket.
type server struct {
	engine engine
	hub    *hub
	log    *slog.Logger
	root   uint32 // the only user ID that may ask: 0, but for a test
	// changed says what has changed on the disk since the agent started.
	changed func() string
	// connection says how it is with the stream to the Upkeep server.
	connection func() Connection
	// noMetrics says why the agent can't write its metrics.
	noMetrics func() string
}

// serve takes connections until ctx ends. Then it closes the socket.
func (s *server) serve(ctx context.Context, l *net.UnixListener) error {
	defer l.Close()
	defer context.AfterFunc(ctx, func() { l.Close() })()
	for {
		conn, err := l.AcceptUnix()
		switch {
		case ctx.Err() != nil:
			if err == nil { // it came in just then
				conn.Close()
			}
			return nil
		case err != nil:
			// Such as too many open files. The runs go on meanwhile.
			s.log.Error("can't take a connection on the local socket", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		go func() {
			defer conn.Close()
			s.answer(ctx, conn)
		}()
	}
}

// answer takes one request, and tells what comes of it until the run has ended or whoever asked is gone.
func (s *server) answer(ctx context.Context, conn *net.UnixConn) {
	to := json.NewEncoder(conn)
	by, err := s.caller(conn)
	var req Request
	if err == nil {
		req, err = readRequest(conn)
	}
	if err != nil {
		s.log.Warn("refused on the local socket", "by", by, "error", err)
		_ = to.Encode(Message{Kind: Refused, Text: err.Error()})
		return
	}
	if req.Do == DoForget {
		said, err := s.engine.Forget(req.Member, by)
		if err != nil {
			_ = to.Encode(Message{Kind: Refused, Text: err.Error()})
			return
		}
		_ = to.Encode(Message{Kind: Notice, Text: said})
		req.Do = DoStatus // and then what the machine knows of the lease now
	}
	if req.Do == DoStatus {
		st, err := s.engine.Status()
		if err != nil {
			_ = to.Encode(Message{Kind: Refused, Text: err.Error()})
			return
		}
		var c *Connection
		if s.connection != nil {
			now := s.connection()
			c = &now
		}
		noMetrics := ""
		if s.noMetrics != nil {
			noMetrics = s.noMetrics()
		}
		_ = to.Encode(Message{Kind: State, At: time.Now(), Status: &Status{st, s.changed(), c, noMetrics}})
		return
	}
	if slices.Contains([]string{DoRun, DoUnblock, DoTake, DoRelease}, req.Do) {
		if c := s.changed(); c != "" {
			_ = to.Encode(Message{Kind: Notice, Text: c})
		}
	}
	w := s.hub.watch(req.Do == DoWatch) // before anything starts
	defer w.close()
	run, err := s.do(ctx, req, by, func() bool { return there(conn) })
	if err != nil {
		_ = to.Encode(Message{Kind: Refused, Text: err.Error()})
		return
	}
	ctx, gone := context.WithCancel(ctx)
	defer gone()
	go func() { // nothing more comes from there, until it is closed
		_, _ = io.Copy(io.Discard, conn)
		gone()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.more:
		}
		for _, m := range w.take() {
			if m.Run != run.Title() { // the one before it
				continue
			}
			m.Text = m.text(run)
			if err := to.Encode(m); err != nil || m.Kind == Ended {
				return
			}
		}
	}
}

// do does what was asked, and gives the run to watch.
func (s *server) do(ctx context.Context, req Request, by string, there func() bool) (runner.RunID, error) {
	switch req.Do {
	case DoRun:
		return s.engine.Start(req.Job, by, req.IgnoreLimit, there)
	case DoUnblock:
		return s.engine.Unblock(by, there)
	case DoTake:
		return s.engine.Take(by, there)
	case DoRelease:
		return s.engine.Release(by, there)
	}
	run, ok := s.engine.Current()
	if !ok {
		err := jobs.Refused{Why: "no job is running"}
		if req.Do == DoAbort { // the engine logs what it refuses itself
			s.log.Warn("not aborted", "by", by, "error", err)
		}
		return run, err
	}
	if req.Do == DoWatch {
		return run, nil
	}
	err := s.engine.Abort(ctx, run, by)
	if err != nil && !errors.As(err, new(jobs.Refused)) { // it is being aborted all the same
		s.hub.Event(jobs.Event{Run: run, At: time.Now(), Text: err.Error()})
		err = nil
	}
	return run, err
}

// there says whether whoever asked hasn't closed the connection. Nothing else comes from there after the request.
func there(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var n int
	var got error
	if err := raw.Control(func(fd uintptr) {
		n, _, got = syscall.Recvfrom(int(fd), make([]byte, 1), syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
	}); err != nil {
		return false
	}
	return n > 0 || errors.Is(got, syscall.EAGAIN)
}

func readRequest(conn net.Conn) (Request, error) {
	var req Request
	if err := conn.SetReadDeadline(time.Now().Add(requestTime)); err != nil {
		return req, err
	}
	line, err := bufio.NewReaderSize(conn, maxRequest).ReadSlice('\n')
	if err != nil {
		return req, fmt.Errorf("the request is no line of at most %d bytes: %w", maxRequest, err)
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		return req, fmt.Errorf("the request can't be read: %w", err)
	}
	if _, more := d.Token(); more != io.EOF {
		return req, errors.New("the request can't be read: there is more after its end")
	}
	switch {
	case !slices.Contains(verbs, req.Do):
		return req, fmt.Errorf("the agent can't %q; it can %s", req.Do, strings.Join(verbs, ", "))
	case (req.Do == DoRun) != (req.Job != ""):
		return req, errors.New("run needs a job, and nothing else takes one")
	case (req.Do == DoForget) != (req.Member != ""):
		return req, errors.New("forget needs a member, and nothing else takes one")
	case req.IgnoreLimit && req.Do != DoRun:
		return req, errors.New("only run can ignore the reboot limit")
	}
	return req, conn.SetReadDeadline(time.Time{})
}

// caller says who is at the other end. The kernel says so, and not whoever asks.
func (s *server) caller(conn *net.UnixConn) (string, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return "", err
	}
	var cred *syscall.Ucred
	var asked error
	if err := raw.Control(func(fd uintptr) {
		cred, asked = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || asked != nil {
		return "", errors.Join(err, asked)
	}
	if cred.Uid != s.root {
		return fmt.Sprintf("uid %d", cred.Uid), fmt.Errorf("only root may ask, and this is user ID %d", cred.Uid)
	}
	login, err := os.ReadFile(fmt.Sprintf("/proc/%d/loginuid", cred.Pid))
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // not a kernel without it, or a program that has ended
		s.log.Warn("can't tell who logged in and asks as root, so the record only says root: "+err.Error(), "error", err)
	}
	return asRoot(strings.TrimSpace(string(login))), nil
}

// asRoot names the person behind a root process: the one who logged in, also after sudo. The kernel keeps that user ID
// with the process. Without a login, as for a service, it is the highest number.
func asRoot(login string) string {
	id, err := strconv.ParseUint(login, 10, 32)
	if err != nil || id == 0 || id == 1<<32-1 {
		return "root"
	}
	name := "uid " + login // such as somebody who isn't in /etc/passwd
	if u, err := user.LookupId(login); err == nil {
		name = u.Username
	}
	return name + " as root"
}
