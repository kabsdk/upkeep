package connect

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/link"
)

// Whoever takes this machine's connection and does not have the server's key gets no signature of this machine's, and no stream.
func TestOnlyTheServerGetsASignature(t *testing.T) {
	w := newWorld(t, "a.example.com")
	real := certificate(t, w.own)
	old := func(max uint16, names ...string) *tls.Config { // as a server of version 0.1 has it
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		c := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return &tls.Config{MaxVersion: max, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	}
	with := func(all ...tls.Certificate) *tls.Config { return &tls.Config{Certificates: all} }
	copied, two := real, real // the certificate is not secret
	breakable := with(real)
	breakable.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}
	copied.PrivateKey = newKey(t, keys.Server, serverName).Main
	two.Certificate = append([][]byte{real.Certificate[0]}, certificate(t, w.key("a.example.com")).Certificate...)
	for _, c := range []struct {
		name string
		cfg  *tls.Config
		why  string
	}{
		{"another key", with(certificate(t, newKey(t, keys.Server, serverName))), "it says that it is upkeep.example.com, with the key sha256//"},
		{"an agent's key, which this machine knows", with(certificate(t, w.key("a.example.com"))), "it says that it is a.example.com, with the key " + w.key("a.example.com").Hash().Short()},
		{"the server's certificate without its key", with(copied), "tls: invalid signature by the server certificate"},
		{"two certificates", with(two), "it is not one, or an older one: it shows 2 certificates, and Upkeep's programs show one"},
		{"a certificate of version 0.1", old(tls.VersionTLS13, serverName), "it is not one, or an older one: it shows a key of another kind (ECDSA) than Upkeep's programs have"},
		{"only key exchanges that a quantum computer breaks", breakable, "tls: "},
		{"no TLS 1.3", old(tls.VersionTLS12, serverName), "tls: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.NextProtos, c.cfg.ClientAuth = []string{"h2"}, tls.RequireAnyClientCert
			l, err := tls.Listen("tcp", "127.0.0.1:0", c.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			shown := make(chan int, 16)
			go func() {
				for {
					conn, err := l.Accept()
					if err != nil {
						return
					}
					conn.(*tls.Conn).Handshake()
					shown <- len(conn.(*tls.Conn).ConnectionState().PeerCertificates)
					conn.Close()
				}
			}()
			s := w.settings("a.example.com")
			s.Address = l.Addr().String()
			a := w.agent(t, s)
			m := a.next()
			if m.State == nil || m.State.Up || m.State.Refused || !strings.Contains(m.State.Why, c.why) {
				t.Errorf("got %+v", m.State)
			}
			if n := <-shown; n != 0 {
				t.Error("it saw who this machine is")
			}
			if n := a.asks.Load(); n != 0 {
				t.Errorf("the agent was asked for %d signatures", n)
			}
		})
	}
}

// What the agent answers counts for the handshake that it was asked for, and for no other.
func TestAgentSigns(t *testing.T) {
	w := newWorld(t, "a.example.com")
	was := signWithin
	signWithin = time.Second
	t.Cleanup(func() { signWithin = was })
	good := signs(w.key("a.example.com"))
	for _, c := range []struct {
		name    string
		answers func(hash []byte) []*link.Signed
		why     string // or connected
	}{
		{"not", func(h []byte) []*link.Signed { return []*link.Signed{{Hash: h, Why: "it signs 60 handshakes at once"}} },
			"the Upkeep server at " + w.addr + ": the agent does not sign for it: it signs 60 handshakes at once"},
		{"nothing", func([]byte) []*link.Signed { return nil }, "the Upkeep server at " + w.addr + ": the agent did not sign for it within 1s"},
		{"for another handshake", func(h []byte) []*link.Signed { return good(bytes.Repeat([]byte{1}, len(h))) }, "the agent did not sign for it within 1s"},
		{"for another handshake first", func(h []byte) []*link.Signed { return append(good(bytes.Repeat([]byte{1}, len(h))), good(h)...) }, ""},
		{"with another key", signs(newKey(t, keys.Agent, "a.example.com")), "closed the connection when it saw this machine's key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.agentWho(t, w.settings("a.example.com"), c.answers).expectState(c.why == "", c.why)
		})
	}
}

// Every connection asks for a signature of its own, and what is signed is another thing each time.
func TestSignatureForEachConnection(t *testing.T) {
	w := newWorld(t, "a.example.com")
	seen := make(chan string, 16)
	a := w.agentWho(t, w.settings("a.example.com"), func(h []byte) []*link.Signed {
		seen <- string(h)
		return signs(w.key("a.example.com"))(h)
	})
	a.expectState(true, "")
	w.stop()
	a.expectState(false, "")
	w.start()
	a.expectState(true, "")
	first, second := <-seen, <-seen
	if first == second || len(first) != 32 && len(first) != 48 {
		t.Errorf("signed %x and %x", first, second)
	}
}

// upkeep-connect has nothing with which it could show itself as this machine: neither what it gets, nor what it could say with it.
func TestConnectHasNoKey(t *testing.T) {
	w := newWorld(t, "a.example.com")
	s := w.settings("a.example.com")
	file, err := w.key("a.example.com").File()
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := net.Pipe()
	defer ours.Close()
	got := make(chan []byte, 1)
	go func() {
		b := make([]byte, 1<<20)
		n, _ := theirs.Read(b)
		got <- b[:n]
	}()
	if err := link.Write(ours, link.Msg{Settings: s}); err != nil {
		t.Fatal(err)
	}
	line := <-got
	for part := range strings.FieldsSeq(string(file)) {
		if len(part) > 20 && bytes.Contains(line, []byte(part)) {
			t.Errorf("the settings have a part of the key's file: %.20s…", part)
		}
	}
}
