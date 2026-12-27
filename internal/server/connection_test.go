package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	"github.com/kabsdk/upkeep/internal/keys"
)

// raw is a connection after its handshake, as the client sees it, with nothing said on it.
func (w *world) raw(cfg *tls.Config, k *keys.Key) (*tls.Conn, error) {
	w.t.Helper()
	cfg.InsecureSkipVerify, cfg.NextProtos = true, []string{"h2"}
	if k != nil {
		cfg.Certificates = []tls.Certificate{must(k.Certificate())}
	}
	c, err := tls.Dial("tcp", w.addr, cfg)
	if err == nil {
		w.t.Cleanup(func() { c.Close() })
	}
	return c, err
}

// closed waits until the server has closed a connection.
func closed(t *testing.T, c *tls.Conn, what string) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, c); err != nil && strings.Contains(err.Error(), "timeout") {
		t.Errorf("%s: the server did not close the connection", what)
	}
}

// An agent is whoever has the key that the list has for its name. Nobody else gets a stream, and the log says who asked and why not.
func TestWhoIsLetIn(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.lists("a.example.com", "b.example.com", "agent c.example.com none", "agent d.example.com sha256//cut")
	w.start()
	first := w.connect("a.example.com")
	another := newKey(t, keys.Agent, "a.example.com")
	old := func(names ...string) []tls.Certificate { // as an agent of version 0.1 has it
		key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
		c := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotAfter: time.Now().Add(time.Hour)}
		return []tls.Certificate{{Certificate: [][]byte{must(x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key))}, PrivateKey: key}}
	}
	forTwo := must(w.key("a.example.com").Certificate())
	forTwo.Certificate = append(slices.Clone(forTwo.Certificate), must(w.key("b.example.com").Certificate()).Certificate...)
	copied := must(w.key("a.example.com").Certificate()) // everybody may see it, as it is not secret
	copied.PrivateKey = another.Main
	for _, c := range []struct {
		name string
		own  []tls.Certificate
		says string
	}{
		{"another key for that name", []tls.Certificate{must(another.Certificate())}, "it says that it is a.example.com, and the list of machines has another key for it"},
		{"the key of another", []tls.Certificate{must((&keys.Key{Kind: keys.Agent, Name: "a.example.com", Main: w.key("b.example.com").Main}).Certificate())},
			"it says that it is a.example.com, and the list of machines has another key for it"},
		{"the server's key", []tls.Certificate{must((&keys.Key{Kind: keys.Agent, Name: "a.example.com", Main: w.own.Main}).Certificate())}, "has another key for it"},
		{"not in the list", []tls.Certificate{must(newKey(t, keys.Agent, "e.example.com").Certificate())}, "it says that it is e.example.com, and it is not in the list of machines"},
		{"none", []tls.Certificate{must(newKey(t, keys.Agent, "c.example.com").Certificate())}, "the list of machines has no key (none) for it"},
		{"a line that does not count", []tls.Certificate{must(newKey(t, keys.Agent, "d.example.com").Certificate())}, "its line in the list of machines does not count: line 4: "},
		{"no key", nil, "it shows 0 certificates, and Upkeep's programs show one"},
		{"two keys", []tls.Certificate{forTwo}, "it shows 2 certificates"},
		{"a certificate of version 0.1", old("a.example.com"), "it shows a key of another kind (ECDSA) than Upkeep's programs have"},
		{"a copy of its certificate", []tls.Certificate{copied}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := w.connWith(c.own)
			defer conn.Close() // or it tries again, and the log says it too
			s, err := w.stream(conn)
			if err == nil {
				err = s.Send(hello("a.example.com"))
			}
			if st := ended(t, s, err); st.Code() != codes.Unavailable {
				t.Fatalf("the stream ended with %v %q, and not as a refused connection", st.Code(), st.Message())
			}
			w.expectLog(c.says)
		})
	}
	// None of them took the place of the agent that is connected.
	b := w.connect("b.example.com")
	send(t, b, leaseTo("a.example.com", "still there"))
	expectLease(t, first, leaseTo("a.example.com", "still there"))
}

