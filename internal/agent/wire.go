package agent

import (
	"cmp"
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
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/local"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/setup"
)

// The agent's end of the socket for upkeep-connect (decisions 32 and 40). The root process speaks only internal/link
// there: it gives upkeep-connect its settings, signs its handshakes with the Upkeep server, and they pass sealed lease
// messages to each other. The agent seals each one that it sends, and opens each one that it gets. Only then is it the
// group's. The machine's key never goes over this socket.

const (
	wireQueue = 64               // lease messages that wait for upkeep-connect; more are dropped, as any may be lost
	wireConns = 8                // connections of upkeep-connect's user at once; one that the newer one ended may take a moment to go
	wireWrite = 10 * time.Second // for upkeep-connect to read what the agent tells it
	maxWhy    = 512              // of upkeep-connect's reason, as the agent shows it
	// Lease messages that upkeep-connect may pass on each second, after a burst, as the Upkeep server takes them from
	// each agent (decision 39). The rest are dropped before they are opened.
	wirePerSecond = 20
	wireBurst     = 100
	// Job requests, and aborts, that the Upkeep server may pass on at once, and then each minute. Each is a line in the job log, which
	// says who asked, so the rest are dropped before they are one. An honest server asks again after 10 seconds. And as many handshakes
	// that the agent signs.
	askedBurst     = 60
	askedPerMinute = 20
	wireRefusals   = 10 // callers that are refused and logged each minute; the rest are counted
	wireChanges    = 10 // the same for lines about upkeep-connect that comes and goes, and its stream
	// What the agent says while upkeep-connect is connected and has not said yet whether it has a stream.
	notYet = "upkeep-connect has not said yet whether it is connected"
)

// NotConnected is why lease messages cannot be sent, when that is the stream to the Upkeep server.
func NotConnected(why string) string {
	return "this machine is not connected to the Upkeep server: " + why
}

// Connection is what the agent knows of its stream to the Upkeep server, as upkeep-connect tells it.
type Connection struct {
	Up    bool      `json:"up"`
	Why   string    `json:"why,omitempty"` // why not
	Since time.Time `json:"since"`
	// Once the server has refused this machine's key: the command that has it let the machine in, and at the latest after how long the
	// agent tries again.
	Add   string `json:"add,omitempty"`
	Again string `json:"again,omitempty"`
}

// account is upkeep-connect's user and group, as the agent found them.
type account struct {
	uid, gid uint32
	why      string // why there are none that the agent can use, or ""
}

// wire is the group's way to the other members, through upkeep-connect. It is a lease.Wire.
type wire struct {
	log      *slog.Logger
	me       string
	now      func() time.Time
	lookup   func() account // upkeep-connect's user and group, as they are now
	settings link.Settings  // what upkeep-connect gets
	key      *keys.Key      // nil if there is none that can be used
	// Why the agent cannot connect, whatever upkeep-connect does, and why it cannot ask every member for the lease; or empty. Both are so
	// until the agent starts again.
	noServer, noLease string

	// mu guards what follows. The engine asks Down with its own lock held, so nobody calls the engine, or what may wait for it,
	// with mu held: each would wait for the other for ever.
	mu        sync.Mutex
	account   account // as it was when the agent made the socket
	conn      *peer   // the upkeep-connect that is connected, or nil
	state     Connection
	lost      int                                       // how many times the connection was lost since the agent started
	open      func(lease.Sealed) (lease.Message, error) // the group's member, as the next two
	receive   func(lease.Message)
	connected func()
	// What the Upkeep server asks of the agent, and the outbox of the runs' messages for it. nil until the agent is ready.
	requests chan *link.Request
	aborts   func(*link.Abort)
	acks     func(*link.Ack)
	again    func()                // the outbox sends again what the server has not acknowledged
	lastSeq  func() uint64         // the last job request the agent answered
	fresh    func()                // has the agent's report sent again, to an upkeep-connect that has just connected
	drops    map[dropKind]*dropped // since report said them, by what was dropped
	leases   allowance             // of what comes in
	asked    allowance
	aborted  allowance
	signs    allowance   // handshakes that the agent signs
	refused  journal.Few // callers on the socket
	changes  journal.Few // lines about upkeep-connect's connection, and its stream
}

