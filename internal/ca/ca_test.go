package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

var now = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func newCA(t *testing.T) (*CA, string, string) {
	t.Helper()
	dir, key := t.TempDir(), filepath.Join(t.TempDir(), "ca.key")
	if err := Init(dir, key, now); err != nil {
		t.Fatal(err)
	}
	ca, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	return ca, dir, key
}

func request(t *testing.T, machine string, use identity.Use) (Request, *ecdsa.PrivateKey) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, err := identity.Request(k, machine, use)
	if err != nil {
		t.Fatal(err)
	}
	name := map[identity.Use]string{identity.Connection: "connection", identity.LeaseMessages: "lease", identity.Server: "server"}[use]
	return Request{Use: name, CSR: string(csr)}, k
}

// A machine's two requests are signed, and the certificates are what the agent takes: from this CA, for its name, and
// each for its use alone. Revoked, they are in the CRL, and the machine gets nothing until it has been rebuilt.
func TestSignAndRevoke(t *testing.T) {
	ca, dir, key := newCA(t)
	const m = "ldap01.example.com"
	conn, _ := request(t, m, identity.Connection)
	lease, _ := request(t, m, identity.LeaseMessages)
	bundle, err := ca.Sign(m, []Request{conn, lease}, false, false, now)
	if err != nil || len(bundle.Certificates) != 2 {
		t.Fatalf("Sign = %v, %v", bundle, err)
	}
	signed := bundle.Certificates
	// With the CA and its CRL as they are in its folder, which a machine takes them with.
	if caPEM, _ := os.ReadFile(filepath.Join(dir, "ca.pem")); bundle.CA != string(caPEM) {
		t.Errorf("the CA: %q", bundle.CA)
	}
	if crl, _ := os.ReadFile(filepath.Join(dir, "crl.pem")); bundle.CRL != string(crl) {
		t.Errorf("the CRL: %q", bundle.CRL)
	}
	if _, err := bundle.Trust(nil); err != nil {
		t.Error(err)
	}
	trust := func() *identity.CA {
		caPEM, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
		crl, _ := os.ReadFile(filepath.Join(dir, "crl.pem"))
		c, err := identity.ReadCA(caPEM)
		if err == nil {
			err = c.ReadCRL(crl)
		}
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	certs := map[string]*x509.Certificate{}
	for _, s := range signed {
		c, err := identity.ReadCertificate([]byte(s.Certificate))
		if err != nil {
			t.Fatal(err)
		}
		certs[s.Use] = c
		if err := trust().Check(c, m, Uses[s.Use], now); err != nil {
			t.Errorf("%s: %v", s.Use, err)
		}
	}
	if err := trust().Check(certs["connection"], m, identity.LeaseMessages, now); err == nil {
		t.Error("the connection's certificate is good for lease messages")
	}
	if issued, _ := filepath.Glob(filepath.Join(dir, "issued", m, "*.pem")); len(issued) != 2 {
		t.Errorf("issued: %v", issued)
	}

	n, _, err := ca.Revoke(m, now)
	if err != nil || n != 2 {
		t.Fatalf("Revoke = %d, %v", n, err)
	}
	var revoked *identity.RevokedError
	if err := trust().Check(certs["connection"], m, identity.Connection, now); !errors.As(err, &revoked) {
		t.Errorf("after the revocation: %v", err)
	}
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err == nil || !strings.Contains(err.Error(), "rebuilt") {
		t.Errorf("signed for a revoked machine: %v", err)
	}
	// Rebuilt, it has new keys: a key that a revoked certificate has is refused, also then.
	if _, err := ca.Sign(m, []Request{conn}, false, true, now); err == nil || !strings.Contains(err.Error(), "a key that a revoked certificate has") {
		t.Errorf("signed a revoked key: %v", err)
	}
	conn, _ = request(t, m, identity.Connection)
	lease, _ = request(t, m, identity.LeaseMessages)
	if _, err := ca.Sign(m, []Request{conn}, false, true, now); err != nil {
		t.Errorf("rebuilt: %v", err)
	}
	if _, err := ca.Sign(m, []Request{lease}, false, false, now); err != nil {
		t.Errorf("after the rebuild: %v", err)
	}
	other := "ldap02.example.com"
	if _, _, err := ca.Revoke(other, now); err == nil {
		t.Error("revoked a machine that the CA never signed for")
	}

	// Again, with the key that isn't readable by its owner alone, and with another key.
	if err := os.Chmod(key, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, key); err == nil {
		t.Error("opened with a key that others can read")
	}
	if err := Init(dir, filepath.Join(t.TempDir(), "k"), now); err == nil {
		t.Error("made a second CA in the same directory")
	}
	otherKey := filepath.Join(t.TempDir(), "other.key")
	if err := Init(t.TempDir(), otherKey, now); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, otherKey); err == nil {
		t.Error("opened with another CA's key")
	}
}