// A newer connection of an agent takes the older one's place, and all of the older one ends, also one on which nothing was said yet.
func TestNewerConnection(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	silent, err := w.raw(&tls.Config{}, w.key("a.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	dialled := false
	conn := w.connWith([]tls.Certificate{must(w.key("a.example.com").Certificate())}, grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		if dialled { // or it comes back as a newer one
			return nil, errors.New("no more")
		}
		dialled = true
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}))
	old := w.welcome("a.example.com", conn)
	closed(t, silent, "one that said nothing")
	b := w.connect("b.example.com")
	w.srv.mu.Lock()
	was := w.srv.conns["a.example.com"]
	w.srv.mu.Unlock()
	newer := w.connect("a.example.com")
	was.end(errors.New("too late")) // as when the list had put it out, and it was slow to end
	expectEnd(t, old, nil, codes.Unavailable, "a newer connection took its place: a.example.com's, from 127.0.0.1:")
	w.expectLog("a newer connection of a.example.com, from 127.0.0.1:")
	another, err := w.stream(conn) // on the older one, which has its last word
	if err == nil {
		err = another.Send(hello("a.example.com"))
	}
	if st := ended(t, another, err); st.Code() != codes.Unavailable {
		t.Errorf("another stream on the older one: %v %q", st.Code(), st.Message())
	}
	m := leaseTo("a.example.com", "to the newer")
	send(t, b, m)
	expectLease(t, newer, m)
	es, err := w.srv.store.Entries(t.Context(), EntryQuery{Agent: "a.example.com", Kinds: []string{actConnection}, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es { // it was never away
		if strings.HasPrefix(e.Text, "disconnected") || strings.HasPrefix(e.Text, "reconnected") {
			t.Errorf("the feed has %q", e.Text)
		}
	}
}

// Whoever has a key that was put out is out, with the connection that they have too.
func TestPutOut(t *testing.T) {
	for _, c := range []struct {
		name string
		out  func(w *world)
		says string
	}{
		{"its line is gone", func(w *world) { w.lists("b.example.com") }, "a.example.com: it is not in the list of machines"},
		{"it has none", func(w *world) { w.lists("agent a.example.com none", "b.example.com") }, "a.example.com: the list of machines has no key (none) for it"},
		{"it has another key", func(w *world) { w.keys["a.example.com"] = nil; w.lists("a.example.com", "b.example.com") }, "a.example.com: the list of machines has another key for it"},
		{"it has two lines", func(w *world) { w.lists("a.example.com", "a.example.com", "b.example.com") }, "a.example.com: its line in the list of machines does not count: line 1: a.example.com has 2 lines"},
		{"it is quarantined", func(w *world) {
			w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "kabs", Reason: "stolen"}; return nil })
		}, "quarantined"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a.example.com", "b.example.com")
			w.start()
			key := w.key("a.example.com")
			conn := w.conn(key)
			a, b := w.welcome("a.example.com", conn), w.connect("b.example.com")
			c.out(w)
			w.srv.lookAtList()
			if err := w.srv.lookAtList(); err != nil {
				t.Fatal(err)
			}
			a.Send(leaseTo("b.example.com", "from whoever has the old key"))
			code := codes.Unauthenticated // so that upkeep-agent status there has the command that lets it in
			if c.says == "quarantined" {
				code = codes.Unavailable
			}
			expectEnd(t, a, nil, code, c.says)
			s, err := w.stream(conn)
			if err == nil {
				err = s.Send(hello("a.example.com"))
			}
			if st := ended(t, s, err); st.Code() != codes.Unavailable && st.Code() != code && st.Code() != codes.PermissionDenied {
				t.Errorf("another stream: %v %q", st.Code(), st.Message())
			}
			conn.Close()
			silent, err := w.raw(&tls.Config{}, key)
			if err == nil && c.name != "it is quarantined" { // that one may ask, and is told
				closed(t, silent, "another connection")
			}
			w.srv.mu.Lock()
			dropped := w.srv.nameOf("b.example.com").dropped
			w.srv.mu.Unlock()
			if dropped != 0 {
				t.Error("b dropped messages")
			}
			send(t, b, leaseTo("b.example.com", "x")) // and b is still there
			w.dropped("b.example.com", 1)
			if strings.Contains(w.logs.String(), "b.example.com's stream ended") {
				t.Error("b was put out too")
			}
			for deadline := time.Now().Add(5 * time.Second); c.name == "its line is gone"; time.Sleep(20 * time.Millisecond) {
				w.srv.report()
				w.srv.mu.Lock()
				_, a := w.srv.names["a.example.com"]
				_, b := w.srv.names["b.example.com"]
				w.srv.mu.Unlock()
				if !a && b {
					break
				} else if time.Now().After(deadline) {
					t.Fatalf("what the server knows of them: a %v, b %v", a, b)
				}
			}
		})
	}
}

