package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

const serverName = "upkeep.example.com"

// world is a server with its own CA, on a port of the loopback, and agents that connect to it as upkeep-connect would.
type world struct {
	t    *testing.T
	ca   *identitytest.CA
	dir  string
	cfg  *Config
	srv  *Server
	addr string
	logs *logs

	mu  sync.Mutex
	now time.Time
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

func newWorld(t *testing.T, agents ...string) *world {
	w := &world{t: t, ca: identitytest.New("Upkeep CA"), dir: t.TempDir(), logs: &logs{}, now: identitytest.Now}
	w.cfg = &Config{Version: 1, Name: serverName, Listen: "127.0.0.1:0", Agents: agents,
		TLS: TLS{Cert: w.path("server.pem"), Key: w.path("server.key"), CA: w.path("ca.pem"), CRL: w.path("crl.pem")}}
	key := identitytest.Key()
	w.write("server.pem", identitytest.PEM(w.ca.Issue(serverName, &key.PublicKey, identitytest.ForServer)))
	w.write("server.key", identitytest.KeyPEM(key))
	w.write("ca.pem", identitytest.PEM(w.ca.Cert))
	w.write("crl.pem", w.ca.Revoke())
	return w
}

func (w *world) path(name string) string { return filepath.Join(w.dir, name) }

// write writes a file, and gives it a time of its own, as a file that Ansible copied has.
func (w *world) write(name string, data []byte) {
	w.t.Helper()
	if err := os.WriteFile(w.path(name), data, 0o600); err != nil {
		w.t.Fatal(err)
	}
	fi, err := os.Stat(w.path(name))
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chtimes(w.path(name), time.Time{}, fi.ModTime().Add(time.Second)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *world) wait(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

func (w *world) start() {
	w.t.Helper()
	srv, err := New(w.cfg, slog.New(slog.NewTextHandler(w.logs, nil)), w.clock)
	if err != nil {
		w.t.Fatal(err)
	}
	srv.hello = 300 * time.Millisecond
	w.srv = srv
	l, err := net.Listen("tcp", w.cfg.Listen)
	if err != nil {
		w.t.Fatal(err)
	}
	w.addr = l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- srv.Serve(ctx, l) }()
	w.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			w.t.Errorf("Serve: %v", err)
		}
	})
}

// cert is an agent's connection certificate, or what change makes of it.
func (w *world) cert(name string, change ...func(*x509.Certificate)) *tls.Certificate {
	key := identitytest.Key()
	c := w.ca.Issue(name, &key.PublicKey, append([]func(*x509.Certificate){identitytest.ForClient}, change...)...)
	return &tls.Certificate{Certificate: [][]byte{c.Raw}, PrivateKey: key, Leaf: c}
}

// dial opens a stream with cert, or none if it is nil. It checks the server's certificate as upkeep-connect does.
func (w *world) dial(cert *tls.Certificate) (upkeepv1.Upkeep_SessionClient, error) {
	w.t.Helper()
	ca, err := identity.ReadCA(identitytest.PEM(w.ca.Cert))
	if err != nil {
		w.t.Fatal(err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, // as the agent does it: by VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			return ca.Check(cs.PeerCertificates[0], serverName, identity.Server, identitytest.Now)
		}}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	conn, err := grpc.NewClient("passthrough:///"+w.addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	w.t.Cleanup(func() {
		cancel()
		conn.Close()
	})
	return upkeepv1.NewUpkeepClient(conn).Session(ctx)
}

func hello(name string) *upkeepv1.AgentMsg {
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Hello{Hello: &upkeepv1.Hello{Name: name, BootId: "b1", Version: "test"}}}
}

func leaseTo(to, body string) *upkeepv1.AgentMsg {
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Lease{Lease: &upkeepv1.LeaseMsg{To: to, Body: []byte(body), Cert: []byte("cert"), Sig: []byte("sig")}}}
}

// connect connects an agent, and waits for the Welcome.
func (w *world) connect(name string, cert ...*tls.Certificate) upkeepv1.Upkeep_SessionClient {
	w.t.Helper()
	if len(cert) == 0 {
		cert = append(cert, w.cert(name))
	}
	s, err := w.dial(cert[0])
	if err != nil {
		w.t.Fatal(err)
	}
	if err := s.Send(hello(name)); err != nil {
		w.t.Fatal(err)
	}
	m, err := s.Recv()
	if err != nil {
		w.t.Fatalf("%s isn't welcome: %v", name, err)
	}
	if m.GetWelcome() == nil {
		w.t.Fatalf("%s got %v and not a Welcome", name, m)
	}
	return s
}

