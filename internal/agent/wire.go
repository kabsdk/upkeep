package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
)

// The agent's end of the socket for upkeep-connect (decision 32). The root process speaks only internal/link there: it
// gives upkeep-connect its settings, and they pass sealed lease messages to each other. The agent seals each one that it
// sends, and opens each one that it gets. Only then is it the group's.

const (
	wireQueue = 64               // lease messages that wait for upkeep-connect; more are dropped, as any may be lost
	wireWrite = 10 * time.Second // for upkeep-connect to read what the agent tells it
	maxWhy    = 512              // of upkeep-connect's reason, as the agent shows it
)

// Connection is what the agent knows of its stream to the Upkeep server, as upkeep-connect tells it.
type Connection struct {
	Up    bool      `json:"up"`
	Why   string    `json:"why,omitempty"` // why not
	Since time.Time `json:"since"`
}

// wire is the group's way to the other members, through upkeep-connect. It is a lease.Wire.
type wire struct {
	log      *slog.Logger
	me       string
	now      func() time.Time // for the certificates
	uid      uint32           // upkeep-connect's user ID, the only one that may connect
	settings link.Settings
	signer   *lease.Signer
	ca       *identity.CA
	// Why there is no wire at all, whatever upkeep-connect does: the agent can't seal or open lease messages. Else empty.
	cant string

	mu        sync.Mutex
	noUser    string // why upkeep-connect can't connect to the agent, if there is no user for it
	conn      *peer  // the upkeep-connect that is connected, or nil
	state     Connection
	receive   func(lease.Message) // the group's member
	connected func()
	drops     map[string]*dropped // since report said them, by what was dropped
}

// dropped is what was dropped of one kind.
type dropped struct {
	n    int
	last string // why the last one was
}

// peer is one connection of upkeep-connect.
type peer struct {
	conn net.Conn
	out  chan link.Msg
}

// newWire makes the agent's end of the wire from what the config check read.
func newWire(cfg *agentconfig.Config, id agentconfig.Identity, bootID string, log *slog.Logger, now func() time.Time) *wire {
	w := &wire{log: log, me: cfg.AgentName, now: now, ca: id.CA, state: Connection{Why: "upkeep-connect hasn't connected to the agent", Since: now()},
		settings: link.Settings{Name: cfg.AgentName, BootID: bootID, Server: cfg.UpkeepServer.Name, Address: cfg.UpkeepServer.Address,
			Cert: string(id.Connection.CertData), Key: string(id.Connection.KeyData), CA: string(id.CAFile), CRL: string(id.CRLFile),
			Keepalive: cfg.Connection.Keepalive.Duration, ReconnectMin: cfg.Connection.ReconnectMin.Duration,
			ReconnectMax: cfg.Connection.ReconnectMax.Duration}}
	var err error
	switch {
	case id.CA == nil:
		w.cant = fmt.Sprintf("this machine has no CA that it can use in %s: %v", cfg.TLS.CA, id.CAWhy)
	case id.CRLWhy != nil:
		w.cant = fmt.Sprintf("this machine has no CRL that it can use in %s: %v", cfg.TLS.CRL, id.CRLWhy)
	case id.Lease.Why != nil:
		w.cant = fmt.Sprintf("this machine's certificate for lease messages, %s, can't be used: %v", id.Lease.File, id.Lease.Why)
	default:
		if w.signer, err = lease.NewSigner(cfg.AgentName, id.Lease.Cert, id.Lease.Key); err != nil {
			w.cant = fmt.Sprintf("this machine's certificate for lease messages, %s: %v", id.Lease.File, err)
		}
	}
	return w
}

// to gives the wire's messages to the group's member, and tells it when they can be sent again.
func (w *wire) to(m *lease.Member) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.receive, w.connected = m.Receive, m.Connected
}

// Send seals a message and passes it to upkeep-connect, if it is connected to the Upkeep server. It never waits.
func (w *wire) Send(m lease.Message) {
	if w.signer == nil {
		return
	}
	w.mu.Lock()
	p, up := w.conn, w.state.Up
	w.mu.Unlock()
	if p == nil || !up {
		return
	}
	s, err := w.signer.Seal(m)
	if err != nil {
		w.drop(toSend, fmt.Errorf("it can't be sealed: %w", err))
		return
	}
	select {
	case p.out <- link.Msg{Lease: &link.Lease{To: m.To, Message: sealed.Message(s)}}:
	default:
		w.drop(toSend, errors.New("upkeep-connect doesn't take them as fast as the agent sends them"))
	}
}

// Down says why lease messages can't be sent now, or nothing if they can.
func (w *wire) Down() string {
	if w.cant != "" {
		return w.cant
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.noUser != "":
		return w.noUser
	case !w.state.Up:
		return "not connected to the Upkeep server: " + w.state.Why
	}
	return ""
}

// Connection says how it is with the stream.
func (w *wire) Connection() Connection {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.noUser != "" {
		return Connection{Why: w.noUser, Since: w.state.Since}
	}
	return w.state
}

// set changes the state, if p is still the one that is connected. It says whether it did.
func (w *wire) set(p *peer, up bool, why string) bool {
	w.mu.Lock()
	if w.conn != p {
		w.mu.Unlock()
		return false
	}
	was := w.state
	if up != was.Up || why != was.Why {
		w.state = Connection{Up: up, Why: why, Since: w.now()}
		if up == was.Up {
			w.state.Since = was.Since
		}
	}
	connected := w.connected
	w.mu.Unlock()
	switch {
	case up && !was.Up:
		w.log.Info("connected to the Upkeep server")
		if connected != nil {
			connected() // the others may have waited for this machine
		}
	case !up && (was.Up || why != was.Why):
		w.log.Warn("not connected to the Upkeep server: "+why, "why", why)
	}
	return true
}