// All of the connection ends at a quarantine, also one that the agent opened before and said nothing on.
func TestQuarantineEndsTheConnection(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	silent, err := w.raw(&tls.Config{}, w.key("a.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) { // the client is done with the handshake before the server
		w.srv.mu.Lock()
		there := w.srv.conns["a.example.com"] != nil
		w.srv.mu.Unlock()
		if there {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the server has no connection")
		}
	}
	if err := w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "kabs"}; return nil }); err != nil {
		t.Fatal(err)
	}
	closed(t, silent, "a silent one")
	w.noConns()
	conn := w.conn(w.key("a.example.com")) // it may come again, and hears why it cannot stay
	s, err := w.stream(conn)
	expectEnd(t, s, err, codes.PermissionDenied, "quarantined")
	w.noConns()
}

// noConns waits until the server has no agent's connection.
func (w *world) noConns() {
	w.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w.srv.mu.Lock()
		n := len(w.srv.conns)
		w.srv.mu.Unlock()
		if n == 0 {
			return
		} else if time.Now().After(deadline) {
			w.t.Fatalf("the server still has %d connections", n)
		}
	}
}

// What comes on a connection after the server has ended it counts for nothing, also what was on its way already.
func TestNothingAfterTheEnd(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	w.connect("a.example.com")
	b := w.connect("b.example.com")
	out := w.srv.session("a.example.com")
	out.conn.end(errors.New("out"))
	if s := w.srv.open(t.Context(), out.conn, hello("a.example.com").GetHello()); s != nil {
		t.Error("a stream began on it")
	}
	w.srv.relay(out, leaseTo("b.example.com", "late").GetLease())
	a := w.connect("a.example.com")
	send(t, a, leaseTo("b.example.com", "in time"))
	expectLease(t, b, leaseTo("b.example.com", "in time"))
}

// The agents' connection has only key exchanges that a quantum computer does not break, no older TLS, and nothing by which a later connection
// could do without the key.
func TestHandshake(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	for _, id := range keys.Exchanges {
		c, err := w.raw(&tls.Config{CurvePreferences: []tls.CurveID{id}}, w.key("a.example.com"))
		if err != nil {
			t.Fatalf("%v: %v", id, err)
		}
		if got := c.ConnectionState().CurveID; got != id {
			t.Errorf("%v: got %v", id, got)
		}
	}
	for _, cfg := range []*tls.Config{{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}}, {MaxVersion: tls.VersionTLS12}} {
		if _, err := w.raw(cfg, w.key("a.example.com")); err == nil {
			t.Errorf("the server takes %+v", cfg)
		}
	}
	cache := tls.NewLRUClientSessionCache(4)
	for range 2 {
		c, err := w.raw(&tls.Config{ClientSessionCache: cache, ServerName: serverName}, w.key("a.example.com"))
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		c.Read(make([]byte, 1)) // a ticket would come after the handshake
		if c.ConnectionState().DidResume {
			t.Error("a connection went on from an earlier one")
		}
		c.Close()
	}
	if _, ok := cache.Get(serverName); ok {
		t.Error("the server gave a ticket")
	}
}

