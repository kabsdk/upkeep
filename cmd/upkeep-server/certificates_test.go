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

	// Without a CA, nothing can be checked.
	if code, out, errs := run(true, false); code != 1 || out != "" || !strings.Contains(errs, "Without it no certificate can be checked, so none is asked for") {
		t.Fatalf("%d\n%s%s", code, out, errs)
	}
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