// allowance is how much of one kind may come in: so much at once, and more as time goes by.
type allowance struct {
	most, perSecond float64
	left            float64
	filled          time.Time // when left was
}

func newAllowance(most, perSecond float64) allowance {
	return allowance{most: most, perSecond: perSecond, left: most}
}

// take takes one, if there is one left.
func (a *allowance) take(now time.Time) bool {
	if !a.filled.IsZero() && now.After(a.filled) {
		a.left = min(a.most, a.left+now.Sub(a.filled).Seconds()*a.perSecond)
	}
	a.filled = now
	if a.left < 1 {
		return false
	}
	a.left--
	return true
}

// dropped is what was dropped of one kind.
type dropped struct {
	n    int
	last string // why the last one was
}

// peer is one connection of upkeep-connect.
type peer struct {
	conn net.Conn
	pid  int32
	out  chan link.Msg // lease messages and answers, which go first
	bulk chan link.Msg // the runs' messages, which the outbox sends again if they are lost
}

// newWire makes the agent's end of the wire. id is who this machine is, and whom it believes.
func newWire(cfg *agentconfig.Config, id setup.Identity, bootID string, log *slog.Logger, now func() time.Time) *wire {
	few := newAllowance(askedBurst, askedPerMinute/60.)
	w := &wire{log: log, me: cfg.AgentName, now: now, key: id.Key, lookup: lookupAccount, noServer: id.NoServer(cfg.UpkeepServer.Name),
		leases: newAllowance(wireBurst, wirePerSecond), asked: few, aborted: few, signs: few,
		state: Connection{Why: "upkeep-connect has not connected to the agent", Since: now()},
		settings: link.Settings{Name: cfg.AgentName, BootID: bootID, Server: cfg.UpkeepServer.Name, Address: cfg.UpkeepServer.Address,
			ServerKeys: id.Servers(cfg.UpkeepServer.Name), Keepalive: cfg.Connection.Keepalive.Duration,
			ReconnectMin: cfg.Connection.ReconnectMin.Duration, ReconnectMax: cfg.Connection.ReconnectMax.Duration, Config: summary(cfg)}}
	if cfg.Group != nil {
		w.noLease = strings.Join(id.NoMembers(others(cfg)), ". ")
	}
	why := id.KeyWhy
	if why == nil {
		cert, err := id.Key.Certificate()
		if why = err; err == nil {
			w.settings.Certificate = cert.Certificate[0]
		}
	}
	if why != nil {
		w.key, w.noServer = nil, why.Error()
		if cfg.Group != nil {
			w.noLease = why.Error()
		}
	}
	return w
}

// others are the other members of the agent's group.
func others(cfg *agentconfig.Config) []string {
	if cfg.Group == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(cfg.Group.Members), func(m string) bool { return m == cfg.AgentName })
}

// lookupAccount finds upkeep-connect's user and group.
func lookupAccount() account { return accountOf(user.Lookup, user.LookupGroup) }

// accountOf finds upkeep-connect's user and group with those lookups.
func accountOf(lookupUser func(string) (*user.User, error), lookupGroup func(string) (*user.Group, error)) account {
	const restart = ", restart the agent: sudo systemctl restart upkeep-agent"
	u, err := lookupUser(link.User)
	if err != nil {
		return account{why: "upkeep-connect is not installed: there was no user " + link.User + " when the agent started. Once it is" + restart}
	}
	g, err := lookupGroup(link.User)
	if err != nil {
		return account{why: "there was no group " + link.User + " when the agent started. Once there is" + restart}
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(g.Gid, 10, 32)
	switch {
	case errors.Join(err1, err2) != nil:
		return account{why: fmt.Sprintf("user or group %s has an ID that is not a number: %v", link.User, errors.Join(err1, err2))}
	case uid == 0:
		return account{why: "user " + link.User + " has user ID 0, which is root's. Once it has one of its own" + restart}
	case gid == 0:
		return account{why: "group " + link.User + " has group ID 0, which is root's. Once it has one of its own" + restart}
	}
	return account{uid: uint32(uid), gid: uint32(gid)}
}

// to gives the wire's messages to the group's member, and tells it when they can be sent again.
func (w *wire) to(m *lease.Member) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.open, w.receive, w.connected = m.Open, m.Receive, m.Connected
}

