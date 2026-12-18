package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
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
}

func newWired(t *testing.T, m *member, server string) *wired {
	t.Helper()
	return newWiredFor(t, m, server, uint32(os.Getuid()))
}

// newWiredFor takes upkeep-connect's connections only from the user ID uid.
func newWiredFor(t *testing.T, m *member, server string, uid uint32) *wired {
	t.Helper()
	w := &wired{logs: &logs{}, got: make(chan lease.Message, 64)}
	w.wire = newWire(m.config(server), m.identity(), "boot-"+m.name, slog.New(slog.NewTextHandler(w.logs, nil)),
		func() time.Time { return identitytest.Now })
	w.receive = func(msg lease.Message) { w.got <- msg }
	w.wire.connected = func() { w.connected.Add(1) }
	w.uid = uid
	w.path = filepath.Join(t.TempDir(), "run", "connect.sock")
	l, err := listenFor(w.path, 0o660, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go w.serve(l)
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

func ask(from, to string) lease.Message {
	return lease.Message{Kind: lease.Ask, From: from, To: to, Lease: lease.Lease{ID: "l1", By: "root", Since: identitytest.Now}}
}

func TestWire(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a, b := newMember(t, ca, "a.example.com"), newMember(t, ca, "b.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	w.downSays(t, "not connected to the Upkeep server: upkeep-connect hasn't connected to the agent")
	w.Send(ask(a.name, "c.example.com")) // dropped: there is nobody to send it to

	f := dialWire(t, w.path)
	s := f.read().Settings
	want := link.Settings{Name: a.name, BootID: "boot-a.example.com", Server: "upkeep.example.com", Address: "upkeep.example.com:8443",
		Cert: string(a.connPEM), Key: string(a.connKeyPEM), CA: string(a.caPEM), CRL: string(a.crlPEM),
		Keepalive: 30 * time.Second, ReconnectMin: time.Second, ReconnectMax: 2 * time.Second}
	if s == nil || *s != want {
		t.Fatalf("settings %+v", s)
	}
	if strings.Contains(s.Cert+s.Key, string(a.leaseKeyPM)) || strings.Contains(s.Cert, string(a.leasePEM)) {
		t.Fatal("upkeep-connect got what is for lease messages")
	}
	w.downSays(t, "upkeep-connect hasn't said yet whether it is connected")
	w.Send(ask(a.name, "c.example.com")) // dropped: not connected to the server yet

	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" && w.connected.Load() == 1 })
	if c := w.Connection(); !c.Up || c.Why != "" {
		t.Fatalf("%+v", c)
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
	if got := <-w.got; !reflect.DeepEqual(got, in) {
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
	if got := <-w.got; !reflect.DeepEqual(got, in) { // and none of the three before it
		t.Fatalf("got %+v", got)
	}
	w.wire.report()
	if logged := w.logs.String(); !strings.Contains(logged, `msg="dropped 3 lease messages that came in; the last because a lease message without a certificate that can be read" count=3`) {
		t.Fatal(logged)
	}

	f.send(link.Msg{State: &link.State{Why: "the Upkeep server at x: \x1b[31mno\n"}})
	w.downSays(t, "not connected to the Upkeep server: the Upkeep server at x: ?[31mno?")
	f.send(link.Msg{State: &link.State{}})
	w.downSays(t, "not connected to the Upkeep server: upkeep-connect doesn't say why")

	f.conn.Close()
	w.downSays(t, "not connected to the Upkeep server: upkeep-connect ended its connection to the agent")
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
	if !strings.Contains(w.logs.String(), "upkeep-connect connected again, and the agent ended the older connection") {
		t.Fatal(w.logs)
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
		return strings.Contains(other.logs.String(), `msg="refused on the socket for upkeep-connect: only user upkeep-connect may connect here`)
	})

	w := newWired(t, a, "upkeep.example.com:8443")
	for _, line := range []string{
		`{"settings":{"name":"x"}}`,   // a kind that the agent doesn't take
		`{"lease":{"to":""}}`,         // for nobody
		`{"state":{"up":true,"x":1}}`, // a field that isn't known
		strings.Repeat("x", link.ToAgent+2),
	} {
		f := dialWire(t, w.path)
		f.read()
		if _, err := f.conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := f.r.Read(); err == nil {
			t.Fatalf("%.40s: the connection goes on", line)
		}
		if w.Down() == "" {
			t.Fatalf("%.40s: connected", line)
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
		{"no lease certificate", func(id *agentconfig.Identity) { id.Lease.Why = os.ErrNotExist },
			"this machine's certificate for lease messages, /etc/upkeep/tls/lease.pem, can't be used"},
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
