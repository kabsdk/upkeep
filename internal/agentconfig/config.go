// Package agentconfig reads and checks the agent's config, /etc/upkeep/agent.yaml.
//
// The machine's deployment writes the file. The agent trusts it to say what each job runs, so it is read strictly: an unknown key, a
// second document, a value that doesn't parse or a command that isn't a list is an error, never ignored. Check then
// looks at what the values mean, and at every file a command or a key names. docs/agent.yaml is the reference.
package agentconfig

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// DefaultPath is where the deployment writes the agent's config.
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
	Checks       Commands        `yaml:"checks"`        // only a place for YAML anchors that several jobs use
	CheckTimeout Duration        `yaml:"check_timeout"` // each of the group's peer and shared checks
	Jobs         map[string]*Job `yaml:"jobs"`
	RebootLimit  RebootLimit     `yaml:"reboot_limit"`
	Runs         Runs            `yaml:"runs"`
	Group        *Group          `yaml:"group"`
	Metrics      Metrics         `yaml:"metrics"`

	Text string `yaml:"-"` // the file as it is, to show it: nothing is read from this again
}

// Server is the Upkeep server the agent dials.
type Server struct {
	Name    string `yaml:"name"`    // the name its certificate must carry
	Address string `yaml:"address"` // host:port; name:8443 if left out
}

// TLS names the agent's certificate files.
type TLS struct {
	CA string `yaml:"ca"`
	// The connection's. The part of the agent that talks to the network has these two, and no other.
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	// Those that sign this machine's lease messages. They never leave the agent's root process.
	LeaseCert string `yaml:"lease_cert"`
	LeaseKey  string `yaml:"lease_key"`
	CRL       string `yaml:"crl"`
}

// Connection is how the agent keeps its stream open.
type Connection struct {
	Keepalive    Duration `yaml:"keepalive"`
	ReconnectMin Duration `yaml:"reconnect_min"`
	ReconnectMax Duration `yaml:"reconnect_max"`
}

// Job is a list of steps that the Upkeep server may ask for by the job's name. The steps, their names and which of them
// need the group's lease are the owner's (decision 21).
type Job struct {
	Remote      *bool        `yaml:"remote"`       // nil means true: the Upkeep server may ask for it
	RemoteLimit *RemoteLimit `yaml:"remote_limit"` // nil means at any time
	Steps       []*Step      `yaml:"steps"`
}

// StartsAnHour is how many runs with the lease may begin on a machine within an hour before the agent refuses the Upkeep
// server another, unless the job has a min_interval of its own (decision 52).
const StartsAnHour = 10

// CountsStarts says whether StartsAnHour holds for the job: it needs the lease, and its config has no min_interval.
func (j *Job) CountsStarts() bool {
	_, to := j.LeaseSteps()
	return to > 0 && (j.RemoteLimit == nil || j.RemoteLimit.MinInterval.Duration <= 0)
}

// RemoteLimit is when the Upkeep server may start a job (decision 35). It never keeps root on the machine from it.
type RemoteLimit struct {
	Window      string   `yaml:"window"`       // "22:00-06:00" local time, or empty for any time
	MinInterval Duration `yaml:"min_interval"` // since the job last changed the machine, whoever started it; 0 for none
}

// WhyNot says why the Upkeep server may not start the job now, or nothing if it may. now is in the machine's time zone.
func (l RemoteLimit) WhyNot(now time.Time) string {
	return outside("remote_limit.window", l.Window, now)
}

// RemoteAllowed says whether the Upkeep server may ask for the job, or only root through the local socket.
func (j *Job) RemoteAllowed() bool { return j.Remote == nil || *j.Remote }

// LeaseSteps is the stretch of the job that needs the group's lease: the index of its first step, and the one after
// its last. Both are 0 when no step needs it. Check refuses a step in between that isn't marked.
func (j *Job) LeaseSteps() (from, to int) {
	for i, s := range j.Steps {
		if s == nil || !s.NeedsLease() {
			continue
		}
		if to == 0 {
			from = i
		}
		to = i + 1
	}
	return from, to
}

