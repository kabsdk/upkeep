package connect

import (
	"cmp"
	"context"
	"crypto/tls"
	"io"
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

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/server"
)

const serverName = "upkeep.example.com"

// world is a real Upkeep server on the loopback, with its CA, and agents' ends of the local socket.
type world struct {
	log  *slog.Logger // upkeep-connect's, or nil for none
	t    *testing.T
	ca   *identitytest.CA
	dir  string
	cfg  *server.Config
	addr string
	stop func()
}

func newWorld(t *testing.T, agents ...string) *world {
	w := &world{t: t, ca: identitytest.New("Upkeep CA"), dir: t.TempDir(), addr: "127.0.0.1:0"}
	p := func(name string) string { return filepath.Join(w.dir, name) }
	w.cfg = &server.Config{Version: 1, Name: serverName, Agents: agents, TLS: server.TLS{Cert: p("s.pem"), Key: p("s.key"), CA: p("ca.pem"), CRL: p("crl.pem")}}
	key := identitytest.Key()
	for name, data := range map[string][]byte{
		"s.pem":   identitytest.PEM(w.ca.Issue(serverName, &key.PublicKey, identitytest.ForServer)),
		"s.key":   identitytest.KeyPEM(key),
		"ca.pem":  identitytest.PEM(w.ca.Cert),
		"crl.pem": w.ca.Revoke(),
	} {
		if err := os.WriteFile(p(name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w.start()
	return w
}

// start starts the server, at the same address as before if it ran before.
func (w *world) start() {
	w.t.Helper()
	files := agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: w.dir, Now: func() time.Time { return identitytest.Now }}
	s, err := server.New(w.cfg, files, slog.New(slog.DiscardHandler))
	if err != nil {
		w.t.Fatal(err)
	}
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		w.t.Fatal(err)
	}
	w.addr = l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Serve(ctx, l)
		close(done)
	}()
	w.stop = func() {
		cancel()
		<-done
	}
	w.t.Cleanup(w.stop)
}

func (w *world) settings(name string, revoked bool) *link.Settings {
	key := identitytest.Key()
	cert := w.ca.Issue(name, &key.PublicKey, identitytest.ForClient)
	crl := w.ca.Revoke()
	if revoked {
		crl = w.ca.Revoke(cert)
	}
	return &link.Settings{Name: name, BootID: "b1", Server: serverName, Address: w.addr, Cert: string(identitytest.PEM(cert)),
		Key: string(identitytest.KeyPEM(key)), CA: string(identitytest.PEM(w.ca.Cert)), CRL: string(crl),
		Keepalive: 30 * time.Second, ReconnectMin: time.Second, ReconnectMax: 2 * time.Second}
}

// agent is the agent's end of the local socket, with upkeep-connect at the other.
type agent struct {
	t    *testing.T
	conn net.Conn
	got  chan link.Msg
	done chan error
}

func (w *world) agent(t *testing.T, s *link.Settings) *agent {
	ours, theirs := net.Pipe()
	a := &agent{t: t, conn: ours, got: make(chan link.Msg, 16), done: make(chan error, 1)}
	c := &client{agent: theirs, log: cmp.Or(w.log, slog.New(slog.DiscardHandler)), now: func() time.Time { return identitytest.Now }}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { a.done <- c.run(ctx) }()
	go func() {
		r := link.NewReader(ours, link.ToAgent, link.KindLease|link.KindState)
		for {
			m, err := r.Read()
			if err != nil {
				close(a.got)
				return
			}
			a.got <- m
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-a.done
	})
	if s != nil {
		a.send(link.Msg{Settings: s})
	}
	return a
}

func (a *agent) send(m link.Msg) {
	a.t.Helper()
	if err := link.Write(a.conn, m); err != nil {
		a.t.Fatal(err)
	}
}

func (a *agent) next() link.Msg {
	a.t.Helper()
	select {
	case m, ok := <-a.got:
		if !ok {
			a.t.Fatal("upkeep-connect ended the connection")
		}
		return m
	case <-time.After(10 * time.Second):
		a.t.Fatal("upkeep-connect says nothing")
	}
	return link.Msg{}
}