// Send seals a message and passes it to upkeep-connect, if it is connected to the Upkeep server. It never waits. A member whose key this
// machine does not know gets none, which Down says.
func (w *wire) Send(m lease.Message) {
	w.mu.Lock()
	p, up := w.conn, w.state.Up
	w.mu.Unlock()
	if p == nil || !up || w.key == nil || m.ToKey == (keys.Hash{}) {
		return
	}
	s, err := lease.Seal(m, w.key)
	if err != nil {
		w.drop(toSend, fmt.Errorf("it cannot be sealed: %w", err))
		return
	}
	select {
	case p.out <- link.Msg{Lease: &link.Lease{To: m.To, Message: sealed.Message(s)}}:
	default:
		w.drop(toSend, errors.New("upkeep-connect does not take them as fast as the agent sends them"))
	}
}

// Down says why the members cannot all be asked for the lease now, or nothing if they can.
func (w *wire) Down() string {
	if w.noLease != "" {
		return w.noLease
	}
	if c := w.Connection(); !c.Up {
		return NotConnected(c.Why)
	}
	return ""
}

// Connection says how it is with the stream.
func (w *wire) Connection() Connection {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.account.why != "":
		return Connection{Why: w.account.why, Since: w.state.Since}
	case w.noServer != "":
		return Connection{Why: w.noServer, Since: w.state.Since}
	}
	return w.state
}

// Lost is how many times the connection to the Upkeep server was lost since the agent started.
func (w *wire) Lost() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lost
}

// changed says whether upkeep-connect's user or group is not what it was when the agent made the socket: then the agent
// takes the wrong one, or none.
func (w *wire) changed() string {
	w.mu.Lock()
	was := w.account
	w.mu.Unlock()
	if w.lookup() != was {
		return "the user or group " + link.User
	}
	return ""
}

// set changes the state, if p is still the one that is connected. It says whether it did.
func (w *wire) set(p *peer, now Connection) bool {
	up, why := now.Up, now.Why
	w.mu.Lock()
	if w.conn != p {
		w.mu.Unlock()
		return false
	}
	was := w.state
	if up != was.Up || why != was.Why {
		if now.Since = was.Since; up != was.Up {
			now.Since = w.now()
		}
		w.state = now
	}
	if was.Up && !up {
		w.lost++
	}
	connected, again := w.connected, w.again
	w.mu.Unlock()
	switch {
	case up && !was.Up:
		if w.changeSays() {
			w.log.Info("connected to the Upkeep server")
		}
		if connected != nil {
			connected() // the others may have waited for this machine
		}
		if again != nil {
			again() // what the server did not acknowledge on the last connection
		}
	case !up && why != notYet && (was.Up || why != was.Why): // it says soon, and that is logged
		if w.changeSays() {
			w.log.Warn(NotConnected(why), "why", why)
		}
	}
	return true
}

// changeSays says whether one more line about upkeep-connect's connection or its stream may go into the log now. report says how many
// more there were, and how it is.
func (w *wire) changeSays() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changes.Take(w.now(), wireChanges)
}

// dropKind is what was dropped, as report says it.
type dropKind struct{ thing, which string }

var (
	toSend      = dropKind{"lease message", "to send"}
	cameIn      = dropKind{"lease message", "that came in"}
	jobRequests = dropKind{"job request", "from the Upkeep server"}
	runAborts   = dropKind{"abort", "from the Upkeep server"}
)

