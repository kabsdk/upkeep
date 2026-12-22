package identity_test

import (
	"bytes"
	"crypto/x509"
	"errors"
	"strings"
	"testing"

	. "github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

func TestReadSigned(t *testing.T) {
	const ca, crl = `"ca": "C", "crl": "R"`, `"certificates": `
	for _, c := range []struct{ in, want string }{
		{`{` + ca + `, ` + crl + `[{"use": "connection", "certificate": "x"}, {"use": "lease", "certificate": "y"}]}`, ""},
		{`{` + ca + `, ` + crl + `[]}`, ""},
		{`{` + ca + `}`, "the list of certificates is missing"},
		{`{"crl": "R", ` + crl + `[]}`, "the CA, the CRL"},
		{`null`, "is missing"},
		{``, "it isn't what upkeep-ca sign prints"},
		{`[{"use": "connection", "certificate": "x"}]`, "it isn't what upkeep-ca sign prints"},
		{`{` + ca + `, ` + crl + `[{"use": "connection", "certificate": "x", "file": "/etc/shadow"}]}`, `unknown field "file"`},
		{`{` + ca + `, ` + crl + `[]} {}`, "there is more after its end"},
		{`{` + ca + `, ` + crl + `[{"use": "lease", "certificate": "x"}, {"use": "lease", "certificate": "y"}]}`, `two certificates for "lease"`},
		{`{` + strings.Repeat(" ", 3*MaxFile) + `}`, "longer than 3072 KiB"},
	} {
		s, err := ReadSigned(strings.NewReader(c.in))
		problem(t, err, c.want)
		if c.want == "" && s.CA != "C" || c.want == "" && len(s.Certificates) == 2 && s.Certificates[1] != (Certificate{Use: "lease", Certificate: "y"}) {
			t.Errorf("%s: got %+v", c.in, s)
		}
	}
}

// What came with the certificates must be the machine's CA, and its CRL no older than the machine's.
func TestTrust(t *testing.T) {
	ca, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA")
	first, second := ca.Revoke(), ca.Revoke()
	signed := func(c *identitytest.CA, crl []byte) *Signed {
		return &Signed{CA: string(identitytest.PEM(c.Cert)), CRL: string(crl), Certificates: []Certificate{}}
	}
	if got, err := signed(ca, second).Trust(nil); err != nil || got == nil {
		t.Errorf("a new machine: %v", err)
	}
	_, err := signed(ca, second).Trust(trust(t, first, ca))
	problem(t, err, "")
	_, err = signed(ca, second).Trust(trust(t, second, ca))
	problem(t, err, "")
	_, err = signed(ca, first).Trust(trust(t, second, ca))
	problem(t, err, "older than the one this machine has, number 2")
	_, err = signed(other, other.Revoke()).Trust(trust(t, first, ca))
	problem(t, err, "isn't the one this machine has")
	// A machine without a CRL: only the CA is compared.
	_, err = signed(ca, first).Trust(trust(t, nil, ca))
	problem(t, err, "")
	// The same number, or a newer one, that leaves out what the machine's revoked: another copy of the folder.
	c := ca.Issue(ldap01, &identitytest.Key().PublicKey, identitytest.ForLeases)
	revoking := ca.Revoke(c) // number 3
	_, err = signed(ca, ca.Revoke()).Trust(trust(t, revoking, ca))
	problem(t, err, "leaves out 1 certificates that this machine's revokes")
	// A second CA beside the machine's: the machine would trust both.
	both := &Signed{CA: string(identitytest.PEM(other.Cert, ca.Cert)), CRL: string(append(other.Revoke(), ca.Revoke(c)...)), Certificates: []Certificate{}}
	_, err = both.Trust(trust(t, revoking, ca))
	problem(t, err, "2 CAs came with them, and upkeep-ca gives one")
	// While the CA is being replaced, the machine has both, and goes on having both whichever signs: only that one's CRL changes.
	old := ca.Issue(ldap01, &identitytest.Key().PublicKey, identitytest.ForLeases)
	two := trust(t, append(ca.Revoke(old), other.Revoke()...), ca, other)
	got, err := signed(other, other.Revoke(c)).Trust(two)
	problem(t, err, "")
	certs, crls := got.Files()
	if !bytes.Equal(certs, identitytest.PEM(ca.Cert, other.Cert)) || bytes.Count(crls, []byte("BEGIN X509 CRL")) != 2 || got.Revoked() != 2 {
		t.Errorf("after the new CA signed: %s%s", certs, crls)
	}
	problem(t, got.Check(old, ldap01, LeaseMessages, now), "revoked")
	// A CRL that the CA didn't sign, or a CA that isn't one.
	_, err = signed(ca, other.Revoke()).Trust(nil)
	problem(t, err, "the CRL that came with them: a CRL that the CA didn't sign")
	_, err = (&Signed{CA: "nothing", CRL: string(first)}).Trust(nil)
	problem(t, err, "the CA that came with them: it isn't a PEM file")
}

func TestInstallable(t *testing.T) {
	ca, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA")
	key, another := identitytest.Key(), identitytest.Key()
	good := ca.Issue(ldap01, &key.PublicKey, identitytest.ForLeases)
	trusted := trust(t, ca.Revoke(), ca)
	signed := func(text string) Certificate { return Certificate{Use: "lease", Certificate: text} }
	got, err := trusted.Installable(signed("from upkeep-ca\n"+string(identitytest.PEM(good))+"and more\n"), ldap01, LeaseMessages, key, now)
	if err != nil || !bytes.Equal(got, identitytest.PEM(good)) {
		t.Errorf("got %q, %v", got, err)
	}
	for _, c := range []struct {
		cert    string
		machine string
		use     Use
		key     bool
		want    string
	}{
		{string(identitytest.PEM(good)), ldap01, LeaseMessages, false, "this machine has no key for it"},
		{string(identitytest.PEM(ca.Issue(ldap01, &another.PublicKey, identitytest.ForLeases))), ldap01, LeaseMessages, true, "another key"},
		{string(identitytest.PEM(good)), ldap01, Connection, true, "it isn't for the connection to the Upkeep server alone"},
		{string(identitytest.PEM(good)), ldap02, LeaseMessages, true, `not for "ldap02.example.com" alone`},
		{string(identitytest.PEM(other.Issue(ldap01, &key.PublicKey, identitytest.ForLeases))), ldap01, LeaseMessages, true, "the CA didn't sign it"},
		{string(identitytest.PEM(good, good)), ldap01, LeaseMessages, true, "2 certificates; it should be one"},
		{"nothing", ldap01, LeaseMessages, true, "it isn't a PEM file"},
	} {
		k := key
		if !c.key {
			k = nil
		}
		_, err := trusted.Installable(signed(c.cert), c.machine, c.use, k, now)
		problem(t, err, c.want)
	}
	revoked := trust(t, ca.Revoke(good), ca)
	if _, err := revoked.Installable(signed(string(identitytest.PEM(good))), ldap01, LeaseMessages, key, now); err == nil || err.Error() != "it is revoked" {
		t.Errorf("got %v", err)
	}
}

// The CRL that takes another's place must have all that the other one has. A CA that goes, or that is new, is no matter here.
func TestTakesBack(t *testing.T) {
	ca, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA 2")
	c := ca.Issue(ldap01, &identitytest.Key().PublicKey, identitytest.ForLeases)
	first, second, third, fourth := ca.Revoke(), ca.Revoke(c), ca.Revoke(), ca.Revoke(c)
	had := trust(t, second, ca)
	for _, x := range []struct {
		name string
		now  *CA
		want string
	}{
		{"the same", trust(t, second, ca), ""},
		{"a newer one", trust(t, fourth, ca), ""},
		{"an older one", trust(t, first, ca), "has number 1, and is older than the one before it, number 2"},
		{"one that leaves something out", trust(t, third, ca), "leaves out 1 certificates that the one before it revokes"},
		{"none", trust(t, nil, ca), "is gone"},
		{"a second CA", trust(t, second, ca, other), ""},
		{"another CA in its place", trust(t, other.Revoke(), other), ""},
	} {
		t.Run(x.name, func(t *testing.T) { problem(t, x.now.TakesBack(had), x.want) })
	}
	problem(t, trust(t, first, ca).TakesBack(trust(t, nil, ca)), "")
	// A CA that went and comes back is compared with the last CRL that it had.
	seen := trust(t, other.Revoke(), other).Newest(had)
	problem(t, trust(t, first, ca).TakesBack(seen), "has number 1, and is older than the one before it, number 2")
	problem(t, trust(t, fourth, ca).TakesBack(seen), "")
	problem(t, trust(t, second, ca).TakesBack(trust(t, fourth, ca).Newest(seen)), "has number 2, and is older than the one before it, number 4")
}

func TestCheckRevoked(t *testing.T) {
	ca, other := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA 2")
	issue := func(ca *identitytest.CA) *x509.Certificate {
		return ca.Issue(ldap01, &identitytest.Key().PublicKey, identitytest.ForServer)
	}
	good, revoked := issue(ca), issue(ca)
	trusted := trust(t, ca.Revoke(revoked), ca, other)
	problem(t, trusted.CheckRevoked(good), "")
	if err := trusted.CheckRevoked(revoked); !errors.As(err, new(*RevokedError)) {
		t.Errorf("a revoked one: %v", err)
	}
	for name, c := range map[string]*x509.Certificate{"a CA without a CRL": issue(other), "an unknown CA": issue(identitytest.New("Upkeep CA"))} {
		if err := trusted.CheckRevoked(c); err == nil || errors.As(err, new(*RevokedError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := trusted.WithoutCRL(); len(got) != 1 || !strings.Contains(got[0], "Upkeep CA 2") {
		t.Errorf("without a CRL: %q", got)
	}
}