// A request for anything else than the machine's own name and one use that it may have is refused, and nothing is
// signed for it.
func TestSignRefuses(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "web01.example.com"
	conn, k := request(t, m, identity.Connection)
	forged := func(change func(*x509.CertificateRequest)) Request {
		t.Helper()
		usage, _ := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 2}})
		tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: m}, DNSNames: []string{m},
			ExtraExtensions: []pkix.Extension{
				{Id: oidBasicConstraints, Critical: true, Value: []byte{0x30, 0}},
				{Id: oidKeyUsage, Critical: true, Value: []byte{0x03, 0x02, 0x07, 0x80}},
				{Id: oidExtKeyUsage, Value: usage},
			}}
		change(tmpl)
		var signer any = k
		if tmpl.SignatureAlgorithm == x509.SHA256WithRSA {
			signer, _ = rsa.GenerateKey(rand.Reader, 2048)
		}
		der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, signer)
		if err != nil {
			t.Fatal(err)
		}
		return Request{Use: "connection", CSR: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))}
	}
	if same := forged(func(*x509.CertificateRequest) {}); true {
		if _, err := ca.Sign(m, []Request{same}, false, false, now); err != nil {
			t.Fatalf("the forger's own copy of a good request: %v", err)
		}
	}
	server, _ := request(t, m, identity.Server)
	for name, reqs := range map[string][]Request{
		"another name":    {forged(func(r *x509.CertificateRequest) { r.DNSNames = []string{"ldap01.example.com"} })},
		"a second name":   {forged(func(r *x509.CertificateRequest) { r.DNSNames = append(r.DNSNames, "x.example.com") })},
		"another subject": {forged(func(r *x509.CertificateRequest) { r.Subject.Organization = []string{"x"} })},
		"a CA":            {forged(func(r *x509.CertificateRequest) { r.ExtraExtensions[0].Value = []byte{0x30, 3, 1, 1, 0xff} })},
		"server use too": {forged(func(r *x509.CertificateRequest) {
			r.ExtraExtensions[2].Value, _ = asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 2}, {1, 3, 6, 1, 5, 5, 7, 3, 1}})
		})},
		"an extension": {forged(func(r *x509.CertificateRequest) {
			r.ExtraExtensions = append(r.ExtraExtensions, pkix.Extension{Id: asn1.ObjectIdentifier{1, 2, 3}, Value: []byte{5, 0}})
		})},
		"an RSA key":       {forged(func(r *x509.CertificateRequest) { r.SignatureAlgorithm = x509.SHA256WithRSA })},
		"the server's use": {server},
		"twice":            {conn, conn},
		"no use":           {{Use: "admin", CSR: conn.CSR}},
		"no request":       {{Use: "lease", CSR: "x"}},
	} {
		if _, err := ca.Sign(m, reqs, false, false, now); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	if _, err := ca.Sign(m, []Request{conn}, true, false, now); err == nil {
		t.Error("signed a connection with --server")
	}
	if _, err := ca.Sign(m, []Request{server}, true, false, now); err != nil {
		t.Errorf("the server's: %v", err)
	}
	if _, err := ca.Sign("Web01", []Request{conn}, false, false, now); err == nil {
		t.Error("signed for a name that isn't a full one in lower case")
	}
	if issued, _ := filepath.Glob(filepath.Join(dir, "issued", m, "*.pem")); len(issued) != 2 {
		t.Errorf("issued: %v", issued)
	}
}

