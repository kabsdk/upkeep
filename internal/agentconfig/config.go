// Package agentconfig reads and checks the agent's config, /etc/upkeep/agent.yaml.
//
// Ansible writes the file. The agent trusts it to say what each job runs, so it is read strictly: an unknown key, a
// second document, a value that doesn't parse or a command that isn't a list is an error, never ignored. Check then
// looks at what the values mean, and at every file a command or a key names. docs/agent.yaml is the reference.
package agentconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// DefaultPath is where Ansible writes the agent's config.
const DefaultPath = "/etc/upkeep/agent.yaml"

// MaxSize is the largest config file read. A real one is a few kilobytes.
const MaxSize = 1 << 20

// Config is the agent's config. Parse fills in the defaults for whatever the file leaves out.
type Config struct {
	Version      int             `yaml:"version"`
	AgentName    string          `yaml:"agent_name"`
	UpkeepServer Server          `yaml:"upkeep_server"`
	TLS          TLS             `yaml:"tls"`
	Connection   Connection      `yaml:"connection"`
	Checks       []Command       `yaml:"checks"` // only a place for YAML anchors that several jobs use
	CheckTimeout Duration        `yaml:"check_timeout"`
	Jobs         map[string]*Job `yaml:"jobs"`
	PostCheck    Retry           `yaml:"post_check"`
	RebootLimit  RebootLimit     `yaml:"reboot_limit"`
	Runs         Runs            `yaml:"runs"`
	Group        *Group          `yaml:"group"`
	Metrics      Metrics         `yaml:"metrics"`
	Paths        Paths           `yaml:"paths"`
	LocalSocket  string          `yaml:"local_socket"`
}

// Server is the Upkeep server the agent dials.
type Server struct {
	Name    string `yaml:"name"`    // the name its certificate must carry
	Address string `yaml:"address"` // host:port; name:8443 if left out
}

// TLS names the agent's certificate files, all written by Ansible.
type TLS struct {
	CA   string `yaml:"ca"`
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	CRL  string `yaml:"crl"`
}

// Connection is how the agent keeps its stream open.
type Connection struct {
	Keepalive    Duration `yaml:"keepalive"`
	ReconnectMin Duration `yaml:"reconnect_min"`
	ReconnectMax Duration `yaml:"reconnect_max"`
}

// Job is a named set of commands the Upkeep server may ask for.
type Job struct {
	Disruptive     bool      `yaml:"disruptive"`
	Remote         *bool     `yaml:"remote"` // nil means true: the Upkeep server may ask for it
	PreCheck       []Command `yaml:"pre_check"`
	Drain          Command   `yaml:"drain"`
	Run            Command   `yaml:"run"`
	Reboot         Reboot    `yaml:"reboot"`
	Undrain        Command   `yaml:"undrain"`
	PostCheck      []Command `yaml:"post_check"`
	Timeout        Duration  `yaml:"timeout"`       // the Run phase
	DrainTimeout   Duration  `yaml:"drain_timeout"` // Drain, and Undrain, each
	PostCheckRetry *Retry    `yaml:"post_check_retry"`
}

// RemoteAllowed says whether the Upkeep server may ask for the job, or only root through the local socket.
func (j *Job) RemoteAllowed() bool { return j.Remote == nil || *j.Remote }

// Reboot says when a job reboots the machine.
type Reboot string

// The values of reboot:.
const (
	RebootNever       Reboot = "never"
	RebootIfRequested Reboot = "if_requested"
	RebootAlways      Reboot = "always"
)

// Retry is how Post-check is retried.
type Retry struct {
	RetryEvery  Duration `yaml:"retry_every"`
	GiveUpAfter Duration `yaml:"give_up_after"`
}

// RebootLimit is how soon the machine may reboot again, and how long a boot may take.
type RebootLimit struct {
	MinUptime   Duration `yaml:"min_uptime"`
	Window      string   `yaml:"window"` // "02:00-05:00" local time, or empty for any time
	BootTimeout Duration `yaml:"boot_timeout"`
}

// Runs is where the agent keeps each run's output, and for how long.
type Runs struct {
	Spool     string   `yaml:"spool"`
	Keep      Duration `yaml:"keep"`
	MaxOutput Size     `yaml:"max_output"`
}

// Group is the group block, identical on every member.
type Group struct {
	Name        string    `yaml:"name" json:"name"`
	Members     []string  `yaml:"members" json:"members"`
	PeerCheck   []Command `yaml:"peer_check" json:"peer_check"`
	SharedCheck []Command `yaml:"shared_check" json:"shared_check"`
}

// Keeper is the member that holds the group's lease file: the first one.
func (g *Group) Keeper() string {
	if len(g.Members) == 0 {
		return ""
	}
	return g.Members[0]
}

// Metrics is where the agent writes its metrics for node_exporter.
type Metrics struct {
	Textfile string `yaml:"textfile"`
}

// Paths is where the agent keeps its state and its job log.
type Paths struct {
	State string `yaml:"state"`
	Log   string `yaml:"log"`
}

// Command is an argv list: the program's absolute path, then its arguments. Never a shell string.
type Command []string