// What was dropped, as report says it.
const (
	toSend = "to send"
	cameIn = "that came in"
)

// drop counts a lease message that was dropped, and why. report says so.
func (w *wire) drop(what string, why error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.drops == nil {
		w.drops = map[string]*dropped{}
	}
	d := w.drops[what]
	if d == nil {
		d = &dropped{}
		w.drops[what] = d
	}
	d.n++
	d.last = why.Error()
}

// report says what was dropped since it last did: how many, and why the last one was.
func (w *wire) report() {
	w.mu.Lock()
	drops := w.drops
	w.drops = nil
	w.mu.Unlock()
	for _, what := range slices.Sorted(maps.Keys(drops)) {
		d := drops[what]
		n := "1 lease message"
		if d.n > 1 {
			n = fmt.Sprintf("%d lease messages", d.n)
		}
		w.log.Warn(fmt.Sprintf("dropped %s %s; the last because %s", n, what, d.last), "count", d.n, "last", d.last)
	}
}

// watch reports what was dropped every so often, until ctx ends.
func (w *wire) watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.report()
		}
	}
}

// listen makes the socket for upkeep-connect, for root and upkeep-connect's group. Without such a user it makes none,
// and the wire says why.
func (w *wire) listen(path string) (*net.UnixListener, error) {
	u, err := user.Lookup(link.User)
	if err != nil {
		w.mu.Lock()
		w.noUser = fmt.Sprintf("there is no user %s on this machine, so upkeep-connect can't connect the agent", link.User)
		w.mu.Unlock()
		return nil, nil
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.Atoi(u.Gid)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("user %s: %w", link.User, err)
	}
	if uid == 0 {
		return nil, fmt.Errorf("user %s has user ID 0, which is root's", link.User)
	}
	w.uid = uint32(uid)
	return listenFor(path, 0o660, gid)
}

// listenFor makes a socket that the group gid may use too, or root alone if gid is -1. Its directory may be gone
// through, and not listed.
func listenFor(path string, mode fs.FileMode, gid int) (*net.UnixListener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o711); err != nil { // as an older agent made it
		return nil, err
	}
	switch fi, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s is there already, and isn't a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// The umask is 077, so nobody else could connect in between.
	if err := os.Chown(path, -1, gid); err != nil {
		l.Close()
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// serve takes upkeep-connect's connections until the listener is closed. A newer one takes the place of the older.
func (w *wire) serve(l *net.UnixListener) {
	for {
		conn, err := l.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			w.log.Error("can't take a connection on the socket for upkeep-connect: "+err.Error(), "error", err)
			time.Sleep(time.Second)
			continue
		}
		uid, err := peerUID(conn)
		if err == nil && uid != w.uid {
			err = fmt.Errorf("only user %s may connect here, and this is user ID %d", link.User, uid)
		}
		if err != nil {
			w.log.Warn("refused on the socket for upkeep-connect: "+err.Error(), "error", err)
			conn.Close()
			continue
		}
		go w.handle(conn)
	}
}

func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var asked error
	if err := raw.Control(func(fd uintptr) {
		cred, asked = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || asked != nil {
		return 0, errors.Join(err, asked)
	}
	return cred.Uid, nil
}

// handle is one connection of upkeep-connect, until it ends.
func (w *wire) handle(conn net.Conn) {
	p := &peer{conn: conn, out: make(chan link.Msg, wireQueue)}
	p.out <- link.Msg{Settings: &w.settings}
	w.mu.Lock()
	old := w.conn
	w.conn = p
	w.mu.Unlock()
	w.set(p, false, "upkeep-connect hasn't said yet whether it is connected")
	if old != nil { // after the state is the newer one's, so that nothing of the older one's changes it
		old.conn.Close()
		w.log.Warn("upkeep-connect connected again, and the agent ended the older connection")
	} else {
		w.log.Info("upkeep-connect connected to the agent")
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case m := <-p.out:
				err := conn.SetWriteDeadline(time.Now().Add(wireWrite))
				if err == nil {
					err = link.Write(conn, m)
				}
				if err != nil {
					conn.Close() // which ends the read
					return
				}
			}
		}
	}()
	r := link.NewReader(conn, link.ToAgent, link.KindLease|link.KindState)
	var err error
	for {
		var m link.Msg
		if m, err = r.Read(); err != nil {
			break
		}
		switch {
		case m.State != nil && m.State.Up:
			w.set(p, true, "")
		case m.State != nil:
			w.set(p, false, plain(m.State.Why))
		case m.Lease != nil:
			w.take(m.Lease)
		}
	}
	conn.Close()
	why := "upkeep-connect ended its connection to the agent"
	if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		why += ": " + err.Error()
	}
	if w.set(p, false, why) {
		w.mu.Lock()
		if w.conn == p {
			w.conn = nil
		}
		w.mu.Unlock()
	}
}

// take opens a lease message from another member, and gives it to the group's member if it is good.
func (w *wire) take(l *link.Lease) {
	if w.cant != "" {
		return
	}
	m, err := lease.Sealed(l.Message).Open(w.ca, w.me, w.now())
	if err != nil {
		w.drop(cameIn, err)
		return
	}
	w.mu.Lock()
	receive := w.receive
	w.mu.Unlock()
	if receive != nil {
		receive(m)
	}
}

// plain is what upkeep-connect says, as the agent shows it: printable, and not too long.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
	if r := []rune(s); len(r) > maxWhy {
		s = string(r[:maxWhy]) + "..."
	}
	if s == "" {
		s = "upkeep-connect doesn't say why"
	}
	return s
}