// drop counts a message that was dropped, and why. report says so.
func (w *wire) drop(what dropKind, why error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.drops == nil {
		w.drops = map[dropKind]*dropped{}
	}
	d := w.drops[what]
	if d == nil {
		d = &dropped{}
		w.drops[what] = d
	}
	d.n++
	d.last = why.Error()
}

// report says what was dropped since it last did: how many, and why the last one was. And how many callers on the socket
// were refused, and how often the connection changed, that were not logged one by one.
func (w *wire) report() {
	w.mu.Lock()
	drops, unsaid, changes := w.drops, w.refused.Unsaid(), w.changes.Unsaid()
	w.drops = nil
	w.mu.Unlock()
	for _, what := range slices.SortedFunc(maps.Keys(drops), func(a, b dropKind) int {
		return cmp.Or(cmp.Compare(a.thing, b.thing), cmp.Compare(a.which, b.which))
	}) {
		d := drops[what]
		w.log.Warn(fmt.Sprintf("dropped %s %s; the last because %s", count(d.n, what.thing), what.which, d.last), "count", d.n,
			"last", d.last)
	}
	if changes > 0 {
		now := "this machine is connected to the Upkeep server"
		if c := w.Connection(); !c.Up {
			now = NotConnected(c.Why)
		}
		w.log.Warn(fmt.Sprintf("the connection comes and goes: %s about it, which are not in the log one by one. Now %s", count(changes, "more line"), now),
			"count", changes)
	}
	if unsaid > 0 {
		w.log.Warn(fmt.Sprintf("refused %s on the socket for upkeep-connect, which are not in the log one by one",
			count(unsaid, "more caller")), "count", unsaid)
	}
}

// count says how many things there are.
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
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

// listen makes the socket for upkeep-connect, for root and the group upkeep-connect. Without that user and group it
// makes none, and the wire says why.
func (w *wire) listen(path string) (*net.UnixListener, error) {
	a := w.lookup()
	w.mu.Lock()
	w.account = a
	w.mu.Unlock()
	if a.why != "" {
		return nil, nil
	}
	return listenFor(path, 0o660, int(a.gid))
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
	return local.Listen(path, mode, gid)
}

// serve takes upkeep-connect's connections until the listener is closed. A newer one takes the place of the older.
func (w *wire) serve(l *net.UnixListener) {
	places := make(chan struct{}, wireConns)
	for {
		conn, err := l.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			w.log.Error("cannot take a connection on the socket for upkeep-connect", "error", err)
			time.Sleep(time.Second)
			continue
		}
		cred, err := local.Peer(conn)
		if err == nil {
			err = w.admit(cred)
		}
		if err == nil {
			select {
			case places <- struct{}{}:
			default:
				err = fmt.Errorf("PID %d is refused, as there are %d connections already", cred.Pid, wireConns)
			}
		}
		if err != nil {
			w.refuse(err)
			conn.Close()
			continue
		}
		go func() {
			defer func() { <-places }()
			w.handle(conn, cred.Pid)
		}()
	}
}

// admit says why a caller is not upkeep-connect, or nil if it is. The user is looked up again: one that was made anew
// since the agent started may have other IDs, and its old ones another user.
func (w *wire) admit(cred *syscall.Ucred) error {
	w.mu.Lock()
	was := w.account
	w.mu.Unlock()
	switch {
	case w.lookup() != was:
		return fmt.Errorf("PID %d is refused, as the user or group %s is not what it was when the agent started. To use the "+
			"new one, restart the agent: sudo systemctl restart upkeep-agent", cred.Pid, link.User)
	case cred.Uid != was.uid:
		return fmt.Errorf("PID %d is user ID %d, and only user %s may connect here", cred.Pid, cred.Uid, link.User)
	}
	return nil
}

// refuse logs why a caller was refused, for the first few each minute. The rest are counted, and report says so.
func (w *wire) refuse(err error) {
	w.mu.Lock()
	logged := w.refused.Take(w.now(), wireRefusals)
	w.mu.Unlock()
	if logged {
		w.log.Warn("refused on the socket for upkeep-connect", "error", err)
	}
}

