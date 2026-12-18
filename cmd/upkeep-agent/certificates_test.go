package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

func TestCertificates(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	dryRun := false
	run := func(ask bool, code int) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		if got := certificates(path, files, ask, ask && dryRun, &out, &errs); got != code {
			t.Fatalf("exit %d, want %d\n%s%s", got, code, out.String(), errs.String())
		}
		return strings.ReplaceAll(out.String(), dir, "@"), strings.ReplaceAll(errs.String(), dir, "@")
	}
	asks := func() map[string]request {
		t.Helper()
		out, _ := run(true, 0)
		var all []request
		if err := json.Unmarshal([]byte(out), &all); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		by := map[string]request{}
		for _, r := range all {
			by[r.Use] = r
		}
		return by
	}
	// What --requests --dry-run says it would ask for, and that it made nothing.
	wouldAsk := func() map[string]request {
		t.Helper()
		before, _ := os.ReadDir(filepath.Join(dir, "tls"))
		dryRun = true
		defer func() { dryRun = false }()
		by := asks()
		if after, _ := os.ReadDir(filepath.Join(dir, "tls")); len(after) != len(before) {
			t.Errorf("--dry-run made %d files", len(after)-len(before))
		}
		for _, r := range by {
			if r.CSR != "" {
				t.Errorf("--dry-run asked for %v", r)
			}
		}
		return by
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if out, _ := run(false, 0); out != "@/tls/ca.pem, the CA: good until 2036-12-17\n@/tls/crl.pem, what the CA has revoked: 0 certificates\n"+
		"@/tls/agent.pem, for the connection to the Upkeep server: good until 2027-12-17\n@/tls/lease.pem, for lease messages: good until 2027-12-17\n" {
		t.Errorf("got %s", out)
	}
	if got := asks(); len(got) > 0 {
		t.Errorf("it asks for %v", got)
	}
	if got := wouldAsk(); len(got) > 0 {
		t.Errorf("it would ask for %v", got)
	}

	// A new machine: it makes both keys, once.
	for _, f := range []string{"agent.pem", "agent.key", "lease.pem", "lease.key"} {
		if err := os.Remove(filepath.Join(dir, "tls", f)); err != nil {
			t.Fatal(err)
		}
	}
	if _, errs := run(false, 1); !strings.Contains(errs, "@/tls/lease.pem, for lease messages: @/tls/lease.key doesn't exist") {
		t.Errorf("got %s", errs)
	}
	if got := wouldAsk(); len(got) != 2 || got["lease"].To != "@/tls/lease.pem" {
		t.Errorf("it would ask for %v", got)
	}
	first := asks()
	if len(first) != 2 || first["lease"].To != "@/tls/lease.pem" || first["connection"].To != "@/tls/agent.pem" {
		t.Fatalf("it asks for %v", first)
	}
	for name, usage := range map[string]asn1.ObjectIdentifier{"connection": {1, 3, 6, 1, 5, 5, 7, 3, 2}, "lease": {1, 3, 6, 1, 5, 5, 7, 3, 36}} {
		b, _ := pem.Decode([]byte(first[name].CSR))
		csr, err := x509.ParseCertificateRequest(b.Bytes)
		if err != nil || csr.CheckSignature() != nil || !slices.Equal(csr.DNSNames, []string{testMember}) || len(csr.Extensions) != 4 {
			t.Errorf("%s: %v, %+v", name, err, csr)
			continue
		}
		var has []asn1.ObjectIdentifier
		for _, e := range csr.Extensions {
			if e.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, 37}) {
				if _, err := asn1.Unmarshal(e.Value, &has); err != nil {
					t.Error(err)
				}
			}
		}
		if len(has) != 1 || !has[0].Equal(usage) {
			t.Errorf("%s: usage %v", name, has)
		}
	}
	for _, f := range []string{"agent.key", "lease.key"} {
		if fi, err := os.Stat(filepath.Join(dir, "tls", f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", f, fi, err)
		}
	}
	key := func(r request) *ecdsa.PublicKey {
		b, _ := pem.Decode([]byte(r.CSR))
		csr, err := x509.ParseCertificateRequest(b.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return csr.PublicKey.(*ecdsa.PublicKey)
	}
	if again := asks(); !key(again["lease"]).Equal(key(first["lease"])) || key(first["lease"]).Equal(key(first["connection"])) {
		t.Error("it made another key, or one for both")
	}

	// Signed, it asks for nothing any more, until 60 days before the end.
	for name, f := range map[string]string{"connection": "agent.pem", "lease": "lease.pem"} {
		use := identitytest.ForClient
		if name == "lease" {
			use = identitytest.ForLeases
		}
		write("tls/"+f, identitytest.PEM(testCA.Issue(testMember, key(first[name]), use)))
	}
	if got := asks(); len(got) > 0 {
		t.Errorf("it asks for %v", got)
	}
	files.Now = func() time.Time { return identitytest.Now.AddDate(1, 0, -59) }
	if got := wouldAsk(); len(got) != 2 || got["lease"].Why != "it expires on 2027-12-17" {
		t.Errorf("it would ask for %v", got)
	}
	if got := asks(); len(got) != 2 || got["lease"].Why != "it expires on 2027-12-17" || !key(got["lease"]).Equal(key(first["lease"])) {
		t.Errorf("it asks for %v", got)
	}
	run(false, 0)
	files.Now = func() time.Time { return identitytest.Now.AddDate(1, 0, -29) }
	if out, _ := run(false, 0); !strings.Contains(out, "@/tls/lease.pem, for lease messages: good until 2027-12-17, which is within 30 days\n") {
		t.Errorf("got %s", out)
	}
	// A clock that is ahead.
	files.Now = func() time.Time { return identitytest.Now.AddDate(1, 0, 1) }
	if _, errs := run(false, 1); !strings.Contains(errs, "@/tls/lease.pem, for lease messages: it expired on 2027-12-17 ") || !strings.Contains(errs, ", and this machine's clock says 2027-12-18 ") {
		t.Errorf("got %s", errs)
	}
	files.Now = func() time.Time { return identitytest.Now }

	// Without the CRL it says so, and still asks for nothing; without the CA it can't check a thing, and asks for nothing
	// either. Else it would ask on every run.
	if err := os.Rename(filepath.Join(dir, "tls/crl.pem"), filepath.Join(dir, "crl.pem")); err != nil {
		t.Fatal(err)
	}
	if out, errs := run(false, 1); !strings.Contains(errs, "@/tls/crl.pem, what the CA has revoked: @/tls/crl.pem doesn't exist; until it can be used, the agent takes no lease messages\n") ||
		strings.Count(out, "good until") != 3 {
		t.Errorf("got %s%s", out, errs)
	}
	if got := asks(); len(got) > 0 {
		t.Errorf("it asks for %v", got)
	}
	if err := os.Rename(filepath.Join(dir, "crl.pem"), filepath.Join(dir, "tls/crl.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "tls/ca.pem"), filepath.Join(dir, "ca.pem")); err != nil {
		t.Fatal(err)
	}
	if out, errs := run(true, 1); out != "" || !strings.HasPrefix(errs, "@/tls/ca.pem, the CA: @/tls/ca.pem doesn't exist. Without it no certificate can be checked") {
		t.Errorf("got %s%s", out, errs)
	}
	if _, errs := run(false, 1); !strings.Contains(errs, "@/tls/crl.pem, what the CA has revoked: there is no CA to check it") {
		t.Errorf("got %s", errs)
	}
	if err := os.Rename(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "tls/ca.pem")); err != nil {
		t.Fatal(err)
	}

	// A machine whose certificate is revoked may be in somebody else's hands.
	cert := testCA.Issue(testMember, key(first["lease"]), identitytest.ForLeases)
	write("tls/lease.pem", identitytest.PEM(cert))
	write("tls/crl.pem", testCA.Revoke(cert))
	if out, errs := run(true, 1); out != "" || !strings.Contains(errs, "@/tls/lease.pem: it is revoked. Rebuild the machine") {
		t.Errorf("got %s%s", out, errs)
	}

	// One key for both uses: it says what to do, and asks for nothing with it.
	write("tls/crl.pem", testCA.Revoke())
	agent, err := os.ReadFile(filepath.Join(dir, "tls/agent.key"))
	if err != nil {
		t.Fatal(err)
	}
	write("tls/lease.key", agent)
	if err := os.Remove(filepath.Join(dir, "tls/lease.pem")); err != nil {
		t.Fatal(err)
	}
	if out, errs := run(true, 1); out != "" || !strings.Contains(errs, "@/tls/lease.pem, for lease messages: it is the connection's key too, and each use needs a key of its own. Delete @/tls/lease.key") {
		t.Errorf("got %s%s", out, errs)
	}
	// The same file for both: the agent wouldn't start with that.
	path = writeConfig(t, dir, strings.Replace(config, "lease_key: @/tls/lease.key", "lease_key: @/tls/agent.key", 1))
	if out, errs := run(true, 2); out != "" || !strings.Contains(errs, "tls.lease_key: it is tls.key's file too") {
		t.Errorf("got %s%s", out, errs)
	}
	path = writeConfig(t, dir, config)

	// A key that can't be read is never replaced.
	write("tls/crl.pem", testCA.Revoke())
	write("tls/lease.key", []byte("damaged"))
	if _, errs := run(true, 1); !strings.Contains(errs, "@/tls/lease.key is there, and can't be used") {
		t.Errorf("got %s", errs)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "tls/lease.key")); err != nil || string(b) != "damaged" {
		t.Errorf("%s, %v", b, err)
	}
}