// expectState waits for upkeep-connect to say it is connected, or why it isn't.
func (a *agent) expectState(up bool, why string) {
	a.t.Helper()
	m := a.next()
	if m.State == nil || m.State.Up != up || !strings.Contains(m.State.Why, why) {
		a.t.Fatalf("got %+v %+v, and not up=%v with %q", m.State, m.Lease, up, why)
	}
}

func TestThroughTheServer(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	a, b := w.agent(t, w.settings("a.example.com", false)), w.agent(t, w.settings("b.example.com", false))
	a.expectState(true, "")
	b.expectState(true, "")
	// The server takes the agent's report, and the stream goes on.
	a.send(link.Msg{Status: &link.Status{Lease: &link.LeaseState{Run: "patch-1", Held: true, Since: 1}, Certificates: []link.CertUntil{{Use: "ca", Until: 2}}}})
	l := &link.Lease{To: "b.example.com", Message: sealed.Message{Body: []byte(`{"kind":"ask"}`), Cert: []byte("c"), Sig: []byte("s")}}
	a.send(link.Msg{Lease: l})
	m := b.next()
	if m.Lease == nil || m.Lease.To != l.To || string(m.Lease.Body) != string(l.Body) || string(m.Lease.Cert) != "c" || string(m.Lease.Sig) != "s" {
		t.Fatalf("%+v", m)
	}
}

func TestNotConnected(t *testing.T) {
	w := newWorld(t, "a.example.com")
	other := identitytest.New("Another CA")
	for _, c := range []struct {
		name   string
		change func(s *link.Settings)
		why    string
	}{
		{"another server", func(s *link.Settings) { s.Server = "other.example.com" },
			`the certificate of the Upkeep server at ` + w.addr + `: it is for ["upkeep.example.com"], and not for "other.example.com" alone`},
		{"another CA", func(s *link.Settings) { // the agent's own certificate is good, and the server's isn't
			key := identitytest.Key()
			s.Cert = string(identitytest.PEM(other.Issue("a.example.com", &key.PublicKey, identitytest.ForClient)))
			s.Key, s.CA, s.CRL = string(identitytest.KeyPEM(key)), string(identitytest.PEM(other.Cert)), string(other.Revoke())
		}, "the certificate of the Upkeep server at " + w.addr + ": the CA didn't sign it"},
		{"not in the list", func(s *link.Settings) {}, "b.example.com isn't in the Upkeep server's list of agents"},
		{"a keepalive too short", func(s *link.Settings) { s.Keepalive = time.Second }, "the agent's settings: connection.keepalive, 1s, isn't from 10s to 1h"},
		{"no port", func(s *link.Settings) { s.Address = "127.0.0.1" }, `the agent's settings: upkeep_server.address, "127.0.0.1", isn't host:port`},
		{"a name that can't be found", func(s *link.Settings) { s.Address = "nonexistent.invalid:8443" }, "the Upkeep server at nonexistent.invalid:8443: dial tcp: lookup nonexistent.invalid"},
		{"nobody there", func(s *link.Settings) { s.Address = "127.0.0.1:1" }, "the Upkeep server at 127.0.0.1:1: dial tcp 127.0.0.1:1: connect: connection refused"},
		{"a key of its own", func(s *link.Settings) { s.Key = string(identitytest.KeyPEM(identitytest.Key())) },
			"this agent's certificate for the connection is for another key than its key"},
		{"a CRL of another CA", func(s *link.Settings) { s.CRL = string(other.Revoke()) }, "the CRL: a CRL that the CA didn't sign"},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := "a.example.com"
			if c.name == "not in the list" {
				name = "b.example.com"
			}
			s := w.settings(name, false)
			c.change(s)
			w.agent(t, s).expectState(false, c.why)
		})
	}
	t.Run("revoked", func(t *testing.T) {
		w.agent(t, w.settings("a.example.com", true)).expectState(false, "this agent's certificate for the connection: it is revoked")
	})
	t.Run("an agent that the server's CA didn't sign", func(t *testing.T) {
		s := w.settings("a.example.com", false)
		s.CA, s.CRL = string(identitytest.PEM(other.Cert, w.ca.Cert)), string(other.Revoke())+string(w.ca.Revoke())
		key := identitytest.Key()
		cert := other.Issue("a.example.com", &key.PublicKey, identitytest.ForClient)
		s.Cert, s.Key = string(identitytest.PEM(cert)), string(identitytest.KeyPEM(key))
		// The agent's certificate is good to the agent; the server refuses it, as its CA didn't sign it.
		w.agent(t, s).expectState(false, "closed the connection before it took the stream; it may refuse this agent's certificate, which its log says")
	})
}

