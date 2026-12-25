package server

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/text"
)

// DefaultPath is where the server's config is.
const DefaultPath = "/etc/upkeep/server.yaml"

// User is the user the server runs as, and who its key belongs to. It isn't root.
const User = keys.ServerUser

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

// People is the port for people: HTTPS with the server's certificate, an API token for each program that uses it, and
// the page, which people sign in to with OIDC.
type People struct {
	Listen string `yaml:"listen"` // host:port; ":9443" unless it says otherwise (decision 78)
	// A certificate that browsers can check, such as one from the organisation's own web CA, and its key. Without it, the
	// port has the server's certificate, which only programs given the Upkeep CA, such as upkeepctl, can check.
	TLS    *PeopleTLS `yaml:"tls"`
	Tokens []Token    `yaml:"tokens"`
	// How people sign in to the page with a browser. Without it, the page says that nobody can.
	SignIn *SignIn `yaml:"sign_in"`
}

// SignIn is how people sign in to the page: OIDC, with the role that the groups they are in give them (decision 19).
type SignIn struct {
	Issuer   string `yaml:"issuer"`    // the OIDC provider, https://, as its discovery document names itself
	ClientID string `yaml:"client_id"` // the Upkeep server's, at the provider
	// A file with the client's secret, which only the server's user may read, as its key; /etc/upkeep/sign-in.secret
	// unless it says otherwise.
	ClientSecretFile string `yaml:"client_secret_file"`
	// The page's address as browsers reach it, https://name or https://name:port. The provider sends them back to
	// URL/sign-in/done, which it has to know as the client's redirect URI.
	URL string `yaml:"url"`
	// The ID token's claim with the groups that someone is in; groups unless it says otherwise.
	GroupsClaim string `yaml:"groups_claim"`
	Roles       Roles  `yaml:"roles"`
	// How somebody confirms with a second factor that they may change something, once a session. Without it, a session can
	// only look.
	SecondFactor *SecondFactor `yaml:"second_factor"`
}

// SecondFactor is how the server asks the provider for a sign-in with a second factor. The ID token has to say that there
// was one: with mfa among its amr, or with the acr that was asked for.
type SecondFactor struct {
	// Another client of the provider, which lets people in to it only with a second factor, and the file with its secret;
	// or the sign-in's own client, if the provider goes by acr_values, or asks everybody for one anyway.
	ClientID         string `yaml:"client_id"`
	ClientSecretFile string `yaml:"client_secret_file"`
	// What the provider calls such a sign-in: the server asks for it in acr_values, and the ID token's acr has to be it.
	ACR string `yaml:"acr"`
}

// Roles are the groups whose members have each role. Somebody in none of them can't sign in.
type Roles struct {
	Viewer   []string `yaml:"viewer"`
	Operator []string `yaml:"operator"`
	Admin    []string `yaml:"admin"`
}

