package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/server"
)

// The server makes its key once, for its own user, asks for a certificate for serverAuth alone, and asks again only when
// it has to.
func TestCertificates(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the server's user can't be root")
	}
	dir := t.TempDir()
	files := mine(t, dir)
	me := uint32(os.Getuid())
	files.KeyOwner = &me
	files.Now = func() time.Time { return identitytest.Now }
	was := lookupUser
	t.Cleanup(func() { lookupUser = was })
	lookupUser = func(name string) (*user.User, error) {
		if name != server.User {
			t.Fatalf("looked up %s", name)
		}
		return &user.User{Username: name, Uid: strconv.Itoa(os.Getuid())}, nil
	}
	ca := identitytest.New("Upkeep CA")
	path := filepath.Join(dir, "server.yaml")
	os.WriteFile(path, []byte(fmt.Sprintf("version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n"+
		"  cert: %[1]s/server.pem\n  key: %[1]s/server.key\n  ca: %[1]s/ca.pem\n  crl: %[1]s/crl.pem\n", dir)), 0o600)
	file := func(name string) string { return filepath.Join(dir, name) }
	run := func(ask, dryRun bool) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := certificates(path, files, ask, dryRun, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	asks := func(dryRun bool, why string) []request {
		t.Helper()
		code, out, errs := run(true, dryRun)
		var all []request
		if code != 0 || errs != "" || json.Unmarshal([]byte(out), &all) != nil || len(all) != 1 || all[0].Use != "server" ||
			all[0].To != file("server.pem") || !strings.Contains(all[0].Why, why) || (all[0].CSR == "") != dryRun {
			t.Fatalf("%d\n%s%s", code, out, errs)
		}
		return all
	}

	// Without a CA, as on a new machine, it asks: the CA comes with the certificate. That makes the key.
	asks(true, "doesn't exist")
	asks(false, "doesn't exist")
	os.Remove(file("server.key"))
	os.WriteFile(file("ca.pem"), identitytest.PEM(ca.Cert), 0o600)
	os.WriteFile(file("crl.pem"), ca.Revoke(), 0o600)

	// --dry-run makes nothing.
	asks(true, file("server.pem"))
	if _, err := os.Lstat(file("server.key")); err == nil {
		t.Fatal("a key from --dry-run")
	}

	// The key is made once, for the server's user, mode 0600.
	csr := asks(false, file("server.pem"))[0].CSR
	fi, err := os.Stat(file("server.key"))
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Sys().(*syscall.Stat_t).Uid != me {
		t.Fatalf("%v %v", fi, err)
	}
	key, _ := os.ReadFile(file("server.key"))
	if strings.Contains(csr, "PRIVATE") {
		t.Fatal("the key in the request")
	}
	block, _ := pem.Decode([]byte(csr))
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || req.CheckSignature() != nil || !slices.Equal(req.DNSNames, []string{"upkeep.example.com"}) {
		t.Fatalf("%+v %v", req, err)
	}
	asks(false, file("server.pem"))
	if again, _ := os.ReadFile(file("server.key")); !bytes.Equal(again, key) {
		t.Fatal("a new key for the same request")
	}

	// Signed, for serverAuth: good, and nothing to ask.
	pub := req.PublicKey
	cert := ca.Issue("upkeep.example.com", identityKey(t, pub), identitytest.ForServer)
	os.WriteFile(file("server.pem"), identitytest.PEM(cert), 0o600)
	if code, out, errs := run(true, false); code != 0 || strings.TrimSpace(out) != "[]" || errs != "" {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	if code, out, errs := run(false, false); code != 0 || errs != "" ||
		!strings.Contains(out, file("server.pem")+", for the Upkeep server: good until "+cert.NotAfter.Local().Format(time.DateOnly)) ||
		!strings.Contains(out, file("crl.pem")+", what the CA has revoked: 0 certificates") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}

	// Within 60 days of its end it asks for the next, with the same key.
	files.Now = func() time.Time { return cert.NotAfter.Add(-59 * 24 * time.Hour) }
	asks(false, "it expires on "+cert.NotAfter.Local().Format(time.DateOnly))
	files.Now = func() time.Time { return identitytest.Now }

	// Without --requests it says so: within 30 days of the end, and a CRL or a key that can't be used.
	files.Now = func() time.Time { return cert.NotAfter.Add(-29 * 24 * time.Hour) }
	if code, out, errs := run(false, false); code != 0 || errs != "" || !strings.Contains(out, ", which is within 30 days") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	files.Now = func() time.Time { return identitytest.Now }
	os.WriteFile(file("crl.pem"), []byte("not a CRL\n"), 0o600)
	if code, _, errs := run(false, false); code != 1 || !strings.Contains(errs, file("crl.pem")+", what the CA has revoked: ") ||
		!strings.Contains(errs, "; until it can be used, the server takes no agent") {
		t.Fatalf("%d\n%s", code, errs)
	}
	os.WriteFile(file("crl.pem"), ca.Revoke(), 0o600)
	os.Chmod(file("server.key"), 0o644)
	if code, _, errs := run(false, false); code != 1 || !strings.Contains(errs, file("server.key")+", the key: ") {
		t.Fatalf("%d\n%s", code, errs)
	}
	os.Chmod(file("server.key"), 0o600)

	// Without the CA, the certificate can't be checked, and isn't said to be good.
	os.Rename(file("ca.pem"), file("ca.away"))
	if code, out, errs := run(false, false); code != 1 || strings.Contains(out, "server.pem, for the Upkeep server: good") ||
		!strings.Contains(errs, file("server.pem")+", for the Upkeep server: there is no CA to check it") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	os.Rename(file("ca.away"), file("ca.pem"))

	// A key that this user can't read is the server's all the same: it says to run this as root, and asks nothing.
	os.Chmod(file("server.key"), 0)
	for _, ask := range []bool{false, true} {
		if code, out, errs := run(ask, false); code != 2 || (ask && out != "") || strings.Contains(out, "server.pem") ||
			!strings.HasSuffix(errs, file("server.key")+" can't be read as user "+strconv.Itoa(os.Geteuid())+"; run this as root\n") {
			t.Fatalf("%v: %d\n%s%s", ask, code, out, errs)
		}
	}
	os.Chmod(file("server.key"), 0o600)

	// A certificate for a client, or for another key, is asked for again.
	other := identitytest.Key()
	for why, c := range map[string]*x509.Certificate{
		"it isn't for the Upkeep server alone":                                      ca.Issue("upkeep.example.com", identityKey(t, pub), identitytest.ForClient),
		"it is for another key than the one in " + file("server.key"):               ca.Issue("upkeep.example.com", &other.PublicKey, identitytest.ForServer),
		`it is for ["upkeep2.example.com"], and not for "upkeep.example.com" alone`: ca.Issue("upkeep2.example.com", identityKey(t, pub), identitytest.ForServer),
	} {
		os.WriteFile(file("server.pem"), identitytest.PEM(c), 0o600)
		asks(false, why)
	}

	// A revoked one isn't: the machine is to be rebuilt.
	os.WriteFile(file("server.pem"), identitytest.PEM(cert), 0o600)
	os.WriteFile(file("crl.pem"), ca.Revoke(cert), 0o600)
	if code, out, errs := run(true, false); code != 1 || out != "" || !strings.Contains(errs, "it is revoked. Rebuild the machine") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	os.WriteFile(file("crl.pem"), ca.Revoke(), 0o600)

	// A key that others can read isn't used, nor replaced.
	os.Chmod(file("server.key"), 0o644)
	if code, out, errs := run(true, false); code != 1 || !strings.Contains(errs, file("server.key")+" is there, and can't be used: ") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	os.Remove(file("server.key"))

	// Without the server's user, no key is made.
	lookupUser = func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) }
	if code, out, errs := run(true, false); code != 1 || !strings.Contains(errs, "there is no user upkeep-server, who would own the key. Make it first") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	lookupUser = func(name string) (*user.User, error) { return &user.User{Username: name, Uid: "0"}, nil }
	if code, out, errs := run(true, false); code != 1 || !strings.Contains(errs, `user upkeep-server has the user ID "0"; it needs one of its own`) {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	if _, err := os.Lstat(file("server.key")); err == nil {
		t.Fatal("a key without the user")
	}

	// Nor in a directory that others can write.
	lookupUser = func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: strconv.Itoa(os.Getuid())}, nil
	}
	os.Mkdir(file("open"), 0o700)
	os.Chmod(file("open"), 0o777)
	os.WriteFile(path, []byte(fmt.Sprintf("version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n"+
		"  cert: %[1]s/server.pem\n  key: %[1]s/open/server.key\n  ca: %[1]s/ca.pem\n  crl: %[1]s/crl.pem\n", dir)), 0o600)
	if code, out, errs := run(true, false); code != 1 || !strings.Contains(errs, file("open")+" is writable by ") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
	if _, err := os.Lstat(file("open/server.key")); err == nil {
		t.Fatal("a key in a directory that others can write")
	}
}

