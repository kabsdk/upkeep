package lease

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Only the machine that a message says it is from can have made it, whatever the Upkeep server does with it.
func TestSeal(t *testing.T) {
	const ldap01, ldap02, ldap03 = "ldap01.example.com", "ldap02.example.com", "ldap03.example.com"
	now := identitytest.Now
	trust := func(t *testing.T, crl []byte, c *identitytest.CA) *identity.CA {
		ca, err := identity.ReadCA(identitytest.PEM(c.Cert))
		if err == nil && crl != nil {
			err = ca.ReadCRL(crl)
		}
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	ours, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA")
	signer := func(ca *identitytest.CA, as, name string, use func(*x509.Certificate)) (*Signer, *x509.Certificate) {
		key := identitytest.Key()
		cert := ca.Issue(name, &key.PublicKey, use)
		s, err := NewSigner(as, cert, key)
		if err != nil {
			t.Fatal(err)
		}
		return s, cert
	}
	l := Lease{ID: "abc", Run: runner.RunID{Job: "patch", Number: 7}, By: "kabs as root", Since: now}
	msg := Message{Kind: Yes, Block: "b", From: ldap02, To: ldap01, Lease: l}
	seal := func(s *Signer, m Message) Sealed {
		x, err := s.Seal(m)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	two, cert := signer(ours, ldap02, ldap02, identitytest.ForLeases)
	ca := trust(t, ours.Revoke(), ours)

	got, err := seal(two, msg).Open(ca, ldap01, now)
	if err != nil || !reflect.DeepEqual(got, msg) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := two.Seal(Message{From: ldap03, To: ldap01}); err == nil {
		t.Error("ldap02 signed as ldap03")
	}

	three, _ := signer(ours, ldap02, ldap03, identitytest.ForLeases) // ldap03 says that it is ldap02
	connection, _ := signer(ours, ldap02, ldap02, identitytest.ForClient)
	stranger, _ := signer(other, ldap02, ldap02, identitytest.ForLeases)
	change := func(f func(*Sealed)) Sealed {
		s := seal(two, msg)
		f(&s)
		return s
	}
	// What a machine with ldap02's key may sign, though no agent would.
	signed := func(body string) Sealed {
		sig, err := ecdsa.SignASN1(rand.Reader, two.key, digest([]byte(body)))
		if err != nil {
			t.Fatal(err)
		}
		return Sealed{[]byte(body), two.cert, sig}
	}
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		s    Sealed
		want string
	}{
		{"another member's certificate", seal(three, msg), `it is for ["ldap03.example.com"], and not for "ldap02.example.com" alone`},
		{"the connection's key", seal(connection, msg), "isn't for lease messages alone"},
		{"another CA", seal(stranger, msg), "CA didn't sign it"},
		{"another body", change(func(s *Sealed) { s.Body = []byte(strings.Replace(string(s.Body), `"yes"`, `"over"`, 1)) }), "wrong signature"},
		{"another signature", change(func(s *Sealed) { s.Sig = seal(two, Message{From: ldap02}).Sig }), "wrong signature"},
		{"no signature", change(func(s *Sealed) { s.Sig = nil }), "wrong signature"},
		{"no certificate", change(func(s *Sealed) { s.Cert = nil }), "without a certificate"},
		{"ldap03's certificate on ldap02's message", change(func(s *Sealed) { s.Cert = seal(three, msg).Cert }), "wrong signature"},
		{"too long", change(func(s *Sealed) { s.Body = make([]byte, 1<<20) }), "too long"},
		{"for another machine", seal(two, Message{Kind: Yes, From: ldap02, To: ldap03, Lease: l}), "for another machine"},
		// Go's reader would take the second "from", and another reader may take the first.
		{"the sender twice", signed(`{"FROM":"ldap03.example.com",` + string(body[1:])), "isn't written as an agent writes it"},
		{"a space more", signed(string(body) + " "), "isn't written as an agent writes it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := c.s.Open(ca, ldap01, now)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if !reflect.DeepEqual(m, Message{}) {
				t.Errorf("it gave %+v all the same", m)
			}
		})
	}
	if _, err := seal(two, msg).Open(trust(t, ours.Revoke(cert), ours), ldap01, now); !errors.As(err, new(*identity.RevokedError)) {
		t.Errorf("a revoked certificate: %v", err)
	}
	if _, err := seal(two, msg).Open(trust(t, nil, ours), ldap01, now); err == nil {
		t.Error("a message was taken without a CRL")
	}
	if _, err := seal(two, msg).Open(ca, ldap01, now.AddDate(2, 0, 0)); !errors.As(err, new(*identity.TimeError)) {
		t.Errorf("an expired certificate: %v", err)
	}
	// Who the sender says it is, is shown as text, whatever it is.
	evil := msg
	evil.From = ldap02 + "\n\x1b[2K"
	if b, err := json.Marshal(evil); err != nil {
		t.Fatal(err)
	} else if _, err := signed(string(b)).Open(ca, ldap01, now); err == nil || strings.ContainsAny(err.Error(), "\n\x1b") {
		t.Errorf("got %q", err)
	}
	if _, err := NewSigner(ldap02, cert, identitytest.Key()); err == nil {
		t.Error("a certificate went with another key")
	}
}
