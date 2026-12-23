package identity_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

const ldap01, ldap02 = "ldap01.example.com", "ldap02.example.com"

var now = identitytest.Now

// trust is what a machine has read: these CAs, and what they have revoked.
func trust(t *testing.T, crl []byte, cas ...*identitytest.CA) *CA {
	t.Helper()
	var all []*x509.Certificate
	for _, c := range cas {
		all = append(all, c.Cert)
	}
	ca, err := ReadCA(identitytest.PEM(all...))
	if err == nil && crl != nil {
		err = ca.ReadCRL(crl)
	}
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func problem(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("refused: %v", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Errorf("got %v, want %q", err, want)
	}
}

func TestCheck(t *testing.T) {
	ours, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA") // also another one of the same name
	key := identitytest.Key()
	issue := func(change ...func(*x509.Certificate)) *x509.Certificate {
		return ours.Issue(ldap01, &key.PublicKey, change...)
	}
	revoked := issue(identitytest.ForLeases)
	ca := trust(t, ours.Revoke(revoked), ours)
	with := func(f func(*x509.Certificate)) *x509.Certificate { return issue(identitytest.ForLeases, f) }
	for _, c := range []struct {
		name string
		cert *x509.Certificate
		use  Use
		want string
	}{
		{"for lease messages", issue(identitytest.ForLeases), LeaseMessages, ""},
		{"for the connection", issue(identitytest.ForClient), Connection, ""},
		{"for the server", issue(identitytest.ForServer), Server, ""},
		{"the connection's, for lease messages", issue(identitytest.ForClient), LeaseMessages, "isn't for lease messages alone"},
		{"the lease messages', for the connection", issue(identitytest.ForLeases), Connection, "isn't for the connection to the Upkeep server alone"},
		{"an agent's, for the server", issue(identitytest.ForClient), Server, "isn't for the Upkeep server alone"},
		{"for anything", issue(), LeaseMessages, "isn't for lease messages alone"},
		{"for two things", issue(identitytest.ForLeases, identitytest.ForClient), LeaseMessages, "isn't for lease messages alone"},
		{"for any use, as a usage of its own", with(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }), LeaseMessages, "alone"},
		{"another machine's", ours.Issue(ldap02, &key.PublicKey, identitytest.ForLeases), LeaseMessages, `for ["ldap02.example.com"], and not for "ldap01.example.com" alone`},
		{"two machines'", with(func(c *x509.Certificate) { c.DNSNames = []string{ldap01, ldap02} }), LeaseMessages, "alone"},
		{"a wildcard", with(func(c *x509.Certificate) { c.DNSNames = []string{"*.example.com"} }), LeaseMessages, "alone"},
		{"only its subject's name", with(func(c *x509.Certificate) { c.DNSNames = nil }), LeaseMessages, "alone"},
		{"an address too", with(func(c *x509.Certificate) { c.IPAddresses = []net.IP{{10, 0, 0, 1}} }), LeaseMessages, "alone"},
		{"a URI too", with(func(c *x509.Certificate) { c.URIs = []*url.URL{{Scheme: "x", Host: "y"}} }), LeaseMessages, "alone"},
		{"a CA's", with(func(c *x509.Certificate) { c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign }), LeaseMessages, "it is a CA's"},
		{"another CA's of the same name", other.Issue(ldap01, &key.PublicKey, identitytest.ForLeases), LeaseMessages, "CA didn't sign it"},
		{"revoked", revoked, LeaseMessages, "it is revoked"},
		{"expired", with(func(c *x509.Certificate) { c.NotAfter = now.Add(-time.Minute) }), LeaseMessages, "it expired on 2026-12-17"},
		{"not yet valid", with(func(c *x509.Certificate) { c.NotBefore = now.Add(time.Hour) }), LeaseMessages, "isn't valid before"},
		{"from before the CA", with(func(c *x509.Certificate) { c.NotBefore = now.AddDate(-1, 0, 0) }), LeaseMessages, ""},
	} {
		t.Run(c.name, func(t *testing.T) { problem(t, ca.Check(c.cert, ldap01, c.use, now), c.want) })
	}
	if err := ca.Check(issue(identitytest.ForLeases), ldap01, LeaseMessages, now.AddDate(11, 0, 0)); !errors.As(err, new(*TimeError)) {
		t.Errorf("after the CA: %v", err)
	}
}

