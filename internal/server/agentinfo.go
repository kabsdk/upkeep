package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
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
	// reboot_limit.window, to show, or empty for any time; also from an agent that is too old to say it.
	RebootWindow string `json:"reboot_window,omitempty"`
	Version      string `json:"version,omitempty"` // the agent's, as its Hello says
	Heard        int64  `json:"heard"`             // Unix milliseconds of that Hello
	// To show, and nothing else (decision 50): the config file as it is on the machine, unless it is too long, and what the
	// group's members check, each command on a line.
	File        string   `json:"file,omitempty"`
	FileSHA256  string   `json:"file_sha256,omitempty"` // of the file on the machine; none from an agent that is older than that
	PeerCheck   []string `json:"peer_check,omitempty"`
	SharedCheck []string `json:"shared_check,omitempty"`
	// The keys by which it knows the members, in their order, or none for one without; nothing from an agent that is older than keys.
	MemberKeys []string `json:"member_keys,omitempty"`
}

// JobInfo is one of an agent's jobs, as far as schedules need it.
type JobInfo struct {
	Name              string   `json:"name"`
	Remote            bool     `json:"remote"` // the server may ask for it
	Lease             bool     `json:"lease"`  // a step has lease: true
	Reboot            bool     `json:"reboot"` // a step reboots
	RemoteWindow      string   `json:"remote_window,omitempty"`
	RemoteMinInterval Duration `json:"remote_min_interval,omitempty"`
	// Its steps in their order, for the page to show, or none from an agent that is older than that (decision 49).
	Steps []JobStep `json:"steps,omitempty"`
}

// JobStep is one of a job's steps: its name, and never what it runs.
type JobStep struct {
	Name   string `json:"name"`
	Lease  bool   `json:"lease,omitempty"`
	Reboot string `json:"reboot,omitempty"` // if_requested or always, for one that reboots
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
	maxMembers = link.MaxConfigMembers
	maxJobs    = link.MaxConfigJobs
	maxSteps   = link.MaxConfigSteps
	maxNameLen = 253
)