// ended says how a stream ended, or fails if it hasn't.
func ended(t *testing.T, s upkeepv1.Upkeep_SessionClient, err error) *status.Status {
	t.Helper()
	for err == nil {
		_, err = s.Recv()
	}
	return status.Convert(err)
}

func expectEnd(t *testing.T, s upkeepv1.Upkeep_SessionClient, err error, code codes.Code, says string) {
	t.Helper()
	st := ended(t, s, err)
	if st.Code() != code || !strings.Contains(st.Message(), says) {
		t.Fatalf("the stream ended with %v %q, and not %v with %q", st.Code(), st.Message(), code, says)
	}
}

// expectLease waits for the next message, which has to be this lease message.
func expectLease(t *testing.T, s upkeepv1.Upkeep_SessionClient, want *upkeepv1.AgentMsg) {
	t.Helper()
	m, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(m.GetLease(), want.GetLease()) {
		t.Fatalf("got %v, and not %v", m, want.GetLease())
	}
}

func send(t *testing.T, s upkeepv1.Upkeep_SessionClient, m *upkeepv1.AgentMsg) {
	t.Helper()
	if err := s.Send(m); err != nil {
		t.Fatal(err)
	}
}

func (w *world) expectLog(says string) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(w.logs.String(), says) {
		if time.Now().After(deadline) {
			w.t.Fatalf("the log doesn't say %q:\n%s", says, w.logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRelay(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	a, b := w.connect("a.example.com"), w.connect("b.example.com")
	m := leaseTo("b.example.com", `{"kind":"ask"}`)
	send(t, a, m)
	expectLease(t, b, m)
	back := leaseTo("a.example.com", `{"kind":"yes"}`)
	send(t, b, back)
	expectLease(t, a, back)
	w.expectLog(`msg="an agent connected" agent=a.example.com boot=b1 version=test`)
}

func TestDrops(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com", "c.example.com")
	w.start()
	a, b := w.connect("a.example.com"), w.connect("b.example.com")
	send(t, a, leaseTo("c.example.com", "not connected: dropped, and nobody is told"))
	send(t, a, leaseTo("d.example.com", "not in the list"))
	send(t, a, leaseTo("a.example.com", "for its sender"))
	long := leaseTo("b.example.com", "")
	long.GetLease().Body = make([]byte, 65<<10)
	send(t, a, long)
	good := leaseTo("b.example.com", "the one that is passed on")
	send(t, a, good)
	expectLease(t, b, good)
	c := w.connect("c.example.com")
	later := leaseTo("c.example.com", "now c is there")
	send(t, a, later)
	expectLease(t, c, later) // and not the one from before it was
	w.expectLog(`msg="dropped lease messages" from=a.example.com count=1 last="it is for \"d.example.com\", which isn't in the list of agents"`)
	a.CloseSend()
	w.expectLog(`msg="dropped lease messages" from=a.example.com count=2`) // for itself, and too long
}

func TestTooBig(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	a := w.connect("a.example.com")
	big := leaseTo("b.example.com", "")
	big.GetLease().Body = make([]byte, maxMessage+1)
	expectEnd(t, a, a.Send(big), codes.ResourceExhausted, "larger than max")
}

func TestRate(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com", "c.example.com")
	w.start()
	a, b := w.connect("a.example.com"), w.connect("b.example.com")
	got := 0
	for batch := range 3 { // in batches that the queue holds; the clock stands still
		for i := range 50 {
			send(t, a, leaseTo("b.example.com", fmt.Sprint(batch*50+i)))
		}
		for got < min(100, (batch+1)*50) {
			expectLease(t, b, leaseTo("b.example.com", fmt.Sprint(got)))
			got++
		}
	}
	a.CloseSend() // and when the server has seen that, it has seen all of a's messages
	w.expectLog(`msg="dropped lease messages" from=a.example.com count=1 last="it sends more than 20 a second"`)
	w.expectLog(`msg="dropped lease messages" from=a.example.com count=49`)
	c := w.connect("c.example.com")
	after := leaseTo("b.example.com", "from c")
	send(t, c, after)
	expectLease(t, b, after) // and none of the 50 that were dropped
}

// The bucket fills again at 20 a second, up to 100.
func TestTake(t *testing.T) {
	var s session
	now := identitytest.Now
	for range burst {
		if !s.take(now) {
			t.Fatal("refused one of the burst")
		}
	}
	if s.take(now) {
		t.Fatal("took one more than the burst")
	}
	now = now.Add(time.Second)
	for range perSecond {
		if !s.take(now) {
			t.Fatal("refused one of a second's")
		}
	}
	if s.take(now) {
		t.Fatal("took one more than a second's")
	}
	now = now.Add(time.Hour)
	n := 0
	for s.take(now) {
		n++
	}
	if n != burst {
		t.Fatalf("after an hour, %d and not %d", n, burst)
	}
}

func TestNewerStream(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	old := w.connect("a.example.com")
	b := w.connect("b.example.com")
	newer := w.connect("a.example.com")
	expectEnd(t, old, nil, codes.Unavailable, "a newer stream of the same agent took its place")
	m := leaseTo("a.example.com", "to the newer")
	send(t, b, m)
	expectLease(t, newer, m)
}

func TestHello(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	for _, c := range []struct {
		name  string
		first *upkeepv1.AgentMsg
		code  codes.Code
		says  string
	}{
		{"none", nil, codes.DeadlineExceeded, "no Hello within 300ms"},
		{"a lease", leaseTo("b.example.com", "x"), codes.InvalidArgument, "the first message isn't a Hello"},
		{"for another", hello("b.example.com"), codes.PermissionDenied, `the Hello is from "b.example.com", and the certificate for a.example.com`},
		{"empty", &upkeepv1.AgentMsg{}, codes.InvalidArgument, "the first message isn't a Hello"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := w.dial(w.cert("a.example.com"))
			if err == nil && c.first != nil {
				err = s.Send(c.first)
			}
			expectEnd(t, s, err, c.code, c.says)
		})
	}
	t.Run("twice", func(t *testing.T) {
		s := w.connect("a.example.com")
		expectEnd(t, s, s.Send(hello("a.example.com")), codes.InvalidArgument, "a message that isn't a lease message")
	})
}

func TestNotInTheList(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	s, err := w.dial(w.cert("c.example.com"))
	if err == nil {
		err = s.Send(hello("c.example.com"))
	}
	expectEnd(t, s, err, codes.PermissionDenied, "c.example.com isn't in the Upkeep server's list of agents")
	w.expectLog(`msg="refused an agent that isn't in the list of agents" agent=c.example.com`)
}

func TestRefusedCertificates(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	other := identitytest.New("Another CA")
	revoked := w.cert("a.example.com")
	w.write("crl.pem", w.ca.Revoke(revoked.Leaf))
	w.start()
	otherKey := identitytest.Key()
	for _, c := range []struct {
		name string
		cert *tls.Certificate
		says string
	}{
		{"revoked", revoked, "it is revoked"},
		{"for lease messages", w.cert("a.example.com", func(c *x509.Certificate) {
			c.ExtKeyUsage = nil
			identitytest.ForLeases(c)
		}), "it isn't for the connection to the Upkeep server alone"},
		{"for a server", w.cert("a.example.com", identitytest.ForServer), "it isn't for the connection to the Upkeep server alone"},
		{"for two names", w.cert("a.example.com", func(c *x509.Certificate) { c.DNSNames = append(c.DNSNames, "b.example.com") }), "and not for one name"},
		{"of another CA", &tls.Certificate{Certificate: [][]byte{other.Issue("a.example.com", &otherKey.PublicKey, identitytest.ForClient).Raw},
			PrivateKey: otherKey}, "the CA didn't sign it"},
		{"not yet valid", w.cert("a.example.com", func(c *x509.Certificate) { c.NotBefore = identitytest.Now.Add(time.Hour) }), "it isn't valid before"},
		{"none", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := w.dial(c.cert)
			if err == nil {
				err = s.Send(hello("a.example.com"))
			}
			if st := ended(t, s, err); st.Code() != codes.Unavailable {
				t.Fatalf("the stream ended with %v %q, and not as a refused connection", st.Code(), st.Message())
			}
			if c.says != "" {
				w.expectLog(c.says)
			}
		})
	}
}

// A CA of two, while the CRL is of one of them: the other one's agents are refused, as nobody can tell whether it
// has revoked them.
func TestNoCRL(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	second := identitytest.New("Upkeep CA 2")
	w.write("ca.pem", identitytest.PEM(w.ca.Cert, second.Cert))
	w.start()
	key := identitytest.Key()
	cert := &tls.Certificate{Certificate: [][]byte{second.Issue("b.example.com", &key.PublicKey, identitytest.ForClient).Raw}, PrivateKey: key}
	s, err := w.dial(cert)
	if err == nil {
		err = s.Send(hello("b.example.com"))
	}
	if st := ended(t, s, err); st.Code() != codes.Unavailable {
		t.Fatalf("the stream ended with %v %q", st.Code(), st.Message())
	}
	w.expectLog(`there is no CRL of \"CN=Upkeep CA 2\"`)
	w.connect("a.example.com")
}

func TestRevokedWhileConnected(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	cert := w.cert("a.example.com")
	a, b := w.connect("a.example.com", cert), w.connect("b.example.com")

	w.write("crl.pem", []byte("not a CRL"))
	w.srv.look()
	w.expectLog("the CA or the CRL changed, and can't be used; the server goes on with the ones it had")
	m := leaseTo("a.example.com", "still there")
	send(t, b, m)
	expectLease(t, a, m)

	w.write("crl.pem", w.ca.Revoke(cert.Leaf))
	w.srv.look()
	w.expectLog(`msg="read the CA and the CRL again" revoked=1`)
	expectEnd(t, a, nil, codes.Unavailable, "its certificate isn't good any more: it is revoked")
	s, err := w.dial(cert)
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	if st := ended(t, s, err); st.Code() != codes.Unavailable {
		t.Fatalf("a revoked agent connected again: %v %q", st.Code(), st.Message())
	}
	w.connect("b.example.com") // and the rest may
}

func TestExpiredWhileConnected(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	a := w.connect("a.example.com")
	w.srv.look()
	w.wait(366 * 24 * time.Hour)
	w.srv.look()
	expectEnd(t, a, nil, codes.Unavailable, "its certificate isn't good any more: it expired on")
}

// A queue that is full, as when an agent doesn't read: what comes for it is dropped, and its sender goes on.
func TestFullQueue(t *testing.T) {
	l := &logs{}
	s := &Server{log: slog.New(slog.NewTextHandler(l, nil)), now: func() time.Time { return identitytest.Now },
		agents: map[string]bool{"a.example.com": true, "b.example.com": true}, sessions: map[string]*session{}}
	b := &session{name: "b.example.com", out: make(chan *upkeepv1.ServerMsg, queue)}
	s.sessions[b.name] = b
	a := &session{name: "a.example.com"}
	for range queue + 1 {
		s.relay(a, leaseTo("b.example.com", "x").GetLease())
	}
	if len(b.out) != queue || a.dropped != 0 {
		t.Fatalf("%d in the queue, %d dropped", len(b.out), a.dropped)
	}
	if !strings.Contains(l.String(), `last="b.example.com doesn't take its messages fast enough"`) {
		t.Fatal(l)
	}
}

func TestNew(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(w *world)
		says   string
	}{
		{"for another name", func(w *world) { w.cfg.Name = "other.example.com" }, `isn't the server's certificate for other.example.com: it is for ["upkeep.example.com"]`},
		{"a client's", func(w *world) {
			key := identitytest.Key()
			w.write("server.pem", identitytest.PEM(w.ca.Issue(serverName, &key.PublicKey, identitytest.ForClient)))
			w.write("server.key", identitytest.KeyPEM(key))
		}, "it isn't for the Upkeep server alone"},
		{"another key", func(w *world) { w.write("server.key", identitytest.KeyPEM(identitytest.Key())) }, "server.pem is for another key than the one in"},
		{"a key that others read", func(w *world) {
			if err := os.Chmod(w.path("server.key"), 0o640); err != nil {
				t.Fatal(err)
			}
		}, "can be read by others than its owner (mode 0640)"},
		{"a CRL of another CA", func(w *world) { w.write("crl.pem", identitytest.New("Another").Revoke()) }, "crl.pem: a CRL that the CA didn't sign"},
		{"no CRL", func(w *world) { os.Remove(w.path("crl.pem")) }, "crl.pem: no such file"},
		{"no CA", func(w *world) { os.Remove(w.path("ca.pem")) }, "ca.pem: no such file"},
		{"expired", func(w *world) { w.wait(400 * 24 * time.Hour) }, "it expired on"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.change(w)
			_, err := New(w.cfg, slog.New(slog.NewTextHandler(w.logs, nil)), w.clock)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v, and not %q", err, c.says)
			}
		})
	}
}

func TestShort(t *testing.T) {
	if got := short("a\x1b[31m\nb" + strings.Repeat("x", 70)); got != "a?[31m?b"+strings.Repeat("x", 56)+"..." {
		t.Fatalf("%q", got)
	}
	if got := short(strings.Repeat("é", 70)); got != strings.Repeat("é", 64)+"..." {
		t.Fatalf("%q", got)
	}
}
