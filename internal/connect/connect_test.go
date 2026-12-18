package connect

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/server"
)

const serverName = "upkeep.example.com"

// world is a real Upkeep server on the loopback, with its CA, and agents' ends of the local socket.
type world struct {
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
	s, err := server.New(w.cfg, slog.New(slog.DiscardHandler), func() time.Time { return identitytest.Now })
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
	c := &client{agent: theirs, log: slog.New(slog.DiscardHandler), now: func() time.Time { return identitytest.Now }}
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
			`: its certificate: it is for ["upkeep.example.com"], and not for "other.example.com" alone`},
		{"another CA", func(s *link.Settings) { // the agent's own certificate is good, and the server's isn't
			key := identitytest.Key()
			s.Cert = string(identitytest.PEM(other.Issue("a.example.com", &key.PublicKey, identitytest.ForClient)))
			s.Key, s.CA, s.CRL = string(identitytest.KeyPEM(key)), string(identitytest.PEM(other.Cert)), string(other.Revoke())
		}, ": its certificate: the CA didn't sign it"},
		{"not in the list", func(s *link.Settings) {}, "b.example.com isn't in the Upkeep server's list of agents"},
		{"a keepalive too short", func(s *link.Settings) { s.Keepalive = time.Second }, "the agent's settings: a keepalive of 1s"},
		{"no port", func(s *link.Settings) { s.Address = "127.0.0.1" }, `the Upkeep server's address "127.0.0.1" isn't host:port`},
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
	a.expectState(false, "the Upkeep server at "+w.addr)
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
	if err := <-a.done; err == nil || err.Error() != "the agent ended the connection" {
		t.Fatal(err)
	}
	a.done <- nil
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
	for attempt, want := range []time.Duration{1, 2, 4, 8, 10, 10, 10} {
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
