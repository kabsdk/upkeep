package server

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

func TestConfig(t *testing.T) {
	c, err := ParseConfig([]byte(`version: 1
name: upkeep.example.com
agents:
  - web01.example.com
  - web02.example.com
`))
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{Version: 1, Name: "upkeep.example.com", Listen: ":8443", Agents: []string{"web01.example.com", "web02.example.com"},
		TLS: TLS{Cert: "/etc/upkeep/tls/server.pem", Key: "/etc/upkeep/tls/server.key", CA: "/etc/upkeep/tls/ca.pem", CRL: "/etc/upkeep/tls/crl.pem"}}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("%+v", c)
	}
	c, err = ParseConfig([]byte(`version: 1
name: upkeep.example.com
listen: 192.0.2.10:9443
tls:
  cert: /srv/tls/s.pem
  key: /srv/tls/s.key
  ca: /srv/tls/ca.pem
  crl: /srv/tls/crl.pem
agents: []
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "192.0.2.10:9443" || c.TLS.Key != "/srv/tls/s.key" || len(c.Agents) != 0 {
		t.Fatalf("%+v", c)
	}
	c, err = ParseConfig([]byte(withSignIn))
	if err != nil {
		t.Fatal(err)
	}
	want2 := &SignIn{Issuer: "https://auth.example.com", ClientID: "upkeep", ClientSecretFile: "/etc/upkeep/sign-in.secret", URL: "https://upkeep.example.com",
		GroupsClaim: "groups", Roles: Roles{Viewer: []string{"staff"}}}
	if !reflect.DeepEqual(c.People.SignIn, want2) {
		t.Fatalf("%+v", c.People.SignIn)
	}
}

// withSignIn is a good config with a sign-in.
const withSignIn = "version: 1\nname: upkeep.example.com\npeople:\n  sign_in:\n    issuer: https://auth.example.com\n    client_id: upkeep\n" +
	"    url: https://upkeep.example.com\n    roles: {viewer: [staff]}\n"

func TestConfigRefuses(t *testing.T) {
	const good = "version: 1\nname: upkeep.example.com\n"
	for _, c := range []struct{ name, yaml, says string }{
		{"empty", "", "the config is empty"},
		{"not YAML", "version: [1", "the config isn't YAML"},
		{"two documents", good + "---\n" + good, "more than one YAML document"},
		{"an alias", "version: &v 1\nname: upkeep.example.com\n", "line 1: an anchor or alias"},
		{"an unknown key", good + "agent: [a.example.com]\n", "line 3: unknown key agent; the keys here are version, name, listen, tls, agents, people"},
		{"a key with a space", good + "my agent: x\n", "line 3: unknown key (not shown, as no key looks like that"},
		{"a key with a line break", good + "\"my\\nagent\": x\n", "line 3: unknown key (not shown, as no key looks like that"},
		{"a duplicate key", good + "name: other.example.com\n", "line 3: the key name is given twice, here and on line 2"},
		{"a string for a number", "version: one\nname: upkeep.example.com\n", `line 1: "one", where a number is wanted`},
		{"another version", "version: 2\nname: upkeep.example.com\n", "version: 2 isn't known"},
		{"no version", "name: upkeep.example.com\n", "version: 0 isn't known"},
		{"no name", "version: 1\n", "name: missing"},
		{"a short name", "version: 1\nname: upkeep\n", "name: "},
		{"a port that isn't", good + "listen: ':http'\n", `listen: ":http" isn't an IP address and a port`},
		{"a host name", good + "listen: upkeep.example.com:8443\n", "isn't an IP address and a port"},
		{"no port", good + "listen: 192.0.2.10\n", `listen: "192.0.2.10" isn't host:port, such as :8443`},
		{"no port for people", good + "people: {listen: 192.0.2.10}\n", `people.listen: "192.0.2.10" isn't host:port, such as :9443`},
		{"the agents where people are", good + "listen: \":9443\"\npeople: {}\n", "people.listen: :9443 is where the agents connect; people have a port of their own, :9443 unless this says otherwise"},
		{"port 0", good + "listen: ':0'\n", "isn't an IP address and a port"},
		{"a relative path", good + "tls: {cert: tls/server.pem}\n", `tls.cert: isn't a clean absolute path`},
		{"a certificate in the key's file", good + "tls: {cert: /etc/upkeep/tls/server.key}\n", `tls.key: it is tls.cert's file too`},
		{"a path with ..", good + "tls: {crl: /etc/upkeep/../crl.pem}\n", "tls.crl: "},
		{"an agent twice", good + "agents: [a.example.com, b.example.com, a.example.com]\n", "agents[2]: a.example.com is there twice"},
		{"an agent that isn't a name", good + "agents: [a.example.com, 'b c']\n", "agents[1]: "},
		{"too long", good + "#" + strings.Repeat("x", MaxSize) + "\n", "longer than"},
		{"an issuer without https", strings.Replace(withSignIn, "https://auth", "http://auth", 1), `people.sign_in.issuer: "http://auth.example.com" isn't`},
		{"no client", strings.Replace(withSignIn, "    client_id: upkeep\n", "", 1), `people.sign_in.client_id: "" isn't`},
		{"a page with a path", strings.Replace(withSignIn, "url: https://upkeep.example.com", "url: https://upkeep.example.com/upkeep", 1), "people.sign_in.url: "},
		{"a people certificate in the server's file", good + "people:\n  tls: {cert: /etc/upkeep/tls/server.pem, key: /etc/upkeep/people.key}\n",
			"people.tls.cert: it is tls.cert's file too"},
		{"a people key by a relative path", good + "people:\n  tls: {cert: /etc/upkeep/people.pem, key: people.key}\n",
			`people.tls.key: isn't a clean absolute path`},
		{"a people certificate without its key", good + "people:\n  tls: {cert: /etc/upkeep/people.pem}\n", "people.tls.key: missing"},
		{"an unknown key in people.tls", good + "people:\n  tls: {cert: /etc/upkeep/people.pem, ca: /etc/ssl/ca.pem}\n",
			"line 4: unknown key ca; the keys in people.tls are cert, key"},
		{"a page by a short name", strings.Replace(withSignIn, "url: https://upkeep.example.com", "url: https://upkeep", 1), "people.sign_in.url: upkeep isn't a full name"},
		{"no role", strings.Replace(withSignIn, "roles: {viewer: [staff]}", "roles: {}", 1), "people.sign_in.roles: no group has a role"},
		{"a group in two roles", strings.Replace(withSignIn, "roles: {viewer: [staff]}", "roles: {viewer: [staff], admin: [ops, staff]}", 1),
			"people.sign_in.roles.admin[1]: staff is in roles.viewer too"},
		{"a token called root", strings.Replace(withSignIn, "people:\n", "people:\n  tokens: [{name: Root, role: viewer, sha256: "+strings.Repeat("a", 64)+", expires: 2999-01-01}]\n", 1), "people.tokens[0].name: Root is what the log calls root on a machine; give the token another name"},
		{"a group twice", strings.Replace(withSignIn, "roles: {viewer: [staff]}", "roles: {viewer: [staff, staff]}", 1), "people.sign_in.roles.viewer[1]: staff is there twice"},
		{"a claim that isn't a name", withSignIn + "    groups_claim: 'a b'\n", `people.sign_in.groups_claim: "a b" isn't`},
		{"a second factor with the sign-in's client", withSignIn + "    second_factor: {client_id: upkeep}\n", "people.sign_in.second_factor.client_id: upkeep is the sign-in's own"},
		{"a second factor's secret without its client", withSignIn + "    second_factor: {client_secret_file: /etc/upkeep/x}\n", "people.sign_in.second_factor.client_secret_file: there is no client_id"},
		{"a second factor's secret by a relative path", withSignIn + "    second_factor: {client_id: b, client_secret_file: x}\n", `people.sign_in.second_factor.client_secret_file: isn't a clean`},
		{"nothing under second_factor", withSignIn + "    second_factor:\n", "line 9: people.sign_in.second_factor has nothing under it"},
		{"only a comment under it", withSignIn + "    second_factor:\n      # client_id: b\n", "write second_factor: {} if everybody signs in with two factors anyway"},
		{"two acr values", withSignIn + "    second_factor: {acr: gold silver}\n", `people.sign_in.second_factor.acr: "gold silver" isn't one value`},
		{"an unknown key of the second factor", withSignIn + "    second_factor: {amr: mfa}\n", "unknown key amr; the keys in people.sign_in.second_factor are client_id, client_secret_file, acr"},
		{"a secret by a relative path", withSignIn + "    client_secret_file: secret\n", `people.sign_in.client_secret_file: isn't a clean absolute path`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(c.yaml))
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v, and not %q", err, c.says)
			}
		})
	}
}

