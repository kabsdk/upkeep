package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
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
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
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

// machine is one member's certificates and keys, from a test CA.
type member struct {
	name                 string
	conn, leaseC         *x509.Certificate
	connKey, leaseKey    *ecdsa.PrivateKey
	signer               *lease.Signer
	caPEM, crlPEM        []byte
	ca                   *identity.CA
	connPEM, connKeyPEM  []byte
	leasePEM, leaseKeyPM []byte
}

func newMember(t *testing.T, ca *identitytest.CA, name string, revoked ...*x509.Certificate) *member {
	t.Helper()
	m := &member{name: name, connKey: identitytest.Key(), leaseKey: identitytest.Key(), caPEM: identitytest.PEM(ca.Cert), crlPEM: ca.Revoke(revoked...)}
	m.conn = ca.Issue(name, &m.connKey.PublicKey, identitytest.ForClient)
	m.leaseC = ca.Issue(name, &m.leaseKey.PublicKey, identitytest.ForLeases)
	m.connPEM, m.connKeyPEM = identitytest.PEM(m.conn), identitytest.KeyPEM(m.connKey)
	m.leasePEM, m.leaseKeyPM = identitytest.PEM(m.leaseC), identitytest.KeyPEM(m.leaseKey)
	var err error
	if m.ca, err = identity.ReadCA(m.caPEM); err == nil {
		err = m.ca.ReadCRL(m.crlPEM)
	}
	if err == nil {
		m.signer, err = lease.NewSigner(name, m.leaseC, m.leaseKey)
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// identity is what the config check would have read for this member.
func (m *member) identity() agentconfig.Identity {
	return agentconfig.Identity{CA: m.ca, CAFile: m.caPEM, CRLFile: m.crlPEM,
		Connection: agentconfig.Credential{Use: identity.Connection, File: "/etc/upkeep/tls/agent.pem", Cert: m.conn, Key: m.connKey,
			CertData: m.connPEM, KeyData: m.connKeyPEM},
		Lease: agentconfig.Credential{Use: identity.LeaseMessages, File: "/etc/upkeep/tls/lease.pem", Cert: m.leaseC, Key: m.leaseKey,
			CertData: m.leasePEM, KeyData: m.leaseKeyPM}}
}

func (m *member) config(server string) *agentconfig.Config {
	c := &agentconfig.Config{AgentName: m.name, UpkeepServer: agentconfig.Server{Name: "upkeep.example.com", Address: server}}
	c.TLS.CA, c.TLS.CRL = "/etc/upkeep/tls/ca.pem", "/etc/upkeep/tls/crl.pem"
	c.Text, c.Runs.MaxOutput.Bytes = "agent_name: "+m.name+"\n", 1<<20
	c.Connection.Keepalive.Duration, c.Connection.ReconnectMin.Duration, c.Connection.ReconnectMax.Duration = 30*time.Second, time.Second, 2*time.Second
	return c
}

// wired is a member's wire, listening on a socket of its own for upkeep-connect, as the user who runs the test.
type wired struct {
	*wire
	path      string
	logs      *logs
	got       chan lease.Message
	connected atomic.Int32
	later     atomic.Int64            // how far its clock is ahead of identitytest.Now
	user      atomic.Pointer[account] // upkeep-connect's user and group, as they are now
}

func newWired(t *testing.T, m *member, server string) *wired {
	t.Helper()
	return newWiredFor(t, m, server, uint32(os.Getuid()))
}

// newWiredFor takes upkeep-connect's connections only from the user ID uid.
func newWiredFor(t *testing.T, m *member, server string, uid uint32) *wired {
	t.Helper()
	return newWiredAs(t, m, m.identity(), server, account{uid: uid, gid: uint32(os.Getgid())})
}

// newWiredAs is the wire of a member with that identity, for whom upkeep-connect's user and group are a.
func newWiredAs(t *testing.T, m *member, id agentconfig.Identity, server string, a account) *wired {
	t.Helper()
	w := &wired{logs: &logs{}, got: make(chan lease.Message, 64)}
	w.wire = newWire(m.config(server), id, "boot-"+m.name, slog.New(slog.NewTextHandler(w.logs, nil)),
		func() time.Time { return identitytest.Now.Add(time.Duration(w.later.Load())) })
	w.receive = func(msg lease.Message) { w.got <- msg }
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
	return &fakeConnect{t: t, conn: conn, r: link.NewReader(conn, link.ToConnect, link.KindSettings|link.KindLease)}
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

func ask(from, to string) lease.Message {
	return lease.Message{Kind: lease.Ask, From: from, To: to, Lease: lease.Lease{ID: "l1", By: "root", Since: identitytest.Now}}
}

func TestWire(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a, b := newMember(t, ca, "a.example.com"), newMember(t, ca, "b.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	w.downSays(t, NotConnected("upkeep-connect hasn't connected to the agent"))
	w.Send(ask(a.name, "c.example.com")) // dropped: there is nobody to send it to

	f := dialWire(t, w.path)
	s := f.read().Settings
	want := link.Settings{Name: a.name, BootID: "boot-a.example.com", Server: "upkeep.example.com", Address: "upkeep.example.com:8443",
		Cert: string(a.connPEM), Key: string(a.connKeyPEM), CA: string(a.caPEM), CRL: string(a.crlPEM),
		Keepalive: 30 * time.Second, ReconnectMin: time.Second, ReconnectMax: 2 * time.Second}
	if s == nil || s.Config == nil || s.Config.Group != "" || len(s.Config.Jobs) != 0 {
		t.Fatalf("settings %+v", s)
	}
	rest := *s
	rest.Config = nil
	if rest != want {
		t.Fatalf("settings %+v", s)
	}
	if strings.Contains(s.Cert+s.Key, string(a.leaseKeyPM)) || strings.Contains(s.Cert, string(a.leasePEM)) {
		t.Fatal("upkeep-connect got what is for lease messages")
	}
	w.downSays(t, NotConnected("upkeep-connect hasn't said yet whether it is connected"))
	w.Send(ask(a.name, "c.example.com")) // dropped: not connected to the server yet

	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" && w.connected.Load() == 1 })
	logged := w.logs.String()
	if !strings.Contains(logged, fmt.Sprintf(`msg="upkeep-connect connected to the agent, as PID %d"`, os.Getpid())) ||
		strings.Contains(logged, "hasn't said yet") { // which it does at once, and that is logged
		t.Fatal(logged)
	}
	if c, n := w.Connection(), w.Lost(); !c.Up || c.Why != "" || n != 0 {
		t.Fatalf("%+v, lost %d times", c, n)
	}
	out := ask(a.name, b.name)
	w.Send(out)
	l := f.read().Lease
	if l == nil || l.To != b.name { // and none of those before
		t.Fatalf("%+v", l)
	}
	if got, err := lease.Sealed(l.Message).Open(b.ca, b.name, identitytest.Now); err != nil || !reflect.DeepEqual(got, out) {
		t.Fatalf("b opens %+v: %v", got, err)
	}

	in := ask(b.name, a.name)
	s2, err := b.signer.Seal(in)
	if err != nil {
		t.Fatal(err)
	}
	f.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(s2)}})
	if got := w.next(t); !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v", got)
	}

	// What doesn't open is dropped, and said every so often, with how many.
	other, _ := b.signer.Seal(ask(b.name, "c.example.com"))
	bad := sealed.Message(s2)
	bad.Sig = other.Sig
	for _, m := range []sealed.Message{sealed.Message(other), bad, {Body: []byte("{}")}} {
		f.send(link.Msg{Lease: &link.Lease{To: a.name, Message: m}})
	}
	f.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(s2)}})
	if got := w.next(t); !reflect.DeepEqual(got, in) { // and none of the three before it
		t.Fatalf("got %+v", got)
	}
	w.wire.report()
	if logged := w.logs.String(); !strings.Contains(logged, `msg="dropped 3 lease messages that came in; the last because a lease message without a certificate that can be read" count=3`) {
		t.Fatal(logged)
	}

	f.send(link.Msg{State: &link.State{Why: "the Upkeep server at x: \x1b[31mno\n"}})
	w.downSays(t, NotConnected("the Upkeep server at x: ?[31mno?"))
	f.send(link.Msg{State: &link.State{}})
	w.downSays(t, NotConnected("upkeep-connect doesn't say why"))

	f.conn.Close()
	w.downSays(t, NotConnected("upkeep-connect ended its connection to the agent"))
	eventually(t, "the log says why", func() bool { // it does so just after the state has changed
		return strings.Contains(w.logs.String(), `msg="this machine isn't connected to the Upkeep server: upkeep-connect ended its connection to the agent"`)
	})
	if n := w.Lost(); n != 1 { // once, though it said why three times
		t.Errorf("lost %d times", n)
	}
}

