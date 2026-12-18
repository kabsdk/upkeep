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
}

func TestConfigRefuses(t *testing.T) {
	const good = "version: 1\nname: upkeep.example.com\n"
	for _, c := range []struct{ name, yaml, says string }{
		{"empty", "", "the config is empty"},
		{"not YAML", "version: [1", "the config isn't YAML"},
		{"two documents", good + "---\n" + good, "more than one YAML document"},
		{"an alias", "version: &v 1\nname: upkeep.example.com\n", "line 1: an anchor or alias"},
		{"an unknown key", good + "agent: [a.example.com]\n", "line 3: unknown key agent; the keys here are version, name, listen, tls, agents, people"},
		{"a duplicate key", good + "name: other.example.com\n", `mapping key "name" already defined`},
		{"a string for a number", "version: one\nname: upkeep.example.com\n", `line 1: "one", where a number is wanted`},
		{"another version", "version: 2\nname: upkeep.example.com\n", "version: 2 isn't known"},
		{"no version", "name: upkeep.example.com\n", "version: 0 isn't known"},
		{"no name", "version: 1\n", "name: missing"},
		{"a short name", "version: 1\nname: upkeep\n", "name: "},
		{"a port that isn't", good + "listen: ':http'\n", `listen: ":http" isn't an IP address and a port`},
		{"a host name", good + "listen: upkeep.example.com:8443\n", "isn't an IP address and a port"},
		{"no port", good + "listen: 192.0.2.10\n", `listen: "192.0.2.10" isn't host:port`},
		{"port 0", good + "listen: ':0'\n", "isn't an IP address and a port"},
		{"a relative path", good + "tls: {cert: tls/server.pem}\n", `tls.cert: "tls/server.pem" isn't a clean absolute path`},
		{"a certificate in the key's file", good + "tls: {cert: /etc/upkeep/tls/server.key}\n", `tls.key: it is tls.cert's file too`},
		{"a path with ..", good + "tls: {crl: /etc/upkeep/../crl.pem}\n", "tls.crl: "},
		{"an agent twice", good + "agents: [a.example.com, b.example.com, a.example.com]\n", "agents[2]: a.example.com is there twice"},
		{"an agent that isn't a name", good + "agents: [a.example.com, 'b c']\n", "agents[1]: "},
		{"too long", good + "#" + strings.Repeat("x", MaxSize) + "\n", "longer than"},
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
	} {
		if _, err := ParseConfig([]byte(c.yaml)); err == nil || err.Error() != c.says {
			t.Errorf("%q: %v", c.yaml, err)
		}
	}
}
