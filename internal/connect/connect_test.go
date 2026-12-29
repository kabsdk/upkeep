package connect

import (
	"cmp"
	"context"
	"crypto/tls"
	"fmt"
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

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

const serverName = "upkeep.example.com"

// world is a real Upkeep server on the loopback, and agents' ends of the local socket.
type world struct {
	log  *slog.Logger // upkeep-connect's, or nil for none
	t    *testing.T
	own  *keys.Key // the server's
	keys map[string]*keys.Key
	dir  string
	addr string
	stop func()
}

func newKey(t *testing.T, kind keys.Kind, name string) *keys.Key {
	t.Helper()
	k, err := keys.New(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newWorld(t *testing.T, agents ...string) *world {
	w := &world{t: t, own: newKey(t, keys.Server, serverName), keys: map[string]*keys.Key{}, dir: t.TempDir(), addr: "127.0.0.1:0"}
	data, err := w.own.File()
	if err != nil {
		t.Fatal(err)
	}
	var list strings.Builder
	for _, a := range agents {
		fmt.Fprintln(&list, w.key(a).Line())
	}
	for name, data := range map[string][]byte{"server.key": data, "machines": []byte(list.String())} {
		if err := os.WriteFile(filepath.Join(w.dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w.start()
	return w
}

// key is an agent's.
func (w *world) key(name string) *keys.Key {
	w.t.Helper()
	if w.keys[name] == nil {
		w.keys[name] = newKey(w.t, keys.Agent, name)
	}
	return w.keys[name]
}

// start starts the server, at the same address as before if it ran before.
func (w *world) start() {
	w.t.Helper()
	m := setup.Machine{Program: "upkeep-server", Kind: keys.Server, Files: agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: w.dir},
		ServerKey: filepath.Join(w.dir, "server.key"), List: filepath.Join(w.dir, "machines"), ServerUser: uint32(os.Getuid())}
	s, err := server.New(&server.Config{Version: 1, Name: serverName}, m, time.Now, slog.New(slog.DiscardHandler))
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

// certificate is the one around a key.
func certificate(t *testing.T, k *keys.Key) tls.Certificate {
	t.Helper()
	c, err := k.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (w *world) settings(name string) *link.Settings {
	w.t.Helper()
	return &link.Settings{Name: name, BootID: "b1", Server: serverName, Address: w.addr, Certificate: certificate(w.t, w.key(name)).Certificate[0],
		ServerKeys: []keys.Hash{w.own.Hash()}, Keepalive: 30 * time.Second, ReconnectMin: time.Second, ReconnectMax: 2 * time.Second}
}

// grpcServer is a server at the world's address in the place of its own, which shows this certificate.
func (w *world) grpcServer(c tls.Certificate, s upkeepv1.UpkeepServer) (stop func()) {
	w.t.Helper()
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, Certificates: []tls.Certificate{c}})))
	upkeepv1.RegisterUpkeepServer(g, s)
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		w.t.Fatal(err)
	}
	go g.Serve(l)
	w.t.Cleanup(g.Stop)
	return g.Stop
}

// signs answers for the agent with this key.
func signs(k *keys.Key) func([]byte) []*link.Signed {
	return func(hash []byte) []*link.Signed {
		sig, err := k.SignHandshake(hash)
		if err != nil {
			return []*link.Signed{{Hash: hash, Why: err.Error()}}
		}
		return []*link.Signed{{Hash: hash, Sig: sig}}
	}
}

// agent is the agent's end of the local socket, with upkeep-connect at the other.
type agent struct {
	t    *testing.T
	conn net.Conn
	got  chan link.Msg // but what is to be signed
	asks atomic.Int32  // how often there was something to be signed
	done chan error
}

func (w *world) agent(t *testing.T, s *link.Settings) *agent {
	t.Helper()
	if s == nil {
		return w.agentWho(t, nil, nil)
	}
	return w.agentWho(t, s, signs(w.key(s.Name)))
}

// agentWho is an agent that gives these answers when it is asked to sign.
func (w *world) agentWho(t *testing.T, s *link.Settings, answers func(hash []byte) []*link.Signed) *agent {
	t.Helper()
	ours, theirs := net.Pipe()
	a := &agent{t: t, conn: ours, got: make(chan link.Msg, 16), done: make(chan error, 1)}
	c := &client{agent: theirs, log: cmp.Or(w.log, slog.New(slog.DiscardHandler))}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { a.done <- c.run(ctx) }()
	go func() {
		r := link.NewReader(ours, link.ToAgent, link.KindLease|link.KindState|link.KindSign)
		for {
			m, err := r.Read()
			if err != nil {
				close(a.got)
				return
			}
			if m.Sign != nil {
				a.asks.Add(1)
				for _, s := range answers(m.Sign.Hash) {
					link.Write(ours, link.Msg{Signed: s})
				}
				continue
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

// expectState waits for upkeep-connect to say it is connected, or why it is not.
func (a *agent) expectState(up bool, why string) {
	a.t.Helper()
	m := a.next()
	if m.State == nil || m.State.Up != up || !strings.Contains(m.State.Why, why) {
		a.t.Fatalf("got %+v %+v, and not up=%v with %q", m.State, m.Lease, up, why)
	}
}

func TestThroughTheServer(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	a, b := w.agent(t, w.settings("a.example.com")), w.agent(t, w.settings("b.example.com"))
	a.expectState(true, "")
	b.expectState(true, "")
	// The server takes the agent's report, and the stream goes on.
	a.send(link.Msg{Status: &link.Status{Lease: &link.LeaseState{Run: "patch-1", Held: true, Since: 1}}})
	l := &link.Lease{To: "b.example.com", Message: sealed.Message{Body: []byte(`{"kind":"ask"}`), Key: []byte("k"), Sig: []byte("s")}}
	a.send(link.Msg{Lease: l})
	m := b.next()
	if m.Lease == nil || m.Lease.To != l.To || string(m.Lease.Body) != string(l.Body) || string(m.Lease.Key) != "k" || string(m.Lease.Sig) != "s" {
		t.Fatalf("%+v", m)
	}
}

func TestNotConnected(t *testing.T) {
	w := newWorld(t, "a.example.com")
	other := newKey(t, keys.Server, serverName).Hash()
	for _, c := range []struct {
		name    string
		agent   string // a.example.com if empty
		change  func(s *link.Settings)
		why     string
		refused bool
		whole   bool // why is all that it says: the log has each reason once, so nothing in it may be another each time
	}{
		{name: "another server", change: func(s *link.Settings) { s.Server = "other.example.com" },
			why: "the Upkeep server at " + w.addr + ": it says that it is upkeep.example.com, with the key " + w.own.Hash().Short() + ", and this machine's list does not have that"},
		{name: "another key", change: func(s *link.Settings) { s.ServerKeys[0] = other },
			why: "the Upkeep server at " + w.addr + ": it says that it is upkeep.example.com, with the key " + w.own.Hash().Short() + ", and this machine's list does not have that. " +
				"On that machine, sudo upkeep-server key prints the right line"},
		{name: "not in the list", agent: "b.example.com", why: "the Upkeep server at " + w.addr + " closed the connection when it saw this machine's key: its list does not have it, or its log says why",
			refused: true, whole: true},
		{name: "a keepalive too short", change: func(s *link.Settings) { s.Keepalive = time.Second }, why: "the agent's settings: connection.keepalive, 1s, is not from 10s to 1h"},
		{name: "no port", change: func(s *link.Settings) { s.Address = "127.0.0.1" }, why: `the agent's settings: upkeep_server.address, "127.0.0.1", is not host:port`},
		{name: "a name that cannot be found", change: func(s *link.Settings) { s.Address = "nonexistent.invalid:8443" },
			why: "the Upkeep server at nonexistent.invalid:8443: dial tcp: lookup nonexistent.invalid"},
		{name: "nobody there", change: func(s *link.Settings) { s.Address = "127.0.0.1:1" }, why: "the Upkeep server at 127.0.0.1:1: dial tcp 127.0.0.1:1: connect: connection refused"},
		{name: "no key", change: func(s *link.Settings) { s.Certificate = nil }, why: "the agent's settings: this machine has no key that can be used"},
		{name: "no key of the server's", change: func(s *link.Settings) { s.ServerKeys = nil }, why: "the agent's settings: no key of the Upkeep server"},
		{name: "a certificate that cannot be read", change: func(s *link.Settings) { s.Certificate = []byte("x") }, why: "the certificate around this machine's key: x509: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := w.settings(cmp.Or(c.agent, "a.example.com"))
			if c.change != nil {
				c.change(s)
			}
			m := w.agent(t, s).next()
			if m.State == nil || m.State.Up || !strings.HasPrefix(m.State.Why, c.why) || c.whole && m.State.Why != c.why || m.State.Refused != c.refused {
				t.Fatalf("got %+v", m.State)
			}
		})
	}
	t.Run("the server has two keys in the list", func(t *testing.T) { // while it gets another one
		s := w.settings("a.example.com")
		s.ServerKeys = []keys.Hash{other, w.own.Hash()}
		w.agent(t, s).expectState(true, "")
	})
}

// New settings connect again at once; the same ones change nothing.
func TestNewSettings(t *testing.T) {
	w := newWorld(t, "a.example.com")
	good := w.settings("a.example.com")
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
	a := w.agent(t, w.settings("a.example.com"))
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
	if err := <-a.done; err == nil || err.Error() != "the agent's first message is not the settings" {
		t.Fatal(err)
	}
	a.done <- nil // for the cleanup

	a = w.agent(t, w.settings("a.example.com"))
	a.expectState(true, "")
	a.conn.Close()
	if err := <-a.done; err == nil || err.Error() != "the agent ended the connection, and its journal says why" {
		t.Fatal(err)
	}
	a.done <- nil
}

// hostile is a server with the real key that says whatever it likes when it ends a stream.
type hostile struct {
	upkeepv1.UnimplementedUpkeepServer
	says string
}

func (h hostile) Session(upkeepv1.Upkeep_SessionServer) error {
	return status.Error(codes.PermissionDenied, h.says)
}

// putsOut is a server that takes a stream, and then the agent's line is gone from its list.
type putsOut struct {
	upkeepv1.UnimplementedUpkeepServer
}

func (putsOut) Session(s upkeepv1.Upkeep_SessionServer) error {
	if _, err := s.Recv(); err != nil {
		return err
	}
	s.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: "test"}}})
	return status.Error(codes.Unauthenticated, "a.example.com: it is not in the list of machines")
}

// An agent that the server puts out while it is connected knows at once that its key is why.
func TestPutOutLater(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	w.grpcServer(certificate(t, w.own), putsOut{})
	a := w.agent(t, w.settings("a.example.com"))
	a.expectState(true, "")
	if m := a.next(); m.State == nil || m.State.Up || !m.State.Refused || m.State.Why != "the Upkeep server at "+w.addr+": a.example.com: it is not in the list of machines" {
		t.Fatalf("got %+v", m.State)
	}
}

// What a server says goes to the agent only as printable text, and only so much of it.
func TestServerWords(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	w.grpcServer(certificate(t, w.own), hostile{says: "\x1b[31mevil\n" + strings.Repeat("x", 200<<10)})
	m := w.agent(t, w.settings("a.example.com")).next()
	if m.State == nil || m.State.Up || !strings.HasPrefix(m.State.Why, "the Upkeep server at "+w.addr+": ?[31mevil?xxx") ||
		!strings.HasSuffix(m.State.Why, "xxx...") || len(m.State.Why) > 400 {
		t.Fatalf("%.200q", m.State.Why)
	}
}

// Settings that cannot be used are said, and nothing is tried until new ones come.
func TestBadSettingsWait(t *testing.T) {
	w := newWorld(t, "a.example.com")
	good := w.settings("a.example.com")
	bad := *good
	bad.ReconnectMin, bad.ReconnectMax = 10*time.Second, 5*time.Second
	a := w.agent(t, &bad)
	a.expectState(false, "the agent's settings: connection.reconnect_min, 10s, is longer than connection.reconnect_max, 5s")
	zero := *good
	zero.ReconnectMin, zero.ReconnectMax = 0, 0
	a.send(link.Msg{Settings: &zero})
	a.expectState(false, "the agent's settings: connection.reconnect_min, 0s, is not from 1s to 1h")
	select {
	case m := <-a.got:
		t.Fatalf("it tried again: %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
	a.send(link.Msg{Settings: good})
	a.expectState(true, "")
}

func TestFromServer(t *testing.T) {
	l := &upkeepv1.LeaseMsg{To: "a.example.com", Body: []byte("b"), Key: []byte("k"), Sig: []byte("s")}
	if m := fromServer("a.example.com", l); m == nil || m.To != l.To || string(m.Body) != "b" || string(m.Key) != "k" || string(m.Sig) != "s" {
		t.Fatalf("%+v", m)
	}
	if m := fromServer("b.example.com", l); m != nil {
		t.Fatal("passed on a message for another agent")
	}
	l.Sig = make([]byte, sealed.SigSize+1)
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
	s := &link.Settings{Address: "upkeep01.example.com:8443"}
	for _, c := range []struct {
		err  error
		says string
	}{
		{io.EOF, " ended the stream"},
		{status.Error(codes.Unavailable, "error reading from server: EOF"), " closed the connection"},
		{status.Error(codes.Unavailable, "error reading from server: read tcp 127.0.0.1:57348->127.0.0.1:35561: read: connection reset by peer"),
			" closed the connection"},
		{status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: context deadline exceeded"`),
			" took the connection, and did not answer in time"},
		{status.Error(codes.Unavailable, `connection error: desc = "keepalive ping failed to receive ACK within timeout"`),
			" stopped answering, and the connection is lost"},
		{status.Error(codes.DeadlineExceeded, "context deadline exceeded"), " did not answer in time"},
		{status.Error(codes.PermissionDenied, "a.example.com is not in the Upkeep server's list of machines"),
			": a.example.com is not in the Upkeep server's list of machines"},
	} {
		if got := said(s, c.err).Error(); got != "the Upkeep server at upkeep01.example.com:8443"+c.says {
			t.Errorf("%v: %q", c.err, got)
		}
	}
}

// recorder is a server with the real key that welcomes each agent, says whether it takes a status, and passes on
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
	return w.grpcServer(certificate(w.t, w.own), r)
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
	blocked := &link.Status{Blocked: []link.Blocked{{Run: "patch-14", Step: "post-check", Why: "exit code 1", Since: 1, Then: "look at it"}},
		Lease: &link.LeaseState{Run: "patch-14", Held: true, Since: 2, Checks: link.ChecksCut}}
	a := w.agent(t, w.settings("a.example.com"))
	a.send(link.Msg{Status: blocked}) // before the stream is up: kept for after the Welcome
	a.expectState(true, "")
	st := r.next(t).GetStatus()
	if st == nil || len(st.GetBlocked()) != 1 || st.GetBlocked()[0].GetRun() != "patch-14" || st.GetBlocked()[0].GetWhy() != "exit code 1" || st.GetBlocked()[0].GetStep() != "post-check" || st.GetBlocked()[0].GetThen() != "look at it" ||
		!st.GetLease().GetHeld() || st.GetLease().GetSinceMs() != 2 || st.GetLease().GetChecks() != "cut off" {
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

// A server that does not say that it takes a status gets none, which would end its stream.
func TestStatusNotTaken(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	r := recorder{got: make(chan *upkeepv1.AgentMsg, 16)}
	w.serve(r)
	a := w.agent(t, w.settings("a.example.com"))
	a.send(link.Msg{Status: &link.Status{Rebooting: 1}})
	a.expectState(true, "")
	a.send(link.Msg{Status: &link.Status{Rebooting: 2}})
	a.send(link.Msg{Lease: &link.Lease{To: "b.example.com", Message: sealed.Message{Body: []byte("x")}}})
	if m := r.next(t); m.GetLease() == nil {
		t.Fatalf("got %v before the lease message", m)
	}
}

// What the server sends and the agent does not take is a few lines a minute in the log, and then a number.
func TestLogOfOddMessages(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.stop()
	out := &lockedLog{}
	w.log = slog.New(slog.NewTextHandler(out, nil))
	r := recorder{odd: 100, takes: true, got: make(chan *upkeepv1.AgentMsg, 16)}
	stop := w.serve(r)
	a := w.agent(t, w.settings("a.example.com"))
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
	if !strings.Contains(l, "more messages that the agent does not take, before the stream ended; dropped") {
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

// All that the agent says of its config gets to the server.
func TestConfigToServer(t *testing.T) {
	var fill func(v reflect.Value)
	fill = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Struct:
			for _, f := range v.Fields() {
				fill(f)
			}
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			fill(v.Index(0))
		case reflect.String:
			v.SetString(strings.Repeat("ab", 32)) // which a hash can be too
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Int, reflect.Int64:
			v.SetInt(int64(time.Hour))
		default:
			t.Fatalf("a field of kind %s", v.Kind())
		}
	}
	var c link.AgentConfig
	fill(reflect.ValueOf(&c).Elem())
	var all func(m protoreflect.Message)
	all = func(m protoreflect.Message) {
		for i := range m.Descriptor().Fields().Len() {
			f := m.Descriptor().Fields().Get(i)
			if !m.Has(f) {
				t.Errorf("%s is not sent", f.FullName())
			} else if f.IsList() && f.Message() != nil {
				all(m.Get(f).List().Get(0).Message())
			}
		}
	}
	all(config(&c).ProtoReflect())
}