// A newer connection of upkeep-connect takes the place of the older one.
func TestWireAgain(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	old := dialWire(t, w.path)
	old.read()
	old.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" })
	newer := dialWire(t, w.path)
	newer.read()
	w.downSays(t, "upkeep-connect hasn't said yet whether it is connected")
	old.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := old.r.Read(); !errors.Is(err, io.EOF) {
		t.Fatalf("the agent didn't end the older connection: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // for the end of the older one, which changes nothing
	w.downSays(t, "upkeep-connect hasn't said yet whether it is connected")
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
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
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
		`{"settings":{"name":"x"}}`,   // a kind that the agent doesn't take
		`{"lease":{"to":""}}`,         // for nobody
		`{"state":{"up":true,"x":1}}`, // a field that isn't known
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
		{net.ErrClosed, syscall.EPIPE, "the agent ended the connection, as it can't write to upkeep-connect: broken pipe"},
		{errors.New("a line with \x1b"), nil, "the agent ended the connection, as upkeep-connect sent a line with ?. Are upkeep-agent and upkeep-connect of the same version?"},
	} {
		if got := ended(c.read, c.wrote); got != c.says {
			t.Errorf("%v, %v: got %q", c.read, c.wrote, got)
		}
	}
}

// Without a CRL, a usable lease certificate or a CA, there is no wire, whatever upkeep-connect says.
func TestWireCant(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	for _, c := range []struct {
		name   string
		change func(*agentconfig.Identity)
		says   string
	}{
		{"no CA", func(id *agentconfig.Identity) { id.CA, id.CAWhy = nil, os.ErrNotExist }, "this machine has no CA that it can use in /etc/upkeep/tls/ca.pem"},
		{"no CRL", func(id *agentconfig.Identity) { id.CRLWhy = os.ErrNotExist }, "this machine has no CRL that it can use in /etc/upkeep/tls/crl.pem"},
		{"no lease certificate", func(id *agentconfig.Identity) { id.Lease.Cert, id.Lease.Why = nil, os.ErrNotExist },
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: file does not exist"},
		{"no lease key", func(id *agentconfig.Identity) { id.Lease.Key, id.Lease.Why = nil, os.ErrNotExist },
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: file does not exist"},
		{"no lease certificate, and nothing said why", func(id *agentconfig.Identity) { id.Lease.Cert = nil }, // not from the config check
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used"},
		{"a lease certificate of another machine", func(id *agentconfig.Identity) { id.Lease.Why = errors.New("it is for another") },
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: it is for another"},
		{"the connection's key", func(id *agentconfig.Identity) { id.Lease.Why = agentconfig.ErrSharedKey },
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: it is the connection's key too"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := a.identity()
			c.change(&id)
			w := newWire(a.config("x:1"), id, "b", slog.New(slog.DiscardHandler), func() time.Time { return identitytest.Now })
			if !strings.Contains(w.Down(), c.says) {
				t.Fatal(w.Down())
			}
		})
	}
}

// What was dropped is said every so often, with how many of each.
func TestWireWatch(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	w := newWired(t, newMember(t, ca, "a.example.com"), "upkeep.example.com:8443")
	w.drop(cameIn, errors.New("first"))
	w.drop(cameIn, errors.New("second"))
	w.drop(toSend, errors.New("upkeep-connect doesn't take them as fast as the agent sends them"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.watch(ctx, 10*time.Millisecond)
	eventually(t, "the drops are said", func() bool {
		l := w.logs.String()
		return strings.Contains(l, `msg="dropped 2 lease messages that came in; the last because second" count=2`) &&
			strings.Contains(l, `msg="dropped 1 lease message to send; the last because upkeep-connect doesn't take them as fast as the agent sends them" count=1`)
	})
	time.Sleep(50 * time.Millisecond)
	if n := strings.Count(w.logs.String(), "dropped"); n != 2 {
		t.Fatalf("said %d times:\n%s", n, w.logs)
	}
}

// What the clock or the CRL says of this machine's certificate for lease messages is looked at each time: a clock that
// was wrong when the agent started may be right by now, and the other way round.
func TestWireMineNow(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	id := a.identity()
	id.Lease.Why = a.ca.Check(a.leaseC, a.name, identity.LeaseMessages, identitytest.Now.Add(-2*time.Hour))
	if !onlyNow(id.Lease.Why) {
		t.Fatal(id.Lease.Why)
	}
	w := newWiredAs(t, a, id, "upkeep.example.com:8443", account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())})
	f := dialWire(t, w.path)
	f.read()
	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" })
	w.later.Store(int64(2 * 365 * 24 * time.Hour))
	if d := w.Down(); !strings.Contains(d, "this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: it expired on") {
		t.Fatal(d)
	}
	w.Send(ask(a.name, "b.example.com")) // not sent: nobody would take it
	w.later.Store(0)
	w.Send(ask(a.name, "c.example.com"))
	if l := f.read().Lease; l == nil || l.To != "c.example.com" {
		t.Fatalf("%+v", l)
	}

	// One that the CA has revoked.
	r := newMember(t, ca, "r.example.com")
	revoked, err := identity.ReadCA(r.caPEM)
	if err == nil {
		err = revoked.ReadCRL(ca.Revoke(r.leaseC))
	}
	if err != nil {
		t.Fatal(err)
	}
	id = r.identity()
	id.CA = revoked
	id.Lease.Why = revoked.Check(r.leaseC, r.name, identity.LeaseMessages, identitytest.Now)
	w2 := newWire(r.config("x:1"), id, "b", slog.New(slog.DiscardHandler), func() time.Time { return identitytest.Now })
	if d := w2.Down(); d != "this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: it is revoked" {
		t.Fatal(d)
	}
}

// upkeep-connect gets the certificate and key for the connection only if they are that, and never the key for lease
// messages.
func TestWireKeys(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	sharing := ca.Issue(a.name, &a.leaseKey.PublicKey, identitytest.ForClient)
	for _, c := range []struct {
		name   string
		change func(*agentconfig.Identity)
		says   string
		down   string // what Down says first, if it isn't the connection
	}{
		{"none", func(id *agentconfig.Identity) { id.Connection.Cert, id.Connection.Why = nil, os.ErrNotExist },
			"this machine's certificate or key for the connection, /etc/upkeep/tls/agent.pem or /etc/upkeep/tls/agent.key, can't be used: file does not exist", ""},
		{"swapped keys", func(id *agentconfig.Identity) {
			id.Connection.Key, id.Connection.KeyData = a.leaseKey, a.leaseKeyPM
			id.Lease.Key, id.Lease.KeyData = a.connKey, a.connKeyPEM
		}, "this machine's certificate for the connection, /etc/upkeep/tls/agent.pem, is for another key than the one in /etc/upkeep/tls/agent.key",
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem: the certificate is for another key"},
		{"the lease's certificate and key", func(id *agentconfig.Identity) {
			id.Connection.Cert, id.Connection.CertData, id.Connection.Key, id.Connection.KeyData = a.leaseC, a.leasePEM, a.leaseKey, a.leaseKeyPM
		}, "/etc/upkeep/tls/agent.pem isn't a certificate for the connection alone, so upkeep-connect doesn't get its key", ""},
		{"one key for both", func(id *agentconfig.Identity) {
			id.Connection.Cert, id.Connection.CertData = sharing, identitytest.PEM(sharing)
			id.Connection.Key, id.Connection.KeyData = a.leaseKey, a.leaseKeyPM
		}, "the key in /etc/upkeep/tls/agent.key is the one for lease messages, which upkeep-connect never gets", ""},
		{"one key for both, and no lease certificate", func(id *agentconfig.Identity) {
			id.Connection.Cert, id.Connection.CertData = sharing, identitytest.PEM(sharing)
			id.Connection.Key, id.Connection.KeyData = a.leaseKey, a.leaseKeyPM
			id.Lease.Cert, id.Lease.CertData, id.Lease.Why = nil, nil, os.ErrNotExist
		}, "the key in /etc/upkeep/tls/agent.key is the one for lease messages, which upkeep-connect never gets",
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: file does not exist"},
		{"one key for both, and no lease key", func(id *agentconfig.Identity) {
			id.Connection.Cert, id.Connection.CertData = sharing, identitytest.PEM(sharing)
			id.Connection.Key, id.Connection.KeyData = a.leaseKey, a.leaseKeyPM
			id.Lease.Key, id.Lease.KeyData, id.Lease.Why = nil, nil, os.ErrNotExist
		}, "the key in /etc/upkeep/tls/agent.key is the one for lease messages, which upkeep-connect never gets",
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used: file does not exist"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := a.identity()
			id.Connection.KeyFile = "/etc/upkeep/tls/agent.key"
			c.change(&id)
			w := newWiredAs(t, a, id, "upkeep.example.com:8443", account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())})
			f := dialWire(t, w.path)
			if s := f.read().Settings; s == nil || s.Cert != "" || s.Key != "" || s.CA != string(a.caPEM) {
				t.Fatalf("%+v", s)
			}
			f.send(link.Msg{State: &link.State{Why: "no certificate"}})
			if got := w.Connection(); got.Up || !strings.HasPrefix(got.Why, c.says) {
				t.Fatalf("%+v", got)
			}
			if c.down == "" {
				w.downSays(t, NotConnected(c.says))
			} else if d := w.Down(); d != c.down {
				t.Fatal(d)
			}
		})
	}
}

// upkeep-connect passes on only so many lease messages each second, whichever connection it is. The rest are dropped
// before they are opened.
func TestWireRate(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a, b := newMember(t, ca, "a.example.com"), newMember(t, ca, "b.example.com")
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
	g := dialWire(t, w.path) // a newer connection doesn't begin anew
	g.read()
	in := ask(b.name, a.name)
	good, err := b.signer.Seal(in)
	if err != nil {
		t.Fatal(err)
	}
	g.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(good)}}) // the last of the burst
	if got := w.next(t); !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v", got)
	}
	g.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(good)}})
	g.send(junk)
	eventually(t, "both dropped", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.drops[cameIn].n == wireBurst+1
	})
	w.later.Store(int64(time.Second / wirePerSecond)) // one more
	g.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(good)}})
	if got := w.next(t); !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v", got)
	}
	w.report()
	if l := w.logs.String(); !strings.Contains(l, `msg="dropped 101 lease messages that came in; the last because upkeep-connect passes on more than 20 a second" count=101`) {
		t.Fatal(l)
	}
}

