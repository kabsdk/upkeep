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
	run := func(ask bool, code int) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		if got := certificates(path, files, ask, &out, &errs); got != code {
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
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if out, _ := run(false, 0); out != "@/tls/agent.pem, for the connection to the Upkeep server: good until 2027-12-17\n@/tls/lease.pem, for lease messages: good until 2027-12-17\n" {
		t.Errorf("got %s", out)
	}
	if got := asks(); len(got) > 0 {
		t.Errorf("it asks for %v", got)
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
	if got := asks(); len(got) != 2 || got["lease"].Why != "it expires on 2027-12-17" || !key(got["lease"]).Equal(key(first["lease"])) {
		t.Errorf("it asks for %v", got)
	}
	run(false, 0)
	files.Now = func() time.Time { return identitytest.Now }

	// A machine whose certificate is revoked may be in somebody else's hands.
	cert := testCA.Issue(testMember, key(first["lease"]), identitytest.ForLeases)
	write("tls/lease.pem", identitytest.PEM(cert))
	write("tls/crl.pem", testCA.Revoke(cert))
	if out, errs := run(true, 1); out != "" || !strings.Contains(errs, "@/tls/lease.pem: it is revoked. Rebuild the machine") {
		t.Errorf("got %s%s", out, errs)
	}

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
