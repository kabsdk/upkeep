package ca

import (
	"crypto/ecdsa"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

// requestWith is a request of machine with that key.
func requestWith(t *testing.T, k *ecdsa.PrivateKey, machine, name string) Request {
	t.Helper()
	csr, err := identity.Request(k, machine, Uses[name])
	if err != nil {
		t.Fatal(err)
	}
	return Request{Use: name, CSR: string(csr)}
}

// issue signs a certificate for machine's connection, and gives it with its file.
func issue(t *testing.T, ca *CA, machine string) (*x509.Certificate, string) {
	t.Helper()
	conn, _ := request(t, machine, identity.Connection)
	s, err := ca.Sign(machine, []Request{conn}, false, false, now)
	if err != nil {
		t.Fatal(err)
	}
	c, err := identity.ReadCertificate([]byte(s.Certificates[0].Certificate))
	if err != nil {
		t.Fatal(err)
	}
	return c, filepath.Join(ca.dir, "issued", machine, "connection-"+c.SerialNumber.String()+".pem")
}

func says(t *testing.T, err error, want ...string) {
	t.Helper()
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Fatalf("got %v, want %q", err, w)
		}
	}
}

// revoked/ has a certificate that crl.pem doesn't revoke, as when crl.pem was taken from before after a conflict in git.
// No machine is given that CRL, and signing it again puts it right, also for a machine that was rebuilt since: its new
// certificates stay good.
func TestCRLThatLeavesOutARevokedCertificate(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	crl := filepath.Join(dir, "crl.pem")
	before, err := os.ReadFile(crl)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := issue(t, ca, m)
	if n, err := ca.Revoke(m, now.Add(time.Minute)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	fresh, _ := request(t, m, identity.Connection)
	s, err := ca.Sign(m, []Request{fresh}, false, true, now)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, _ := identity.ReadCertificate([]byte(s.Certificates[0].Certificate))
	if err := os.WriteFile(crl, before, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ca.Sign("ldap02.example.com", nil, false, false, now.Add(time.Hour))
	says(t, err, "doesn't revoke 1 of the certificates", "upkeep-ca crl "+dir+" --key FILE")
	if n, err := ca.SignCRL(now.Add(time.Hour)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := ca.Sign("ldap02.example.com", nil, false, false, now.Add(time.Hour)); err != nil {
		t.Error(err)
	}
	if l, _ := ca.crl(); !revokes(l, old.SerialNumber) || revokes(l, rebuilt.SerialNumber) {
		t.Error("the CRL doesn't revoke the old one alone")
	}
	// Both sides of a conflict in one file.
	os.WriteFile(crl, []byte("<<<<<<< ours\n"+string(before)+"=======\n"+string(before)+">>>>>>> theirs\n"), 0o644)
	_, err = ca.Sign(m, nil, false, false, now)
	says(t, err, "as after a conflict in git", "upkeep-ca crl "+dir)
}

// crl.pem revokes a certificate that isn't in revoked/, as when only a part of the directory was committed. Then nobody
// knows whose it was, and nothing is signed, or it might be the revoked key again.
func TestRevokedCertificateThatIsntThere(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	conn, _ := request(t, m, identity.Connection)
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Revoke(m, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "revoked", "*.pem"))
	was, _ := os.ReadFile(files[0])
	os.Remove(files[0])
	_, err := ca.Sign(m, []Request{conn}, false, false, now.Add(time.Hour))
	says(t, err, "nobody knows which machine", "git log --all --name-only -- '*-", "echo lost >"+dir+"/revoked/")
	if left, _ := filepath.Glob(filepath.Join(dir, "issued", m, "*")); len(left) != 0 {
		t.Errorf("signed %v", left)
	}
	// Whatever is in the file, its name says whose it is, and that it is revoked; and only a person says that it is lost.
	os.WriteFile(files[0], nil, 0o644)
	_, err = ca.Sign("ldap02.example.com", []Request{requestWith(t, mustKey(t), "ldap02.example.com", "lease")}, false, false, now)
	says(t, err, "can't be used", "from git")
	os.WriteFile(files[0], was, 0o644)
	_, err = ca.Sign(m, []Request{conn}, false, true, now)
	says(t, err, "a key that a revoked certificate has")
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	data, err := identity.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := identity.Key(data)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Each machine has keys of its own, one for each use (decision 38): a machine that was copied from another asks with that
// one's, and whoever has them could speak for both.
func TestKeyOfAnotherMachine(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m, other = "ldap01.example.com", "ldap02.example.com"
	k := mustKey(t)
	for range 2 { // the second time as for a renewal, with the key that the machine has
		if _, err := ca.Sign(m, []Request{requestWith(t, k, m, "connection")}, false, false, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, use := range []string{"connection", "lease"} {
		_, err := ca.Sign(other, []Request{requestWith(t, k, other, use)}, false, false, now)
		says(t, err, "with the key that "+m+" has for connection", "on "+other+" delete the key for "+use)
	}
	_, err := ca.Sign(m, []Request{requestWith(t, k, m, "lease")}, false, false, now)
	says(t, err, "with the key that "+m+" has for connection")
	// Its own certificate, which isn't secret, put where another machine's are, doesn't keep it from a new one.
	files, _ := filepath.Glob(filepath.Join(dir, "issued", m, "*"))
	planted := filepath.Join(dir, "issued", "web01.example.com")
	os.Mkdir(planted, 0o755)
	data, _ := os.ReadFile(files[0])
	os.WriteFile(filepath.Join(planted, filepath.Base(files[0])), data, 0o644)
	if _, err := ca.Sign(m, []Request{requestWith(t, k, m, "connection")}, false, false, now); err != nil {
		t.Error(err)
	}
	k = mustKey(t)
	_, err = ca.Sign(other, []Request{requestWith(t, k, other, "connection"), requestWith(t, k, other, "lease")}, false, false, now)
	says(t, err, "with one key for two certificates")
	if _, err := os.Stat(filepath.Join(dir, "issued", other)); err == nil {
		t.Error("signed one of them")
	}
}

// A certificate's file that can't be read stops signing, as it may have the key that is asked for, until it is repaired
// or somebody has written down that it is lost. It doesn't keep the CRL from anybody.
func TestSignDamaged(t *testing.T) {
	ca, _, _ := newCA(t)
	_, file := issue(t, ca, "ldap01.example.com")
	os.WriteFile(file, []byte("damaged\n"), 0o644)
	const m = "ldap02.example.com"
	conn, _ := request(t, m, identity.Connection)
	_, err := ca.Sign(m, []Request{conn}, false, false, now)
	says(t, err, file+" can't be used", "echo lost >"+file)
	if _, err := ca.Sign(m, nil, false, false, now); err != nil {
		t.Error(err)
	}
	os.WriteFile(file, []byte("lost\n"), 0o644)
	if _, err := ca.Sign(m, []Request{conn}, false, false, now); err != nil {
		t.Error(err)
	}
}

// A CA that has ended signs nothing, and says so.
func TestSignAfterTheCAsEnd(t *testing.T) {
	ca, dir, _ := newCA(t)
	conn, _ := request(t, "ldap01.example.com", identity.Connection)
	_, err := ca.Sign("ldap01.example.com", []Request{conn}, false, false, now.AddDate(caYears, 0, 1))
	says(t, err, "the CA in "+dir+" ended on 2036-12-18")
	// A certificate of its last year ends with it.
	s, err := ca.Sign("ldap01.example.com", []Request{conn}, false, false, now.AddDate(caYears, -1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := identity.ReadCertificate([]byte(s.Certificates[0].Certificate)); !c.NotAfter.Equal(ca.cert.NotAfter) {
		t.Errorf("good until %s, and the CA until %s", c.NotAfter, ca.cert.NotAfter)
	}
}

// A revocation goes by the numbers in the names of the files, whatever is in them: each of the machine's certificates is
// revoked, and nobody else's.
func TestRevokeWhateverIsInTheFiles(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	one, damagedFile := issue(t, ca, m)
	two, otherFile := issue(t, ca, m)
	three, renamed := issue(t, ca, m)
	web, webFile := issue(t, ca, "web01.example.com")
	os.WriteFile(damagedFile, []byte("damaged\n"), 0o644)
	data, _ := os.ReadFile(webFile)
	os.WriteFile(otherFile, data, 0o644)
	os.Rename(renamed, filepath.Join(filepath.Dir(renamed), "connection-7.pem"))
	if n, err := ca.Revoke(m, now.Add(time.Minute)); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	l, err := ca.crl()
	if err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]*x509.Certificate{"damaged": one, "with another's certificate": two, "renamed": three} {
		if !revokes(l, c.SerialNumber) {
			t.Errorf("the one whose file is %s isn't revoked", what)
		}
	}
	if revokes(l, web.SerialNumber) {
		t.Error("another machine's certificate is revoked")
	}
	// The others get the CRL, and nothing is signed until the files are repaired.
	if _, err := ca.Sign("web01.example.com", nil, false, false, now); err != nil {
		t.Error(err)
	}
	conn, _ := request(t, "web01.example.com", identity.Connection)
	_, err = ca.Sign("web01.example.com", []Request{conn}, false, false, now)
	says(t, err, dir+"/revoked/", "can't be used")
	// Again, nothing is left to do.
	if n, err := ca.Revoke(m, now.Add(time.Hour)); err != nil || n != 0 {
		t.Error(n, err)
	}
}

// Whatever stops a revocation stops it before anything is moved.
func TestRevokeStopsBeforeItMoves(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	_, file := issue(t, ca, m)
	crl := filepath.Join(dir, "crl.pem")
	was, _ := os.ReadFile(crl)
	stops := func(want string) {
		t.Helper()
		_, err := ca.Revoke(m, now.Add(time.Minute))
		says(t, err, want)
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%s, and the certificate was moved", want)
		}
	}
	os.WriteFile(crl, []byte("<<<<<<< ours\n"), 0o644)
	stops("isn't one CRL")
	os.WriteFile(crl, was, 0o644)
	stray := filepath.Join(dir, "revoked", "notes.txt")
	os.WriteFile(stray, []byte("x"), 0o644)
	stops("notes.txt isn't a certificate")
	os.Remove(stray)
	another, _, _ := newCA(t)
	_, theirs := issue(t, another, m)
	data, _ := os.ReadFile(theirs)
	mine, _ := os.ReadFile(file)
	os.WriteFile(file, data, 0o644)
	stops("this CA didn't sign")
	os.WriteFile(file, mine, 0o644)
	// Cut off after the files were moved, and run again.
	if err := os.Rename(file, filepath.Join(dir, "revoked", m+"-"+filepath.Base(file))); err != nil {
		t.Fatal(err)
	}
	if n, err := ca.Revoke(m, now.Add(time.Minute)); err != nil || n != 1 {
		t.Error(n, err)
	}
}
