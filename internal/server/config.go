package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/identity"
)

// DefaultPath is where the server's config is.
const DefaultPath = "/etc/upkeep/server.yaml"

// User is the user the server runs as, and who its key belongs to. It isn't root.
const User = "upkeep-server"

// MaxSize is the longest config that is read: a list of thousands of agents. ReadConfig reads no more than this and one
// byte, as it reads a certificate.
const MaxSize = identity.MaxFile

// Config is server.yaml.
type Config struct {
	Version int    `yaml:"version"`
	Name    string `yaml:"name"`   // the server's own full name, as in its certificate
	Listen  string `yaml:"listen"` // where agents connect, host:port; ":8443" unless it says otherwise
	TLS     TLS    `yaml:"tls"`
	// The agents that may connect, by full name. Nobody adds one in any other way (decision 18).
	Agents []string `yaml:"agents"`
	// The port for people and their programs, such as upkeepctl. Without it, there is none.
	People *People `yaml:"people"`
}

// People is the port for people: HTTPS with the server's certificate, and an API token for each program that uses it.
type People struct {
	Listen string  `yaml:"listen"` // host:port; ":443" unless it says otherwise
	Tokens []Token `yaml:"tokens"`
}

// Token is an API token, as the server knows it: by the SHA-256 of what its holder sends, never the token itself.
type Token struct {
	Name    string `yaml:"name"`    // who has it, as the audit log says it
	Role    string `yaml:"role"`    // viewer, operator or admin
	SHA256  string `yaml:"sha256"`  // in hex
	Expires string `yaml:"expires"` // a date, such as 2027-06-30: it works until the end of the day before, in UTC
}

// The roles, each with what the one before it may do.
var roles = map[string]int{"viewer": 1, "operator": 2, "admin": 3}

// TLS are the server's files for the connection.
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	CA   string `yaml:"ca"`
	CRL  string `yaml:"crl"`
}

// ReadConfig reads and checks a config, as f checks a file before it is trusted: it is root's, and only root may write
// it. Every problem is in the error, one on each line, at its key. If the file isn't there or can't be read, the error
// is a ReadError.
func ReadConfig(path string, f agentconfig.Files) (*Config, error) {
	data, err := f.ReadFile(path)
	if errors.Is(err, agentconfig.ErrNotExist) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil, &ReadError{err}
	}
	if err != nil {
		return nil, err
	}
	return ParseConfig(data)
}

// ReadDraft reads a config that isn't in place yet, such as the one that a deployment tool checks in a temporary directory of its
// own before it puts it in place. Only the file itself is checked, and warning says what is wrong with it: the server
// refuses that once the config is in place.
func ReadDraft(path string, f agentconfig.Files) (c *Config, warning string, err error) {
	data, owner, err := f.ReadDraft(path)
	if err != nil {
		if pe := (*fs.PathError)(nil); !errors.As(err, &pe) {
			err = fmt.Errorf("%s %w", path, err)
		}
		return nil, "", &ReadError{err}
	}
	if owner != nil {
		warning = owner.Error() + "; the server refuses to start with a config that root doesn't own or that others can write"
	}
	c, err = ParseConfig(data)
	return c, warning, err
}

// ReadError is a config that isn't there, or can't be read.
type ReadError struct{ error }

func (e *ReadError) Unwrap() error { return e.error }