// Who isn't upkeep-connect is refused, and logged; after the first few each minute, only counted.
func TestWireRefusals(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	w := newWiredFor(t, newMember(t, ca, "a.example.com"), "upkeep.example.com:8443", uint32(os.Getuid())+1)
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
		!strings.Contains(l, `msg="refused 2 more callers on the socket for upkeep-connect, which aren't in the log one by one" count=2`) {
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
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	me := account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}
	w := newWiredAs(t, a, a.identity(), "upkeep.example.com:8443", me)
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
			`upkeep-connect isn't what it was when the agent started. To use the new one, restart the agent: sudo systemctl restart upkeep-agent"`, os.Getpid()))
	})
	w.user.Store(&me)
	f = dialWire(t, w.path)
	f.read()

	// Without the user, there is no socket, and the agent says why.
	gone := account{why: "upkeep-connect isn't installed"}
	n := newWiredAs(t, a, a.identity(), "upkeep.example.com:8443", gone)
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
		{"", "980", account{why: "upkeep-connect isn't installed: there was no user upkeep-connect when the agent started. Once it is" + restart}},
		{"990", "", account{why: "there was no group upkeep-connect when the agent started. Once there is" + restart}},
		{"0", "980", account{why: "user upkeep-connect has user ID 0, which is root's. Once it has one of its own" + restart}},
		{"990", "0", account{why: "group upkeep-connect has group ID 0, which is root's. Once it has one of its own" + restart}},
		{"x", "980", account{why: `user or group upkeep-connect has an ID that isn't a number: strconv.ParseUint: parsing "x": invalid syntax`}},
	} {
		if got := accountOf(users(c.uid), groups(c.gid)); got != c.want {
			t.Errorf("%s, %s: got %+v", c.uid, c.gid, got)
		}
	}
}