// identityKey is the public key of a request, for the test CA.
func identityKey(t *testing.T, pub any) *ecdsa.PublicKey {
	t.Helper()
	k, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("%T", pub)
	}
	return k
}

// What upkeep-ca sign --server printed is installed once it is checked, and nothing else.
func TestInstall(t *testing.T) {
	dir := t.TempDir()
	files := mine(t, dir)
	me := uint32(os.Getuid())
	files.KeyOwner = &me
	files.Now = func() time.Time { return identitytest.Now }
	ca, key := identitytest.New("Upkeep CA"), identitytest.Key()
	path := filepath.Join(dir, "server.yaml")
	os.WriteFile(path, []byte(fmt.Sprintf("version: 1\nname: upkeep.example.com\nagents: [a.example.com]\ntls:\n"+
		"  cert: %[1]s/server.pem\n  key: %[1]s/server.key\n  ca: %[1]s/ca.pem\n  crl: %[1]s/crl.pem\n", dir)), 0o600)
	file := func(name string) string { return filepath.Join(dir, name) }
	os.WriteFile(file("server.key"), identitytest.KeyPEM(key), 0o600)
	crl := ca.Revoke()
	signed := func(use string, c *x509.Certificate) string {
		s := identity.Signed{CA: string(identitytest.PEM(ca.Cert)), CRL: string(crl), Certificates: []identity.Certificate{}}
		if c != nil {
			s.Certificates = append(s.Certificates, identity.Certificate{Use: use, Certificate: string(identitytest.PEM(c))})
		}
		b, _ := json.Marshal(s)
		return string(b)
	}
	run := func(in string, code int, want string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		got := install(path, files, strings.NewReader(in), &stdout, &stderr)
		if got != code || !strings.Contains(stdout.String()+stderr.String(), want) {
			t.Fatalf("exit %d, want %d and %q\n%s%s", got, code, want, stdout.String(), stderr.String())
		}
	}
	good := ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForServer)
	run(signed("server", ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForClient)), 1, "it isn't for the Upkeep server alone. Nothing is installed")
	run(signed("server", ca.Issue("upkeep.example.com", &identitytest.Key().PublicKey, identitytest.ForServer)), 1, "it is for another key than this machine's")
	run(signed("server", ca.Issue("a.example.com", &key.PublicKey, identitytest.ForServer)), 1, `not for "upkeep.example.com" alone`)
	run(signed("connection", ca.Issue("upkeep.example.com", &key.PublicKey, identitytest.ForClient)), 1, `stdin: a certificate for "connection"; the Upkeep server has one, for server`)
	run("[]", 2, "stdin: it isn't what upkeep-ca sign prints")
	for _, f := range []string{"server.pem", "ca.pem", "crl.pem"} {
		if _, err := os.Lstat(file(f)); err == nil {
			t.Fatalf("it installed %s with one that was refused", f)
		}
	}
	run(signed("server", good), 0, file("ca.pem")+", the CA: installed\n"+file("crl.pem")+", what the CA has revoked: installed\n"+
		file("server.pem")+", for the Upkeep server: installed\nThe server uses its certificate once it is restarted")
	if b, err := os.ReadFile(file("server.pem")); err != nil || !bytes.Equal(b, identitytest.PEM(good)) {
		t.Fatalf("%s, %v", b, err)
	}
	run(signed("server", good), 0, "Nothing has changed")
	// A newer CRL alone, as after a revoke: the server reads it by itself.
	first := crl
	crl = ca.Revoke()
	run(signed("", nil), 0, file("crl.pem")+", what the CA has revoked: installed\n")
	// An older one, or another CA's, is refused.
	crl = first
	run(signed("", nil), 1, "the CRL that came with them is older than the one this machine has, number 2")
	other := identitytest.New("Upkeep CA")
	b, _ := json.Marshal(identity.Signed{CA: string(identitytest.PEM(other.Cert)), CRL: string(other.Revoke()), Certificates: []identity.Certificate{}})
	run(string(b), 1, "the CA that came with them isn't the one this machine has")
	// Nor when ca.pem is lost, as the CRL is still there to compare.
	os.Remove(file("ca.pem"))
	run(signed("", nil), 1, "the CRL that came with them is older than the one this machine has, number 2")
	run(string(b), 1, file("ca.pem")+" isn't there, and "+file("crl.pem")+" can't be checked with the CA that came: ")
	// A CA that can't be used isn't replaced.
	os.WriteFile(file("ca.pem"), []byte("damaged\n"), 0o600)
	run(string(b), 1, file("ca.pem")+" can't be used: ")
	os.WriteFile(file("ca.pem"), identitytest.PEM(ca.Cert), 0o600)
	// A second CA whose CRL was forgotten, as while the CA is replaced: certificates says so, whatever the first one's revokes.
	for _, revoked := range [][]*x509.Certificate{nil, {ca.Issue("a.example.com", &identitytest.Key().PublicKey, identitytest.ForClient)}} {
		first, second := ca.Revoke(revoked...), other.Revoke()
		os.WriteFile(file("ca.pem"), identitytest.PEM(ca.Cert, other.Cert), 0o600)
		for _, c := range []struct {
			crl  []byte
			code int
		}{{first, 1}, {append(first, second...), 0}} {
			os.WriteFile(file("crl.pem"), c.crl, 0o600)
			var stdout, stderr bytes.Buffer
			if code := certificates(path, files, false, false, &stdout, &stderr); code != c.code || strings.Contains(stderr.String(), "it has no CRL of ") != (code == 1) {
				t.Errorf("exit %d, want %d:\n%s%s", code, c.code, stdout.String(), stderr.String())
			}
		}
	}
	os.WriteFile(file("ca.pem"), identitytest.PEM(ca.Cert), 0o600)
	os.WriteFile(file("crl.pem"), ca.Revoke(), 0o600)
	// One that the CA has revoked.
	crl = ca.Revoke(good)
	run(signed("server", good), 1, "it is revoked")
}