// Check reads the files that a config names, as New does, and says what is wrong with them. A problem keeps the server
// from starting. A file that isn't there yet is a warning, as the deployment may write it after the config; the server doesn't
// start without it either. until is when the server's certificate expires, or zero if it can't be read.
func Check(cfg *Config, f agentconfig.Files) (problems, warnings []string, until time.Time) {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	l, problems, missing := load(cfg, f, now())
	for _, m := range missing {
		warnings = append(warnings, m+"; the server doesn't start until it is there")
	}
	if len(cfg.Agents) == 0 {
		warnings = append(warnings, "agents: none; the server takes no agent")
	}
	if l.cert != nil {
		until = l.cert.NotAfter
		if len(problems) == 0 && until.Before(now().Add(agentconfig.WarnBefore)) {
			warnings = append(warnings, fmt.Sprintf("tls.cert: %s expires on %s, and nobody has renewed it", cfg.TLS.Cert,
				until.Local().Format(time.DateOnly)))
		}
	}
	return problems, warnings, until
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
		return nil, errors.New(strings.Join(inWords(err), "\n"))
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
	if c.People != nil && c.People.Listen == "" {
		c.People.Listen = ":443"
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
	listen := func(key, at, example string) {
		if host, port, err := net.SplitHostPort(at); err != nil {
			problem(key, "%q isn't host:port, such as %s", at, example)
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || host != "" && net.ParseIP(host) == nil {
			problem(key, "%q isn't an IP address and a port, such as %s or 192.0.2.10%s", at, example, example)
		}
	}
	listen("listen", c.Listen, ":8443")
	if p := c.People; p != nil {
		listen("people.listen", p.Listen, ":443")
		if p.Listen == c.Listen {
			problem("people.listen", "%s is where the agents connect; people have a port of their own (decision 19)", p.Listen)
		}
		names, sums := map[string]bool{}, map[string]bool{}
		for i, t := range p.Tokens {
			key := fmt.Sprintf("people.tokens[%d]", i)
			switch {
			case !tokenName.MatchString(t.Name):
				problem(key+".name", "%q isn't a name of 1 to 64 letters, digits, and . _ @ -", t.Name)
			case names[t.Name]:
				problem(key+".name", "%s is there twice", t.Name)
			}
			names[t.Name] = true
			if roles[t.Role] == 0 {
				problem(key+".role", "%q isn't viewer, operator or admin", t.Role)
			}
			switch {
			case !sha256Hex.MatchString(t.SHA256):
				problem(key+".sha256", "isn't 64 lowercase hex digits: the SHA-256 of the token, which upkeepctl token prints")
			case sums[t.SHA256]:
				problem(key+".sha256", "is another token's too")
			}
			sums[t.SHA256] = true
			if _, err := time.Parse(time.DateOnly, t.Expires); err != nil {
				problem(key+".expires", "%q isn't a date, such as 2027-06-30; every token has an end", t.Expires)
			}
		}
	}
	files := map[string]string{}
	for _, x := range []struct{ key, path string }{{"tls.cert", c.TLS.Cert}, {"tls.key", c.TLS.Key}, {"tls.ca", c.TLS.CA}, {"tls.crl", c.TLS.CRL}} {
		if !strings.HasPrefix(x.path, "/") || path.Clean(x.path) != x.path {
			problem(x.key, "%q isn't a clean absolute path", x.path)
		} else if other, ok := files[x.path]; ok {
			// certificates --install would write one over the other, such as the certificate over the key.
			problem(x.key, "it is %s's file too; each needs a file of its own", other)
		}
		files[x.path] = x.key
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

// TokenProblem says what is wrong with an API token's name or role, as check-config would, or nothing.
func TokenProblem(name, role string) string {
	switch {
	case !tokenName.MatchString(name):
		return fmt.Sprintf("%q isn't a name of 1 to 64 letters, digits, and . _ @ -", name)
	case roles[role] == 0:
		return fmt.Sprintf("%q isn't viewer, operator or admin", role)
	}
	return ""
}

var (
	tokenName = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	notFound  = regexp.MustCompile(`^line (\d+): field (\S+) not found in type server\.(\w+)$`)
	cannot    = regexp.MustCompile("^line (\\d+): cannot unmarshal !!(\\w+)(?: `(.*)`)? into (\\S+)$")
)

// inWords says what the YAML library found as the agent's check-config says it: an unknown key with the keys that are
// known there, and a value of the wrong kind with the kind that is wanted.
func inWords(err error) []string {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return []string{"the config can't be read: " + strings.TrimPrefix(err.Error(), "yaml: ")}
	}
	var all []string
	for _, e := range te.Errors {
		if m := notFound.FindStringSubmatch(e); m != nil {
			where, t := "here", reflect.TypeFor[Config]()
			switch m[3] {
			case "TLS":
				where, t = "in tls", reflect.TypeFor[TLS]()
			case "People":
				where, t = "in people", reflect.TypeFor[People]()
			case "Token":
				where, t = "in a token", reflect.TypeFor[Token]()
			}
			all = append(all, fmt.Sprintf("line %s: unknown key %s; the keys %s are %s", m[1], m[2], where, strings.Join(keysOf(t), ", ")))
		} else if m := cannot.FindStringSubmatch(e); m != nil {
			verb := "is"
			if m[4] == "server.TLS" {
				verb = "are"
			}
			all = append(all, fmt.Sprintf("line %s: %s, where %s %s wanted", m[1], kindOf(m[2], m[3]), wanted(m[4]), verb))
		} else {
			all = append(all, e)
		}
	}
	return all
}

func keysOf(t reflect.Type) []string {
	var keys []string
	for f := range t.Fields() {
		keys = append(keys, strings.Split(f.Tag.Get("yaml"), ",")[0])
	}
	return keys
}

// kindOf says what a YAML value is, as the library names its tag. The library shortens a long value to its first few
// characters and "...", and then it is only "a single value".
func kindOf(tag, value string) string {
	switch {
	case tag == "seq":
		return "a list"
	case tag == "map":
		return "keys and their values"
	case tag == "null":
		return "nothing"
	case value == "" || strings.HasSuffix(value, "..."):
		return "a single value"
	}
	return strconv.Quote(value)
}

// wanted says what a Go type is in the config.
func wanted(goType string) string {
	switch goType {
	case "int":
		return "a number"
	case "string":
		return "a single value"
	case "[]string":
		return "a list"
	case "server.TLS":
		return "the keys " + strings.Join(keysOf(reflect.TypeFor[TLS]()), ", ")
	}
	return goType
}
