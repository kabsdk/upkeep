package keys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	app01    = "app01.infra.example.com"
	upkeep01 = "upkeep01.infra.example.com"
)

func made(t testing.TB, kind Kind, name string) (*Key, []byte) {
	t.Helper()
	k, err := New(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	b, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	return k, b
}

func TestFile(t *testing.T) {
	for kind, name := range map[Kind]string{Agent: app01, Server: upkeep01} {
		k, file := made(t, kind, name)
		if !strings.HasPrefix(string(file), string(kind)+" "+name+"\n-----BEGIN PRIVATE KEY-----\n") || len(file) > 700 {
			t.Errorf("%s: %d bytes", kind, len(file)) // never the key
		}
		// Whoever keeps a copy where their passwords are may get it back with other line ends, or some space around it.
		for how, f := range map[string][]byte{"as it was": file, "from Windows": bytes.ReplaceAll(file, []byte("\n"), []byte("\r\n")), "without its last line end": bytes.TrimSpace(file),
			"with a few more": append(slices.Clone(file), "\n \n"...)} {
			got, err := Read(f, kind, name)
			if err != nil || got.Hash() != k.Hash() || got.Kind != kind || got.Name != name || !got.Main.Equal(k.Main) || (kind == Server) != (got.Other != nil) || kind == Server && !got.Other.Equal(k.Other) {
				t.Errorf("%s, %s: another key, or %v", kind, how, err)
			}
		}
		if h, err := ParseHash(strings.Fields(k.Line())[2]); err != nil || h != k.Hash() || !strings.HasPrefix(k.Line(), string(kind)+" "+name+" sha256//") {
			t.Errorf("%s: %q, %v", kind, k.Line(), err)
		}
		if other, _ := made(t, kind, name); other.Hash() == k.Hash() {
			t.Errorf("%s: twice the same key", kind)
		}
	}
}

func TestReadRefuses(t *testing.T) {
	k, agent := made(t, Agent, app01)
	_, server := made(t, Server, upkeep01)
	line, key, _ := strings.Cut(string(agent), "\n")
	_, two, _ := strings.Cut(string(server), "\n")
	block := func(key any) string {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	small, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), nil)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), nil)
	for name, c := range map[string]struct {
		file string
		kind Kind
		is   string
		want string
	}{
		"empty":                    {"", Agent, app01, "is not a key's file"},
		"no key":                   {line + "\n", Agent, app01, "is not a key's file"},
		"no name":                  {key, Agent, app01, "is not a key's file"},
		"an empty first line":      {"\n" + key, Agent, app01, `its first line is not "agent app01.infra.example.com"`},
		"another name":             {"agent app02.infra.example.com\n" + key, Agent, app01, "was made for app02.infra.example.com, and this is app01.infra.example.com"},
		"another kind":             {string(agent), Server, app01, "it does not have the keys of an Upkeep server"},
		"a server's":               {string(server), Agent, upkeep01, "it does not have the keys of an agent"},
		"a server's with one":      {"server " + app01 + "\n" + key, Server, app01, "it does not have the keys of an Upkeep server"},
		"an agent's as a server's": {"server " + app01 + "\n" + key, Agent, app01, `its first line is not "agent app01.infra.example.com"`},
		"a secret as its name":     {"agent hunter2\n" + key, Agent, app01, `its first line is not "agent app01.infra.example.com"`},
		"more on the first line":   {line + " hunter2\n" + key, Agent, app01, `its first line is not "agent app01.infra.example.com"`},
		"text in between":          {line + "\nhunter2\n" + key, Agent, app01, "is not a key's file"},
		"text after it":            {string(agent) + "hunter2\n", Agent, app01, "is not a key's file"},
		"a header":                 {line + "\n" + strings.Replace(key, "\n", "\nhunter2: x\n\n", 1), Agent, app01, "is not a key's file"},
		"another type":             {line + "\n" + strings.ReplaceAll(key, "PRIVATE KEY", "HUNTER2"), Agent, app01, "is not a key's file"},
		"cut off":                  {string(agent[:len(agent)-30]), Agent, app01, "is not a key's file"},
		"a damaged one before it":  {line + "\n-----BEGIN PRIVATE KEY-----\nhunter2!\n-----END PRIVATE KEY-----\n" + key, Agent, app01, "is not a key's file"},
		"not a key":                {line + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("hunter2")})), Agent, app01, "the key in it is damaged"},
		"ML-DSA-65":                {line + "\n" + block(small), Agent, app01, "is not an ML-DSA-87 key"},
		"0.1.0's":                  {line + "\n" + block(p256), Agent, app01, "is not an ML-DSA-87 key"},
		"a server's with P-256":    {"server " + upkeep01 + "\n" + block(k.Main) + block(p256), Server, upkeep01, "it does not have the keys of an Upkeep server"},
		"a server's the wrong way": {"server " + upkeep01 + "\n" + block(p384) + block(k.Main), Server, upkeep01, "is not an ML-DSA-87 key"},
		"a server's with three":    {"server " + upkeep01 + "\n" + two + block(p384), Server, upkeep01, "it does not have the keys of an Upkeep server"},
		"far too long":             {string(agent) + strings.Repeat("\n", maxFile), Agent, app01, "is not a key's file"},
	} {
		got, err := Read([]byte(c.file), c.kind, c.is)
		if got != nil || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.Contains(strings.ToLower(err.Error()), "hunter2") {
			t.Errorf("%s: the error has what is in the file: %v", name, err)
		}
	}
	var copied *OtherMachineError
	if _, err := Read(agent, Agent, "app02.infra.example.com"); !errors.As(err, &copied) || copied.Made != app01 {
		t.Errorf("a copy: %v", err)
	}
}