// A lease message from a member whose certificate the CA has revoked is dropped.
func TestWireRevokedMember(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	c := newMember(t, ca, "c.example.com")
	a := newMember(t, ca, "a.example.com", c.leaseC)
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	s, err := c.signer.Seal(ask(c.name, a.name))
	if err != nil {
		t.Fatal(err)
	}
	f.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(s)}})
	eventually(t, "dropped", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.drops[cameIn] != nil
	})
	select {
	case m := <-w.got:
		t.Fatalf("got %+v", m)
	default:
	}
	w.report()
	if l := w.logs.String(); !strings.Contains(l, `msg="dropped 1 lease message that came in; the last because a lease message whose certificate isn't good: it is revoked"`) {
		t.Fatal(l)
	}

	// Without a CRL the agent opens none, though this CA would open it: nobody knows what was revoked.
	b := newMember(t, ca, "b.example.com")
	id := a.identity()
	id.CRLWhy = os.ErrNotExist
	n := newWiredAs(t, a, id, "upkeep.example.com:8443", account{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())})
	g := dialWire(t, n.path)
	g.read()
	if s, err = b.signer.Seal(ask(b.name, a.name)); err != nil {
		t.Fatal(err)
	}
	g.send(link.Msg{Lease: &link.Lease{To: a.name, Message: sealed.Message(s)}})
	g.send(link.Msg{State: &link.State{Why: "after it"}}) // taken in order
	eventually(t, "the state after it", func() bool { return n.Connection().Why == "after it" })
	select {
	case m := <-n.got:
		t.Fatalf("got %+v without a CRL", m)
	default:
	}
}