// NoReturn is the index of the job's point of no return, the first step with the lease and without an undo, or -1. Once
// it has started, nobody can abort the job.
func (j *Job) NoReturn() int {
	for i, s := range j.Steps {
		if s != nil && s.NeedsLease() && s.Undo == "" {
			return i
		}
	}
	return -1
}

// Step is one step of a job: commands to run, or the reboot.
type Step struct {
	Name    string   `yaml:"name"`
	Lease   *bool    `yaml:"lease"`   // true: only with the group's lease; nil is false, and Check asks where that looks forgotten
	Run     Run      `yaml:"run"`     // one command, or a list of them
	Reboot  Reboot   `yaml:"reboot"`  // instead of run; the agent reboots by itself
	Undo    string   `yaml:"undo"`    // the later step that also runs when the run ends early after this one started
	Timeout Duration `yaml:"timeout"` // for one try of the step, all its commands together
	Retry   *Retry   `yaml:"retry"`   // nil means a failure is final
}

// NeedsLease says whether the step runs only with the group's lease.
func (s *Step) NeedsLease() bool { return s.Lease != nil && *s.Lease }

// ClosingCheck is the index of the step that decides whether the lease may be given back, or -1 when the job has none:
// the last step with the lease. It may run again, when a run ends early and for upkeep unblock, so it must have a
// retry, which says that it can. It is never a reboot, the point of no return or a step that puts things back.
func (j *Job) ClosingCheck() int {
	_, to := j.LeaseSteps()
	if to == 0 {
		return -1
	}
	if j.WhyNotClosing(j.Steps[to-1].Name) != "" {
		return -1
	}
	return to - 1
}

// WhyNotClosing says what keeps the step of this name from being the closing check, or nothing if it is.
func (j *Job) WhyNotClosing(name string) string {
	_, to := j.LeaseSteps()
	i := slices.IndexFunc(j.Steps, func(s *Step) bool { return s.Name == name })
	undoes := slices.IndexFunc(j.Steps, func(s *Step) bool { return s.Undo == name })
	switch {
	case i < 0:
		return "the job has no step " + name
	case !j.Steps[i].NeedsLease():
		return "step " + name + " has no lease: true"
	case i != to-1:
		return "step " + j.Steps[to-1].Name + " has the lease after step " + name
	case j.Steps[i].Reboot != "":
		return "step " + name + " is a reboot"
	case undoes >= 0:
		return "step " + name + " is the undo of step " + j.Steps[undoes].Name
	case j.Steps[i].Retry == nil:
		return "step " + name + " has no retry"
	case i == j.NoReturn():
		return "step " + name + " is the point of no return, as no step before it has lease: true without an undo"
	}
	return ""
}

// Reboot says when a reboot step reboots the machine.
type Reboot string

// The values of reboot:.
const (
	RebootIfRequested Reboot = "if_requested" // when an earlier step exited 10
	RebootAlways      Reboot = "always"
)

// Retry is how a step that fails is tried again, and how long it has to go on passing.
type Retry struct {
	Every Duration `yaml:"every"`
	For   Duration `yaml:"for"`
	// A service may come up and go down again a moment later. So the step is tried again after it has passed too, until it
	// has passed every time for as long as this (decision 36).
	Stable Duration `yaml:"stable"`
}

// Passes is how many times in a row the step has to pass.
func (r Retry) Passes() int {
	if r.Stable.Duration <= 0 || r.Every.Duration <= 0 {
		return 1
	}
	return 1 + int((r.Stable.Duration+r.Every.Duration-1)/r.Every.Duration)
}

// RebootLimit is how soon the machine may reboot again, and how long a boot may take.
type RebootLimit struct {
	MinUptime   Duration `yaml:"min_uptime"`
	Window      string   `yaml:"window"` // "02:00-05:00" local time, or empty for any time
	BootTimeout Duration `yaml:"boot_timeout"`
}