// While a CA is being replaced, both count, each with what it has revoked itself.
func TestTwoCAs(t *testing.T) {
	old, fresh := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA 2")
	key := identitytest.Key()
	a, b := old.Issue(ldap01, &key.PublicKey, identitytest.ForLeases), fresh.Issue(ldap01, &key.PublicKey, identitytest.ForLeases)
	ca := trust(t, append(old.Revoke(a), fresh.Revoke()...), old, fresh)
	problem(t, ca.Check(a, ldap01, LeaseMessages, now), "revoked")
	problem(t, ca.Check(b, ldap01, LeaseMessages, now), "")
	ca = trust(t, old.Revoke(), old, fresh)
	problem(t, ca.SaysWhatItRevoked(a), "")
	problem(t, ca.SaysWhatItRevoked(b), `there is no CRL of "CN=Upkeep CA 2"`)
}

func TestReadFiles(t *testing.T) {
	ours, other := identitytest.New("Upkeep CA"), identitytest.New("Another CA")
	key := identitytest.Key()
	leaf := ours.Issue(ldap01, &key.PublicKey, identitytest.ForLeases)
	readCA := func(b []byte) error { _, err := ReadCA(b); return err }
	readCert := func(b []byte) error { _, err := ReadCertificate(b); return err }
	readKey := func(b []byte) error { _, err := Key(b); return err }
	readCRL := func(b []byte) error { return trust(t, nil, ours).ReadCRL(b) }
	big, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	text := func(b []byte) []byte { return append([]byte("made on Thursday\n"), b...) }
	for _, c := range []struct {
		name string
		read func([]byte) error
		data []byte
		want string
	}{
		{"a CA", readCA, text(identitytest.PEM(ours.Cert)), ""},
		{"an empty file for a CA", readCA, nil, "isn't a PEM file"},
		{"a certificate that isn't a CA's", readCA, identitytest.PEM(leaf), "isn't a CA that may sign"},
		{"a CA twice", readCA, identitytest.PEM(ours.Cert, ours.Cert), "is there twice"},
		{"nine CAs", readCA, identitytest.PEM(slices9(ours.Cert)...), "at most 8"},
		{"a key beside the CA", readCA, append(identitytest.PEM(ours.Cert), identitytest.KeyPEM(ours.Key)...), `should only have a "CERTIFICATE"`},
		{"a certificate cut off", readCA, append(identitytest.PEM(ours.Cert), "-----BEGIN CERTIFICATE-----\nMIIB"...), "isn't a PEM file"},
		{"a file that is too long", readCA, make([]byte, MaxFile+1), "longer than"},
		{"one certificate", readCert, identitytest.PEM(leaf), ""},
		{"two certificates", readCert, identitytest.PEM(leaf, leaf), "it should be one"},
		{"a key", readKey, identitytest.KeyPEM(key), ""},
		{"a key on another curve", readKey, identitytest.KeyPEM(big), "P-256"},
		{"a certificate for a key", readKey, identitytest.PEM(leaf), "isn't a PEM file with one private key"},
		{"two keys", readKey, append(identitytest.KeyPEM(key), identitytest.KeyPEM(key)...), "one private key"},
		{"a CRL", readCRL, ours.Revoke(leaf), ""},
		{"a CRL of another CA", readCRL, other.Revoke(leaf), "the CA didn't sign"},
		{"two CRLs of one CA", readCRL, append(ours.Revoke(leaf), ours.Revoke()...), "two CRLs"},
		{"an empty CRL file", readCRL, nil, "isn't a PEM file"},
	} {
		t.Run(c.name, func(t *testing.T) { problem(t, c.read(c.data), c.want) })
	}
}

func slices9(c *x509.Certificate) (all []*x509.Certificate) {
	for range 9 {
		all = append(all, c)
	}
	return all
}
