package keys

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// shake is a handshake between two ends of one connection. It says how each end's went.
func shake(t *testing.T, client, server *tls.Config) (c, s tls.ConnectionState, cerr, serr error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0") // not a pipe, which holds nothing: both ends may write at once
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	a.SetDeadline(time.Now().Add(20 * time.Second))
	b.SetDeadline(time.Now().Add(20 * time.Second))
	cc, sc := tls.Client(a, client), tls.Server(b, server)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if serr = sc.Handshake(); serr != nil {
			b.Close()
		} else {
			_, serr = sc.Write([]byte("x"))
		}
		s = sc.ConnectionState()
	}()
	if cerr = cc.Handshake(); cerr == nil { // the server looks at the client's key after the client is done
		_, cerr = io.ReadFull(cc, make([]byte, 1))
	}
	a.Close()
	<-done
	return cc.ConnectionState(), s, cerr, serr
}

func configs(t *testing.T, agent, server *Key) (client, serve *tls.Config) {
	t.Helper()
	ac, err := agent.Certificate()
	sc, serr := server.Certificate()
	if err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	ac.PrivateKey = Elsewhere{agent.Main.PublicKey(), agent.SignHandshake}.Signer()
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: []tls.Certificate{ac}, CurvePreferences: Exchanges},
		&tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, Certificates: []tls.Certificate{sc}, CurvePreferences: Exchanges}
}

func TestHandshake(t *testing.T) {
	agent, _ := made(t, Agent, app01)
	server, _ := made(t, Server, upkeep01)
	for _, group := range Exchanges {
		client, serve := configs(t, agent, server)
		serve.CurvePreferences = []tls.CurveID{group}
		c, s, cerr, serr := shake(t, client, serve)
		if cerr != nil || serr != nil {
			t.Fatalf("%s: %v, %v", group, cerr, serr)
		}
		if name, key, err := Shown(s); name != app01 || key != agent.Hash() || err != nil {
			t.Errorf("%s: the server sees %s, %v", group, name, err)
		}
		if name, key, err := Shown(c); name != upkeep01 || key != server.Hash() || err != nil {
			t.Errorf("%s: the client sees %s, %v", group, name, err)
		}
		if s.CurveID != group {
			t.Errorf("they agreed by %s, and not by %s", s.CurveID, group)
		}
	}
	// Whoever has only the other's certificate, which is no secret, cannot be them.
	other, _ := made(t, Agent, app01)
	client, serve := configs(t, agent, server)
	client.Certificates[0].PrivateKey = Elsewhere{agent.Main.PublicKey(), other.SignHandshake}.Signer()
	if _, _, cerr, serr := shake(t, client, serve); cerr == nil || serr == nil {
		t.Errorf("another key under the agent's certificate: %v, %v", cerr, serr)
	}
	// An exchange that a quantum computer breaks is not one of them.
	client, serve = configs(t, agent, server)
	client.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}
	if _, _, cerr, serr := shake(t, client, serve); cerr == nil || serr == nil {
		t.Errorf("without a hybrid exchange: %v, %v", cerr, serr)
	}
}

// Root's process signs a client's part of a handshake for upkeep-connect, and nothing else.
func TestSignHandshake(t *testing.T) {
	agent, _ := made(t, Agent, app01)
	server, _ := made(t, Server, upkeep01)
	for n := range 100 {
		sig, err := agent.SignHandshake(make([]byte, n))
		if good := n == 32 || n == 48; good != (err == nil) || good != (sig != nil) {
			t.Errorf("%d bytes: %d, %v", n, len(sig), err)
		}
	}
	if sig, err := server.SignHandshake(make([]byte, 32)); err == nil || sig != nil {
		t.Error("the server's key signs a client's part")
	}
	hash := bytes.Repeat([]byte("h"), 48)
	sig, err := agent.SignHandshake(hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := mldsa.Verify(agent.Main.PublicKey(), hash, sig, nil); err == nil {
		t.Error("it signs the bytes that it is given")
	}
	asked := 0
	s := Elsewhere{agent.Main.PublicKey(), func(h []byte) ([]byte, error) { asked++; return h, nil }}.Signer()
	good := strings.Repeat(" ", 64) + "TLS 1.3, client CertificateVerify\x00" + string(hash)
	if got, err := s.Sign(nil, []byte(good), crypto.Hash(0)); err != nil || !bytes.Equal(got, hash) || asked != 1 {
		t.Errorf("%q, %v", got, err)
	}
	for _, m := range []string{"", string(hash), strings.Replace(good, "client", "server", 1), good[1:]} {
		if _, err := s.Sign(nil, []byte(m), crypto.Hash(0)); err == nil || asked != 1 {
			t.Errorf("it asks for a signature of %q", m)
		}
	}
	s = Elsewhere{agent.Main.PublicKey(), func([]byte) ([]byte, error) { return nil, errors.New("no") }}.Signer()
	if _, err := s.Sign(nil, []byte(good), crypto.Hash(0)); err == nil {
		t.Error("a refusal gets lost")
	}
}

func TestShown(t *testing.T) {
	agent, _ := made(t, Agent, app01)
	good, err := agent.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	of := func(names []string, key crypto.Signer) *x509.Certificate {
		c := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names}
		der, err := x509.CreateCertificate(rand.Reader, c, c, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		c, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	small, serr := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	for what, c := range map[string][]*x509.Certificate{
		"none": nil, "two": {good.Leaf, good.Leaf}, "another kind": {of([]string{app01}, p384)}, "a smaller key": {of([]string{app01}, small)},
		"no name": {of(nil, agent.Main)}, "two names": {of([]string{app01, upkeep01}, agent.Main)}, "no machine's name": {of([]string{"app01"}, agent.Main)},
		"a name with more in it": {of([]string{"*.example.com"}, agent.Main)},
	} {
		if name, key, err := Shown(tls.ConnectionState{PeerCertificates: c}); err == nil || name != "" || key != (Hash{}) {
			t.Errorf("%s: %q, %v", what, name, err)
		}
	}
	if name, key, err := Shown(tls.ConnectionState{PeerCertificates: []*x509.Certificate{good.Leaf}}); err != nil || name != app01 || key != agent.Hash() {
		t.Errorf("%q, %v", name, err)
	}
}