// PeopleTLS is the people port's own certificate. The server reads the files again when they change, so a renewed
// certificate needs no restart.
type PeopleTLS struct {
	Cert string `yaml:"cert"` // the certificate, then any intermediate ones, in PEM
	Key  string `yaml:"key"`  // its key, which only the server's user may read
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
	if l.ca != nil {
		for _, name := range l.ca.WithoutCRL() {
			warnings = append(warnings, fmt.Sprintf("tls.crl: %s has no CRL of %s, which is in %s; until it has, the server takes no agent with "+
				"a certificate of that CA", cfg.TLS.CRL, name, cfg.TLS.CA))
		}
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
	if p := l.people; p != nil {
		leaf := p.cert.Leaf
		if err := peopleDates(leaf, now()); err != nil {
			warnings = append(warnings, fmt.Sprintf("people.tls.cert: %s: %v; browsers refuse it, and the people port shows it until it is renewed",
				cfg.People.TLS.Cert, err))
		} else if leaf.NotAfter.Before(now().Add(14 * 24 * time.Hour)) {
			warnings = append(warnings, fmt.Sprintf("people.tls.cert: %s expires on %s", cfg.People.TLS.Cert, leaf.NotAfter.Local().Format(time.DateOnly)))
		}
		if in := cfg.People.SignIn; in != nil {
			if u, err := url.Parse(in.URL); err == nil && leaf.VerifyHostname(u.Hostname()) != nil {
				warnings = append(warnings, fmt.Sprintf("people.tls.cert: %s isn't for %s, the page's address in people.sign_in.url; "+
					"browsers refuse it there, unless a proxy in front has the page", cfg.People.TLS.Cert, u.Hostname()))
			}
		}
	}
	if cfg.People != nil {
		for _, t := range cfg.People.Tokens {
			if end, err := time.Parse(time.DateOnly, t.Expires); err == nil && !now().Before(end) {
				warnings = append(warnings, fmt.Sprintf("people.tokens: %s expired on %s, and the server refuses it", t.Name, t.Expires))
			}
		}
	}
	if p := cfg.People; p != nil {
		if elsewhere := p.PageElsewhere(); elsewhere != "" {
			warnings = append(warnings, elsewhere)
		}
	}
	return problems, warnings, until
}

// PageElsewhere is a warning if people.sign_in.url leads to another port than the page's, and nothing says that a proxy has it there.
func (p *People) PageElsewhere() string {
	if p.SignIn == nil {
		return ""
	}
	host, mine, _ := net.SplitHostPort(p.Listen)
	u, err := url.Parse(p.SignIn.URL)
	// On this machine alone, only a proxy can have the page at the URL.
	if err != nil || cmp.Or(u.Port(), "443") == mine || net.ParseIP(host).IsLoopback() {
		return ""
	}
	return fmt.Sprintf("people.sign_in.url's port is %s, and the server has the page on %s: browsers find nothing there, unless a proxy in front leads to it",
		cmp.Or(u.Port(), "443"), mine)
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
		return nil, fmt.Errorf("the config isn't YAML: %s", agentconfig.NoAlias(strings.TrimPrefix(err.Error(), "yaml: ")))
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
	if line := nothing(&root, "people", "sign_in", "second_factor"); line > 0 {
		return nil, fmt.Errorf("line %d: people.sign_in.second_factor has nothing under it. Give it the client_id of the client "+
			"that asks for a second factor, or the acr that stands for one; write second_factor: {} if everybody signs in with two "+
			"factors anyway; or leave it out, and the page can only look", line)
	}
	c.defaults()
	if problems := c.check(); len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return &c, nil
}

// nothing is the line of the key at this path if it is there without a value, which the decoder takes for a key that isn't
// there; or 0.
func nothing(n *yaml.Node, path ...string) int {
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		n = n.Content[0]
	}
	for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
		if k, v := n.Content[i], n.Content[i+1]; k.Value == path[0] {
			if len(path) > 1 {
				return nothing(v, path[1:]...)
			}
			if v.Tag == "!!null" {
				return k.Line
			}
		}
	}
	return 0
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
		c.People.Listen = ":9443"
	}
	if c.People != nil && c.People.SignIn != nil {
		in := c.People.SignIn
		in.ClientSecretFile = cmp.Or(in.ClientSecretFile, "/etc/upkeep/sign-in.secret")
		in.GroupsClaim = cmp.Or(in.GroupsClaim, "groups")
		if two := in.SecondFactor; two != nil && two.ClientID != "" {
			two.ClientSecretFile = cmp.Or(two.ClientSecretFile, "/etc/upkeep/second-factor.secret")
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
	listen := func(key, at, example string) {
		if host, port, err := net.SplitHostPort(at); err != nil {
			problem(key, "%q isn't host:port, such as %s", at, example)
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || host != "" && net.ParseIP(host) == nil {
			problem(key, "%q isn't an IP address and a port, such as %s or 192.0.2.10%s", at, example, example)
		}
	}
	listen("listen", c.Listen, ":8443")
	if p := c.People; p != nil {
		listen("people.listen", p.Listen, ":9443")
		if p.Listen == c.Listen {
			problem("people.listen", "%s is where the agents connect; people have a port of their own, :9443 unless this says otherwise (decision 19)", p.Listen)
		}
		names, sums := map[string]bool{}, map[string]bool{}
		for i, t := range p.Tokens {
			key := fmt.Sprintf("people.tokens[%d]", i)
			switch {
			case !tokenName.MatchString(t.Name):
				problem(key+".name", "%q isn't a name of 1 to 64 letters, digits, and . _ @ -", t.Name)
			case strings.EqualFold(t.Name, "root"):
				problem(key+".name", "%s is what the log calls root on a machine; give the token another name", t.Name)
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
		if in := p.SignIn; in != nil {
			all = append(all, in.check()...)
		}
	}
	files := map[string]string{}
	paths := []struct{ key, path string }{{"tls.cert", c.TLS.Cert}, {"tls.key", c.TLS.Key}, {"tls.ca", c.TLS.CA}, {"tls.crl", c.TLS.CRL}}
	if c.People != nil && c.People.TLS != nil {
		paths = append(paths, struct{ key, path string }{"people.tls.cert", c.People.TLS.Cert}, struct{ key, path string }{"people.tls.key", c.People.TLS.Key})
	}
	for _, x := range paths {
		if x.path == "" {
			problem(x.key, "missing; it is the file's full path")
		} else if !strings.HasPrefix(x.path, "/") || path.Clean(x.path) != x.path {
			// Without what is there: somebody may have put the key itself where its file's path belongs.
			problem(x.key, "isn't a clean absolute path, such as /etc/upkeep/tls/server.key")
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

// notAFile is said of a client_secret_file, without what is there: somebody may have written the secret itself.
const notAFile = "isn't a clean absolute path. It names the file with the secret, and is never the secret. If you wrote the secret here, get a new one at " +
	"the provider: this file isn't kept secret"

// noPassword is an address for a message, but for one with a user in it, which may have a password too.
func noPassword(address string) string {
	if strings.Contains(address, "@") {
		return "an address with a user in it"
	}
	return strconv.Quote(address)
}

func (in *SignIn) check() []string {
	var all []string
	problem := func(key, msg string, a ...any) { all = append(all, "people.sign_in."+key+": "+fmt.Sprintf(msg, a...)) }
	if u, err := url.Parse(in.Issuer); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		problem("issuer", "%s isn't the OIDC provider's https:// address, such as https://auth.example.com", noPassword(in.Issuer))
	}
	if !named(in.ClientID, 255) {
		problem("client_id", "%q isn't the client's ID at the provider: 1 to 255 printable characters", in.ClientID)
	}
	if !strings.HasPrefix(in.ClientSecretFile, "/") || path.Clean(in.ClientSecretFile) != in.ClientSecretFile {
		problem("client_secret_file", notAFile)
	}
	u, err := url.Parse(in.URL)
	switch {
	case err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		u.Opaque != "" || strings.HasSuffix(in.URL, "?") || strings.HasSuffix(in.URL, "#"):
		problem("url", "%s isn't the page's address as browsers reach it, https://name or https://name:port, without a path", noPassword(in.URL))
	case net.ParseIP(u.Hostname()) == nil && agentconfig.NameProblem(u.Hostname()) != "":
		problem("url", "%s isn't a full name, such as upkeep.example.com", u.Hostname())
	}
	// Its port may differ from people.listen's: a proxy in front may have the page at another.
	if !claimName.MatchString(in.GroupsClaim) {
		problem("groups_claim", "%q isn't a claim's name of 1 to 64 letters, digits, and _ . : / -", in.GroupsClaim)
	}
	seen, given := map[string]string{}, false
	for _, r := range []struct {
		role   string
		groups []string
	}{{"viewer", in.Roles.Viewer}, {"operator", in.Roles.Operator}, {"admin", in.Roles.Admin}} {
		for i, g := range r.groups {
			key := fmt.Sprintf("roles.%s[%d]", r.role, i)
			switch {
			case !named(g, 255):
				problem(key, "%q isn't a group's name: 1 to 255 printable characters", g)
			case seen[g] == r.role:
				problem(key, "%s is there twice", g)
			case seen[g] != "":
				problem(key, "%s is in roles.%s too; give each group one role", g, seen[g])
			default:
				seen[g], given = r.role, true
			}
		}
	}
	if two := in.SecondFactor; two != nil {
		switch {
		case two.ClientID == "" && two.ClientSecretFile != "":
			problem("second_factor.client_secret_file", "there is no client_id that it is the secret of")
		case two.ClientID == in.ClientID:
			problem("second_factor.client_id", "%s is the sign-in's own; leave it out if the provider asks for a second factor there too", two.ClientID)
		case two.ClientID != "" && !named(two.ClientID, 255):
			problem("second_factor.client_id", "%q isn't the client's ID at the provider: 1 to 255 printable characters", two.ClientID)
		case two.ClientID != "" && (!strings.HasPrefix(two.ClientSecretFile, "/") || path.Clean(two.ClientSecretFile) != two.ClientSecretFile):
			problem("second_factor.client_secret_file", notAFile)
		}
		if two.ACR != "" && (!named(two.ACR, 255) || strings.ContainsAny(two.ACR, " \t")) {
			problem("second_factor.acr", "%q isn't one value of 1 to 255 printable characters without a space", two.ACR)
		}
	}
	if !given {
		problem("roles", "no group has a role, so nobody can sign in; give a group the role viewer, operator or admin")
	}
	return all
}

// named says whether s is 1 to most bytes of printable UTF-8.
func named(s string, most int) bool { return s != "" && utf8.ValidString(s) && printable(s, most) }

// TokenProblem says what is wrong with an API token's name or role, as check-config would, or nothing.
func TokenProblem(name, role string) string {
	switch {
	case !tokenName.MatchString(name):
		return fmt.Sprintf("%q isn't a name of 1 to 64 letters, digits, and . _ @ -", name)
	case strings.EqualFold(name, "root"):
		return fmt.Sprintf("%q is what the log calls root on a machine; give the token another name", name)
	case roles[role] == 0:
		return fmt.Sprintf("%q isn't viewer, operator or admin", role)
	}
	return ""
}

var (
	tokenName = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)
	claimName = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,64}$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	notFound  = regexp.MustCompile(`(?s)^line (\d+): field (.*) not found in type server\.(\w+)$`)
	twice     = regexp.MustCompile(`(?s)^line (\d+): mapping key "(.*)" already defined at line (\d+)$`)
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
			case "SignIn":
				where, t = "in people.sign_in", reflect.TypeFor[SignIn]()
			case "SecondFactor":
				where, t = "in people.sign_in.second_factor", reflect.TypeFor[SecondFactor]()
			case "Roles":
				where, t = "in people.sign_in.roles", reflect.TypeFor[Roles]()
			case "PeopleTLS":
				where, t = "in people.tls", reflect.TypeFor[PeopleTLS]()
			}
			all = append(all, fmt.Sprintf("line %s: unknown key %s; the keys %s are %s", m[1], text.Key(m[2]), where, strings.Join(keysOf(t), ", ")))
		} else if m := twice.FindStringSubmatch(e); m != nil {
			all = append(all, fmt.Sprintf("line %s: the key %s is given twice, here and on line %s", m[1], text.Key(m[2]), m[3]))
		} else if m := cannot.FindStringSubmatch(e); m != nil {
			verb := "is"
			if m[4] == "server.TLS" || m[4] == "server.Config" {
				verb = "are"
			}
			is := kindOf(m[2], m[3])
			if strings.HasPrefix(m[4], "server.") && m[3] != "" { // not which: in another file it may be a secret
				is = "a single value"
			}
			all = append(all, fmt.Sprintf("line %s: %s, where %s %s wanted", m[1], is, wanted(m[4]), verb))
		} else { // without the library's words, which have what is there in them
			line, _, _ := strings.Cut(strings.TrimPrefix(e, "line "), ":")
			if _, err := strconv.Atoi(line); err != nil {
				line = "?"
			}
			all = append(all, "line "+line+": this isn't what belongs there, or has a tag, which begins with !. Quote a text that begins so")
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
	case "server.Config":
		return "the keys " + strings.Join(keysOf(reflect.TypeFor[Config]()), ", ")
	case "server.TLS":
		return "the keys " + strings.Join(keysOf(reflect.TypeFor[TLS]()), ", ")
	}
	return goType
}
