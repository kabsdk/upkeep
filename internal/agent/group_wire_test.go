package agent

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/connect"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	upkeepserver "github.com/kabsdk/upkeep/internal/server"
)

// upkeepServer starts a real Upkeep server for these agents, on the loopback. It says where it is.
func upkeepServer(t *testing.T, ca *identitytest.CA, agents ...string) string {
	t.Helper()
	addr, _, _ := upkeepServerToo(t, ca, nil, nil, agents...)
	return addr
}

// upkeepServerToo is upkeepServer, which keeps the runs' messages in st if that isn't nil, has a people port if people
// isn't nil, and gives the server and the people port's address too.
func upkeepServerToo(t *testing.T, ca *identitytest.CA, st upkeepserver.Store, people *upkeepserver.People, agents ...string) (string, *upkeepserver.Server, string) {
	t.Helper()
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	key := identitytest.Key()
	for name, data := range map[string][]byte{
		"s.pem":   identitytest.PEM(ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForServer)),
		"s.key":   identitytest.KeyPEM(key),
		"ca.pem":  identitytest.PEM(ca.Cert),
		"crl.pem": ca.Revoke(),
	} {
		if err := os.WriteFile(p(name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &upkeepserver.Config{Version: 1, Name: "upkeep.example.com", Agents: agents,
		TLS: upkeepserver.TLS{Cert: p("s.pem"), Key: p("s.key"), CA: p("ca.pem"), CRL: p("crl.pem")}, People: people}
	files := agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir, Now: func() time.Time { return identitytest.Now }}
	s, err := upkeepserver.New(cfg, files, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if st != nil {
		s.UseStore(st)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Serve(ctx, l)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	if people == nil {
		return l.Addr().String(), s, ""
	}
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.ServePeople(ctx, pl)
	return l.Addr().String(), s, pl.Addr().String()
}

// onTheWire is a member of a group as the agent has it: its lease, its wire, and its upkeep-connect.
type onTheWire struct {
	*wired
	member *lease.Member
	stop   func() // upkeep-connect
}

func joinOnTheWire(t *testing.T, m *member, server string, group lease.Group) *onTheWire {
	t.Helper()
	w := newWired(t, m, server)
	lm, err := lease.Join(filepath.Join(t.TempDir(), "lease.json"), m.name, "boot-"+m.name, group, w.wire,
		slog.New(slog.DiscardHandler), func(lease.Lease) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go lm.Run(ctx)
	w.to(lm)
	o := &onTheWire{wired: w, member: lm}
	o.start(t)
	return o
}

// start starts its upkeep-connect, as systemd would.
func (o *onTheWire) start(t *testing.T) {
	conn, err := net.Dial("unix", o.path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		connect.Run(ctx, conn, slog.New(slog.DiscardHandler), func() time.Time { return identitytest.Now })
		close(done)
	}()
	o.stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(o.stop)
}

func (o *onTheWire) held(t *testing.T) {
	t.Helper()
	eventually(t, o.wire.me+" has the lease", func() bool { v := o.member.View(); return v.Mine != nil && v.Held })
}

// Two members take turns with the lease through upkeep-connect, the Upkeep server and upkeep-connect again, and one waits
// for the other while that is cut off.
func TestGroupOnTheWire(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	ma, mb := newMember(t, ca, "a.example.com"), newMember(t, ca, "b.example.com")
	addr := upkeepServer(t, ca, ma.name, mb.name)
	group := lease.Group{Members: []string{ma.name, mb.name}, Block: "block"}
	a, b := joinOnTheWire(t, ma, addr, group), joinOnTheWire(t, mb, addr, group)
	for _, o := range []*onTheWire{a, b} {
		eventually(t, o.wire.me+" connected", func() bool { return o.Down() == "" })
	}

	run := runner.RunID{Job: "patch", Number: 1}
	if err := a.member.Want(run, "root"); err != nil {
		t.Fatal(err)
	}
	a.held(t)
	if err := b.member.Want(run, "root"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b is refused while a has it", func() bool { v := b.member.View(); return v.Refused != "" || v.Waits != "" })
	if v := b.member.View(); v.Held {
		t.Fatal("both have the lease")
	}
	if err := a.member.Over(func(lease.Lease) bool { return true }); err != nil {
		t.Fatal(err)
	}
	b.held(t)
	if err := b.member.Over(func(lease.Lease) bool { return true }); err != nil {
		t.Fatal(err)
	}

	// b is cut off: a asks, and waits until b is back.
	b.stop()
	eventually(t, "b knows that it is cut off", func() bool { return b.Down() != "" })
	if err := a.member.Want(runner.RunID{Job: "patch", Number: 2}, "root"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if a.member.View().Held {
		t.Fatal("a has the lease without b's yes")
	}
	b.start(t)
	a.held(t) // when a asks again
}
