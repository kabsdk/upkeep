package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/connect"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	upkeepserver "github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

// upkeepServer starts a real Upkeep server for these agents, on the loopback. It says where it is.
func upkeepServer(t *testing.T, k *known) string {
	t.Helper()
	addr, _, _ := upkeepServerToo(t, k, nil, nil)
	return addr
}

// upkeepServerToo is upkeepServer, which keeps the runs' messages in st if that is not nil, has a people port if people
// is not nil, and gives the server and the people port's address too.
func upkeepServerToo(t *testing.T, k *known, st upkeepserver.Store, people *upkeepserver.People) (string, *upkeepserver.Server, string) {
	t.Helper()
	dir := t.TempDir()
	key, err := k.server.File()
	if err != nil {
		t.Fatal(err)
	}
	var list strings.Builder
	for _, m := range k.all {
		fmt.Fprintln(&list, m.key.Line())
	}
	for name, data := range map[string]string{"server.key": string(key), "machines": list.String()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := setup.Machine{Program: "upkeep-server", Kind: keys.Server, Files: agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir},
		ServerKey: filepath.Join(dir, "server.key"), List: filepath.Join(dir, "machines"), ServerUser: uint32(os.Getuid())}
	s, err := upkeepserver.New(&upkeepserver.Config{Version: 1, Name: "upkeep.example.com", People: people}, m, time.Now, slog.New(slog.DiscardHandler))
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

func joinOnTheWire(t *testing.T, m *member, server string) *onTheWire {
	t.Helper()
	w := newWired(t, m, server)
	lm := m.joins(t, m.identity(t), w.wire)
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
		connect.Run(ctx, conn, slog.New(slog.DiscardHandler))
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
	k := newKnown(t)
	ma, mb := newMember(t, k, "a.example.com"), newMember(t, k, "b.example.com")
	addr := upkeepServer(t, k)
	a, b := joinOnTheWire(t, ma, addr), joinOnTheWire(t, mb, addr)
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

// peopleOf is a client of the people port that knows the server by its key, as upkeepctl does.
func peopleOf(k *known) *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if name, key, err := keys.Shown(cs); err != nil || name != k.server.Name || key != k.server.Hash() {
			return fmt.Errorf("another server: %s, %v", name, err)
		}
		return nil
	}}}}
}
