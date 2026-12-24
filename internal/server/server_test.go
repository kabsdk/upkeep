package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

const serverName = "upkeep.example.com"

// world is a server with its own CA, on a port of the loopback, and agents that connect to it as upkeep-connect would.
type world struct {
	store Store // what the server is to keep things in, if not in memory
	t     *testing.T
	ca    *identitytest.CA
	dir   string
	cfg   *Config
	srv   *Server
	addr  string
	logs  *logs

	keyOwner *uint32 // for TestNew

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

// files checks the world's files as the server checks its own: they are the test's user's, and so is the key.
func (w *world) files() agentconfig.Files {
	return agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: w.dir, Now: w.clock}
}

// write writes a file, and gives it a time of its own, as a file that a deployment tool copied has.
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
	srv, err := New(w.cfg, w.files(), slog.New(slog.NewTextHandler(w.logs, nil)))
	if err != nil {
		w.t.Fatal(err)
	}
	srv.every = time.Hour // the tests call look and report themselves
	srv.hello = 300 * time.Millisecond
	w.srv = srv
	if w.store != nil {
		srv.UseStore(w.store)
	}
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

// dial opens a stream with cert, or none if it is nil, on a connection of its own.
func (w *world) dial(cert *tls.Certificate) (upkeepv1.Upkeep_SessionClient, error) {
	w.t.Helper()
	return w.stream(w.conn(cert))
}

// stream opens a stream on a connection.
func (w *world) stream(conn *grpc.ClientConn) (upkeepv1.Upkeep_SessionClient, error) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	w.t.Cleanup(cancel)
	return upkeepv1.NewUpkeepClient(conn).Session(ctx)
}

// conn is a connection with cert, or none if it is nil. It checks the server's certificate as upkeep-connect does.
func (w *world) conn(cert *tls.Certificate) *grpc.ClientConn {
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
	w.t.Cleanup(func() { conn.Close() })
	return conn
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
	return w.welcome(name, w.conn(cert[0]))
}

// welcome opens a stream on conn, and waits for the Welcome, and until the server has taken the stream.
func (w *world) welcome(name string, conn *grpc.ClientConn) upkeepv1.Upkeep_SessionClient {
	w.t.Helper()
	s, err := w.stream(conn)
	if err != nil {
		w.t.Fatal(err)
	}
	was := w.session(name)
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
	w.opened(name, was)
	return s
}

func (w *world) session(name string) *session {
	w.srv.mu.Lock()
	defer w.srv.mu.Unlock()
	return w.srv.sessions[name]
}

// opened waits until the server has taken a stream of name other than was. It sends the Welcome before that, and a lease
// message for an agent without a stream is dropped without a word.
func (w *world) opened(name string, was *session) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if now := w.session(name); now != nil && now != was {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the server hasn't taken the stream of %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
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
	expectLog(w.t, w.logs, says)
}