// New settings connect again at once; the same ones change nothing.
func TestNewSettings(t *testing.T) {
	w := newWorld(t, "a.example.com")
	good := w.settings("a.example.com", false)
	bad := *good
	bad.Address = "127.0.0.1:1"
	a := w.agent(t, &bad)
	a.expectState(false, "127.0.0.1:1")
	a.send(link.Msg{Settings: &bad})
	a.send(link.Msg{Settings: good})
	a.expectState(true, "")
	a.send(link.Msg{Settings: good})
	bad.ReconnectMin = 2 * time.Second
	a.send(link.Msg{Settings: &bad})
	a.expectState(false, "127.0.0.1:1")
}

// When the server goes away, upkeep-connect says so, and connects again when it is back.
func TestServerAway(t *testing.T) {
	w := newWorld(t, "a.example.com")
	a := w.agent(t, w.settings("a.example.com", false))
	a.expectState(true, "")
	w.stop()
	a.expectState(false, "the Upkeep server at "+w.addr+" closed the connection")
	w.start()
	a.expectState(true, "")
}

func TestAgentEnds(t *testing.T) {
	w := newWorld(t, "a.example.com")
	a := w.agent(t, nil)
	a.send(link.Msg{Lease: &link.Lease{To: "b.example.com", Message: sealed.Message{Body: []byte("x")}}})
	if err := <-a.done; err == nil || err.Error() != "the agent's first message isn't the settings" {
		t.Fatal(err)
	}
	a.done <- nil // for the cleanup

	a = w.agent(t, w.settings("a.example.com", false))
	a.expectState(true, "")
	a.conn.Close()
	if err := <-a.done; err == nil || err.Error() != "the agent ended the connection, and its journal says why" {
		t.Fatal(err)
	}
	a.done <- nil
}

// hostile is a server with the real certificate that says whatever it likes when it ends a stream.
type hostile struct {
	upkeepv1.UnimplementedUpkeepServer
	says string
}

func (h hostile) Session(upkeepv1.Upkeep_SessionServer) error {
	return status.Error(codes.PermissionDenied, h.says)
}

// What a server says goes to the agent only as printable text, and only so much of it.
func TestServerWords(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	key := identitytest.Key()
	cert := w.ca.Issue(serverName, &key.PublicKey, identitytest.ForServer)
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}})))
	upkeepv1.RegisterUpkeepServer(g, hostile{says: "\x1b[31mevil\n" + strings.Repeat("x", 200<<10)})
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		t.Fatal(err)
	}
	go g.Serve(l)
	t.Cleanup(g.Stop)
	m := w.agent(t, w.settings("a.example.com", false)).next()
	if m.State == nil || m.State.Up || !strings.HasPrefix(m.State.Why, "the Upkeep server at "+w.addr+": ?[31mevil?xxx") ||
		!strings.HasSuffix(m.State.Why, "xxx...") || len(m.State.Why) > 400 {
		t.Fatalf("%.200q", m.State.Why)
	}
}