// Every problem is told at once, each on its own line.
func TestConfigTellsAll(t *testing.T) {
	_, err := ParseConfig([]byte("version: 2\nlisten: x\nagents: [a.example.com, a.example.com]\n"))
	if err == nil {
		t.Fatal("taken")
	}
	if lines := strings.Split(err.Error(), "\n"); len(lines) != 4 {
		t.Fatalf("%d lines: %v", len(lines), err)
	}
}

func TestReadConfig(t *testing.T) {
	dir := t.TempDir()
	f := agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir}
	p := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(p, []byte("version: 1\nname: upkeep.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(p, f); err != nil {
		t.Fatal(err)
	}
	var re *ReadError
	if _, err := ReadConfig(p+".missing", f); !errors.As(err, &re) || !errors.Is(err, agentconfig.ErrNotExist) {
		t.Fatalf("a file that isn't there: %v", err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(p, f); err == nil || errors.As(err, &re) || !strings.Contains(err.Error(), "is writable by its group and others (mode 0666)") {
		t.Fatalf("a file that others may write is a problem, and not a file that can't be read: %v", err)
	}
}

// A mistake in the YAML is said as the agent's check-config says it.
func TestConfigWords(t *testing.T) {
	for _, c := range []struct{ yaml, says string }{
		{"version: 1\nname: upkeep.example.com\nagent: [a.example.com]\n",
			"line 3: unknown key agent; the keys here are version, name, listen, tls, agents, people"},
		{"version: 1\nname: upkeep.example.com\ntls:\n  certs: /x\n", "line 4: unknown key certs; the keys in tls are cert, key, ca, crl"},
		{"version: 1\nname: upkeep.example.com\nagents: a.example.com\n", "line 3: a single value, where a list is wanted"},
		{"version: one\nname: upkeep.example.com\n", `line 1: "one", where a number is wanted`},
		{"version: 1\nname: [upkeep.example.com]\n", "line 2: a list, where a single value is wanted"},
		{"version: 1\nname: upkeep.example.com\ntls: /etc/upkeep/tls\n", "line 3: a single value, where the keys cert, key, ca, crl are wanted"},
		{withSignIn + "    secret: x\n", "line 9: unknown key secret; the keys in people.sign_in are issuer, client_id, client_secret_file, url, groups_claim, roles, second_factor"},
		{strings.Replace(withSignIn, "roles: {viewer: [staff]}", "roles: {viewers: [staff]}", 1),
			"line 8: unknown key viewers; the keys in people.sign_in.roles are viewer, operator, admin"},
	} {
		if _, err := ParseConfig([]byte(c.yaml)); err == nil || err.Error() != c.says {
			t.Errorf("%q: %v", c.yaml, err)
		}
	}
}

// Whoever gives check-config another file by mistake finds nothing of it in the log.
func TestAnotherFileIsNotRepeated(t *testing.T) {
	for name, file := range map[string]string{
		"a private key":                       "-----BEGIN PRIVATE KEY-----\nMIGHSECRETAEAAAAA\nSECRET==\n-----END PRIVATE KEY-----\n",
		"a token":                             "SECRET-3f9a\n",
		"such a key on one line":              "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "tls: {key: MIGHSECRETAEAAA==}\n",
		"such a key, folded":                  "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "tls:\n  key: -----BEGIN PRIVATE KEY-----\n    MIGHSECRET\n    -----END PRIVATE KEY-----\n",
		"such a key, in quotes":               "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "tls:\n  key: \"-----BEGIN PRIVATE KEY-----\n    MIGHSECRET\n    -----END PRIVATE KEY-----\"\n",
		"such a key, folded with >":           "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "tls:\n  key: >-\n    -----BEGIN PRIVATE KEY-----\n    MIGHSECRET\n",
		"a password that begins with *":       "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "password: *SECRETpw\n",
		"and nothing else":                    "*SECRETpw\n",
		"a password that begins with !":       "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "listen: !SECRETpw x\n",
		"such a one at the top":               "!SECRETpw x\n",
		"such a one on a number":              "version: !SECRETpw 1\n",
		"another program's keys":              "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\n" + "tls: postgres://app:SECRETpw@db/app\nconnection: postgres://app:SECRETpw@db/app\npeople: SECRETpw\n",
		"a key with a line break in it":       "\"SECRET\\npw\": x\n",
		"a number as a key":                   "4711471147114711: SECRET\n",
		"a password in an address":            strings.ReplaceAll(withSignIn, "https://", "https://app:SECRETpw@"),
		"/etc/shadow":                         "root:$y$j9T$SECRET$abc:20000:0:99999:7:::\nbin:*:19000:0:99999:7:::\n",
		"the same line twice":                 "root:$y$j9T$SECRET$abc:20000:0:99999:7:::\nroot:$y$j9T$SECRET$abc:20000:0:99999:7:::\n",
		"keys and their values":               "ssh-ed25519 AAAASECRET: x\nPASSWORD: SECRET\n",
		"a list":                              "- SECRET\n",
		"a key where its file's path belongs": "version: 1\nname: upkeep01.infra.example.com\nagents: [app01.infra.example.com]\ntls:\n  key: |\n    -----BEGIN PRIVATE KEY-----\n    MIGHSECRET\n",
	} {
		if _, err := ParseConfig([]byte(file)); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
