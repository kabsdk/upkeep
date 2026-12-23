package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

// The CA is made once; a machine's requests, as the agent prints them, are signed, and printed for the deployment to
// install; revoked, the machine gets nothing more until it has been rebuilt.
func TestCommands(t *testing.T) {
	dir, key := t.TempDir(), filepath.Join(t.TempDir(), "ca.key")
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	said := "" // on stderr
	cmd := func(stdin string, want int, args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if got := run(args, strings.NewReader(stdin), &out, &errs, now); got != want {
			t.Fatalf("upkeep-ca %v = %d, want %d: %s%s", args, got, want, out.String(), errs.String())
		}
		if said = errs.String(); want != 0 {
			return out.String() + said
		}
		return out.String()
	}
	cmd("", 0, "init", dir, "--key", key)
	cmd("", 1, "init", dir, "--key", filepath.Join(t.TempDir(), "k"))
	cmd("", 2, "sign", dir, "--key", key) // no machine

	const m = "ldap01.example.com"
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, _ := identity.Request(k, m, identity.Connection)
	asked, _ := json.Marshal([]map[string]string{{"use": "connection", "file": "/etc/upkeep/tls/agent.pem", "why": "none yet",
		"csr": string(csr)}})
	signed, err := identity.ReadSigned(strings.NewReader(cmd(string(asked), 0, "sign", dir, m, "--key", key)))
	if err != nil || len(signed.Certificates) != 1 || signed.Certificates[0].Use != "connection" ||
		!strings.HasPrefix(signed.Certificates[0].Certificate, "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("signed %+v, %v", signed, err)
	}
	if !strings.HasPrefix(said, "Signed for "+m+": for connection, number ") ||
		!strings.HasSuffix(said, ", good until 2027-12-18. Commit all of "+dir+", new files too. The CRL that comes with it revokes 0 certificates.\n") {
		t.Errorf("it says %s", said)
	}
	// Nothing asked: the CA and its CRL all the same, so that a machine gets the CRL.
	signed, err = identity.ReadSigned(strings.NewReader(cmd("[]", 0, "sign", dir, m, "--key", key)))
	if err != nil || len(signed.Certificates) != 0 || !strings.HasPrefix(signed.CRL, "-----BEGIN X509 CRL-----") {
		t.Errorf("nothing asked: %+v, %v", signed, err)
	}
	if said != "" { // a timer may send it to somebody
		t.Errorf("nothing was signed, and it says %s", said)
	}
	cmd(string(asked), 1, "sign", dir, "ldap02.example.com", "--key", key) // another machine's request
	if got := cmd("", 0, "revoke", dir, m, "--key", key); !strings.HasPrefix(got, "Revoked 1 certificate of "+m+". Commit all of ") {
		t.Errorf("revoke: %s", got)
	}
	if got := cmd("", 0, "revoke", dir, m, "--key", key); !strings.HasPrefix(got, "Nothing new was revoked: ") ||
		!strings.Contains(got, "If "+m+" has had a certificate since, "+dir+" isn't up to date") {
		t.Errorf("revoke again: %s", got)
	}
	if got := cmd(string(asked), 1, "sign", dir, m, "--key", key); !strings.Contains(got, "--rebuilt") {
		t.Errorf("after revoke: %s", got)
	}
	// Rebuilt, with a new key.
	if got := cmd(string(asked), 1, "sign", dir, m, "--key", key, "--rebuilt"); !strings.Contains(got, "a key that a revoked certificate has") {
		t.Errorf("the revoked key: %s", got)
	}
	k, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, _ = identity.Request(k, m, identity.Connection)
	asked, _ = json.Marshal([]map[string]string{{"use": "connection", "csr": string(csr)}})
	cmd(string(asked), 0, "sign", dir, m, "--key", key, "--rebuilt")

	// A revoke that was cut off, or crl.pem taken from before: crl says how many the one before left out.
	crl := filepath.Join(dir, "crl.pem")
	was, _ := os.ReadFile(crl)
	resign := func(want string) {
		t.Helper()
		if got := cmd("", 0, "crl", dir, "--key", key); !strings.HasPrefix(got, "Signed "+crl+" again. "+want+" Commit it. ") {
			t.Errorf("crl: %s", got)
		}
	}
	resign("The one before left nothing out.")
	os.WriteFile(filepath.Join(dir, "revoked", m+"-lease-5.pem"), []byte("damaged\n"), 0o644)
	resign("The one before left out 1 certificate, and this one revokes it too.")
	os.WriteFile(filepath.Join(dir, "revoked", m+"-lease-6.pem"), []byte("lost\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "revoked", m+"-lease-7.pem"), []byte("lost\n"), 0o644)
	resign("The one before left out 2 certificates, and this one revokes them too.")
	now2, _ := os.ReadFile(crl)
	os.WriteFile(crl, []byte("<<<<<<< HEAD\n"+string(was)+"=======\n"+string(now2)+">>>>>>> theirs\n"), 0o644)
	resign("It revokes 4 certificates: all that each side of the conflict did, and all that is in revoked.")
	os.WriteFile(crl, []byte("lost\n"), 0o644)
	resign("There was none before it: it revokes 4 certificates, all that is in revoked, and nothing else.")
	// A file that can't be used is said where it is revoked.
	cmd("", 0, "revoke", dir, m, "--key", key)
	if !strings.Contains(said, m+"-lease-5.pem can't be used: ") || !strings.HasSuffix(said, "The number in its name is revoked all the same.\n") {
		t.Errorf("revoke with a damaged file: %s", said)
	}
	os.WriteFile(filepath.Join(dir, "revoked", m+"-lease-5.pem"), []byte("lost\n"), 0o644)
	// What a name or a file says is one line of text in the terminal.
	if got := cmd("", 1, "crl", dir+"\x1b[2J\n", "--key", key); strings.ContainsAny(strings.TrimSuffix(got, "\n"), "\x1b\n") {
		t.Errorf("shown as it is: %q", got)
	}
	// The CA's last year.
	now = now.AddDate(9, 0, 1)
	cmd("[]", 0, "sign", dir, "web01.example.com", "--key", key)
	if !strings.HasPrefix(said, "The CA itself ends on 2036-12-18, and no certificate is good for longer. ") {
		t.Errorf("in the CA's last year: %s", said)
	}
}
