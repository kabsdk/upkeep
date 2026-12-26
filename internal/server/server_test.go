package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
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
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/setup"
)

const serverName = "upkeep.example.com"

// world is a server on a port of the loopback, and agents that connect to it as upkeep-connect would.
type world struct {
	store Store // what the server is to keep things in, if not in memory
	t     *testing.T
	own   *keys.Key            // the server's
	keys  map[string]*keys.Key // the agents', by name
	dir   string
	cfg   *Config
	srv   *Server
	addr  string
	logs  *logs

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
	w := &world{t: t, dir: t.TempDir(), logs: &logs{}, now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), keys: map[string]*keys.Key{}}
	w.cfg = &Config{Version: 1, Name: serverName, Listen: "127.0.0.1:0"}
	w.own = newKey(t, keys.Server, serverName)
	data, err := w.own.File()
	if err != nil {
		t.Fatal(err)
	}
	w.write("server.key", data)
	w.lists(agents...)
	return w
}

func newKey(t *testing.T, kind keys.Kind, name string) *keys.Key {
	t.Helper()
	k, err := keys.New(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// key is an agent's.
func (w *world) key(name string) *keys.Key {
	w.t.Helper()
	if w.keys[name] == nil {
		w.keys[name] = newKey(w.t, keys.Agent, name)
	}
	return w.keys[name]
}

// lists writes a list of machines with these agents and their keys, or with lines as they are.
func (w *world) lists(agents ...string) {
	w.t.Helper()
	var b strings.Builder
	for _, a := range agents {
		if !strings.Contains(a, " ") {
			a = w.key(a).Line()
		}
		fmt.Fprintln(&b, a)
	}
	w.write("machines", []byte(b.String()))
}

// machine is the server's machine in the world's directory.
func (w *world) machine() setup.Machine {
	return setup.Machine{Program: "upkeep-server", Kind: keys.Server, Config: w.path("server.yaml"), Files: w.files(), ServerKey: w.path("server.key"),
		List: w.path("machines"), ServerUser: uint32(os.Getuid())}
}

// listed has a server that no world made go by a list with these agents.
func listed(s *Server, agents ...string) *Server {
	var b strings.Builder
	for _, a := range agents {
		fmt.Fprintf(&b, "agent %s %s\n", a, keys.Hash(sha256.Sum256([]byte(a))))
	}
	s.list.Store(newRoster([]byte(b.String())))
	return s
}

// begins has a server that is not started know what nobody has decided yet, and note the keys in its list.
func (w *world) begins() {
	w.srv.held, w.srv.pairs = map[string]Held{}, map[string][]Pair{}
	w.srv.takePairs(w.srv.list.Load())
}

func (w *world) path(name string) string { return filepath.Join(w.dir, name) }

// files checks the world's files as the server checks its own: they are the test's user's, and so is the key.
func (w *world) files() agentconfig.Files {
	return agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: w.dir}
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
	srv, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		w.t.Fatal(err)
	}
	srv.every, srv.settle = time.Hour, 10*time.Millisecond // the tests call lookAtList and report themselves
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
	deadline := time.Now().Add(10 * time.Second)
	for up := false; !up; time.Sleep(time.Millisecond) { // it has noted who is in its first list
		if time.Now().After(deadline) {
			w.t.Fatal("the Upkeep server does not start")
		}
		srv.listing.Lock()
		srv.mu.Lock()
		up = srv.pairs != nil
		srv.mu.Unlock()
		srv.listing.Unlock()
	}
}

// dial opens a stream with a key, or none if it is nil, on a connection of its own.
func (w *world) dial(k *keys.Key) (upkeepv1.Upkeep_SessionClient, error) {
	w.t.Helper()
	return w.stream(w.conn(k))
}

// stream opens a stream on a connection.
func (w *world) stream(conn *grpc.ClientConn) (upkeepv1.Upkeep_SessionClient, error) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	w.t.Cleanup(cancel)
	return upkeepv1.NewUpkeepClient(conn).Session(ctx)
}

