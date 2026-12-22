package ca

import (
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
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
	if n, _, err := ca.Revoke(m, now.Add(time.Minute)); err != nil || n != 1 {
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
	if r, err := ca.SignCRL(now.Add(time.Hour)); err != nil || *r != (Resigned{Before: 1, LeftOut: 1, Revokes: 1}) {
		t.Fatal(r, err)
	}
	if _, err := ca.Sign("ldap02.example.com", nil, false, false, now.Add(time.Hour)); err != nil {
		t.Error(err)
	}
	if l, _ := ca.crl(); !revokes(l, old.SerialNumber) || revokes(l, rebuilt.SerialNumber) {
		t.Error("the CRL doesn't revoke the old one alone")
	}
}

// conflict is what git leaves of a file that two branches changed: the lines at the start and the end that both have, and
// what each has between them. With before, as with merge.conflictStyle=diff3, also what both had.
func conflict(ours, before, theirs string) string {
	a, b := strings.SplitAfter(ours, "\n"), strings.SplitAfter(theirs, "\n")
	start, end := 0, 0
	for a[start] == b[start] {
		start++
	}
	for a[len(a)-1-end] == b[len(b)-1-end] {
		end++
	}
	base := ""
	if before != "" {
		base = "||||||| 1234567\n" + strings.Join(strings.SplitAfter(before, "\n")[1:3], "")
	}
	return strings.Join(a[:start], "") + "<<<<<<< HEAD\n" + strings.Join(a[start:len(a)-end], "") + base + "=======\n" +
		strings.Join(b[start:len(b)-end], "") + ">>>>>>> theirs\n" + strings.Join(a[len(a)-end:], "")
}

// Two people revoke on two branches, and one leaves the new file in revoked/ out of the commit. The revocation is only on that
// side of the conflict in crl.pem, and signing the CRL again keeps both sides'.
func TestCRLWithAConflict(t *testing.T) {
	for _, diff3 := range []bool{false, true} {
		ca, dir, _ := newCA(t)
		crl := filepath.Join(dir, "crl.pem")
		one, _ := issue(t, ca, "ldap01.example.com")
		two, _ := issue(t, ca, "ldap02.example.com")
		read := func() string {
			t.Helper()
			data, err := os.ReadFile(crl)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		before := read()
		if _, _, err := ca.Revoke("ldap01.example.com", now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		ours := read()
		os.WriteFile(crl, []byte(before), 0o644)
		if err := os.RemoveAll(filepath.Join(dir, "revoked")); err != nil { // git commit -a leaves new files out
			t.Fatal(err)
		}
		if _, _, err := ca.Revoke("ldap02.example.com", now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		theirs := read()
		last, _ := ca.crl()
		if !diff3 {
			before = ""
		}
		merged := conflict(ours, before, theirs)
		if strings.Count(merged, "-----BEGIN") != 1 {
			t.Fatal("git leaves the first line, which both sides have, outside the conflict")
		}
		os.WriteFile(crl, []byte(merged), 0o644)
		_, err := ca.Sign("web01.example.com", nil, false, false, now)
		says(t, err, "has more than one CRL, as after a conflict in git", "Leave it as it is, and run upkeep-ca crl "+dir)
		_, _, err = ca.Revoke("ldap02.example.com", now)
		says(t, err, "has more than one CRL")
		// The clock is behind: the number still goes past both.
		if r, err := ca.SignCRL(now); err != nil || *r != (Resigned{Before: 2, LeftOut: 0, Revokes: 2}) {
			t.Fatal(r, err)
		}
		l, err := ca.crl()
		if err != nil || !revokes(l, one.SerialNumber) || !revokes(l, two.SerialNumber) || l.Number.Cmp(last.Number) <= 0 {
			t.Errorf("number %v after %v, and it revokes %d: %v", l.Number, last.Number, len(l.RevokedCertificateEntries), err)
		}
		// One side that is damaged isn't passed over.
		merged = conflict(ours, "", strings.Replace(theirs, "\nMI", "\nM!", 1))
		os.WriteFile(crl, []byte(merged), 0o644)
		_, err = ca.SignCRL(now)
		says(t, err, crl+" is damaged", "Take the newest whole one from git")
		if read() != merged {
			t.Error("it was written over")
		}
	}
}

// crl.pem is missing: a revocation may be nowhere else, so nothing takes it for empty until a person says that it is lost.
func TestCRLMissing(t *testing.T) {
	ca, dir, _ := newCA(t)
	crl := filepath.Join(dir, "crl.pem")
	os.Remove(crl)
	// Cut off when the CA was made: nothing was signed, so nothing is missing.
	if r, err := ca.SignCRL(now); err != nil || *r != (Resigned{}) {
		t.Fatal(r, err)
	}
	const m = "ldap01.example.com"
	_, file := issue(t, ca, m)
	refused := func(want string) {
		t.Helper()
		_, err := ca.Sign("web01.example.com", nil, false, false, now)
		says(t, err, want)
		_, _, err = ca.Revoke(m, now)
		says(t, err, want)
		if _, err := os.Stat(file); err != nil {
			t.Error("the certificate was moved")
		}
	}
	os.Remove(crl)
	refused(crl + " isn't there. Take the newest whole one from git")
	_, err := ca.SignCRL(now)
	says(t, err, crl+" isn't there", "echo lost >"+crl)
	os.WriteFile(crl, []byte("lost\n"), 0o644)
	refused("there is no CRL in " + dir + ". Run upkeep-ca crl " + dir)
	if r, err := ca.SignCRL(now); err != nil || *r != (Resigned{}) {
		t.Fatal(r, err)
	}
	if n, _, err := ca.Revoke(m, now); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// Also when there are only revoked ones.
	os.Remove(crl)
	_, err = ca.SignCRL(now)
	says(t, err, crl+" isn't there")
}

// While one upkeep-ca is in the directory, no other reads or changes it: a machine that is revoked would else keep what is
// signed for it at the same moment.
func TestOneAtATime(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m = "ldap01.example.com"
	_, file := issue(t, ca, m)
	conn, _ := request(t, m, identity.Connection)
	was := lockWait
	t.Cleanup(func() { lockWait = was })
	lockWait = 50 * time.Millisecond
	unlock, err := ca.lock()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ca.Sign(m, []Request{conn}, false, false, now)
	says(t, err, "another upkeep-ca", dir)
	_, _, err = ca.Revoke(m, now)
	says(t, err, "another upkeep-ca")
	_, err = ca.SignCRL(now)
	says(t, err, "another upkeep-ca")
	if files, _ := filepath.Glob(filepath.Join(dir, "*", m, "*")); len(files) != 1 || files[0] != file {
		t.Errorf("in the directory: %v", files)
	}
	// One that waits goes on once the other has ended.
	lockWait = was
	time.AfterFunc(50*time.Millisecond, unlock)
	if n, _, err := ca.Revoke(m, now); err != nil || n != 1 {
		t.Error(n, err)
	}
	if all, _ := os.ReadDir(dir); len(all) != 4 {
		t.Errorf("in the directory: %v", all)
	}
}

// Whoever can push to the directory names what is in it. A name that isn't a machine's is refused, and shown as text.
func TestNamesInTheDirectory(t *testing.T) {
	ca, dir, _ := newCA(t)
	const m, bad = "ldap01.example.com", "x\x1b[2J;reboot"
	conn, _ := request(t, m, identity.Connection)
	refused := func(path, want string) {
		t.Helper()
		_, err := ca.Sign(m, []Request{conn}, false, false, now)
		says(t, err, want, `x\x1b[2J;reboot`)
		if strings.Contains(err.Error(), bad) {
			t.Errorf("shown as it is: %q", err)
		}
		os.RemoveAll(path)
	}
	path := filepath.Join(dir, "issued", bad)
	os.Mkdir(path, 0o755)
	os.WriteFile(filepath.Join(path, "connection-5.pem"), []byte("x"), 0o644)
	refused(path, "which isn't a machine's name")
	path = filepath.Join(dir, "revoked", bad+"-connection-5.pem")
	os.WriteFile(path, []byte("x"), 0o644)
	refused(path, "isn't named after a machine")
	path = filepath.Join(dir, "revoked", bad)
	os.WriteFile(path, []byte("x"), 0o644)
	refused(path, "isn't a certificate")
	c, file := issue(t, ca, m)
	data, _ := os.ReadFile(file)
	path = filepath.Join(dir, "revoked", bad) // a revoked certificate under another name counts all the same
	os.WriteFile(path, data, 0o644)
	refused(path, "doesn't revoke 1 of the certificates")
	os.WriteFile(filepath.Join(filepath.Dir(file), bad), []byte("x"), 0o644)
	_, _, err := ca.Revoke(m, now)
	says(t, err, `x\x1b[2J;reboot`, "Nothing is revoked yet")
	os.Remove(filepath.Join(filepath.Dir(file), bad))
	// The word for a machine that nobody knows is a name.
	os.WriteFile(filepath.Join(dir, "revoked", "unknown-connection-5.pem"), []byte("lost\n"), 0o644)
	if _, _, err := ca.Revoke(m, now); err != nil {
		t.Error(err)
	}
	if l, _ := ca.crl(); !revokes(l, c.SerialNumber) {
		t.Error("it isn't revoked")
	}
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
	if _, _, err := ca.Revoke(m, now.Add(time.Minute)); err != nil {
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
	four, foreign := issue(t, ca, m)
	web, webFile := issue(t, ca, "web01.example.com")
	os.WriteFile(damagedFile, []byte("damaged\n"), 0o644)
	data, _ := os.ReadFile(webFile)
	os.WriteFile(otherFile, data, 0o644)
	os.Rename(renamed, filepath.Join(filepath.Dir(renamed), "connection-7.pem"))
	another, _, _ := newCA(t)
	theirs, theirFile := issue(t, another, m)
	data, _ = os.ReadFile(theirFile)
	os.WriteFile(foreign, data, 0o644)
	n, odd, err := ca.Revoke(m, now.Add(time.Minute))
	if err != nil || n != 4 || len(odd) != 4 {
		t.Fatal(n, odd, err)
	}
	if all := errors.Join(odd...).Error(); !strings.Contains(all, m+"-"+filepath.Base(foreign)+" can't be used: this CA didn't sign the certificate in it") {
		t.Error(all)
	}
	l, err := ca.crl()
	if err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]*x509.Certificate{"damaged": one, "with another's certificate": two, "renamed": three,
		"with another CA's certificate": four} {
		if !revokes(l, c.SerialNumber) {
			t.Errorf("the one whose file is %s isn't revoked", what)
		}
	}
	if revokes(l, web.SerialNumber) || revokes(l, theirs.SerialNumber) {
		t.Error("another machine's certificate is revoked, or another CA's")
	}
	// The others get the CRL, and nothing is signed until the files are repaired.
	if _, err := ca.Sign("web01.example.com", nil, false, false, now); err != nil {
		t.Error(err)
	}
	conn, _ := request(t, "web01.example.com", identity.Connection)
	_, err = ca.Sign("web01.example.com", []Request{conn}, false, false, now)
	says(t, err, dir+"/revoked/", "can't be used")
	// Again, nothing is left to do.
	if n, _, err := ca.Revoke(m, now.Add(time.Hour)); err != nil || n != 0 {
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
		_, _, err := ca.Revoke(m, now.Add(time.Minute))
		says(t, err, want)
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%s, and the certificate was moved", want)
		}
	}
	os.WriteFile(crl, []byte("<<<<<<< ours\n"), 0o644)
	stops("is damaged")
	os.WriteFile(crl, was, 0o644)
	stray := filepath.Join(dir, "revoked", "notes.txt")
	os.WriteFile(stray, []byte("x"), 0o644)
	stops("notes.txt\" isn't a certificate")
	os.Remove(stray)
	// Cut off after the files were moved, and run again.
	if err := os.Rename(file, filepath.Join(dir, "revoked", m+"-"+filepath.Base(file))); err != nil {
		t.Fatal(err)
	}
	if n, _, err := ca.Revoke(m, now.Add(time.Minute)); err != nil || n != 1 {
		t.Error(n, err)
	}
}
