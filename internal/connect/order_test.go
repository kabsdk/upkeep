package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/link"
)

// says is a server that says these messages after the Hello, and then waits.
type says struct {
	upkeepv1.UnimplementedUpkeepServer
	all []*upkeepv1.ServerMsg
}

func (x says) Session(s upkeepv1.Upkeep_SessionServer) error {
	if _, err := s.Recv(); err != nil {
		return err
	}
	for _, m := range x.all {
		if err := s.Send(m); err != nil {
			return err
		}
	}
	<-s.Context().Done()
	return nil
}

// serveSays runs such a server in the place of the world's, and gives its certificate.
func (w *world) serveSays(all ...*upkeepv1.ServerMsg) *x509.Certificate {
	w.t.Helper()
	w.stop()
	key := identitytest.Key()
	cert := w.ca.Issue(serverName, &key.PublicKey, identitytest.ForServer)
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}})))
	upkeepv1.RegisterUpkeepServer(g, says{all: all})
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		w.t.Fatal(err)
	}
	go g.Serve(l)
	w.t.Cleanup(g.Stop)
	return cert
}

func welcome() *upkeepv1.ServerMsg {
	return &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: "test"}}}
}

func request(reason string) *upkeepv1.ServerMsg {
	return &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Request{Request: &upkeepv1.JobRequest{Seq: 1, Job: "patch", BootId: "b1", RequestedBy: "kabs", Reason: reason}}}
}

// raw is the agent's end of the socket that takes everything the server may say, unlike world.agent's.
func (w *world) raw(t *testing.T, s *link.Settings, now func() time.Time) *link.Reader {
	t.Helper()
	ours, theirs := net.Pipe()
	c := &client{agent: theirs, log: slog.New(slog.DiscardHandler), now: now, look: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := link.Write(ours, link.Msg{Settings: s}); err != nil {
		t.Fatal(err)
	}
	ours.SetReadDeadline(time.Now().Add(45 * time.Second))
	return link.NewReader(ours, link.ToAgent, link.KindLease|link.KindState|link.KindRequest|link.KindAbort|link.KindAck)
}

func fixed() time.Time { return identitytest.Now }

// What the server says before the Welcome, twice, of no kind, or too long doesn't reach the agent.
func TestServerOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		all  []*upkeepv1.ServerMsg
		ups  int // how often it is connected before that
		why  string
	}{
		{"a request before the Welcome", []*upkeepv1.ServerMsg{request("")}, 0, "doesn't say welcome"},
		{"a second Welcome", []*upkeepv1.ServerMsg{welcome(), welcome()}, 1, "sent a message that upkeep-connect doesn't know"},
		{"a message of no kind", []*upkeepv1.ServerMsg{welcome(), {}}, 1, "sent a message that upkeep-connect doesn't know"},
		{"a message longer than any", []*upkeepv1.ServerMsg{welcome(), request(strings.Repeat("a", maxMessage))}, 1, "larger than max"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a.example.com")
			s := w.settings("a.example.com", false)
			w.serveSays(c.all...)
			r := w.raw(t, s, fixed)
			for range c.ups {
				if m, err := r.Read(); err != nil || m.State == nil || !m.State.Up {
					t.Fatalf("got %+v, %v", m, err)
				}
			}
			if m, err := r.Read(); err != nil || m.State == nil || m.State.Up || !strings.Contains(m.State.Why, c.why) {
				t.Fatalf("got %+v, %v; want %q", m.State, err, c.why)
			}
		})
	}
	t.Run("a request that is too long is dropped, and the next one passed on", func(t *testing.T) {
		w := newWorld(t, "a.example.com")
		s := w.settings("a.example.com", false)
		w.serveSays(welcome(), request(strings.Repeat("a", link.MaxReason+1)), request("a test"))
		r := w.raw(t, s, fixed)
		r.Read() // connected
		if m, err := r.Read(); err != nil || m.Request == nil || m.Request.Reason != "a test" {
			t.Fatalf("got %+v, %v", m, err)
		}
	})
}