// WhyNot says why a machine that has been up for so long may not reboot now, or nothing if it may. now is in its time zone.
func (l RebootLimit) WhyNot(now time.Time, up time.Duration) string {
	if up < l.MinUptime.Duration {
		return fmt.Sprintf("the machine has been up for %s, and reboot_limit.min_uptime is %s", Duration{Duration: up.Truncate(time.Second)}, l.MinUptime)
	}
	return outside("reboot_limit.window", l.Window, now)
}

// outside says that now isn't in a window such as 02:00-05:00, the one of this key, or nothing if it is.
func outside(key, window string, now time.Time) string {
	at := now.Format("15:04")
	if window == "" || within(window, at) {
		return ""
	}
	return fmt.Sprintf("it is %s by this machine's clock, and %s is %s", at, key, window)
}

// within says whether a time of the day, such as 02:00, is in a window, which may cross midnight.
func within(window, at string) bool {
	from, to, _ := strings.Cut(window, "-")
	if to < from {
		return from <= at || at < to
	}
	return from <= at && at < to
}

// overlap says whether there is a time of the day in both windows. If there is, one of them begins in the other.
func overlap(a, b string) bool {
	return within(a, b[:5]) || within(b, a[:5])
}

// Runs is how much of the runs' output the agent keeps, and for how long.
type Runs struct {
	Keep      Duration `yaml:"keep"`
	MaxOutput Size     `yaml:"max_output"`
}

// Group is the group block, identical on every member. Its JSON is what Hash hashes: a list left out and an empty
// one are the same.
type Group struct {
	Name        string   `yaml:"name" json:"name"`
	Members     []string `yaml:"members" json:"members"`
	PeerCheck   Commands `yaml:"peer_check" json:"peer_check,omitempty"`
	SharedCheck Commands `yaml:"shared_check" json:"shared_check,omitempty"`
}

// Metrics is where the agent writes its metrics for node_exporter.
type Metrics struct {
	Textfile string `yaml:"textfile"`
}

// Command is an argv list: the program's absolute path, then its arguments. Never a shell string.
type Command []string

// UnmarshalYAML reads a command. Parse has already checked its shape, and said where it is wrong.
func (c *Command) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.SequenceNode {
		return typeError(n, "a command is a list, never a string")
	}
	argv := []string{} // not nil: "run: []" is an empty command, which Check refuses, not a missing one
	for _, e := range n.Content {
		e = resolveAlias(e)
		if e.Kind != yaml.ScalarNode {
			return typeError(e, "each part of a command is a single value")
		}
		argv = append(argv, e.Value)
	}
	*c = argv
	return nil
}

// ForPeer is a peer check with the name of the member that it looks at.
func (c Command) ForPeer(member string) Command {
	c = slices.Clone(c)
	for i := range c {
		c[i] = strings.ReplaceAll(c[i], peerToken, member)
	}
	return c
}

// Commands is a list of commands, such as peer_check.
type Commands []Command

// Run is what a step runs: one command, or a list of commands that run in order.
type Run []Command

// UnmarshalYAML reads a step's run. A list whose first part is a list is a list of commands; any other is one command.
// Parse has already checked its shape.
func (r *Run) UnmarshalYAML(n *yaml.Node) error {
	if !isCommandList(n) {
		var c Command
		if err := c.UnmarshalYAML(n); err != nil {
			return err
		}
		*r = Run{c}
		return nil
	}
	out := make(Run, 0, len(n.Content))
	for _, e := range n.Content {
		var c Command
		if err := c.UnmarshalYAML(resolveAlias(e)); err != nil {
			return err
		}
		out = append(out, c)
	}
	*r = out
	return nil
}