func TestParseHash(t *testing.T) {
	const good = "sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0="
	h, err := ParseHash(good)
	if err != nil || h.String() != good || h.Short() != "sha256//cPB4j3+j…" {
		t.Errorf("%s, %s, %v", h, h.Short(), err)
	}
	for s, want := range map[string]string{
		"":                           "begins with sha256//",
		"SHA256" + good[6:]:          "begins with sha256//",
		"sha256:" + good[8:]:         "begins with sha256//",
		good[8:]:                     "begins with sha256//",
		good[:51]:                    "has 51 characters, and not 52: its end is missing",
		good + "=":                   "has 53 characters, and not 52",
		good[:50] + "1=":             "a character in it is wrong", // the same 32 bytes, with bits after them that decoding would drop
		good[:20] + "\n" + good[21:]: "a character in it is wrong",
		good[:20] + "-" + good[21:]:  "a character in it is wrong",
		good[:20] + " " + good[21:]:  "a character in it is wrong",
	} {
		if _, err := ParseHash(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// fixed is a key that is the same each time.
func fixed(t *testing.T, kind Kind, name string) *Key {
	t.Helper()
	main, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), bytes.Repeat([]byte{7}, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	k := &Key{Kind: kind, Name: name, Main: main}
	if kind == Server {
		if k.Other, err = ecdsa.ParseRawPrivateKey(elliptic.P384(), bytes.Repeat([]byte{7}, 48)); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

// Whoever has a proxy in front of the server, or uses curl, has its certificates in a file, and compares every byte. So these change
// with no version of Upkeep and of Go. If this fails, what makes them has to be repaired, and never the sums.
func TestCertificatesNeverChange(t *testing.T) {
	long := strings.Repeat("a", 60) + ".infra.example.com"
	for _, c := range []struct {
		kind        Kind
		name        string
		main, other string
	}{
		{Server, upkeep01, "018b64b5ae8a3d7c009173f13ec2f15b064aa7a88626ee98809c0221afcc975d", "0bf9fd14caf57245f70e56f13a422e9a4fe4c4a6996169fb67abba8b8ad632ee"},
		{Agent, app01, "30743617ddebd734423dc937ec7af2ee83259ac3ad83c5bb4defe36a0eab677f", ""},
		{Server, long, "b46f6c4b36c309d446ab313d365c464521b6773d28938068b1ab2303d092b00b", "ca03ce110b11c4b7e497d51710b365ff47e24c0344b5f6319b01f24c4373e67b"},
	} {
		k := fixed(t, c.kind, c.name)
		cert, err := k.Certificate()
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(cert.Certificate[0]); hex.EncodeToString(sum[:]) != c.main {
			t.Errorf("%s %s: %x", c.kind, c.name, sum)
		}
		if c.kind == Agent {
			continue
		}
		if cert, err = k.OtherCertificate(); err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(cert.Certificate[0]); hex.EncodeToString(sum[:]) != c.other {
			t.Errorf("%s %s, for others: %x", c.kind, c.name, sum)
		}
	}
	const line = "server upkeep01.infra.example.com sha256//ZnMgj4GlNzJJdZ8T9bEWeTDCro9AzshKWYACe1t6MV8="
	if got := fixed(t, Server, upkeep01).Line(); got != line {
		t.Errorf("the line is %q", got)
	}
}

func TestCertificate(t *testing.T) {
	k, _ := made(t, Server, upkeep01)
	pool, first := x509.NewCertPool(), []*x509.Certificate(nil)
	for _, f := range []func() (*x509.Certificate, error){
		func() (*x509.Certificate, error) { c, err := k.Certificate(); return c.Leaf, err },
		func() (*x509.Certificate, error) { c, err := k.OtherCertificate(); return c.Leaf, err },
	} {
		c, err := f()
		if err != nil {
			t.Fatal(err)
		}
		first = append(first, c)
		pool.AddCert(c)
	}
	for i, c := range first {
		for _, at := range []time.Time{time.Unix(0, 0).AddDate(31, 0, 0), time.Date(9000, 1, 1, 0, 0, 0, 0, time.UTC)} {
			if _, err := c.Verify(x509.VerifyOptions{Roots: pool, DNSName: upkeep01, CurrentTime: at}); err != nil {
				t.Errorf("%d: whoever trusts the two does not trust it in %d: %v", i, at.Year(), err)
			}
		}
		if _, err := c.Verify(x509.VerifyOptions{Roots: pool, DNSName: app01}); err == nil {
			t.Errorf("%d: it is good for another name", i)
		}
		if c.IsCA || !c.BasicConstraintsValid || c.KeyUsage != x509.KeyUsageDigitalSignature || !slices.Equal(c.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
			t.Errorf("%d: it is good for more than it should", i)
		}
		if h, err := Of(c.PublicKey); err != nil || (h == k.Hash()) != (i == 0) {
			t.Errorf("%d: %v, %v", i, h, err)
		}
	}
	agent, _ := made(t, Agent, app01)
	if c, err := agent.Certificate(); err != nil || !slices.Equal(c.Leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
		t.Errorf("an agent's: %v", err)
	}
}

func FuzzRead(f *testing.F) {
	_, agent := made(f, Agent, app01)
	_, server := made(f, Server, upkeep01)
	f.Add(agent)
	f.Add(server)
	f.Fuzz(func(t *testing.T, data []byte) {
		for kind, name := range map[Kind]string{Agent: app01, Server: upkeep01} {
			k, err := Read(data, kind, name)
			if err != nil {
				continue
			}
			again, err := k.File()
			if err != nil {
				t.Fatal(err)
			}
			if k2, err := Read(again, kind, name); err != nil || k2.Hash() != k.Hash() {
				t.Errorf("%s: written and read again it is another: %v", kind, err)
			}
			if !strings.HasPrefix(string(data), string(kind)+" "+name) {
				t.Errorf("%s: %q begins otherwise", kind, data[:20])
			}
		}
	})
}

func FuzzParseHash(f *testing.F) {
	f.Add("sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0=")
	f.Fuzz(func(t *testing.T, s string) {
		if h, err := ParseHash(s); err == nil && h.String() != s {
			t.Errorf("%q is another spelling of %s", s, h)
		}
	})
}

// What a name says of itself is cut, as it may be a whole file.
func TestLongName(t *testing.T) {
	if why := NameProblem(strings.Repeat("a", 1<<20)); why != `"`+strings.Repeat("a", 40)+`"… is longer than 253 characters` {
		t.Errorf("%.300s", why)
	}
}