// The directory comes from git, which keeps no empty directory and may hold links that whoever can push to it planted.
func TestDirectoryFromGit(t *testing.T) {
	ca, dir, key := newCA(t)
	const m = "ldap01.example.com"
	conn, _ := request(t, m, identity.Connection)
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err != nil {
		t.Fatal(err)
	}
	// A .gitkeep, which git needs for an empty directory, is no certificate and no problem.
	os.WriteFile(filepath.Join(dir, "revoked", ".gitkeep"), nil, 0o644)
	if _, err := ca.Sign(m, nil, false, false, now); err != nil {
		t.Errorf("with .gitkeep: %v", err)
	}
	os.Remove(filepath.Join(dir, "revoked", ".gitkeep"))
	// A clone: revoked/ isn't there.
	if err := os.Remove(filepath.Join(dir, "revoked")); err != nil {
		t.Fatal(err)
	}
	if n, _, err := ca.Revoke(m, now); err != nil || n != 1 {
		t.Fatalf("Revoke = %d, %v", n, err)
	}
	first, err := ca.crl()
	if err != nil || len(first.RevokedCertificateEntries) != 1 {
		t.Fatalf("%v, %v", first, err)
	}
	// A revoked certificate's file lost, as in a bad merge: the CRL still revokes it, and its number grows.
	lost, _ := filepath.Glob(filepath.Join(dir, "revoked", "*.pem"))
	os.Remove(lost[0])
	other := "ldap02.example.com"
	conn2, _ := request(t, other, identity.Connection)
	if _, err := ca.Sign(other, []Request{conn2}, false, false, now); err == nil || !strings.Contains(err.Error(), "nobody knows which machine") {
		t.Fatalf("signed though the revoked certificate may be anybody's: %v", err)
	}
	// Whoever asks for nothing gets the CRL all the same. Once somebody has written down that the file is gone, it goes on.
	if _, err := ca.Sign(other, nil, false, false, now); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(lost[0], []byte("lost\n"), 0o644)
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err == nil || !strings.Contains(err.Error(), "--rebuilt") {
		t.Fatalf("signed for the machine whose revoked certificate is lost: %v", err)
	}
	if _, err := ca.Sign(other, []Request{conn2}, false, false, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ca.Revoke(other, now); err != nil {
		t.Fatal(err)
	}
	second, err := ca.crl()
	if err != nil || len(second.RevokedCertificateEntries) != 2 || second.Number.Cmp(first.Number) <= 0 {
		t.Fatalf("%v, %v", second, err)
	}
	// Even with crl.pem lost, the next one's number is past it, as it counts seconds.
	os.WriteFile(filepath.Join(dir, "crl.pem"), []byte("lost\n"), 0o644)
	if _, err := ca.SignCRL(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if third, _ := ca.crl(); third.Number.Cmp(second.Number) <= 0 {
		t.Errorf("number %v after %v", third.Number, second.Number)
	}

	// Links: crl.pem to the key, and issued/MACHINE to elsewhere.
	os.Remove(filepath.Join(dir, "crl.pem"))
	if err := os.Symlink(key, filepath.Join(dir, "crl.pem")); err != nil {
		t.Fatal(err)
	}
	conn3, _ := request(t, "ldap03.example.com", identity.Connection)
	signed, err := ca.Sign("ldap03.example.com", []Request{conn3}, false, false, now)
	if err == nil || !strings.Contains(err.Error(), "is a link") || signed != nil {
		t.Errorf("signed with a link: %v, %v", signed, err)
	}
	os.Remove(filepath.Join(dir, "crl.pem"))
	ca.signCRL(now, nil)
	elsewhere := t.TempDir()
	os.WriteFile(filepath.Join(elsewhere, "connection-1.pem"), []byte("x"), 0o644)
	if err := os.Symlink(elsewhere, filepath.Join(dir, "issued", "ldap04.example.com")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ca.Revoke("ldap04.example.com", now); err == nil || !strings.Contains(err.Error(), "isn't a directory") {
		t.Errorf("revoked through a link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "connection-1.pem")); err != nil {
		t.Error("moved a file from elsewhere")
	}
}

// The key never goes in the directory, which is kept in git.
func TestKeyOutside(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, filepath.Join(dir, "ca.key"), now); err == nil || !strings.Contains(err.Error(), "keep the CA's key elsewhere") {
		t.Errorf("a key in the directory: %v", err)
	}
	if err := Init(filepath.Join(dir, "inside"), filepath.Join(dir, "inside", "ca.key"), now); err == nil {
		t.Error("a key in a directory that isn't there yet")
	}
	if _, err := os.Stat(filepath.Join(dir, "inside")); err == nil {
		t.Error("made the directory all the same")
	}
	// A relative directory and an absolute key, as from the home directory.
	t.Chdir(dir)
	if err := Init("rel", filepath.Join(dir, "rel", "ca.key"), now); err == nil {
		t.Error("a key in a relative directory")
	}
	if err := Init(filepath.Join(dir, "ca"), filepath.Join(dir, "ca.key"), now); err != nil {
		t.Errorf("a key beside it: %v", err)
	}
}

// What a person mixes up is said as such, not as a machine that somebody changed.
func TestSignMixUps(t *testing.T) {
	ca, _, _ := newCA(t)
	const m = "ldap01.example.com"
	conn, _ := request(t, m, identity.Connection)
	server, _ := request(t, m, identity.Server)
	other, _ := request(t, "ldap02.example.com", identity.Connection)
	// Where the file may have come from a machine that somebody changed, it never says to sign it as something else
	// without the warning: the other name's certificate would be for their key.
	for _, c := range []struct {
		reqs    []Request
		server  bool
		want    string
		warning bool
	}{
		{[]Request{{Use: "connection"}}, false, "they are what --dry-run prints", false},
		{[]Request{conn}, true, "these ask for an agent's certificates, and --server signs only the Upkeep server's", false},
		{[]Request{server}, false, "If ldap01.example.com is the Upkeep server, and upkeep-server certificates --requests printed them there, sign them with --server", true},
		{[]Request{other}, false, "these ask for certificates for ldap02.example.com, not for ldap01.example.com. Run certificates --requests on ldap01.example.com again", true},
	} {
		_, err := ca.Sign(m, c.reqs, c.server, false, now)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "broken into") != c.warning {
			t.Errorf("got %v, want %q", err, c.want)
		}
	}
}

// A revoked machine stays blocked whatever else is in issued/MACHINE, until a certificate is signed for it again.
func TestBlockedStrayFiles(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	conn, _ := request(t, m, identity.Connection)
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ca.Revoke(m, now); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{".gitkeep", "connection-1.pem~", "lease-2.pem"} {
		os.WriteFile(filepath.Join(dir, "issued", m, f), []byte("x"), 0o644)
	}
	fresh, _ := request(t, m, identity.Connection)
	if _, err := ca.Sign(m, []Request{fresh}, false, false, now); err == nil || !strings.Contains(err.Error(), "--rebuilt") {
		t.Errorf("unblocked by a stray file: %v", err)
	}
	os.Remove(filepath.Join(dir, "issued", m, "lease-2.pem")) // signing for another machine stops at it: see TestSignDamaged
	// A revocation in an incident doesn't stop half done: a dotfile is skipped, and a stray file stops it before
	// anything is moved.
	m2 := "ldap02.example.com"
	conn2, _ := request(t, m2, identity.Connection)
	lease2, _ := request(t, m2, identity.LeaseMessages)
	if _, err := ca.Sign(m2, []Request{conn2, lease2}, false, false, now); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "issued", m2, ".gitkeep"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "issued", m2, "zz.pem~"), []byte("x"), 0o644)
	if _, _, err := ca.Revoke(m2, now); err == nil || !strings.Contains(err.Error(), "Nothing is revoked yet") {
		t.Errorf("revoke with a stray file: %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "issued", m2)); len(left) != 4 {
		t.Errorf("revoke that stopped moved files: %d left", len(left))
	}
	os.Remove(filepath.Join(dir, "issued", m2, "zz.pem~"))
	if n, _, err := ca.Revoke(m2, now.Add(time.Minute)); err != nil || n != 2 {
		t.Errorf("revoke with .gitkeep: %d, %v", n, err)
	}
	// A link in issued/'s place.
	os.RemoveAll(filepath.Join(dir, "issued"))
	os.Symlink(t.TempDir(), filepath.Join(dir, "issued"))
	if _, err := ca.Sign(m, []Request{fresh}, false, true, now); err == nil || !strings.Contains(err.Error(), "isn't a directory") {
		t.Errorf("through a link: %v", err)
	}
}
