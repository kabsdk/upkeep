package agent

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/setup"
)

// logs is what a test's agent logged.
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

// known is who knows each other: the Upkeep server and some agents, each with its key.
type known struct {
	server *keys.Key
	all    []*member
}

func newKey(t *testing.T, kind keys.Kind, name string) *keys.Key {
	t.Helper()
	k, err := keys.New(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newKnown(t *testing.T) *known {
	t.Helper()
	return &known{server: newKey(t, keys.Server, "upkeep.example.com")}
}

// member is one agent's machine.
type member struct {
	*known
	name string
	key  *keys.Key
	dir  string // with its key and its list of machines
}

func newMember(t *testing.T, k *known, name string) *member {
	t.Helper()
	m := &member{known: k, name: name, key: newKey(t, keys.Agent, name), dir: t.TempDir()}
	k.all = append(k.all, m)
	file, err := m.key.File()
	if err != nil {
		t.Fatal(err)
	}
	m.write(t, "agent.key", string(file))
	return m
}

func (m *member) write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// identity is what the agent reads of who it is, with a list that has all who are known by now, or these lines.
func (m *member) identity(t *testing.T, lines ...string) setup.Identity {
	t.Helper()
	if len(lines) == 0 {
		lines = append(lines, m.server.Line())
		for _, o := range m.all {
			lines = append(lines, o.key.Line())
		}
	}
	m.write(t, "machines", strings.Join(lines, "\n")+"\n")
	return m.machine().Identity(m.name)
}

func (m *member) machine() setup.Machine {
	return setup.Machine{Program: "upkeep-agent", Kind: keys.Agent, Files: agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: m.dir},
		AgentKey: filepath.Join(m.dir, "agent.key"), List: filepath.Join(m.dir, "machines")}
}

func (m *member) config(server string) *agentconfig.Config {
	c := &agentconfig.Config{AgentName: m.name, UpkeepServer: agentconfig.Server{Name: "upkeep.example.com", Address: server}}
	c.Text, c.Runs.MaxOutput.Bytes = "agent_name: "+m.name+"\n", 1<<20
	c.Connection.Keepalive.Duration, c.Connection.ReconnectMin.Duration, c.Connection.ReconnectMax.Duration = 30*time.Second, time.Second, 2*time.Second
	return c
}

// ask is a message from m to another member.
func (m *member) ask(to *member) lease.Message {
	return lease.Message{Kind: lease.Ask, From: m.name, To: to.name, ToKey: to.key.Hash(), Lease: lease.Lease{ID: "l1", By: "root", Since: start}}
}

// seals is that message, as m's agent sends it.
func (m *member) seals(t *testing.T, msg lease.Message) *link.Lease {
	t.Helper()
	s, err := lease.Seal(msg, m.key)
	if err != nil {
		t.Fatal(err)
	}
	return &link.Lease{To: msg.To, Message: sealed.Message(s)}
}

// group is m's place in the group of all who are known by now.
func (m *member) group(id setup.Identity) lease.Group {
	g := lease.Group{Block: "block", Keys: id.Agents()}
	for _, o := range m.all {
		g.Members = append(g.Members, o.name)
	}
	return g
}

func (m *member) joins(t *testing.T, id setup.Identity, w lease.Wire) *lease.Member {
	t.Helper()
	lm, err := lease.Join(filepath.Join(t.TempDir(), "lease.json"), m.name, "boot-"+m.name, m.group(id), w, slog.New(slog.DiscardHandler),
		func(lease.Lease, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return lm
}

// start is when a wired's clock starts.
var start = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// wired is a member's wire, listening on a socket of its own for upkeep-connect, as the user who runs the test.
type wired struct {
	*wire
	path      string
	logs      *logs
	got       chan lease.Message
	connected atomic.Int32
	later     atomic.Int64            // how far its clock is ahead of start
	user      atomic.Pointer[account] // upkeep-connect's user and group, as they are now
}

func newWired(t *testing.T, m *member, server string) *wired {
	t.Helper()
	return newWiredFor(t, m, server, uint32(os.Getuid()))
}

// newWiredFor takes upkeep-connect's connections only from the user ID uid.
func newWiredFor(t *testing.T, m *member, server string, uid uint32) *wired {
	t.Helper()
	return newWiredAs(t, m, m.identity(t), server, account{uid: uid, gid: uint32(os.Getgid())})
}

// newWiredAs is the wire of a member with that identity, for whom upkeep-connect's user and group are a.
func newWiredAs(t *testing.T, m *member, id setup.Identity, server string, a account) *wired {
	t.Helper()
	w := &wired{logs: &logs{}, got: make(chan lease.Message, 64)}
	w.wire = newWire(m.config(server), id, "boot-"+m.name, slog.New(slog.NewTextHandler(w.logs, nil)),
		func() time.Time { return start.Add(time.Duration(w.later.Load())) })
	w.receive, w.open = func(msg lease.Message) { w.got <- msg }, m.joins(t, id, w.wire).Open
	w.wire.connected = func() { w.connected.Add(1) }
	w.user.Store(&a)
	w.lookup = func() account { return *w.user.Load() }
	w.path = filepath.Join(t.TempDir(), "run", "connect.sock")
	l, err := w.listen(w.path)
	if err != nil {
		t.Fatal(err)
	}
	if l != nil {
		t.Cleanup(func() { l.Close() })
		go w.serve(l)
	}
	return w
}

// fakeConnect is upkeep-connect, as the agent sees it.
type fakeConnect struct {
	t    *testing.T
	conn net.Conn
	r    *link.Reader
}

func dialWire(t *testing.T, path string) *fakeConnect {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &fakeConnect{t: t, conn: conn, r: link.NewReader(conn, link.ToConnect, link.KindSettings|link.KindLease|link.KindSigned|link.KindAnswer)}
}

func (f *fakeConnect) read() link.Msg {
	f.t.Helper()
	f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	m, err := f.r.Read()
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fakeConnect) send(m link.Msg) {
	f.t.Helper()
	if err := link.Write(f.conn, m); err != nil {
		f.t.Fatal(err)
	}
}

// eventually waits until ok, or fails.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (w *wired) downSays(t *testing.T, says string) {
	t.Helper()
	eventually(t, "Down says "+says, func() bool { return strings.Contains(w.Down(), says) })
}

// next is the next lease message that the wire gives the group's member.
func (w *wired) next(t *testing.T) lease.Message {
	t.Helper()
	select {
	case m := <-w.got:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no lease message")
		return lease.Message{}
	}
}

func TestWire(t *testing.T) {
	k := newKnown(t)
	a, b, c := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com"), newMember(t, k, "c.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	w.downSays(t, NotConnected("upkeep-connect has not connected to the agent"))
	w.Send(a.ask(c)) // dropped: there is nobody to send it to

	f := dialWire(t, w.path)
	s := f.read().Settings
	mine, err := a.key.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	want := link.Settings{Name: a.name, BootID: "boot-a.example.com", Server: "upkeep.example.com", Address: "upkeep.example.com:8443",
		Certificate: mine.Certificate[0], ServerKeys: []keys.Hash{k.server.Hash()},
		Keepalive: 30 * time.Second, ReconnectMin: time.Second, ReconnectMax: 2 * time.Second}
	if s == nil || s.Config == nil || s.Config.Group != "" || len(s.Config.Jobs) != 0 {
		t.Fatalf("settings %+v", s)
	}
	rest := *s
	rest.Config = nil
	if !reflect.DeepEqual(rest, want) {
		t.Fatalf("settings %+v", s)
	}
	w.downSays(t, NotConnected("upkeep-connect has not said yet whether it is connected"))
	w.Send(a.ask(c)) // dropped: not connected to the server yet

	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" && w.connected.Load() == 1 })
	logged := w.logs.String()
	if !strings.Contains(logged, fmt.Sprintf(`msg="upkeep-connect connected to the agent, as PID %d"`, os.Getpid())) ||
		strings.Contains(logged, "has not said yet") { // which it does at once, and that is logged
		t.Fatal(logged)
	}
	if c, n := w.Connection(), w.Lost(); !c.Up || c.Why != "" || n != 0 {
		t.Fatalf("%+v, lost %d times", c, n)
	}
	out := a.ask(b)
	w.Send(lease.Message{Kind: lease.Ask, From: a.name, To: "d.example.com", Lease: out.Lease}) // not sent: nobody has its key
	w.Send(out)
	l := f.read().Lease
	if l == nil || l.To != b.name { // and none of those before
		t.Fatalf("%+v", l)
	}
	from := func(m *member, msg lease.Message) lease.Message { msg.Key = m.key.Hash(); return msg }
	if got, err := b.joins(t, b.identity(t), w.wire).Open(lease.Sealed(l.Message)); err != nil || !reflect.DeepEqual(got, from(a, out)) {
		t.Fatalf("b opens %+v: %v", got, err)
	}

	in := b.ask(a)
	good := b.seals(t, in)
	f.send(link.Msg{Lease: good})
	if got := w.next(t); !reflect.DeepEqual(got, from(b, in)) {
		t.Fatalf("got %+v", got)
	}

	// What does not open is dropped, and said every so often, with how many.
	other := b.seals(t, b.ask(c))
	bad := *good
	bad.Sig = other.Sig
	other.To = a.name
	for _, m := range []*link.Lease{other, &bad, {To: a.name, Message: sealed.Message{Body: []byte("{}")}}} {
		f.send(link.Msg{Lease: m})
	}
	f.send(link.Msg{Lease: good})
	if got := w.next(t); !reflect.DeepEqual(got, from(b, in)) { // and none of the three before it
		t.Fatalf("got %+v", got)
	}
	w.wire.report()
	if logged := w.logs.String(); !strings.Contains(logged, `msg="dropped 3 lease messages that came in; the last because a lease message without a key that can be read" count=3`) {
		t.Fatal(logged)
	}

	f.send(link.Msg{State: &link.State{Why: "the Upkeep server at x: \x1b[31mno\n"}})
	w.downSays(t, NotConnected("the Upkeep server at x: ?[31mno?"))
	f.send(link.Msg{State: &link.State{}})
	w.downSays(t, NotConnected("upkeep-connect does not say why"))

	f.conn.Close()
	w.downSays(t, NotConnected("upkeep-connect ended its connection to the agent"))
	eventually(t, "the log says why", func() bool { // it does so just after the state has changed
		return strings.Contains(w.logs.String(), `msg="this machine is not connected to the Upkeep server: upkeep-connect ended its connection to the agent"`)
	})
	if n := w.Lost(); n != 1 { // once, though it said why three times
		t.Errorf("lost %d times", n)
	}
}

// A newer connection of upkeep-connect takes the place of the older one.
func TestWireAgain(t *testing.T) {
	k := newKnown(t)
	a := newMember(t, k, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	old := dialWire(t, w.path)
	old.read()
	old.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" })
	newer := dialWire(t, w.path)
	newer.read()
	w.downSays(t, "upkeep-connect has not said yet whether it is connected")
	old.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := old.r.Read(); !errors.Is(err, io.EOF) {
		t.Fatalf("the agent did not end the older connection: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // for the end of the older one, which changes nothing
	w.downSays(t, "upkeep-connect has not said yet whether it is connected")
	newer.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected again", func() bool { return w.Down() == "" && w.connected.Load() == 2 })
	if !strings.Contains(w.logs.String(), fmt.Sprintf("upkeep-connect connected again, as PID %d, and the agent ended the connection of PID %[1]d. "+
		"If this repeats, two of them are running", os.Getpid())) {
		t.Fatal(w.logs)
	}
	if n := w.Lost(); n != 1 {
		t.Errorf("lost %d times", n)
	}
}

// Only upkeep-connect's user may connect, and what it sends is read strictly.
func TestWireRefuses(t *testing.T) {
	k := newKnown(t)
	a := newMember(t, k, "a.example.com")
	other := newWiredFor(t, a, "upkeep.example.com:8443", uint32(os.Getuid())+1)
	f := dialWire(t, other.path)
	f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := f.r.Read(); err == nil {
		t.Fatal("another user got the settings")
	}
	eventually(t, "refused", func() bool {
		return strings.Contains(other.logs.String(), fmt.Sprintf(`msg="refused on the socket for upkeep-connect" error="PID %d is user ID %d, and only user upkeep-connect may connect here"`,
			os.Getpid(), os.Getuid()))
	})

	w := newWired(t, a, "upkeep.example.com:8443")
	for _, line := range []string{
		`{"settings":{"name":"x"}}`,   // a kind that the agent does not take
		`{"lease":{"to":""}}`,         // for nobody
		`{"state":{"up":true,"x":1}}`, // a field that is not known
		strings.Repeat("x", link.ToAgent+2),
	} {
		says := NotConnected("the agent ended the connection, as upkeep-connect sent ")
		f := dialWire(t, w.path)
		f.read()
		if _, err := f.conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := f.r.Read(); err == nil {
			t.Fatalf("%.40s: the connection goes on", line)
		}
		w.downSays(t, says)
		if !strings.Contains(w.Down(), "Are upkeep-agent and upkeep-connect of the same version?") {
			t.Fatal(w.Down())
		}
	}
}

// Who ended a connection, and why.
func TestWireEnded(t *testing.T) {
	for _, c := range []struct {
		read, wrote error
		says        string
	}{
		{io.EOF, nil, "upkeep-connect ended its connection to the agent"},
		{net.ErrClosed, os.ErrDeadlineExceeded, "upkeep-connect read nothing for 10s, so the agent ended the connection"},
		{net.ErrClosed, syscall.EPIPE, "the agent ended the connection, as it cannot write to upkeep-connect: broken pipe"},
		{errors.New("a line with \x1b"), nil, "the agent ended the connection, as upkeep-connect sent a line with ?. Are upkeep-agent and upkeep-connect of the same version?"},
	} {
		if got := ended(c.read, c.wrote); got != c.says {
			t.Errorf("%v, %v: got %q", c.read, c.wrote, got)
		}
	}
}

// Whom this machine does not know, by its files, is said instead of what upkeep-connect says, and until the agent starts again.
func TestWireCant(t *testing.T) {
	k := newKnown(t)
	a, b, c := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com"), newMember(t, k, "c.example.com")
	mine, server := a.key.Line(), k.server.Line()
	const until = ". Until then nobody in the group gets the lease"
	for _, x := range []struct {
		name   string
		does   func(m *member) // to its files
		lines  []string        // of its list
		server string          // why it cannot connect, or empty
		lease  string          // why it cannot ask for the lease, or empty
		none   bool            // it has no key
	}{
		{name: "all there", lines: []string{server, b.key.Line(), c.key.Line()}},
		{name: "no line for the server", lines: []string{mine, b.key.Line(), c.key.Line()},
			server: "/machines has no line that counts for the Upkeep server, upkeep.example.com. On that machine, sudo upkeep-server key prints it"},
		{name: "no line for a member", lines: []string{server, b.key.Line()},
			lease: "/machines has no line that counts for c.example.com, from this machine's group. On each machine, sudo upkeep-agent key prints its line" + until},
		{name: "a member without a key", lines: []string{server, b.key.Line(), "agent c.example.com none"},
			lease: "/machines has no key (none) for c.example.com, from this machine's group" + until},
		{name: "no key", does: func(m *member) { os.Remove(filepath.Join(m.dir, "agent.key")) }, lines: []string{server, b.key.Line(), c.key.Line()},
			server: "/agent.key: sudo upkeep-agent key makes it, and prints this machine's line for the others",
			lease:  "/agent.key: sudo upkeep-agent key makes it, and prints this machine's line for the others", none: true},
		{name: "a key that others can read", does: func(m *member) { os.Chmod(filepath.Join(m.dir, "agent.key"), 0o644) }, lines: []string{server, b.key.Line(), c.key.Line()},
			server: "/agent.key cannot be used", lease: "/agent.key cannot be used", none: true},
		{name: "a list that others can write", does: func(m *member) { os.Chmod(filepath.Join(m.dir, "machines"), 0o666) }, lines: []string{server, b.key.Line(), c.key.Line()},
			server: "/machines is writable by its group and others", lease: "/machines is writable by its group and others"},
	} {
		t.Run(x.name, func(t *testing.T) {
			m := &member{known: k, name: a.name, key: a.key, dir: t.TempDir()}
			file, err := a.key.File()
			if err != nil {
				t.Fatal(err)
			}
			m.write(t, "agent.key", string(file))
			id := m.identity(t, x.lines...)
			if x.does != nil {
				x.does(m)
				id = m.machine().Identity(m.name)
			}
			cfg := m.config("x:1")
			cfg.Group = &agentconfig.Group{Name: "web", Members: []string{a.name, b.name, c.name}}
			w := newWire(cfg, id, "b", slog.New(slog.DiscardHandler), func() time.Time { return start })
			w.state = Connection{Up: true, Since: start} // whatever upkeep-connect says
			if got := w.Connection(); got.Up != (x.server == "") || !strings.Contains(got.Why, x.server) || !got.Since.Equal(start) {
				t.Errorf("the connection: %+v", got)
			}
			down := x.lease
			if down == "" && x.server != "" {
				down = x.server
			}
			if got := w.Down(); (got == "") != (down == "") || !strings.Contains(got, down) {
				t.Errorf("Down: %s", got)
			}
			if none := len(w.settings.Certificate) == 0; none != x.none || w.key == nil != x.none {
				t.Errorf("upkeep-connect gets a certificate: %v, and the key is there: %v", !none, w.key != nil)
			}
			if x.server != "" && !x.none && len(w.settings.ServerKeys) != 0 {
				t.Errorf("upkeep-connect gets the server's keys %v", w.settings.ServerKeys)
			}
		})
	}
	w := newWire(a.config("x:1"), a.identity(t, server), "b", slog.New(slog.DiscardHandler), func() time.Time { return start })
	if w.noLease != "" { // a single asks nobody
		t.Error(w.noLease)
	}
}

// Without its key the agent neither sends nor opens anything, and signs nothing.
func TestWireWithoutKey(t *testing.T) {
	k := newKnown(t)
	a, b := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com")
	os.Remove(filepath.Join(a.dir, "agent.key"))
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	f.send(link.Msg{State: &link.State{Up: true}})
	w.Send(a.ask(b))
	f.send(link.Msg{Lease: b.seals(t, b.ask(a))})
	f.send(link.Msg{Sign: &link.Sign{Hash: make([]byte, 32)}})
	if s := f.read().Signed; s == nil || len(s.Sig) != 0 || s.Why != "this machine has no key that can be used" { // and not a lease message
		t.Fatalf("%+v", s)
	}
	if len(w.got) != 0 {
		t.Error("it opened a lease message")
	}
}

// The agent signs upkeep-connect's part of a handshake with the server, and nothing else: whatever it gets, it is signed as that. And
// only so often.
func TestWireSigns(t *testing.T) {
	k := newKnown(t)
	a := newMember(t, k, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	asks := func(hash []byte) *link.Signed {
		t.Helper()
		f.send(link.Msg{Sign: &link.Sign{Hash: hash}})
		s := f.read().Signed
		if s == nil || !bytes.Equal(s.Hash, hash) {
			t.Fatalf("got %+v", s)
		}
		return s
	}
	covers := func(hash []byte) []byte { // RFC 8446, 4.4.3
		return append([]byte(strings.Repeat(" ", 64)+"TLS 1.3, client CertificateVerify\x00"), hash...)
	}
	for _, n := range []int{32, 48} {
		hash := bytes.Repeat([]byte{7}, n)
		s := asks(hash)
		if s.Why != "" || mldsa.Verify(a.key.Main.PublicKey(), covers(hash), s.Sig, nil) != nil {
			t.Errorf("%d bytes: %s", n, s.Why)
		}
		if mldsa.Verify(a.key.Main.PublicKey(), hash, s.Sig, nil) == nil {
			t.Error("it signs what upkeep-connect gives it as it is")
		}
	}
	for _, n := range []int{0, 31, 33, 64} {
		if s := asks(make([]byte, n)); len(s.Sig) != 0 || s.Why != fmt.Sprintf("a handshake's hash has 32 or 48 bytes, and not %d", n) {
			t.Errorf("%d bytes: %+v", n, s)
		}
	}
	hash := make([]byte, 32)
	for i := 6; i < askedBurst; i++ {
		if s := asks(hash); s.Why != "" {
			t.Fatalf("after %d: %s", i, s.Why)
		}
	}
	const many = "it signs 60 handshakes at once, and then 20 a minute"
	if s := asks(hash); len(s.Sig) != 0 || s.Why != many {
		t.Errorf("one too many: %+v", s)
	}
	f = dialWire(t, w.path) // a newer connection does not begin anew
	f.read()
	if s := asks(hash); s.Why != many {
		t.Errorf("one too many on another connection: %+v", s)
	}
	w.later.Store(int64(3 * time.Second))
	if s := asks(hash); s.Why != "" {
		t.Errorf("3 seconds later: %s", s.Why)
	}
	if s := asks(hash); s.Why != many {
		t.Errorf("and one more: %+v", s)
	}
}

// upkeep-connect never gets this machine's key, in whatever the agent says to it.
func TestWireGivesNoKey(t *testing.T) {
	k := newKnown(t)
	a, b := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	conn, err := net.Dial("unix", w.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, m := range []link.Msg{{State: &link.State{Up: true}}, {Sign: &link.Sign{Hash: make([]byte, 32)}}, {Lease: b.seals(t, b.ask(a))}, {State: &link.State{Refused: true, Why: "x"}}} {
		if err := link.Write(conn, m); err != nil {
			t.Fatal(err)
		}
	}
	w.next(t)
	w.downSays(t, NotConnected("x"))
	w.Send(a.ask(b))
	conn.SetReadDeadline(time.Now().Add(time.Second))
	said, _ := io.ReadAll(conn)
	if !bytes.Contains(said, []byte(`"settings"`)) || !bytes.Contains(said, []byte(`"signed"`)) {
		t.Fatalf("%.300s", said)
	}
	secret := a.key.Main.Bytes() // the seed
	for _, x := range [][]byte{secret, []byte(base64.StdEncoding.EncodeToString(secret)), []byte(hex.EncodeToString(secret))} {
		if len(x) < 32 || bytes.Contains(said, x[:32]) {
			t.Errorf("it says the key: %d bytes", len(x))
		}
	}
}

// When the server refused this machine's key, upkeep-agent status has the whole command for the server's machine.
func TestWireRefused(t *testing.T) {
	k := newKnown(t)
	a := newMember(t, k, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	f.send(link.Msg{State: &link.State{Refused: true, Why: "the Upkeep server at x:1 closed the connection"}})
	w.downSays(t, NotConnected("the Upkeep server at x:1 closed the connection"))
	if c := w.Connection(); c.Add != "sudo upkeep-server add "+a.key.Line() || c.Again != "2s" {
		t.Errorf("%+v", c)
	}
	f.send(link.Msg{State: &link.State{Why: "the Upkeep server at x:1: connection refused"}})
	w.downSays(t, "connection refused")
	if c := w.Connection(); c.Add != "" || c.Again != "" {
		t.Errorf("%+v", c)
	}
}

// What was dropped is said every so often, with how many of each.
func TestWireWatch(t *testing.T) {
	k := newKnown(t)
	w := newWired(t, newMember(t, k, "a.example.com"), "upkeep.example.com:8443")
	w.drop(cameIn, errors.New("first"))
	w.drop(cameIn, errors.New("second"))
	w.drop(toSend, errors.New("upkeep-connect does not take them as fast as the agent sends them"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.watch(ctx, 10*time.Millisecond)
	eventually(t, "the drops are said", func() bool {
		l := w.logs.String()
		return strings.Contains(l, `msg="dropped 2 lease messages that came in; the last because second" count=2`) &&
			strings.Contains(l, `msg="dropped 1 lease message to send; the last because upkeep-connect does not take them as fast as the agent sends them" count=1`)
	})
	time.Sleep(50 * time.Millisecond)
	if n := strings.Count(w.logs.String(), "dropped"); n != 2 {
		t.Fatalf("said %d times:\n%s", n, w.logs)
	}
}

// upkeep-connect passes on only so many lease messages each second, whichever connection it is. The rest are dropped
// before they are opened.
func TestWireRate(t *testing.T) {
	k := newKnown(t)
	a, b := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	junk := link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message{Body: []byte("{}")}}}
	for range wireBurst - 1 {
		f.send(junk)
	}
	eventually(t, "all read", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.drops[cameIn] != nil && w.drops[cameIn].n == wireBurst-1
	})
	g := dialWire(t, w.path) // a newer connection does not begin anew
	g.read()
	in := b.ask(a)
	good := b.seals(t, in)
	in.Key = b.key.Hash()
	g.send(link.Msg{Lease: good}) // the last of the burst
	if got := w.next(t); !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v", got)
	}
	g.send(link.Msg{Lease: good})
	g.send(junk)
	eventually(t, "both dropped", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.drops[cameIn].n == wireBurst+1
	})
	w.later.Store(int64(time.Second / wirePerSecond)) // one more
	g.send(link.Msg{Lease: good})
	if got := w.next(t); !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v", got)
	}
	w.report()
	if l := w.logs.String(); !strings.Contains(l, `msg="dropped 101 lease messages that came in; the last because upkeep-connect passes on more than 20 a second" count=101`) {
		t.Fatal(l)
	}
}

// Who is not upkeep-connect is refused, and logged; after the first few each minute, only counted.
func TestWireRefusals(t *testing.T) {
	k := newKnown(t)
	w := newWiredFor(t, newMember(t, k, "a.example.com"), "upkeep.example.com:8443", uint32(os.Getuid())+1)
	for range wireRefusals + 2 {
		f := dialWire(t, w.path)
		f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := f.r.Read(); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	w.report()
	l := w.logs.String()
	if n := strings.Count(l, "refused on the socket"); n != wireRefusals ||
		!strings.Contains(l, `msg="refused 2 more callers on the socket for upkeep-connect, which are not in the log one by one" count=2`) {
		t.Fatal(l)
	}
	w.later.Store(int64(time.Minute))
	f := dialWire(t, w.path)
	f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	f.r.Read()
	eventually(t, "logged again", func() bool { return strings.Count(w.logs.String(), "refused on the socket") == wireRefusals+1 })
}

// upkeep-connect's user and group are looked up again for each connection: one that was made anew since the agent
// started may have other IDs, and its old ones another user.
func TestWireUser(t *testing.T) {
	k := newKnown(t)
	a := newMember(t, k, "a.example.com")
	me := account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}
	w := newWiredAs(t, a, a.identity(t), "upkeep.example.com:8443", me)
	if c := w.changed(); c != "" {
		t.Fatal(c)
	}
	other := me
	other.gid++
	w.user.Store(&other)
	if c := w.changed(); c != "the user or group upkeep-connect" {
		t.Fatal(c)
	}
	f := dialWire(t, w.path)
	f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := f.r.Read(); !errors.Is(err, io.EOF) {
		t.Fatal("upkeep-connect got the settings, though its user changed")
	}
	eventually(t, "refused", func() bool {
		return strings.Contains(w.logs.String(), fmt.Sprintf(`msg="refused on the socket for upkeep-connect" error="PID %d is refused, as the user or group `+
			`upkeep-connect is not what it was when the agent started. To use the new one, restart the agent: sudo systemctl restart upkeep-agent"`, os.Getpid()))
	})
	w.user.Store(&me)
	f = dialWire(t, w.path)
	f.read()

	// Without the user, there is no socket, and the agent says why.
	gone := account{why: "upkeep-connect is not installed"}
	n := newWiredAs(t, a, a.identity(t), "upkeep.example.com:8443", gone)
	if _, err := os.Stat(n.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if c := n.Connection(); c.Up || c.Why != gone.why {
		t.Fatalf("%+v", c)
	}
	if d := n.Down(); d != NotConnected(gone.why) {
		t.Fatal(d)
	}
	if c := n.changed(); c != "" {
		t.Fatal(c)
	}
	n.user.Store(&me)
	if c := n.changed(); c != "the user or group upkeep-connect" {
		t.Fatal(c)
	}
}

// The agent takes upkeep-connect's user and group only if they are of their own.
func TestAccountOf(t *testing.T) {
	users := func(uid string) func(string) (*user.User, error) {
		return func(name string) (*user.User, error) {
			if uid == "" {
				return nil, user.UnknownUserError(name)
			}
			return &user.User{Username: name, Uid: uid, Gid: "1"}, nil
		}
	}
	groups := func(gid string) func(string) (*user.Group, error) {
		return func(name string) (*user.Group, error) {
			if gid == "" {
				return nil, user.UnknownGroupError(name)
			}
			return &user.Group{Name: name, Gid: gid}, nil
		}
	}
	restart := ", restart the agent: sudo systemctl restart upkeep-agent"
	for _, c := range []struct {
		uid, gid string
		want     account
	}{
		{"990", "980", account{uid: 990, gid: 980}},
		{"", "980", account{why: "upkeep-connect is not installed: there was no user upkeep-connect when the agent started. Once it is" + restart}},
		{"990", "", account{why: "there was no group upkeep-connect when the agent started. Once there is" + restart}},
		{"0", "980", account{why: "user upkeep-connect has user ID 0, which is root's. Once it has one of its own" + restart}},
		{"990", "0", account{why: "group upkeep-connect has group ID 0, which is root's. Once it has one of its own" + restart}},
		{"x", "980", account{why: `user or group upkeep-connect has an ID that is not a number: strconv.ParseUint: parsing "x": invalid syntax`}},
	} {
		if got := accountOf(users(c.uid), groups(c.gid)); got != c.want {
			t.Errorf("%s, %s: got %+v", c.uid, c.gid, got)
		}
	}
}

// A lease message from a machine that was put out of the list is dropped, and so is one from a machine whose key is another one now.
func TestWirePutOut(t *testing.T) {
	k := newKnown(t)
	a, b, c := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com"), newMember(t, k, "c.example.com")
	was := *c
	c.key = newKey(t, keys.Agent, c.name) // it was rebuilt
	w := newWiredAs(t, a, a.identity(t, k.server.Line(), "agent b.example.com none", c.key.Line()), "upkeep.example.com:8443", account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())})
	f := dialWire(t, w.path)
	f.read()
	for _, m := range []*member{b, &was} {
		f.send(link.Msg{Lease: m.seals(t, m.ask(a))})
	}
	f.send(link.Msg{Lease: c.seals(t, c.ask(a))})
	if m := w.next(t); m.From != c.name || m.Key != c.key.Hash() {
		t.Fatalf("got %+v", m)
	}
	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "it is connected", func() bool { return w.Connection().Up })
	w.Send(lease.Message{Kind: lease.Ask, Block: "b", From: a.name, To: b.name}) // it has no key: nothing goes there, which is no news each time
	w.report()
	if l := w.logs.String(); strings.Contains(l, "cannot be sealed") {
		t.Error(l)
	}
	if l := w.logs.String(); !strings.Contains(l, `msg="dropped 2 lease messages that came in; the last because a lease message that says it is from c.example.com is signed with another key, `+was.key.Hash().Short()) {
		t.Fatal(l)
	}
}

// A line of a machine that is not the agent's server or in its group comes and goes without a restart.
func TestListChanged(t *testing.T) {
	k := newKnown(t)
	a, b, c := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com"), newMember(t, k, "c.example.com")
	cfg := a.config("upkeep.example.com:8443")
	cfg.Group = &agentconfig.Group{Members: []string{a.name, b.name}}
	of := func(lines ...string) setup.Identity { return a.identity(t, lines...) }
	was := of(k.server.Line(), b.key.Line())
	for _, x := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"the same", []string{b.key.Line(), "# a remark", k.server.Line()}, false},
		{"another machine's line", []string{k.server.Line(), b.key.Line(), c.key.Line()}, false},
		{"its own", []string{k.server.Line(), b.key.Line(), a.key.Line()}, false},
		{"a member's other key", []string{k.server.Line(), newKey(t, keys.Agent, b.name).Line()}, true},
		{"a member was put out", []string{k.server.Line(), "agent " + b.name + " none"}, true},
		{"a member is gone", []string{k.server.Line()}, true},
		{"the server's other key", []string{newKey(t, keys.Server, k.server.Name).Line(), b.key.Line()}, true},
	} {
		of(x.lines...)
		if listChanged(a.machine(), cfg, was) != x.want {
			t.Errorf("%s: it says %v", x.name, !x.want)
		}
	}
	list := a.machine().List
	os.Chmod(list, 0o666)
	of(k.server.Line(), b.key.Line())
	if !listChanged(a.machine(), cfg, was) {
		t.Error("a list that cannot be used now is no change")
	}
	if listChanged(a.machine(), cfg, a.machine().Identity(a.name)) {
		t.Error("one that could not be used when the agent started is a change")
	}
	os.Remove(list)
	if !listChanged(a.machine(), cfg, was) {
		t.Error("a list that is gone is no change")
	}
}