// UnmarshalYAML refuses a string where a command belongs: a string is never split into words.
func (c *Command) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: a command is a list, the program and then its arguments, such as "+
			"[/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:636\"]; a string is never split into words", n.Line)
	}
	argv := []string{} // not nil: "run: []" is an empty command, which Check refuses, not a missing one
	for _, e := range n.Content {
		if e.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: each part of a command is a single value, not a list or a mapping", e.Line)
		}
		argv = append(argv, e.Value)
	}
	*c = argv
	return nil
}

func (c Command) String() string { return "[" + strings.Join(c, " ") + "]" }

// Defaults, as docs/agent.yaml gives them.
const (
	defaultPort         = "8443"
	defaultKeepalive    = 20 * time.Second
	defaultReconnectMin = time.Second
	defaultReconnectMax = time.Minute
	defaultCheckTimeout = 2 * time.Minute
	defaultRunTimeout   = time.Hour
	defaultDrainTimeout = 30 * time.Minute
	defaultRetryEvery   = 30 * time.Second
	defaultGiveUpAfter  = time.Hour
	defaultMinUptime    = 2 * time.Hour
	defaultBootTimeout  = 15 * time.Minute
	defaultKeep         = 30 * 24 * time.Hour
	defaultMaxOutput    = 5 << 20
	defaultSpool        = "/var/lib/upkeep/runs"
	defaultState        = "/var/lib/upkeep"
	defaultLog          = "/var/log/upkeep/jobs.log"
	defaultSocket       = "/run/upkeep/agent.sock"
	defaultCA           = "/etc/upkeep/tls/ca.pem"
	defaultCert         = "/etc/upkeep/tls/agent.pem"
	defaultKey          = "/etc/upkeep/tls/agent.key"
	defaultCRL          = "/etc/upkeep/tls/crl.pem"
)

var unknownField = regexp.MustCompile(`field (\S+) not found in type \S+`)

// Parse reads a config from data and fills in the defaults. It fails on anything it can't read exactly: an unknown
// key, a duplicate key, a second document, a value of the wrong kind. It doesn't check what the values mean; Check
// does.
func Parse(data []byte) (*Config, error) {
	if len(data) > MaxSize {
		return nil, fmt.Errorf("the file is %d bytes; a config is at most %d", len(data), MaxSize)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the file is empty")
		}
		return nil, cleanYAMLError(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file has more than one YAML document; a config is one")
	}
	c.applyDefaults()
	return &c, nil
}

// cleanYAMLError says "unknown key" instead of naming Go's types.
func cleanYAMLError(err error) error {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	msg = strings.ReplaceAll(msg, "unmarshal errors:\n  ", "")
	msg = unknownField.ReplaceAllString(msg, "unknown key $1")
	return errors.New(msg)
}

func (c *Config) applyDefaults() {
	if c.UpkeepServer.Address == "" && c.UpkeepServer.Name != "" {
		c.UpkeepServer.Address = c.UpkeepServer.Name + ":" + defaultPort
	}
	str(&c.TLS.CA, defaultCA)
	str(&c.TLS.Cert, defaultCert)
	str(&c.TLS.Key, defaultKey)
	str(&c.TLS.CRL, defaultCRL)
	c.Connection.Keepalive.orDefault(defaultKeepalive)
	c.Connection.ReconnectMin.orDefault(defaultReconnectMin)
	c.Connection.ReconnectMax.orDefault(defaultReconnectMax)
	c.CheckTimeout.orDefault(defaultCheckTimeout)
	c.PostCheck.RetryEvery.orDefault(defaultRetryEvery)
	c.PostCheck.GiveUpAfter.orDefault(defaultGiveUpAfter)
	for _, j := range c.Jobs {
		if j == nil {
			continue
		}
		if j.Reboot == "" {
			j.Reboot = RebootNever
		}
		j.Timeout.orDefault(defaultRunTimeout)
		j.DrainTimeout.orDefault(defaultDrainTimeout)
		if j.PostCheckRetry != nil {
			j.PostCheckRetry.RetryEvery.orDefault(c.PostCheck.RetryEvery.Duration)
			j.PostCheckRetry.GiveUpAfter.orDefault(c.PostCheck.GiveUpAfter.Duration)
		}
	}
	c.RebootLimit.MinUptime.orDefault(defaultMinUptime)
	c.RebootLimit.BootTimeout.orDefault(defaultBootTimeout)
	str(&c.Runs.Spool, defaultSpool)
	c.Runs.Keep.orDefault(defaultKeep)
	if !c.Runs.MaxOutput.set {
		c.Runs.MaxOutput = Size{Bytes: defaultMaxOutput}
	}
	str(&c.Paths.State, defaultState)
	str(&c.Paths.Log, defaultLog)
	str(&c.LocalSocket, defaultSocket)
}

// PostCheckRetry is the retry that applies to job: its own, or the config's.
func (c *Config) PostCheckRetry(j *Job) Retry {
	if j.PostCheckRetry != nil {
		return *j.PostCheckRetry
	}
	return c.PostCheck
}

func str(s *string, def string) {
	if *s == "" {
		*s = def
	}
}