var (
	jobName    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	groupName  = jobName
	stepName   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	timeWindow = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])-([01][0-9]|2[0-3]):([0-5][0-9])$`)
	zoneName   = regexp.MustCompile(`^[A-Za-z0-9_+/-]{0,64}$`) // Europe/Copenhagen, Etc/GMT+1, CET or +04, never a path
)

// agentConfig reads what a Hello says of the agent's config, or says why it cannot. An older agent says nothing, and one
// with too many jobs or members only that: nil, and no error. A time zone that the server cannot use is left out, as
// unknown, and the rest kept.
func agentConfig(c *upkeepv1.AgentConfig, version string, now time.Time) (*AgentConfig, error) {
	if c == nil || c.GetTooMany() {
		return nil, nil
	}
	out := &AgentConfig{Group: c.GetGroup(), Members: c.GetMembers(), Jobs: []JobInfo{}, TimeZone: c.GetTimeZone(), Version: short(version),
		Heard: now.UnixMilli(), FileSHA256: configHash(c.GetFileSha256())}
	switch {
	case out.Group != "" && !groupName.MatchString(out.Group):
		return nil, fmt.Errorf("a group whose name is not one: %q", short(out.Group))
	case out.Group == "" && len(out.Members) > 0, out.Group != "" && len(out.Members) < 2:
		return nil, errors.New("a group with fewer than two members, or members without a group")
	case len(out.Members) > maxMembers:
		return nil, fmt.Errorf("a group of more than %d members", maxMembers)
	case len(c.GetJobs()) > maxJobs:
		return nil, fmt.Errorf("more than %d jobs", maxJobs)
	}
	if !zoneName.MatchString(out.TimeZone) || strings.HasPrefix(out.TimeZone, "/") {
		out.TimeZone = "" // unknown: the warnings then cannot compare its clock
	}
	for _, m := range out.Members {
		if !printable(m, maxNameLen) || m == "" {
			return nil, fmt.Errorf("a member whose name is not one: %q", short(m))
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(out.Members)))) != len(out.Members) {
		return nil, errors.New("a member listed twice")
	}
	if ks := c.GetMemberKeys(); len(ks) > 0 {
		if len(ks) != len(out.Members) {
			return nil, errors.New("not one key for each member")
		}
		for _, k := range ks {
			if _, err := keys.ParseHash(k); err != nil && k != "none" {
				return nil, errors.New("a member's key that is not one")
			}
		}
		out.MemberKeys = ks
	}
	bt, err := duration(c.GetBootTimeoutMs())
	if err != nil || bt == 0 {
		return nil, errors.New("a boot_timeout that is not one")
	}
	if out.RebootWindow = c.GetRebootWindow(); out.RebootWindow != "" && !timeWindow.MatchString(out.RebootWindow) {
		return nil, errors.New("a reboot_limit.window that is not one")
	}
	out.BootTimeout = Duration(min(bt, agentconfig.MaxBootTimeout)) // an agent up to 0.2.0 may have more, and one that somebody broke into
	if f := c.GetFile(); len(f) <= link.MaxConfigFile {
		out.File = shown(f, link.MaxConfigFile)
	}
	size := 0
	for _, line := range slices.Concat(c.GetPeerCheck(), c.GetSharedCheck()) {
		size += len(line)
	}
	if size <= link.MaxConfigChecks && len(c.GetPeerCheck())+len(c.GetSharedCheck()) <= link.MaxConfigCheckLines {
		line := func(s string) string { return shown(s, link.MaxConfigChecks) }
		out.PeerCheck, out.SharedCheck = mapped(c.GetPeerCheck(), line), mapped(c.GetSharedCheck(), line)
	}
	steps := 0
	for _, j := range c.GetJobs() {
		mi, err := duration(j.GetRemoteMinIntervalMs())
		switch {
		case !jobName.MatchString(j.GetName()):
			return nil, fmt.Errorf("a job whose name is not one: %q", short(j.GetName()))
		case j.GetName() == lease.JobByHand: // no agent has such a config, unless somebody broke into it
			return nil, fmt.Errorf("a job %s, which is the name of root's lease by hand", j.GetName())
		case j.GetRemoteWindow() != "" && !timeWindow.MatchString(j.GetRemoteWindow()):
			return nil, fmt.Errorf("job %s: a remote_limit.window that is not one", j.GetName())
		case err != nil:
			return nil, fmt.Errorf("job %s: a remote_limit.min_interval that is not one", j.GetName())
		case out.job(j.GetName()) != nil:
			return nil, fmt.Errorf("job %s twice", j.GetName())
		}
		job := JobInfo{Name: j.GetName(), Remote: j.GetRemote(), Lease: j.GetLease(), Reboot: j.GetReboot(),
			RemoteWindow: j.GetRemoteWindow(), RemoteMinInterval: Duration(mi)}
		if steps += len(j.GetSteps()); steps > maxSteps {
			return nil, fmt.Errorf("more than %d steps", maxSteps)
		}
		for _, st := range j.GetSteps() {
			switch r := st.GetReboot(); {
			case !stepName.MatchString(st.GetName()):
				return nil, fmt.Errorf("job %s: a step whose name is not one: %q", job.Name, short(st.GetName()))
			case slices.ContainsFunc(job.Steps, func(o JobStep) bool { return o.Name == st.GetName() }):
				return nil, fmt.Errorf("job %s: step %s twice", job.Name, st.GetName())
			case r != "" && r != string(agentconfig.RebootIfRequested) && r != string(agentconfig.RebootAlways):
				return nil, fmt.Errorf("job %s: step %s reboots in a way that this Upkeep server does not know", job.Name, st.GetName())
			}
			job.Steps = append(job.Steps, JobStep{Name: st.GetName(), Lease: st.GetLease(), Reboot: st.GetReboot()})
		}
		out.Jobs = append(out.Jobs, job)
	}
	return out, nil
}

func mapped(all []string, f func(string) string) (out []string) {
	for _, s := range all {
		out = append(out, f(s))
	}
	return out
}

// duration is a number of milliseconds, of any length that a time.Duration holds.
func duration(ms int64) (time.Duration, error) {
	if ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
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

// heard keeps what an agent's Hello said of its config. One that it cannot read is dropped with a warning, and the stream
// goes on: the lease runs through it, and the schedules can do without.
//
// It also keeps why the server has nothing of an agent's config, when it has nothing.
func (s *Server) heard(name string, hello *upkeepv1.Hello) {
	pc := hello.GetConfig()
	c, err := agentConfig(pc, hello.GetVersion(), s.now())
	var why string
	switch {
	case err != nil:
	case pc == nil:
		why = fmt.Sprintf("its version, %s, does not say what its config is", short(hello.GetVersion()))
	case pc.GetTooMany():
		why = fmt.Sprintf("it has more than %d jobs or members, or %d steps, and does not tell the Upkeep server of them", maxJobs, maxSteps)
	case c.Group != "" && !slices.Contains(c.Members, name):
		err = fmt.Errorf("it says that it is in group %s, and is not among its members", c.Group)
	}
	if err != nil {
		why = "what it said of its config cannot be used: " + err.Error()
		if s.agentSays(name, aboutStream) {
			s.log.Warn(fmt.Sprintf("%s's Hello says something of its config that the Upkeep server cannot use, so its schedules go without it: %v",
				name, err), "agent", name)
		}
		c = nil
	}
	s.mu.Lock()
	if c == nil {
		delete(s.configs, name)
	} else {
		s.configs[name] = c
	}
	if why == "" {
		delete(s.said, name)
	} else {
		s.said[name] = why
	}
	s.mu.Unlock()
	s.keepVersion(name, pc)
	if err := s.store.SaveConfig(name, c); err != nil && s.agentSays(name, aboutStream) {
		s.log.Warn(fmt.Sprintf("cannot keep %s's config on the disk; the Upkeep server knows it until it stops", name), "agent", name,
			"error", err)
	}
}

// configOf is what the server last heard of an agent's config, or nil, and why it has nothing, when it knows.
func (s *Server) configOf(name string) (*AgentConfig, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configs[name], s.said[name]
}

// noConfig is what the server says when it has nothing of an agent's config, and why, if it knows.
func noConfig(name, why string) string {
	return fmt.Sprintf("the Upkeep server has nothing of %s's config: %s", name, cmp.Or(why, "it has not connected since the server started keeping that"))
}
