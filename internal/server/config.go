package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// DefaultPath is where the server's config is, as Ansible writes it.
const DefaultPath = "/etc/upkeep/server.yaml"

// MaxSize is the longest config that is read: a list of thousands of agents.
const MaxSize = 1 << 20

// Config is server.yaml.
type Config struct {
	Version int    `yaml:"version"`
	Name    string `yaml:"name"`   // the server's own full name, as in its certificate
	Listen  string `yaml:"listen"` // where agents connect, host:port; ":8443" unless it says otherwise
	TLS     TLS    `yaml:"tls"`
	// The agents that may connect, by full name. Nobody adds one in any other way (decision 18).
	Agents []string `yaml:"agents"`
}

// TLS are the server's files for the connection.
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	CA   string `yaml:"ca"`
	CRL  string `yaml:"crl"`
}

// ReadConfig reads and checks a config. Every problem is in the error, one on each line, at its key.
func ReadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return nil, err
	}
	return ParseConfig(data)
}

// ParseConfig reads a config as strictly as the agent reads its own: an unknown or duplicate key, a second document, an
// alias, or a value of the wrong kind is refused. Then each value is checked.
func ParseConfig(data []byte) (*Config, error) {
	if len(data) > MaxSize {
		return nil, fmt.Errorf("the config is longer than %d bytes", MaxSize)
	}
	var root yaml.Node
	d := yaml.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the config is empty")
		}
		return nil, fmt.Errorf("the config isn't YAML: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if err := d.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("the config has more than one YAML document; it is one")
	}
	if line := aliased(&root); line > 0 {
		return nil, fmt.Errorf("line %d: an anchor or alias; write each value out", line)
	}
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	var c Config
	if err := strict.Decode(&c); err != nil {
		return nil, fmt.Errorf("the config can't be read: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	c.defaults()
	if problems := c.check(); len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return &c, nil
}

func aliased(n *yaml.Node) int {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return n.Line
	}
	for _, c := range n.Content {
		if line := aliased(c); line > 0 {
			return line
		}
	}
	return 0
}

func (c *Config) defaults() {
	for _, x := range []struct {
		to    *string
		value string
	}{
		{&c.Listen, ":8443"},
		{&c.TLS.Cert, "/etc/upkeep/tls/server.pem"},
		{&c.TLS.Key, "/etc/upkeep/tls/server.key"},
		{&c.TLS.CA, "/etc/upkeep/tls/ca.pem"},
		{&c.TLS.CRL, "/etc/upkeep/tls/crl.pem"},
	} {
		if *x.to == "" {
			*x.to = x.value
		}
	}
}

func (c *Config) check() []string {
	var all []string
	problem := func(key, msg string, a ...any) { all = append(all, key+": "+fmt.Sprintf(msg, a...)) }
	if c.Version != 1 {
		problem("version", "%d isn't known; this server reads version 1", c.Version)
	}
	if c.Name == "" {
		problem("name", "missing; it is the server's full name, as in its certificate")
	} else if p := agentconfig.NameProblem(c.Name); p != "" {
		problem("name", "%s", p)
	}
	if host, port, err := net.SplitHostPort(c.Listen); err != nil {
		problem("listen", "%q isn't host:port, such as :8443", c.Listen)
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || host != "" && net.ParseIP(host) == nil {
		problem("listen", "%q isn't an IP address and a port, such as :8443 or 192.0.2.10:8443", c.Listen)
	}
	for _, x := range []struct{ key, path string }{{"tls.cert", c.TLS.Cert}, {"tls.key", c.TLS.Key}, {"tls.ca", c.TLS.CA}, {"tls.crl", c.TLS.CRL}} {
		if !strings.HasPrefix(x.path, "/") || path.Clean(x.path) != x.path {
			problem(x.key, "%q isn't a clean absolute path", x.path)
		}
	}
	seen := map[string]bool{}
	for i, a := range c.Agents {
		if p := agentconfig.NameProblem(a); p != "" {
			problem(fmt.Sprintf("agents[%d]", i), "%s", p)
		} else if seen[a] {
			problem(fmt.Sprintf("agents[%d]", i), "%s is there twice", a)
		}
		seen[a] = true
	}
	return all
}