// An agent of version 0.1 cannot check the server's key, and the log says so.
func TestOlderAgentsHandshake(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	ask := func(sig ...tls.SignatureScheme) {
		if _, err := w.srv.agentsTLS().GetConfigForClient(&tls.ClientHelloInfo{SignatureSchemes: sig, SupportedVersions: []uint16{tls.VersionTLS13},
			CipherSuites: []uint16{tls.TLS_AES_128_GCM_SHA256}, SupportedCurves: keys.Exchanges, Conn: remote{at: "192.0.2.1:4000"}}); err != nil {
			t.Fatal(err)
		}
	}
	ask(tls.MLDSA87)
	if strings.Contains(w.logs.String(), "refused a connection") {
		t.Fatalf("one that can check it: %s", w.logs)
	}
	ask(tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256)
	w.expectLog("it cannot check a key such as the Upkeep server's, as no agent of version 0.1 can")
}

// The list may change while a handshake goes on: it counts as it is at the end.
func TestListChangesDuringAHandshake(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	if _, err := w.srv.begin(remote{at: "192.0.2.1:1"}, time.Now(), "a.example.com", w.key("a.example.com").Hash()); err != nil {
		t.Fatal(err)
	}
	w.lists("b.example.com")
	if err := w.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.srv.begin(remote{at: "192.0.2.1:2"}, time.Now(), "a.example.com", w.key("a.example.com").Hash()); err == nil || !strings.Contains(err.Error(), "is not in the list of machines") {
		t.Errorf("got %v", err)
	}
	w.srv.mu.Lock()
	defer w.srv.mu.Unlock()
	if c := w.srv.conns["a.example.com"]; c != nil && c.ctx.Err() == nil {
		t.Error("the server still goes by the connection")
	}
}

// One agent that connects again and again takes no other's place, though each of its connections has a moment left when a newer one replaces
// it. In a quarantine neither.
func TestOneAgentTakesFewPlaces(t *testing.T) {
	for _, quarantined := range []bool{false, true} {
		t.Run(fmt.Sprintf("quarantined %v", quarantined), func(t *testing.T) {
			w := newWorld(t, "a.example.com", "b.example.com")
			w.start()
			w.connect("b.example.com")
			if quarantined {
				if err := w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = &Action{By: "kabs"}; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			var all sync.WaitGroup
			for range 8 {
				all.Go(func() {
					for range 15 {
						c, err := w.raw(&tls.Config{}, w.key("a.example.com"))
						if err != nil {
							continue // its place went to a newer one
						}
						defer c.Close()
						w.srv.places.mu.Lock()
						n := w.srv.places.kept["a.example.com"]
						w.srv.places.mu.Unlock()
						if n > 4 {
							t.Errorf("%d of its connections keep their place", n)
							return
						}
					}
				})
			}
			for range 5 {
				w.connect("b.example.com")
			}
			all.Wait()
			w.connect("b.example.com")
			w.srv.mu.Lock()
			defer w.srv.mu.Unlock()
			if n := w.srv.waited[agentsPort]; n != 0 {
				t.Errorf("%d connections had to wait for a place", n)
			}
		})
	}
}

// asKey is a client's certificate for a key whose signatures come from sign.
func asKey(k *keys.Key, sign func(hash []byte) ([]byte, error)) []tls.Certificate {
	c := must(k.Certificate())
	c.PrivateKey = keys.Elsewhere{Key: k.Main.PublicKey(), Sign: sign}.Signer()
	return []tls.Certificate{c}
}

// A signature is of one handshake: another handshake with it fails, at the same server and at another. The log says whose key was shown.
func TestSignatureOfAnotherHandshake(t *testing.T) {
	for _, hostile := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed for a hostile server %v", hostile), func(t *testing.T) {
			w := newWorld(t, "a.example.com")
			w.start()
			k, at, sig := w.key("a.example.com"), w.addr, []byte(nil)
			if hostile {
				l := must(tls.Listen("tcp", "127.0.0.1:0", &tls.Config{ClientAuth: tls.RequireAnyClientCert, CurvePreferences: keys.Exchanges,
					Certificates: []tls.Certificate{must(newKey(t, keys.Server, serverName).Certificate())}}))
				defer l.Close()
				go func() {
					if c, err := l.Accept(); err == nil {
						c.(*tls.Conn).Handshake()
					}
				}()
				at = l.Addr().String()
			}
			c, err := tls.Dial("tcp", at, &tls.Config{InsecureSkipVerify: true, Certificates: asKey(k, func(hash []byte) (_ []byte, err error) {
				sig, err = k.SignHandshake(hash)
				return sig, err
			})})
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			w.noConns()
			again, err := w.raw(&tls.Config{Certificates: asKey(k, func([]byte) ([]byte, error) { return sig, nil })}, nil)
			if err != nil { // the client is done before the server has looked at it
				t.Fatal(err)
			}
			closed(t, again, "the second one")
			w.expectLog("it shows the name and the key of a.example.com, and the handshake failed before it proved that it has that key: tls: invalid signature by the client certificate")
			w.noConns()
		})
	}
}

