package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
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

	// Without the CRL it says so, and still asks for nothing. Without the CA it can't check a thing, as on a new machine,
	// and asks for both: the CA comes with them.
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
	if got := asks(); len(got) != 2 || got["lease"].Why != "there is no CA to check it" || got["lease"].CSR == "" {
		t.Errorf("it asks for %v", got)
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

// A machine that was made as a copy of another has that one's keys and certificates, and a name of its own. It never asks
// with those keys, or whoever has the first machine's could speak for this one. Without them it makes its own.
func TestCopiedMachine(t *testing.T) {
	dir, files := machine(t)
	const name = "web02.infra.example.com"
	path := writeConfig(t, dir, strings.Replace(config, "agent_name: "+testMember, "agent_name: "+name, 1))
	for _, ask := range []bool{false, true} {
		var out, errs bytes.Buffer
		code := certificates(path, files, ask, false, &out, &errs)
		if code != 1 || ask && out.Len() > 0 {
			t.Errorf("exit %d: %s", code, out.String())
		}
		for _, key := range []string{"agent.key", "lease.key"} {
			if want := `it is for "` + testMember + `", and this machine is "` + name + `" in agent_name`; !strings.Contains(errs.String(), want) ||
				!strings.Contains(errs.String(), "delete "+dir+"/tls/"+key+", and run") {
				t.Errorf("%s: it says %s", key, errs.String())
			}
			if ask {
				os.Remove(filepath.Join(dir, "tls", key))
			}
		}
	}
	var out, errs bytes.Buffer
	if code := certificates(path, files, true, false, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	var all []request
	if err := json.Unmarshal(out.Bytes(), &all); err != nil || len(all) != 2 {
		t.Fatalf("%v: %s", err, out.String())
	}
	for _, r := range all {
		b, _ := pem.Decode([]byte(r.CSR))
		csr, err := x509.ParseCertificateRequest(b.Bytes)
		if err != nil || agentKey.PublicKey.Equal(csr.PublicKey) || leaseKey.PublicKey.Equal(csr.PublicKey) {
			t.Errorf("%s: %v, or the first machine's key", r.Use, err)
		}
	}
}

func TestInstall(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	running := ""
	was := agentChanged
	t.Cleanup(func() { agentChanged = was })
	agentChanged = func() string { return running }
	run := func(in string, code int) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		if got := install(path, files, strings.NewReader(in), &out, &errs); got != code {
			t.Fatalf("exit %d, want %d\n%s%s", got, code, out.String(), errs.String())
		}
		return strings.ReplaceAll(out.String(), dir, "@"), strings.ReplaceAll(errs.String(), dir, "@")
	}
	crl := testCA.Revoke() // newer than the machine's
	signedBy := func(ca *identitytest.CA, crl []byte, all ...[2]any) string {
		t.Helper()
		s := identity.Signed{CA: string(identitytest.PEM(ca.Cert)), CRL: string(crl), Certificates: []identity.Certificate{}}
		for _, c := range all {
			s.Certificates = append(s.Certificates, identity.Certificate{Use: c[0].(string), Certificate: string(identitytest.PEM(c[1].(*x509.Certificate)))})
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	signed := func(all ...[2]any) string { return signedBy(testCA, crl, all...) }
	has := func(name string, want []byte) bool {
		b, err := os.ReadFile(filepath.Join(dir, "tls", name))
		return err == nil && bytes.Equal(b, want)
	}
	connection := testCA.Issue(testMember, &agentKey.PublicKey, identitytest.ForClient)
	lease := testCA.Issue(testMember, &leaseKey.PublicKey, identitytest.ForLeases)

	if out, _ := run(signed([2]any{"connection", connection}, [2]any{"lease", lease}), 0); out != "@/tls/crl.pem, what the CA has revoked: installed\n"+
		"@/tls/agent.pem, for the connection to the Upkeep server: installed\n@/tls/lease.pem, for lease messages: installed\n"+
		"The agent uses them once it is restarted: sudo systemctl restart upkeep-agent\n" {
		t.Errorf("got %s", out)
	}
	if !has("agent.pem", identitytest.PEM(connection)) || !has("lease.pem", identitytest.PEM(lease)) || !has("crl.pem", crl) {
		t.Error("they aren't installed")
	}
	if fi, err := os.Stat(filepath.Join(dir, "tls/lease.pem")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("%v, %v", fi, err)
	}
	if out, _ := run(signed([2]any{"lease", lease}), 0); out != "Nothing has changed: this machine has all of it already\n" {
		t.Errorf("again: %s", out)
	}
	// Again, after a run that wasn't followed by a restart: the agent says so.
	running = "@/tls/crl.pem; restart the agent"
	if out, _ := run(signed(), 0); out != "The files are in place already, but the agent doesn't use all of them yet: @/tls/crl.pem; restart the agent\n" {
		t.Errorf("not restarted: %s", out)
	}
	running = ""

	// Anything wrong, and nothing is installed.
	newer := testCA.Issue(testMember, &agentKey.PublicKey, identitytest.ForClient)
	other := identitytest.New("Upkeep CA")
	for _, c := range []struct {
		in   string
		code int
		want string
	}{
		{signed([2]any{"connection", newer}, [2]any{"lease", testCA.Issue(testMember, &agentKey.PublicKey, identitytest.ForLeases)}), 1,
			"@/tls/lease.pem, for lease messages: it is for another key than this machine's. Nothing is installed"},
		{signed([2]any{"connection", newer}, [2]any{"lease", testCA.Issue(testMember, &leaseKey.PublicKey, identitytest.ForClient)}), 1,
			"@/tls/lease.pem, for lease messages: it isn't for lease messages alone"},
		{signed([2]any{"connection", newer}, [2]any{"lease", testCA.Issue("web02.infra.example.com", &leaseKey.PublicKey, identitytest.ForLeases)}), 1,
			`not for "web01.infra.example.com" alone`},
		{signed([2]any{"connection", newer}, [2]any{"lease", other.Issue(testMember, &leaseKey.PublicKey, identitytest.ForLeases)}), 1,
			"the CA didn't sign it"},
		{signed([2]any{"connection", newer}, [2]any{"server", testCA.Issue(testMember, &leaseKey.PublicKey, identitytest.ForServer)}), 1,
			`stdin: a certificate for "server"; an agent has one for connection and one for lease`},
		{signed([2]any{"connection", newer}, [2]any{"connection", newer}), 2, `stdin: it has two certificates for "connection"`},
		{`[]`, 2, "stdin: it isn't what upkeep-ca sign prints"},
		// Another CA's folder, or an old one, that would take back what was revoked.
		{signedBy(other, other.Revoke(), [2]any{"connection", other.Issue(testMember, &agentKey.PublicKey, identitytest.ForClient)}), 1,
			"the CA that came with them isn't the one this machine has"},
		{signedBy(testCA, tlsFiles["tls/crl.pem"], [2]any{"connection", newer}), 1, "the CRL that came with them is older than the one this machine has"},
	} {
		out, errs := run(c.in, c.code)
		if out != "" || !strings.Contains(errs, c.want) {
			t.Errorf("%s: got %s%s", c.want, out, errs)
		}
		if !has("agent.pem", identitytest.PEM(connection)) || !has("crl.pem", crl) {
			t.Fatalf("%s: it installed something", c.want)
		}
	}
	// A certificate that the new CRL revokes.
	if _, errs := run(signedBy(testCA, testCA.Revoke(newer), [2]any{"connection", newer}), 1); !strings.Contains(errs, "it is revoked") {
		t.Errorf("got %s", errs)
	}

	// Without the key, as before certificates --requests.
	if err := os.Remove(filepath.Join(dir, "tls/lease.key")); err != nil {
		t.Fatal(err)
	}
	if _, errs := run(signed([2]any{"lease", lease}), 1); !strings.Contains(errs, "@/tls/lease.pem, for lease messages: this machine has no key for it") {
		t.Errorf("got %s", errs)
	}
	// A CA or CRL that is there and can't be used isn't replaced: it is compared with nothing.
	for _, f := range []string{"crl.pem", "ca.pem"} {
		good, _ := os.ReadFile(filepath.Join(dir, "tls", f))
		os.WriteFile(filepath.Join(dir, "tls", f), []byte("damaged\n"), 0o644)
		fix := map[string]string{"ca.pem": "if the CA was made again on purpose, delete @/tls/ca.pem and @/tls/crl.pem",
			"crl.pem": "Repair it, or delete it: then the CRL that comes with the certificates is taken"}[f]
		if _, errs := run(signedBy(other, other.Revoke()), 1); !strings.Contains(errs, "@/tls/"+f+" can't be used: ") ||
			!strings.Contains(errs, fix) {
			t.Errorf("%s: got %s", f, errs)
		}
		os.WriteFile(filepath.Join(dir, "tls", f), good, 0o644)
	}
	// A config that the agent can't use: it says so, and what isn't done.
	writeConfig(t, dir, strings.Replace(config, "agent_name: web01.infra.example.com", "agent_name: Web01", 1))
	if _, errs := run(signed(), 2); !strings.HasPrefix(errs, "@/agent.yaml: 2 problems; the agent can't use it, so nothing is installed\n  agent_name") {
		t.Errorf("got %s", errs)
	}
	path = writeConfig(t, dir, config)

	// A new machine, without a CA: it gets this one.
	for _, f := range []string{"ca.pem", "crl.pem"} {
		if err := os.Remove(filepath.Join(dir, "tls", f)); err != nil {
			t.Fatal(err)
		}
	}
	if out, _ := run(signedBy(other, other.Revoke()), 0); !strings.HasPrefix(out, "@/tls/ca.pem, the CA: installed\n@/tls/crl.pem, what the CA has revoked: installed\n") ||
		!has("ca.pem", identitytest.PEM(other.Cert)) {
		t.Errorf("got %s", out)
	}
}

// ca.pem is lost, and crl.pem is there: an older CRL still doesn't take its place, and neither does another CA.
func TestInstallWithoutCA(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	was := agentChanged
	t.Cleanup(func() { agentChanged = was })
	agentChanged = func() string { return "" }
	older := testCA.Revoke()
	newer := testCA.Revoke(testCA.Issue("web02.infra.example.com", &identitytest.Key().PublicKey, identitytest.ForLeases))
	caFile, crlFile := filepath.Join(dir, "tls/ca.pem"), filepath.Join(dir, "tls/crl.pem")
	if err := errors.Join(os.WriteFile(crlFile, newer, 0o644), os.Remove(caFile)); err != nil {
		t.Fatal(err)
	}
	other := identitytest.New("Upkeep CA")
	for _, c := range []struct {
		ca   *identitytest.CA
		crl  []byte
		code int
		want string
	}{
		{testCA, older, 1, "is older than the one this machine has"},
		{other, other.Revoke(), 1, caFile + " isn't there, and " + crlFile + " can't be checked with the CA that came: "},
		{testCA, newer, 0, caFile + ", the CA: installed"},
	} {
		in, _ := json.Marshal(identity.Signed{CA: string(identitytest.PEM(c.ca.Cert)), CRL: string(c.crl), Certificates: []identity.Certificate{}})
		var out, errs bytes.Buffer
		code := install(path, files, bytes.NewReader(in), &out, &errs)
		if code != c.code || !strings.Contains(out.String()+errs.String(), c.want) {
			t.Errorf("exit %d, want %d and %q:\n%s%s", code, c.code, c.want, out.String(), errs.String())
		}
		if got, _ := os.ReadFile(crlFile); !bytes.Equal(got, newer) {
			t.Fatalf("another CRL is in the place of the machine's:\n%s%s", out.String(), errs.String())
		}
	}
}

// Two CAs, as while one is replaced, and the CRL of only the old one: nothing of the new one is taken, and certificates says so.
func TestSecondCAWithoutCRL(t *testing.T) {
	dir, files := machine(t)
	path := writeConfig(t, dir, config)
	fresh := identitytest.New("Upkeep CA 2")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "tls", name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ca.pem", identitytest.PEM(testCA.Cert, fresh.Cert))
	write("agent.pem", identitytest.PEM(fresh.Issue(testMember, &agentKey.PublicKey, identitytest.ForClient)))
	write("lease.pem", identitytest.PEM(fresh.Issue(testMember, &leaseKey.PublicKey, identitytest.ForLeases)))
	write("crl.pem", testCA.Revoke())
	var out, errs bytes.Buffer
	if code := certificates(path, files, false, false, &out, &errs); code != 1 || !strings.Contains(errs.String(), "it has no CRL of ") ||
		!strings.Contains(errs.String(), "Upkeep CA 2") {
		t.Errorf("exit %d:\n%s%s", code, out.String(), errs.String())
	}
	write("crl.pem", append(testCA.Revoke(), fresh.Revoke()...))
	out.Reset()
	errs.Reset()
	if code := certificates(path, files, false, false, &out, &errs); code != 0 {
		t.Errorf("with both, exit %d:\n%s%s", code, out.String(), errs.String())
	}
}