// handle is one connection of upkeep-connect, until it ends.
func (w *wire) handle(conn net.Conn, pid int32) {
	p := &peer{conn: conn, pid: pid, out: make(chan link.Msg, wireQueue), bulk: make(chan link.Msg, 2)}
	settings := w.settings
	w.mu.Lock()
	lastSeq := w.lastSeq
	w.mu.Unlock()
	if lastSeq != nil {
		settings.LastSeq = lastSeq() // without the lock: the engine asks the wire with its own held
	}
	p.out <- link.Msg{Settings: &settings}
	w.mu.Lock()
	old := w.conn
	w.conn = p
	w.mu.Unlock()
	w.set(p, Connection{Why: notYet})
	w.mu.Lock()
	fresh := w.fresh
	w.mu.Unlock()
	if fresh != nil {
		fresh() // after the settings, which come first
	}
	if old != nil { // after the state is the newer one's, so that nothing of the older one's changes it
		old.conn.Close()
		if w.changeSays() {
			w.log.Warn(fmt.Sprintf("upkeep-connect connected again, as PID %d, and the agent ended the connection of PID %d. "+
				"If this repeats, two of them are running", pid, old.pid), "pid", pid, "old", old.pid)
		}
	} else if w.changeSays() {
		w.log.Info(fmt.Sprintf("upkeep-connect connected to the agent, as PID %d", pid), "pid", pid)
	}
	done, wrote := make(chan struct{}), make(chan error, 1) // why the agent stopped writing to it
	defer close(done)
	go func() {
		for {
			var m link.Msg
			select { // lease messages and answers first
			case <-done:
				return
			case m = <-p.out:
			default:
				select {
				case <-done:
					return
				case m = <-p.out:
				case m = <-p.bulk:
				}
			}
			err := conn.SetWriteDeadline(time.Now().Add(wireWrite))
			if err == nil {
				err = link.Write(conn, m)
			}
			if err != nil {
				wrote <- err
				conn.Close() // which ends the read
				return
			}
		}
	}()
	r := link.NewReader(conn, link.ToAgent, link.KindLease|link.KindState|link.KindRequest|link.KindAbort|link.KindAck|link.KindSign)
	var err error
	for {
		var m link.Msg
		if m, err = r.Read(); err != nil {
			break
		}
		switch {
		case m.State != nil && m.State.Up:
			w.set(p, Connection{Up: true})
		case m.State != nil:
			c := Connection{Why: plain(m.State.Why)}
			if m.State.Refused && w.key != nil {
				c.Add, c.Again = "sudo upkeep-server add "+w.key.Line(), agentconfig.Duration{Duration: w.settings.ReconnectMax}.String()
			}
			w.set(p, c)
		case m.Sign != nil:
			select {
			case p.out <- link.Msg{Signed: w.sign(m.Sign.Hash)}:
			default: // upkeep-connect does not read, and tries another handshake later
			}
		case m.Lease != nil:
			w.take(m.Lease)
		case m.Request != nil:
			w.request(m.Request)
		case m.Abort != nil:
			w.mu.Lock()
			abort, ok := w.aborts, w.aborted.take(w.now())
			w.mu.Unlock()
			if !ok {
				w.drop(runAborts, errTooMany)
			} else if abort != nil {
				abort(m.Abort) // which only queues it
			}
		case m.Ack != nil:
			w.mu.Lock()
			ack := w.acks
			w.mu.Unlock()
			if ack != nil {
				ack(m.Ack)
			}
		}
	}
	conn.Close()
	var why error
	select {
	case why = <-wrote:
	default:
	}
	if w.set(p, Connection{Why: ended(err, why)}) {
		w.mu.Lock()
		if w.conn == p {
			w.conn = nil
		}
		w.mu.Unlock()
	}
}

