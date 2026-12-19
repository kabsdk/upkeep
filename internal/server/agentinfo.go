package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

// AgentConfig is what an agent's Hello told the server of its config (decision 44): its group and the group's members in
// their order, its jobs, and its boot_timeout. The server shows it, and its schedules go by it for timing alone: whether
// a job may run, and whether it is safe, the agent's config decides on the machine.
type AgentConfig struct {
	Group       string    `json:"group,omitempty"`
	Members     []string  `json:"members,omitempty"`
	Jobs        []JobInfo `json:"jobs"`
	BootTimeout Duration  `json:"boot_timeout"`
	TimeZone    string    `json:"time_zone,omitempty"`
	Version     string    `json:"version,omitempty"` // the agent's, as its Hello says
	Heard       int64     `json:"heard"`             // Unix milliseconds of that Hello
}

// JobInfo is one of an agent's jobs, as far as schedules need it.
type JobInfo struct {
	Name              string   `json:"name"`
	Remote            bool     `json:"remote"` // the server may ask for it
	Lease             bool     `json:"lease"`  // a step has lease: true
	Reboot            bool     `json:"reboot"` // a step reboots
	RemoteWindow      string   `json:"remote_window,omitempty"`
	RemoteMinInterval Duration `json:"remote_min_interval,omitempty"`
}

// Duration is a time.Duration that JSON writes as Go writes it, such as 15m0s.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return fmt.Appendf(nil, "%q", time.Duration(d).String()), nil
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

// job is the agent's job of that name, or nil.
func (c *AgentConfig) job(name string) *JobInfo {
	if c == nil {
		return nil
	}
	for i := range c.Jobs {
		if c.Jobs[i].Name == name {
			return &c.Jobs[i]
		}
	}
	return nil
}

// What the server takes of an agent's word on its config: at most so many members and jobs, and names of a name's length.
const (
	maxMembers  = link.MaxConfigMembers
	maxJobs     = link.MaxConfigJobs
	maxNameLen  = 253
	maxDuration = 30 * 24 * time.Hour
)

var (
	jobName    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	groupName  = jobName
	timeWindow = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])-([01][0-9]|2[0-3]):([0-5][0-9])$`)
	zoneName   = regexp.MustCompile(`^[A-Za-z0-9_+/-]{0,64}$`) // Europe/Copenhagen, Etc/GMT+1, CET or +04, never a path
)

// agentConfig reads what a Hello says of the agent's config, or says why it can't. An older agent says nothing: nil, and
// no error.
func agentConfig(c *upkeepv1.AgentConfig, version string, now time.Time) (*AgentConfig, error) {
	if c == nil {
		return nil, nil
	}
	out := &AgentConfig{Group: c.GetGroup(), Members: c.GetMembers(), Jobs: []JobInfo{}, TimeZone: c.GetTimeZone(), Version: short(version),
		Heard: now.UnixMilli()}
	switch {
	case out.Group != "" && !groupName.MatchString(out.Group):
		return nil, fmt.Errorf("a group whose name isn't one: %q", short(out.Group))
	case out.Group == "" && len(out.Members) > 0, out.Group != "" && len(out.Members) < 2:
		return nil, errors.New("a group with fewer than two members, or members without a group")
	case len(out.Members) > maxMembers:
		return nil, fmt.Errorf("a group of more than %d members", maxMembers)
	case len(c.GetJobs()) > maxJobs:
		return nil, fmt.Errorf("more than %d jobs", maxJobs)
	case !zoneName.MatchString(out.TimeZone) || strings.HasPrefix(out.TimeZone, "/"):
		return nil, fmt.Errorf("a time zone that isn't one: %q", short(out.TimeZone))
	}
	for _, m := range out.Members {
		if !printable(m, maxNameLen) || m == "" {
			return nil, fmt.Errorf("a member whose name isn't one: %q", short(m))
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(out.Members)))) != len(out.Members) {
		return nil, errors.New("a member listed twice")
	}
	bt, err := duration(c.GetBootTimeoutMs())
	if err != nil || bt == 0 {
		return nil, errors.New("a boot_timeout that isn't one")
	}
	out.BootTimeout = Duration(bt)
	for _, j := range c.GetJobs() {
		mi, err := duration(j.GetRemoteMinIntervalMs())
		switch {
		case !jobName.MatchString(j.GetName()):
			return nil, fmt.Errorf("a job whose name isn't one: %q", short(j.GetName()))
		case j.GetRemoteWindow() != "" && !timeWindow.MatchString(j.GetRemoteWindow()):
			return nil, fmt.Errorf("job %s: a remote_limit.window that isn't one", j.GetName())
		case err != nil:
			return nil, fmt.Errorf("job %s: a remote_limit.min_interval that isn't one", j.GetName())
		case out.job(j.GetName()) != nil:
			return nil, fmt.Errorf("job %s twice", j.GetName())
		}
		out.Jobs = append(out.Jobs, JobInfo{Name: j.GetName(), Remote: j.GetRemote(), Lease: j.GetLease(), Reboot: j.GetReboot(),
			RemoteWindow: j.GetRemoteWindow(), RemoteMinInterval: Duration(mi)})
	}
	return out, nil
}

func duration(ms int64) (time.Duration, error) {
	if ms < 0 || ms > maxDuration.Milliseconds() {
		return 0, errors.New("out of range")
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// printable says whether s is at most n bytes of printable characters.
func printable(s string, n int) bool {
	if len(s) > n {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// heard keeps what an agent's Hello said of its config. One that it can't read is dropped with a warning, and the stream
// goes on: the lease runs through it, and the schedules can do without.
func (s *Server) heard(name string, hello *upkeepv1.Hello) {
	c, err := agentConfig(hello.GetConfig(), hello.GetVersion(), s.now())
	if err == nil && c != nil && c.Group != "" && !slices.Contains(c.Members, name) {
		err = fmt.Errorf("it says that it is in group %s, and isn't among its members", c.Group)
	}
	if err != nil {
		s.log.Warn(fmt.Sprintf("%s's Hello says something of its config that the server can't use, so its schedules go without it: %v",
			name, err), "agent", name)
		c = nil
	}
	s.mu.Lock()
	if c == nil {
		delete(s.configs, name)
	} else {
		s.configs[name] = c
	}
	s.mu.Unlock()
	if err := s.store.SaveConfig(name, c); err != nil {
		s.log.Warn(fmt.Sprintf("can't keep %s's config on the disk; the server knows it until it stops", name), "agent", name,
			"error", err)
	}
}

// configOf is what the server last heard of an agent's config, or nil.
func (s *Server) configOf(name string) *AgentConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configs[name]
}