// conn is a connection with a key, or none if it is nil. It checks the server's key as upkeep-connect does.
func (w *world) conn(k *keys.Key) *grpc.ClientConn {
	w.t.Helper()
	var own []tls.Certificate
	if k != nil {
		c, err := k.Certificate()
		if err != nil {
			w.t.Fatal(err)
		}
		own = append(own, c)
	}
	return w.connWith(own)
}

func (w *world) connWith(own []tls.Certificate, more ...grpc.DialOption) *grpc.ClientConn {
	w.t.Helper()
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: own, // as the agent does it: by VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if name, key, err := keys.Shown(cs); err != nil || name != serverName || key != w.own.Hash() {
				return fmt.Errorf("another server: %s, %v", name, err)
			}
			return nil
		}}
	conn, err := grpc.NewClient("passthrough:///"+w.addr, append(more, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))...)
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
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Lease{Lease: &upkeepv1.LeaseMsg{To: to, Body: []byte(body), Key: []byte("key"), Sig: []byte("sig")}}}
}

// connect connects an agent, and waits for the Welcome.
func (w *world) connect(name string, key ...*keys.Key) upkeepv1.Upkeep_SessionClient {
	w.t.Helper()
	if len(key) == 0 {
		key = append(key, w.key(name))
	}
	return w.welcome(name, w.conn(key[0]))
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
		w.t.Fatalf("%s is not welcome: %v", name, err)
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
		if now := w.session(name); now != nil && now != was && w.srv.wasHere(name) {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the server has not taken the stream of %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ended says how a stream ended, or fails if it has not.
func ended(t *testing.T, s upkeepv1.Upkeep_SessionClient, err error) *status.Status {
	t.Helper()
	if err == io.EOF { // from Send: it had ended already, and Recv says why
		err = nil
	}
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
			t.Fatalf("the log does not say %q:\n%s", says, l)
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
	s := listed(&Server{now: func() time.Time { return time.Unix(1797508800, 0) }, names: map[string]*name{},
		sessions: map[string]*session{}}, "a.example.com", "b.example.com")
	a := &session{name: "a.example.com", ctx: t.Context()}
	long := leaseTo("b.example.com", "").GetLease()
	long.Body = make([]byte, 65<<10)
	for _, c := range []struct {
		m   *upkeepv1.LeaseMsg
		why string
	}{
		{leaseTo("b.example.com", "not connected").GetLease(), ""},
		{leaseTo("d.example.com", "").GetLease(), `it is for "d.example.com", which is not in the list of machines`},
		{leaseTo("d\x1b[31m.example.com", "").GetLease(), `it is for "d?[31m.example.com", which is not in the list of machines`},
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

// An agent's messages are counted under its name, and not under its stream: a new stream does not bring new tokens.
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
	now := time.Unix(1797508800, 0)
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

// A newer stream on the same connection takes the older one's place.
func TestNewerStream(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	conn := w.conn(w.key("a.example.com"))
	old := w.welcome("a.example.com", conn)
	b := w.connect("b.example.com")
	newer := w.welcome("a.example.com", conn)
	expectEnd(t, old, nil, codes.Unavailable, "a newer stream of a.example.com, from 127.0.0.1:")
	m := leaseTo("a.example.com", "to the newer")
	send(t, b, m)
	expectLease(t, newer, m)
}

// The feed says that an agent went in words of its own, and not in the program's, such as "context canceled".
func TestWent(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	conn := w.conn(w.key("a.example.com"))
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
	t.Error("the feed does not say that it went")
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
		{"a lease", leaseTo("b.example.com", "x"), codes.InvalidArgument, "the first message is not a Hello"},
		{"for another", hello("b.example.com"), codes.PermissionDenied, `the Hello is from "b.example.com", and the key a.example.com's`},
		{"empty", &upkeepv1.AgentMsg{}, codes.InvalidArgument, "the first message is not a Hello"},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := w.conn(w.key("a.example.com"))
			defer conn.Close()
			s, err := w.stream(conn)
			if err == nil && c.first != nil {
				err = s.Send(c.first)
			}
			expectEnd(t, s, err, c.code, c.says)
		})
	}
	t.Run("twice", func(t *testing.T) {
		s := w.connect("a.example.com")
		expectEnd(t, s, s.Send(hello("a.example.com")), codes.InvalidArgument, "a message of a kind that the Upkeep server does not take")
	})
}

// A queue that is full, as when an agent does not read: what comes for it is dropped, and its sender goes on.
func TestFullQueue(t *testing.T) {
	l := &logs{}
	s := listed(&Server{log: slog.New(slog.NewTextHandler(l, nil)), now: func() time.Time { return time.Unix(1797508800, 0) },
		sessions: map[string]*session{}, names: map[string]*name{}}, "a.example.com", "b.example.com")
	b := &session{name: "b.example.com", out: make(chan *upkeepv1.ServerMsg, queue)}
	s.sessions[b.name] = b
	a := &session{name: "a.example.com", ctx: t.Context()}
	for range queue + 1 {
		s.relay(a, leaseTo("b.example.com", "x").GetLease())
	}
	if n := s.names[a.name]; len(b.out) != queue || n.dropped != 1 {
		t.Fatalf("%d in the queue, %d dropped", len(b.out), n.dropped)
	}
	s.report()
	if !strings.Contains(l.String(), `msg="dropped 1 lease message from a.example.com; the last because b.example.com does not take its messages fast enough"`) {
		t.Fatal(l)
	}
}

// The first refusals of each minute are in the log, one by one, with where they came from. The rest are counted.
func TestRefuse(t *testing.T) {
	w := newWorld(t)
	s, err := New(w.cfg, w.machine(), w.clock, testLog(w))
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
		!strings.Contains(got, `msg="refused 2 more connections, which are not in the log one by one" count=2`) {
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
// After the Welcome, a stuck one takes nothing more, as an agent that does not read.
type fake struct {
	grpc.ServerStream
	ctx   context.Context
	in    chan *upkeepv1.AgentMsg
	sent  chan *upkeepv1.ServerMsg
	stuck bool
	held  chan struct{} // when a stuck one holds a message in Send
	n     int
}

// remote is a connection of which only the other end's address is known.
type remote struct {
	net.Conn
	at string
}

func (r remote) RemoteAddr() net.Addr { a, _ := net.ResolveTCPAddr("tcp", r.at); return a }
func (r remote) Close() error         { return nil }

// open is a stream of an agent's that no agent is at the other end of.
func (w *world) open(name string) *session {
	w.t.Helper()
	conn, err := w.srv.begin(remote{at: "192.0.2.1:1"}, time.Now(), name, w.key(name).Hash())
	if err != nil {
		w.t.Fatal(err)
	}
	return w.srv.open(w.t.Context(), conn, &upkeepv1.Hello{})
}

func (w *world) fake(name string, stuck bool) (*fake, context.CancelFunc) {
	conn, err := w.srv.begin(remote{at: "192.0.2.1:4000"}, time.Now(), name, w.key(name).Hash())
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(peer.NewContext(context.Background(), &peer.Peer{
		Addr:     &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 4000},
		AuthInfo: conn,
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
		t.Fatal("the server does not read")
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

// An agent that does not read holds up only what is sent to it: what it sends is passed on, and its stream ends when it
// is cut.
func TestStuckAgent(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	s, err := New(w.cfg, w.machine(), w.clock, testLog(w))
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
			t.Fatalf("%s is not welcome", f.name)
		}
		w.opened(f.name, nil)
	}
	a.give(t, leaseTo("b.example.com", "0"))
	select { // one in Send
	case <-b.held:
	case <-time.After(5 * time.Second):
		t.Fatal("the server does not send to b")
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
		t.Fatal("the stream of b did not end")
	}
	w.expectLog(`msg="b.example.com's stream ended: `)
}

// Headers longer than an agent needs are refused.
func TestBigHeaders(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	conn := w.conn(w.key("a.example.com"))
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