// ended says who ended a connection of upkeep-connect, and why. read is why the agent's read ended, and wrote why its
// writes did, if they did.
func ended(read, wrote error) string {
	switch {
	case errors.Is(wrote, os.ErrDeadlineExceeded):
		return fmt.Sprintf("upkeep-connect read nothing for %s, so the agent ended the connection", wireWrite)
	case wrote != nil:
		return "the agent ended the connection, as it cannot write to upkeep-connect: " + wrote.Error()
	case errors.Is(read, io.EOF), errors.Is(read, net.ErrClosed):
		return "upkeep-connect ended its connection to the agent"
	}
	return "the agent ended the connection, as upkeep-connect sent " + plain(read.Error()) +
		". Are upkeep-agent and upkeep-connect of the same version?"
}

// sign signs upkeep-connect's part of a handshake with the Upkeep server, only so often. What it signs can be nothing else: see
// keys.Key.SignHandshake.
func (w *wire) sign(hash []byte) *link.Signed {
	w.mu.Lock()
	ok := w.signs.take(w.now())
	w.mu.Unlock()
	s := &link.Signed{Hash: hash}
	var err error
	switch {
	case !ok:
		err = fmt.Errorf("it signs %d handshakes at once, and then %d a minute", askedBurst, askedPerMinute)
	case w.key == nil:
		err = errors.New("this machine has no key that can be used")
	default:
		s.Sig, err = w.key.SignHandshake(hash)
	}
	if err != nil {
		s.Why = err.Error()
	}
	return s
}

// take opens a lease message from another member, and gives it to the group's member if it is good. Only so many are
// opened each second.
func (w *wire) take(l *link.Lease) {
	w.mu.Lock()
	open := w.open
	ok := w.leases.take(w.now()) // the wire's, whichever connection of upkeep-connect passes the message on
	w.mu.Unlock()
	if !ok {
		w.drop(cameIn, fmt.Errorf("upkeep-connect passes on more than %d a second", wirePerSecond))
		return
	}
	if w.key == nil || open == nil {
		return
	}
	m, err := open(lease.Sealed(l.Message))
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

// errTooMany is why a job request or an abort is dropped before the agent looks at it.
var errTooMany = fmt.Errorf("the agent takes %d of them at once, and then %d a minute", askedBurst, askedPerMinute)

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
		s = "upkeep-connect does not say why"
	}
	return s
}

// serveServer takes what the Upkeep server asks of the agent from now on: job requests, which go to requests, aborts,
// which aborts must take without waiting, and acknowledgements. again sends what the server has not acknowledged, after a
// new connection.
func (w *wire) serveServer(requests chan *link.Request, aborts func(*link.Abort), acks func(*link.Ack), again func(), lastSeq func() uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests, w.aborts, w.acks, w.again, w.lastSeq = requests, aborts, acks, again, lastSeq
}

// reports takes what has the agent's report sent again, to each upkeep-connect that connects from now on.
func (w *wire) reports(fresh func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fresh = fresh
}

// request passes a job request on to the agent, which answers them one at a time, in order. One that does not fit in the
// queue, or that is one too many, is dropped: the server asks again, and the same number gets the same answer.
func (w *wire) request(q *link.Request) {
	w.mu.Lock()
	requests, ok := w.requests, w.asked.take(w.now())
	w.mu.Unlock()
	if !ok {
		w.drop(jobRequests, errTooMany)
		return
	}
	if requests == nil {
		return
	}
	select {
	case requests <- q:
	default:
		w.log.Warn("the Upkeep server asks for more jobs than the agent answers; one was dropped, and is asked for again",
			"request", q.Seq, "job", plain(q.Job))
	}
}

// post passes a message for the Upkeep server to upkeep-connect, if it is connected to the server, and an answer or the
// agent's report as long as upkeep-connect is connected to the agent, which then has the number for its next Hello, and the
// report for after it. A run's messages go after lease messages, answers and reports. It never waits, and says whether it
// was taken.
func (w *wire) post(m link.Msg) bool {
	w.mu.Lock()
	p, up := w.conn, w.state.Up
	w.mu.Unlock()
	if p == nil || !up && m.Answer == nil && m.Status == nil {
		return false
	}
	q := p.out
	if m.Runs != nil {
		q = p.bulk
	}
	select {
	case q <- m:
		return true
	default:
		return false
	}
}