func expectLog(t *testing.T, l *logs, says string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(l.String(), says) {
		if time.Now().After(deadline) {
			t.Fatalf("the log doesn't say %q:\n%s", says, l)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dropped waits until the server has dropped n of an agent's messages since it last said so.
func (w *world) dropped(who string, n int) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.srv.mu.Lock()
		got := w.srv.nameOf(who).dropped
		w.srv.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%d of %s's messages dropped, and not %d", got, who, n)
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
	w.expectLog(`msg="a.example.com connected" agent=a.example.com from=127.0.0.1:`)
	w.expectLog(` boot=b1 version=test`)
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
	w.srv.report()
	w.expectLog(`msg="dropped 3 lease messages from a.example.com; the last because it is too long" agent=a.example.com count=3`)
}

// Why each lease message was dropped, as report says of the last.
func TestDropWhy(t *testing.T) {
	s := &Server{now: func() time.Time { return identitytest.Now }, names: map[string]*name{},
		agents: map[string]bool{"a.example.com": true, "b.example.com": true}, sessions: map[string]*session{}}
	a := &session{name: "a.example.com"}
	long := leaseTo("b.example.com", "").GetLease()
	long.Body = make([]byte, 65<<10)
	for _, c := range []struct {
		m   *upkeepv1.LeaseMsg
		why string
	}{
		{leaseTo("b.example.com", "not connected").GetLease(), ""},
		{leaseTo("d.example.com", "").GetLease(), `it is for "d.example.com", which isn't in the list of agents`},
		{leaseTo("d\x1b[31m.example.com", "").GetLease(), `it is for "d?[31m.example.com", which isn't in the list of agents`},
		{leaseTo("a.example.com", "").GetLease(), "it is for its sender"},
		{long, "it is too long"},
	} {
		n := s.nameOf(a.name)
		n.dropped, n.last = 0, ""
		s.relay(a, c.m)
		if c.why == "" && n.dropped != 0 || c.why != "" && (n.dropped != 1 || n.last != c.why) {
			t.Errorf("%q: %d dropped, the last because %q", c.m.To, n.dropped, n.last)
		}
	}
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
	w.expectLog(`msg="a.example.com's stream ended: it ended it"`)
	w.srv.report()
	w.expectLog(`msg="dropped 50 lease messages from a.example.com; the last because it sends more than 20 a second"`)
	c := w.connect("c.example.com")
	after := leaseTo("b.example.com", "from c")
	send(t, c, after)
	expectLease(t, b, after) // and none of the 50 that were dropped
}

// An agent's messages are counted under its name, and not under its stream: a new stream doesn't bring new tokens.
func TestRateAcrossStreams(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	a, b := w.connect("a.example.com"), w.connect("b.example.com")
	for i := range burst {
		m := leaseTo("b.example.com", fmt.Sprint(i))
		send(t, a, m)
		expectLease(t, b, m)
	}
	again := w.connect("a.example.com")
	send(t, again, leaseTo("b.example.com", "one too many"))
	w.dropped("a.example.com", 1)
	w.wait(time.Second)
	later := leaseTo("b.example.com", "a second later")
	send(t, again, later)
	expectLease(t, b, later)
	w.srv.report()
	w.expectLog(`msg="dropped 1 lease message from a.example.com; the last because it sends more than 20 a second"`)
}

// The bucket fills again at 20 a second, up to 100.
func TestTake(t *testing.T) {
	s := &name{tokens: burst}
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
	expectEnd(t, old, nil, codes.Unavailable, "a newer stream of a.example.com, from 127.0.0.1:")
	w.expectLog("took the place of the one from 127.0.0.1:")
	m := leaseTo("a.example.com", "to the newer")
	send(t, b, m)
	expectLease(t, newer, m)
}

// The feed says that an agent went in words of its own, and not in the program's, such as "context canceled".
func TestWent(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	conn := w.conn(w.cert("a.example.com"))
	w.welcome("a.example.com", conn)
	conn.Close()
	w.expectLog("a.example.com's stream ended: ")
	for range 200 { // the feed gets it after the log
		if all, err := w.srv.store.Entries(t.Context(), EntryQuery{Kinds: []string{actConnection}, Agent: "a.example.com", Limit: 10}); err != nil {
			t.Fatal(err)
		} else if len(all) == 1 { // that it came, right after the server's start, is of another kind
			if all[0].Text != "disconnected" {
				t.Errorf("the feed says %q", all[0].Text)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the feed doesn't say that it went")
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
			conn := w.conn(w.cert("a.example.com"))
			defer conn.Close() // an agent has at most 4 connections
			s, err := w.stream(conn)
			if err == nil && c.first != nil {
				err = s.Send(c.first)
			}
			expectEnd(t, s, err, c.code, c.says)
		})
	}
	t.Run("twice", func(t *testing.T) {
		s := w.connect("a.example.com")
		expectEnd(t, s, s.Send(hello("a.example.com")), codes.InvalidArgument, "a message of a kind that the server doesn't take")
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
	w.expectLog(`msg="c.example.com isn't in the list of agents; refused" agent=c.example.com from=127.0.0.1:`)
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
		{"for two names", w.cert("a.example.com", func(c *x509.Certificate) { c.DNSNames = append(c.DNSNames, "b.example.com") }), "a certificate for 2 names, and not for one"},
		{"of another CA", &tls.Certificate{Certificate: [][]byte{other.Issue("a.example.com", &otherKey.PublicKey, identitytest.ForClient).Raw},
			PrivateKey: otherKey}, "the CA didn't sign it"},
		{"not yet valid", w.cert("a.example.com", func(c *x509.Certificate) { c.NotBefore = identitytest.Now.Add(time.Hour) }), "it isn't valid before"},
		{"none", nil, "no certificate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := w.conn(c.cert)
			defer conn.Close() // or it tries again, and the log says it too
			s, err := w.stream(conn)
			if err == nil {
				err = s.Send(hello("a.example.com"))
			}
			if st := ended(t, s, err); st.Code() != codes.Unavailable {
				t.Fatalf("the stream ended with %v %q, and not as a refused connection", st.Code(), st.Message())
			}
			expectLog(t, w.logs, c.says)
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
	w.expectLog(`msg="read the CA and the CRL again; they revoke 1 certificate" revoked=1`)
	expectEnd(t, a, nil, codes.Unavailable, "the certificate of a.example.com isn't good any more: it is revoked")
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
	expectEnd(t, a, nil, codes.Unavailable, "the certificate of a.example.com isn't good any more: it expired on")
}

// A connection that was made before its certificate was revoked can't open a new stream after.
func TestRevokedConnection(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	cert := w.cert("a.example.com")
	conn := w.conn(cert)
	first := w.welcome("a.example.com", conn)
	w.write("crl.pem", w.ca.Revoke(cert.Leaf))
	w.srv.look()
	expectEnd(t, first, nil, codes.Unavailable, "isn't good any more: it is revoked")
	s, err := w.stream(conn)
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	expectEnd(t, s, err, codes.Unauthenticated, "the certificate of a.example.com isn't good any more: it is revoked")
	w.expectLog(`msg="a.example.com's certificate isn't good any more; refused"`)
}

// A queue that is full, as when an agent doesn't read: what comes for it is dropped, and its sender goes on.
func TestFullQueue(t *testing.T) {
	l := &logs{}
	s := &Server{log: slog.New(slog.NewTextHandler(l, nil)), now: func() time.Time { return identitytest.Now },
		agents: map[string]bool{"a.example.com": true, "b.example.com": true}, sessions: map[string]*session{}, names: map[string]*name{}}
	b := &session{name: "b.example.com", out: make(chan *upkeepv1.ServerMsg, queue)}
	s.sessions[b.name] = b
	a := &session{name: "a.example.com"}
	for range queue + 1 {
		s.relay(a, leaseTo("b.example.com", "x").GetLease())
	}
	if n := s.names[a.name]; len(b.out) != queue || n.dropped != 1 {
		t.Fatalf("%d in the queue, %d dropped", len(b.out), n.dropped)
	}
	s.report()
	if !strings.Contains(l.String(), `msg="dropped 1 lease message from a.example.com; the last because b.example.com doesn't take its messages fast enough"`) {
		t.Fatal(l)
	}
}

func TestNew(t *testing.T) {
	chmod := func(file string, mode os.FileMode) func(w *world) {
		return func(w *world) {
			if err := os.Chmod(w.path(file), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name   string
		change func(w *world)
		says   string
	}{
		{"for another name", func(w *world) { w.cfg.Name = "other.example.com" }, `tls.cert: ` + "DIR" + `/server.pem: it isn't the Upkeep server's certificate for other.example.com: it is for ["upkeep.example.com"]`},
		{"a client's", func(w *world) {
			key := identitytest.Key()
			w.write("server.pem", identitytest.PEM(w.ca.Issue(serverName, &key.PublicKey, identitytest.ForClient)))
			w.write("server.key", identitytest.KeyPEM(key))
		}, "it isn't for the Upkeep server alone"},
		{"another key", func(w *world) { w.write("server.key", identitytest.KeyPEM(identitytest.Key())) }, "tls.cert: DIR/server.pem: it is for another key than the one in DIR/server.key"},
		{"a key that others read", chmod("server.key", 0o640), "tls.key: DIR/server.key can be read or written by its group (mode 0640); a key must be readable by its owner only (0600)"},
		{"a key of another user", func(w *world) {
			other := uint32(3999999999) // a user that isn't there, whose name nobody can look up
			w.keyOwner = &other
		}, fmt.Sprintf("tls.key: DIR/server.key belongs to user %d; it must belong to user 3999999999", os.Getuid())},
		{"a CA that others may write", chmod("ca.pem", 0o646), "tls.ca: DIR/ca.pem is writable by others (mode 0646); it must be writable by its owner only"},
		{"a certificate in a directory that others may write", func(w *world) {
			os.Mkdir(w.path("open"), 0o777)
			os.Chmod(w.path("open"), 0o777)
			os.Rename(w.path("server.pem"), w.path("open/server.pem"))
			w.cfg.TLS.Cert = w.path("open/server.pem")
		}, "tls.cert: DIR/open/server.pem: directory DIR/open is writable by its group and others (mode 0777)"},
		{"a CRL of another CA", func(w *world) { w.write("crl.pem", identitytest.New("Another").Revoke()) }, "tls.crl: DIR/crl.pem: a CRL that the CA didn't sign"},
		{"no CRL", func(w *world) { os.Remove(w.path("crl.pem")) }, "tls.crl: DIR/crl.pem doesn't exist"},
		{"no CA", func(w *world) { os.Remove(w.path("ca.pem")) }, "tls.ca: DIR/ca.pem doesn't exist"},
		{"expired", func(w *world) { w.wait(400 * 24 * time.Hour) }, "it expired on"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.change(w)
			f := w.files()
			f.KeyOwner = w.keyOwner
			_, err := New(w.cfg, f, slog.New(slog.NewTextHandler(w.logs, nil)))
			says := strings.ReplaceAll(c.says, "DIR", w.dir)
			if err == nil || !strings.Contains(err.Error(), says) {
				t.Fatalf("got %v, and not %q", err, says)
			}
		})
	}
}

// check-config says what New would refuse, and warns of what isn't there yet.
func TestCheck(t *testing.T) {
	w := newWorld(t)
	problems, warnings, until := Check(w.cfg, w.files())
	if len(problems) != 0 || !slices.Equal(warnings, []string{"agents: none; the server takes no agent"}) || until.IsZero() {
		t.Fatalf("%q %q %v", problems, warnings, until)
	}
	w.cfg.Agents = []string{"a.example.com"}
	os.Remove(w.path("crl.pem"))
	chmod := os.Chmod(w.path("server.key"), 0o644)
	problems, warnings, _ = Check(w.cfg, w.files())
	if chmod != nil || !slices.Equal(problems, []string{"tls.key: " + w.path("server.key") + " can be read or written by its group and others (mode 0644); a key must be readable by its owner only (0600)"}) ||
		!slices.Equal(warnings, []string{"tls.crl: " + w.path("crl.pem") + " doesn't exist; the server doesn't start until it is there"}) {
		t.Fatalf("%q %q", problems, warnings)
	}
	w.write("crl.pem", w.ca.Revoke())
	os.Chmod(w.path("server.key"), 0o600)
	w.wait(365*24*time.Hour - 10*24*time.Hour)
	problems, warnings, _ = Check(w.cfg, w.files())
	if len(problems) != 0 || len(warnings) != 1 || !strings.HasPrefix(warnings[0], "tls.cert: "+w.path("server.pem")+" expires on ") {
		t.Fatalf("%q %q", problems, warnings)
	}
}

// The first refusals of each minute are in the log, one by one, with where they came from. The rest are counted.
func TestRefuse(t *testing.T) {
	w := newWorld(t)
	s, err := New(w.cfg, w.files(), slog.New(slog.NewTextHandler(w.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for i := range refusals + 2 {
		s.refuse(fmt.Sprintf("192.0.2.%d:4000", i), errors.New("no certificate"))
	}
	s.report()
	w.wait(time.Minute)
	s.refuse("192.0.2.99:4000", errors.New("no certificate"))
	got := w.logs.String()
	if n := strings.Count(got, "refused a connection from"); n != refusals+1 ||
		!strings.Contains(got, `msg="refused a connection from 192.0.2.0:4000" from=192.0.2.0:4000 error="no certificate"`) ||
		strings.Contains(got, "192.0.2.10:") || !strings.Contains(got, "192.0.2.99:") ||
		!strings.Contains(got, `msg="refused 2 more connections, which aren't in the log one by one" count=2`) {
		t.Fatalf("%d refusals in the log:\n%s", n, got)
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

// fake is a stream that the test drives: what the agent sends comes from in, and what the server sends goes to sent.
// After the Welcome, a stuck one takes nothing more, as an agent that doesn't read.
type fake struct {
	grpc.ServerStream
	ctx   context.Context
	in    chan *upkeepv1.AgentMsg
	sent  chan *upkeepv1.ServerMsg
	stuck bool
	held  chan struct{} // when a stuck one holds a message in Send
	n     int
}

func (w *world) fake(name string, stuck bool) (*fake, context.CancelFunc) {
	cert := w.cert(name).Leaf
	ctx, cancel := context.WithCancel(peer.NewContext(context.Background(), &peer.Peer{
		Addr:     &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 4000},
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}},
	}))
	w.t.Cleanup(cancel)
	return &fake{ctx: ctx, in: make(chan *upkeepv1.AgentMsg), sent: make(chan *upkeepv1.ServerMsg, 1000), stuck: stuck,
		held: make(chan struct{}, 1)}, cancel
}

func (f *fake) Context() context.Context { return f.ctx }

func (f *fake) Recv() (*upkeepv1.AgentMsg, error) {
	select {
	case m := <-f.in:
		return m, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func (f *fake) Send(m *upkeepv1.ServerMsg) error {
	if f.n > 0 && f.stuck {
		f.held <- struct{}{}
		<-f.ctx.Done()
		return f.ctx.Err()
	}
	f.n++
	f.sent <- m
	return nil
}

// give is what the agent sends next.
func (f *fake) give(t *testing.T, m *upkeepv1.AgentMsg) {
	t.Helper()
	select {
	case f.in <- m:
	case <-time.After(5 * time.Second):
		t.Fatal("the server doesn't read")
	}
}

func (f *fake) next(t *testing.T) *upkeepv1.ServerMsg {
	t.Helper()
	select {
	case m := <-f.sent:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("nothing came")
		return nil
	}
}

// An agent that doesn't read holds up only what is sent to it: what it sends is passed on, and its stream ends when it
// is cut.
func TestStuckAgent(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	s, err := New(w.cfg, w.files(), slog.New(slog.NewTextHandler(w.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	w.srv = s
	a, _ := w.fake("a.example.com", false)
	b, cut := w.fake("b.example.com", true)
	ended := make(chan error)
	go func() { ended <- s.Session(a) }()
	go func() { ended <- s.Session(b) }()
	for _, f := range []struct {
		f    *fake
		name string
	}{{a, "a.example.com"}, {b, "b.example.com"}} {
		f.f.give(t, hello(f.name))
		if f.f.next(t).GetWelcome() == nil {
			t.Fatalf("%s isn't welcome", f.name)
		}
		w.opened(f.name, nil)
	}
	a.give(t, leaseTo("b.example.com", "0"))
	select { // one in Send
	case <-b.held:
	case <-time.After(5 * time.Second):
		t.Fatal("the server doesn't send to b")
	}
	for i := range queue + 4 { // the queue, and four too many
		a.give(t, leaseTo("b.example.com", fmt.Sprint(i+1)))
	}
	w.dropped("a.example.com", 4)
	back := leaseTo("a.example.com", "b still sends")
	b.give(t, back)
	if m := a.next(t); !proto.Equal(m.GetLease(), back.GetLease()) {
		t.Fatalf("got %v", m)
	}
	cut()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the stream of b ended well")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream of b didn't end")
	}
	w.expectLog(`msg="b.example.com's stream ended: `)
}

// An agent has at most four connections. One more is refused, until one of them ends.
func TestConnectionsOfOne(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	var conns []*grpc.ClientConn
	for range perName {
		conn := w.conn(w.cert("a.example.com"))
		w.welcome("a.example.com", conn)
		conns = append(conns, conn)
	}
	conn := w.conn(w.cert("a.example.com"))
	s, err := w.stream(conn)
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	if st := ended(t, s, err); st.Code() != codes.Unavailable {
		t.Fatalf("the fifth: %v %q", st.Code(), st.Message())
	}
	conn.Close()
	w.expectLog(`msg="refused a connection from 127.0.0.1:`)
	w.expectLog(`error="a.example.com has 4 connections already"`)
	conns[0].Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.srv.mu.Lock()
		n := w.srv.nameOf("a.example.com").conns
		w.srv.mu.Unlock()
		if n == perName-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.connect("a.example.com")
}

// Headers longer than an agent needs are refused.
func TestBigHeaders(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	conn := w.conn(w.cert("a.example.com"))
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "x", strings.Repeat("x", maxHeaders)), 20*time.Second)
	defer cancel()
	s, err := upkeepv1.NewUpkeepClient(conn).Session(ctx)
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	if st := ended(t, s, err); st.Code() == codes.OK || st.Code() == codes.DeadlineExceeded {
		t.Fatalf("taken: %v %q", st.Code(), st.Message())
	}
	w.connect("a.example.com") // and the next is taken
}

// A CRL that would take back what was revoked, as from an old copy of the CA's folder, doesn't take the newer one's place.
func TestCRLThatTakesBack(t *testing.T) {
	w := newWorld(t, "a.example.com")
	cert := w.cert("a.example.com")
	older := w.ca.Revoke()
	w.write("crl.pem", w.ca.Revoke(cert.Leaf))
	w.start()
	revoked := func(when string) {
		t.Helper()
		w.srv.look()
		if err := w.srv.good(cert.Leaf, "a.example.com"); !errors.As(err, new(*identity.RevokedError)) {
			t.Errorf("%s, the revoked certificate gives: %v", when, err)
		}
	}
	revoked("at the start")
	w.write("crl.pem", older)
	revoked("with an older CRL")
	w.write("crl.pem", w.ca.Revoke())
	revoked("with one that leaves it out")
	// One that is newer, and has all of it, is taken.
	b := w.ca.Issue("b.example.com", &identitytest.Key().PublicKey, identitytest.ForClient)
	w.write("crl.pem", w.ca.Revoke(cert.Leaf, b))
	revoked("with a newer one")
	if n := w.srv.currentCA().Revoked(); n != 2 {
		t.Errorf("the server's CRL revokes %d", n)
	}
	// ca.pem loses the CA, whose certificates are then good for nothing, and gets it back with an older CRL.
	other := identitytest.New("Upkeep CA 2")
	w.write("ca.pem", identitytest.PEM(other.Cert))
	w.write("crl.pem", other.Revoke())
	w.srv.look()
	c := w.cert("a.example.com")
	if err := w.srv.good(c.Leaf, "a.example.com"); err == nil {
		t.Error("a certificate of a CA that is gone is good")
	}
	w.write("ca.pem", identitytest.PEM(w.ca.Cert, other.Cert))
	w.write("crl.pem", append(slices.Clone(older), other.Revoke()...))
	w.srv.look()
	if err := w.srv.good(cert.Leaf, "a.example.com"); err == nil {
		t.Error("the CA came back with an older CRL, and the revoked certificate is good again")
	}
	w.write("crl.pem", append(w.ca.Revoke(cert.Leaf, b), other.Revoke()...))
	revoked("once it came back with the newest")
	if err := w.srv.good(c.Leaf, "a.example.com"); err != nil {
		t.Errorf("one that isn't revoked: %v", err)
	}
}

// A second CA in ca.pem whose CRL was forgotten: its agents aren't taken, so check-config says so.
func TestCheckSecondCAWithoutCRL(t *testing.T) {
	w := newWorld(t, "a.example.com")
	fresh := identitytest.New("Upkeep CA 2")
	w.write("ca.pem", identitytest.PEM(w.ca.Cert, fresh.Cert))
	problems, warnings, _ := Check(w.cfg, w.files())
	if len(problems) != 0 || len(warnings) != 1 || !strings.HasPrefix(warnings[0], "tls.crl: "+w.path("crl.pem")+" has no CRL of ") {
		t.Errorf("%q %q", problems, warnings)
	}
	w.write("crl.pem", append(w.ca.Revoke(), fresh.Revoke()...))
	if problems, warnings, _ := Check(w.cfg, w.files()); len(problems)+len(warnings) != 0 {
		t.Errorf("with both: %q %q", problems, warnings)
	}
}