// isCommandList says whether run holds a list of commands, and not one command: its first part isn't a single value.
func isCommandList(n *yaml.Node) bool {
	return n.Kind == yaml.SequenceNode && len(n.Content) > 0 && resolveAlias(n.Content[0]).Kind != yaml.ScalarNode
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// typeError is how a value's own decoder reports a problem: decoding goes on, so every problem is found at once.
func typeError(n *yaml.Node, msg string) error {
	return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %s", n.Line, msg)}}
}

func (c Command) String() string { return "[" + strings.Join(c, " ") + "]" }

// Where the agent keeps its files, on every machine (decision 27): whether it is blocked, the run that is going on, what it
// knows about its group's lease, and in RunsDir a folder for each run. Socket is where it listens for root.
const (
	StateDir = "/var/lib/upkeep"
	RunsDir  = StateDir + "/runs"
	Socket   = "/run/upkeep/agent.sock"
)

// Defaults, as docs/agent.yaml gives them.
const (
	defaultPort         = "8443"
	defaultKeepalive    = 20 * time.Second
	defaultReconnectMin = time.Second
	defaultReconnectMax = time.Minute
	defaultCheckTimeout = 2 * time.Minute
	defaultStepTimeout  = time.Hour
	defaultRetryEvery   = 30 * time.Second
	defaultRetryFor     = time.Hour
	defaultStable       = time.Minute // of the closing check in a group; no other step has one
	defaultMinUptime    = 2 * time.Hour
	defaultBootTimeout  = 15 * time.Minute
	defaultKeep         = 30 * 24 * time.Hour
	defaultMaxOutput    = 5 << 20
	defaultCA           = "/etc/upkeep/tls/ca.pem"
	defaultCert         = "/etc/upkeep/tls/agent.pem"
	defaultKey          = "/etc/upkeep/tls/agent.key"
	defaultLeaseCert    = "/etc/upkeep/tls/lease.pem"
	defaultLeaseKey     = "/etc/upkeep/tls/lease.key"
	defaultCRL          = "/etc/upkeep/tls/crl.pem"
)

func (c *Config) applyDefaults() {
	if c.UpkeepServer.Address == "" && c.UpkeepServer.Name != "" {
		c.UpkeepServer.Address = c.UpkeepServer.Name + ":" + defaultPort
	}
	str(&c.TLS.CA, defaultCA)
	str(&c.TLS.Cert, defaultCert)
	str(&c.TLS.Key, defaultKey)
	str(&c.TLS.LeaseCert, defaultLeaseCert)
	str(&c.TLS.LeaseKey, defaultLeaseKey)
	str(&c.TLS.CRL, defaultCRL)
	c.Connection.Keepalive.orDefault(defaultKeepalive)
	c.Connection.ReconnectMin.orDefault(defaultReconnectMin)
	c.Connection.ReconnectMax.orDefault(defaultReconnectMax)
	c.CheckTimeout.orDefault(defaultCheckTimeout)
	for _, j := range c.Jobs {
		if j == nil {
			continue
		}
		for _, s := range j.Steps {
			if s == nil || s.Reboot != "" {
				continue
			}
			s.Timeout.orDefault(defaultStepTimeout)
			if s.Retry != nil {
				s.Retry.Every.orDefault(defaultRetryEvery)
				s.Retry.For.orDefault(defaultRetryFor)
			}
		}
		if c.Group != nil && !slices.Contains(j.Steps, nil) {
			if i := j.ClosingCheck(); i >= 0 {
				j.Steps[i].Retry.Stable.orDefault(defaultStable)
			}
		}
	}
	c.RebootLimit.MinUptime.orDefault(defaultMinUptime)
	c.RebootLimit.BootTimeout.orDefault(defaultBootTimeout)
	c.Runs.Keep.orDefault(defaultKeep)
	if !c.Runs.MaxOutput.set {
		c.Runs.MaxOutput = Size{Bytes: defaultMaxOutput}
	}
}

func str(s *string, def string) {
	if *s == "" {
		*s = def
	}
}