// Settings that can't be used are said, and nothing is tried until new ones come.
func TestBadSettingsWait(t *testing.T) {
	w := newWorld(t, "a.example.com")
	good := w.settings("a.example.com", false)
	bad := *good
	bad.ReconnectMin, bad.ReconnectMax = 10*time.Second, 5*time.Second
	a := w.agent(t, &bad)
	a.expectState(false, "the agent's settings: connection.reconnect_min, 10s, is longer than connection.reconnect_max, 5s")
	zero := *good
	zero.ReconnectMin, zero.ReconnectMax = 0, 0
	a.send(link.Msg{Settings: &zero})
	a.expectState(false, "the agent's settings: connection.reconnect_min, 0s, isn't from 1s to 1h")
	select {
	case m := <-a.got:
		t.Fatalf("it tried again: %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
	a.send(link.Msg{Settings: good})
	a.expectState(true, "")
}

func TestFromServer(t *testing.T) {
	l := &upkeepv1.LeaseMsg{To: "a.example.com", Body: []byte("b"), Cert: []byte("c"), Sig: []byte("s")}
	if m := fromServer("a.example.com", l); m == nil || m.To != l.To || string(m.Body) != "b" || string(m.Cert) != "c" || string(m.Sig) != "s" {
		t.Fatalf("%+v", m)
	}
	if m := fromServer("b.example.com", l); m != nil {
		t.Fatal("passed on a message for another agent")
	}
	l.Sig = make([]byte, 257)
	if m := fromServer("a.example.com", l); m != nil {
		t.Fatal("passed on a message that is too long")
	}
}

func TestWait(t *testing.T) {
	s := &link.Settings{ReconnectMin: time.Second, ReconnectMax: 10 * time.Second}
	most := func(d time.Duration) time.Duration { return d - 1 }
	least := func(time.Duration) time.Duration { return 0 }
	for attempt, want := range []time.Duration{2, 4, 8, 10, 10, 10} {
		if got := wait(s, attempt, most); got != want*time.Second {
			t.Errorf("attempt %d: at most %s, and not %s", attempt, got, want*time.Second)
		}
		if got := wait(s, attempt, least); got != time.Second {
			t.Errorf("attempt %d: at least %s", attempt, got)
		}
	}
	if got := wait(s, 1000, most); got != 10*time.Second {
		t.Errorf("attempt 1000: %s", got)
	}
}

// What gRPC says is put into words, where it is one of the usual ends.
func TestSaid(t *testing.T) {
	s := &link.Settings{Address: "patch01.example.com:8443"}
	for _, c := range []struct {
		err  error
		says string
	}{
		{io.EOF, " ended the stream"},
		{status.Error(codes.Unavailable, "error reading from server: EOF"), " closed the connection"},
		{status.Error(codes.Unavailable, "error reading from server: read tcp 127.0.0.1:57348->127.0.0.1:35561: read: connection reset by peer"),
			" closed the connection"},
		{status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: context deadline exceeded"`),
			" took the connection, and didn't answer in time"},
		{status.Error(codes.Unavailable, `connection error: desc = "keepalive ping failed to receive ACK within timeout"`),
			" stopped answering, and the connection is lost"},
		{status.Error(codes.DeadlineExceeded, "context deadline exceeded"), " didn't answer in time"},
		{status.Error(codes.PermissionDenied, "a.example.com isn't in the Upkeep server's list of agents"),
			": a.example.com isn't in the Upkeep server's list of agents"},
	} {
		if got := said(s, c.err).Error(); got != "the Upkeep server at patch01.example.com:8443"+c.says {
			t.Errorf("%v: %q", c.err, got)
		}
	}
}

// recorder is a server with the real certificate that welcomes each agent, says whether it takes a status, and passes on
// what comes.
type recorder struct {
	odd int // lease messages for another agent that it sends after the Welcome
	upkeepv1.UnimplementedUpkeepServer
	takes bool
	got   chan *upkeepv1.AgentMsg
}

func (r recorder) Session(s upkeepv1.Upkeep_SessionServer) error {
	if _, err := s.Recv(); err != nil {
		return err
	}
	if err := s.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: "test", TakesStatus: r.takes}}}); err != nil {
		return err
	}
	for range r.odd {
		if err := s.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Lease{Lease: &upkeepv1.LeaseMsg{To: "somebody.else"}}}); err != nil {
			return err
		}
	}
	for {
		m, err := s.Recv()
		if err != nil {
			return err
		}
		r.got <- m
	}
}

// serve runs a recorder in the place of the world's server, until the test ends or stop is called.
func (w *world) serve(r recorder) (stop func()) {
	w.t.Helper()
	key := identitytest.Key()
	cert := w.ca.Issue(serverName, &key.PublicKey, identitytest.ForServer)
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}})))
	upkeepv1.RegisterUpkeepServer(g, r)
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		w.t.Fatal(err)
	}
	go g.Serve(l)
	w.t.Cleanup(g.Stop)
	return g.Stop
}