// Whoever was in an agent's upkeep-connect may have a signed handshake left that is not finished. It counts for nothing once the agent has had
// a connection that began later, also when that one is over.
func TestHandshakeFromBefore(t *testing.T) {
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("the later one is over %v", over), func(t *testing.T) {
			w := newWorld(t, "a.example.com", "b.example.com")
			w.start()
			k, signed, finish, done := w.key("a.example.com"), make(chan bool), make(chan bool), make(chan bool)
			go func() {
				defer close(done)
				c, err := w.raw(&tls.Config{Certificates: asKey(k, func(hash []byte) ([]byte, error) {
					sig, err := k.SignHandshake(hash)
					close(signed)
					<-finish
					return sig, err
				})}, nil)
				if err == nil {
					closed(t, c, "the one from before")
				}
			}()
			<-signed
			conn := w.conn(k)
			a, b := w.welcome("a.example.com", conn), w.connect("b.example.com")
			if over {
				conn.Close()
				ended(t, a, nil)
				w.srv.mu.Lock()
				gone := w.srv.conns["a.example.com"] == nil
				w.srv.mu.Unlock()
				for deadline := time.Now().Add(5 * time.Second); !gone && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
					w.srv.mu.Lock()
					gone = w.srv.conns["a.example.com"] == nil
					w.srv.mu.Unlock()
				}
			}
			close(finish)
			w.expectLog("a.example.com: its handshake began before that of a connection which the agent has had since")
			<-done
			if over {
				return
			}
			send(t, b, leaseTo("a.example.com", "still there"))
			expectLease(t, a, leaseTo("a.example.com", "still there"))
		})
	}
}

// Whoever shows very many certificates is refused all the same.
func TestManyCertificates(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	small := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der := must(x509.CreateCertificate(rand.Reader, small, small, &key.PublicKey, key))
	for n, says := range map[int]string{700: "it shows 700 certificates, and Upkeep's programs show one", 2000: ""} {
		c, err := w.raw(&tls.Config{Certificates: []tls.Certificate{{Certificate: slices.Repeat([][]byte{der}, n), PrivateKey: key}}}, nil)
		if err == nil {
			closed(t, c, fmt.Sprintf("%d certificates", n))
		}
		w.expectLog(says)
		w.noConns()
	}
	w.connect("a.example.com")
}