func (r recorder) next(t *testing.T) *upkeepv1.AgentMsg {
	t.Helper()
	select {
	case m := <-r.got:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("nothing came to the server")
		return nil
	}
}

// The agent's last report goes to a server that takes it after each Welcome, and each new one while the stream is up.
func TestStatusToServer(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	r := recorder{takes: true, got: make(chan *upkeepv1.AgentMsg, 16)}
	stop := w.serve(r)
	blocked := &link.Status{Blocked: []link.Blocked{{Run: "patch-14", Step: "post-check", Why: "the closing check failed", Since: 1}},
		Lease: &link.LeaseState{Run: "patch-14", Held: true, Since: 2}, Certificates: []link.CertUntil{{Use: "ca", Until: 3}}}
	a := w.agent(t, w.settings("a.example.com", false))
	a.send(link.Msg{Status: blocked}) // before the stream is up: kept for after the Welcome
	a.expectState(true, "")
	st := r.next(t).GetStatus()
	if st == nil || len(st.GetBlocked()) != 1 || st.GetBlocked()[0].GetRun() != "patch-14" || st.GetBlocked()[0].GetWhy() != "the closing check failed" || st.GetBlocked()[0].GetStep() != "post-check" ||
		!st.GetLease().GetHeld() || st.GetLease().GetSinceMs() != 2 || st.GetCertificates()[0].GetUntilMs() != 3 {
		t.Fatalf("got %v", st)
	}
	a.send(link.Msg{Status: &link.Status{Reboot: &link.Reboot{Run: "patch-15", Step: "reboot", Since: 4}, Rebooting: 5,
		Again: []link.Again{{Job: "patch", From: 6, Run: "patch-15"}}, NoLease: "old1 left"}})
	if st := r.next(t).GetStatus(); st.GetReboot().GetRun() != "patch-15" || len(st.GetAgain()) != 1 || st.GetAgain()[0].GetJob() != "patch" ||
		st.GetAgain()[0].GetFromMs() != 6 || st.GetAgain()[0].GetRun() != "patch-15" || st.GetReboot().GetStep() != "reboot" || st.GetRebootingSinceMs() != 5 ||
		st.GetBlocked() != nil || st.GetNoLease() != "old1 left" {
		t.Fatalf("got %v", st)
	}
	stop()
	a.expectState(false, "")
	w.serve(r)
	a.expectState(true, "")
	if st := r.next(t).GetStatus(); st.GetRebootingSinceMs() != 5 {
		t.Fatalf("after the new Welcome: %v", st)
	}
}

// A server that doesn't say that it takes a status gets none, which would end its stream.
func TestStatusNotTaken(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	r := recorder{got: make(chan *upkeepv1.AgentMsg, 16)}
	w.serve(r)
	a := w.agent(t, w.settings("a.example.com", false))
	a.send(link.Msg{Status: &link.Status{Rebooting: 1}})
	a.expectState(true, "")
	a.send(link.Msg{Status: &link.Status{Rebooting: 2}})
	a.send(link.Msg{Lease: &link.Lease{To: "b.example.com", Message: sealed.Message{Body: []byte("x")}}})
	if m := r.next(t); m.GetLease() == nil {
		t.Fatalf("got %v before the lease message", m)
	}
}

// What the server sends and the agent doesn't take is a few lines a minute in the log, and then a number.
func TestLogOfOddMessages(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	out := &lockedLog{}
	w.log = slog.New(slog.NewTextHandler(out, nil))
	r := recorder{odd: 100, takes: true, got: make(chan *upkeepv1.AgentMsg, 16)}
	stop := w.serve(r)
	a := w.agent(t, w.settings("a.example.com", false))
	a.expectState(true, "")
	for deadline := time.Now().Add(10 * time.Second); strings.Count(out.String(), "for another agent") < oddLines && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	a.expectState(false, "")
	l := out.String()
	if n := strings.Count(l, "sent a lease message for another agent, or too long; dropped"); n != oddLines {
		t.Errorf("100 messages for another agent gave %d lines:\n%s", n, l)
	}
	if !strings.Contains(l, "more messages that the agent doesn't take, before the stream ended; dropped") {
		t.Errorf("nothing says how many more there were:\n%s", l)
	}
}

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
