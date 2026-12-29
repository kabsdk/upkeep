package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/link"
)

func goodConfig() *upkeepv1.AgentConfig {
	return &upkeepv1.AgentConfig{Group: "lb", Members: []string{"a.example.com", "b.example.com"}, BootTimeoutMs: 600000, RebootWindow: "02:00-05:00",
		TimeZone: "Europe/Copenhagen", Jobs: []*upkeepv1.JobInfo{
			{Name: "patch", Remote: true, Lease: true, Reboot: true, RemoteWindow: "01:00-05:00", RemoteMinIntervalMs: 16 * 3600000,
				Steps: []*upkeepv1.JobStep{{Name: "pre-check"}, {Name: "patch", Lease: true}, {Name: "reboot", Lease: true, Reboot: "if_requested"}}},
			{Name: "find-updates", Remote: true},
		}}
}

// What an agent says of its config is read as strictly as the rest of what it sends: one thing wrong, and none of it is
// taken. An older agent says nothing.
func TestAgentConfig(t *testing.T) {
	now := time.UnixMilli(1766000000000)
	c, err := agentConfig(goodConfig(), "v1.2", now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Group != "lb" || len(c.Members) != 2 || time.Duration(c.BootTimeout) != 10*time.Minute || c.RebootWindow != "02:00-05:00" || c.Version != "v1.2" ||
		c.Heard != now.UnixMilli() || c.job("patch") == nil || time.Duration(c.job("patch").RemoteMinInterval) != 16*time.Hour ||
		c.job("find-updates").Lease || c.job("nope") != nil {
		t.Errorf("read %+v", c)
	}
	if want := []JobStep{{Name: "pre-check"}, {Name: "patch", Lease: true}, {Name: "reboot", Lease: true, Reboot: "if_requested"}}; !slices.Equal(c.job("patch").Steps, want) ||
		c.job("find-updates").Steps != nil {
		t.Errorf("steps %+v", c.Jobs)
	}
	c1 := goodConfig()
	c1.MemberKeys = []string{keys.Hash{1}.String(), "none"}
	if c, err := agentConfig(c1, "", now); err != nil || !slices.Equal(c.MemberKeys, c1.MemberKeys) {
		t.Errorf("the members' keys: %+v, %v", c, err)
	}
	// The file and the checks are only shown: what a page cannot show is a ?, and what is too long is left out.
	c2 := goodConfig()
	c2.File, c2.PeerCheck, c2.SharedCheck = "version: 1\n# \u202eæ\x1b[0m\n", []string{"/x/tcp {member}"}, []string{"/x/https\n"}
	if c, err := agentConfig(c2, "", now); err != nil || c.File != "version: 1\n# ?æ?[0m\n" || !slices.Equal(c.PeerCheck, c2.PeerCheck) || len(c.SharedCheck) != 1 {
		t.Errorf("the file and the checks: %+v, %v", c, err)
	}
	c2.File, c2.PeerCheck = strings.Repeat("a", link.MaxConfigFile+1), []string{strings.Repeat("b", link.MaxConfigChecks+1)}
	if c, err := agentConfig(c2, "", now); err != nil || c.File != "" || c.PeerCheck != nil || c.SharedCheck != nil || c.Group != "lb" {
		t.Errorf("a file and checks that are too long: %+v, %v", c, err)
	}
	if c, err := agentConfig(nil, "v1.1", now); c != nil || err != nil {
		t.Errorf("an older agent: %v, %v", c, err)
	}
	single := goodConfig()
	single.Group, single.Members = "", nil
	if _, err := agentConfig(single, "", now); err != nil {
		t.Errorf("an agent without a group: %v", err)
	}
	for want, change := range map[string]func(c *upkeepv1.AgentConfig){
		"a group whose name is not one":         func(c *upkeepv1.AgentConfig) { c.Group = "LB" },
		"fewer than two members":                func(c *upkeepv1.AgentConfig) { c.Members = c.Members[:1] },
		"members without a group":               func(c *upkeepv1.AgentConfig) { c.Group = "" },
		"a member listed twice":                 func(c *upkeepv1.AgentConfig) { c.Members = []string{"a", "b", "a"} },
		"not one key for each member":           func(c *upkeepv1.AgentConfig) { c.MemberKeys = []string{"none"} },
		"a member's key that is not one":        func(c *upkeepv1.AgentConfig) { c.MemberKeys = []string{"none", "<b>"} },
		"a member whose name is not one":        func(c *upkeepv1.AgentConfig) { c.Members = []string{"a", "b\n"} },
		"more than 256 members":                 func(c *upkeepv1.AgentConfig) { c.Members = make([]string, 257) },
		"a boot_timeout that is not one":        func(c *upkeepv1.AgentConfig) { c.BootTimeoutMs = 0 },
		"a reboot_limit.window that is not one": func(c *upkeepv1.AgentConfig) { c.RebootWindow = "02:00-05:00\n" },
		"a job whose name is not one":           func(c *upkeepv1.AgentConfig) { c.Jobs[1].Name = "Find" },
		"a job lease, which is the name of":     func(c *upkeepv1.AgentConfig) { c.Jobs[1].Name = "lease" },
		"job patch twice":                       func(c *upkeepv1.AgentConfig) { c.Jobs[1].Name = "patch" },
		"job patch: a remote_limit.window":      func(c *upkeepv1.AgentConfig) { c.Jobs[0].RemoteWindow = "1:00-5:00" },
		"job patch: a remote_limit.min_inter":   func(c *upkeepv1.AgentConfig) { c.Jobs[0].RemoteMinIntervalMs = -1 },
		"job patch: a step whose name is not":   func(c *upkeepv1.AgentConfig) { c.Jobs[0].Steps[0].Name = "<b>" },
		"job patch: step patch twice":           func(c *upkeepv1.AgentConfig) { c.Jobs[0].Steps[0].Name = "patch" },
		"job patch: step reboot reboots in a ":  func(c *upkeepv1.AgentConfig) { c.Jobs[0].Steps[2].Reboot = "now" },
		"more than 1024 steps": func(c *upkeepv1.AgentConfig) {
			for i := range 1022 {
				c.Jobs[1].Steps = append(c.Jobs[1].Steps, &upkeepv1.JobStep{Name: fmt.Sprint("s", i)})
			}
		},
		"more than 256 jobs": func(c *upkeepv1.AgentConfig) {
			for range 256 {
				c.Jobs = append(c.Jobs, &upkeepv1.JobInfo{Name: "x"})
			}
		},
	} {
		c := goodConfig()
		change(c)
		if got, err := agentConfig(c, "", now); got != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, %v", want, got, err)
		}
	}
	// A time zone that cannot be one is left out, as unknown, and the rest is kept.
	for _, tz := range []string{"../x", "/etc/passwd", "CET-1CEST,M3.5.0", strings.Repeat("A", 65)} {
		c := goodConfig()
		c.TimeZone = tz
		if got, err := agentConfig(c, "", now); err != nil || got.TimeZone != "" || got.Group != "lb" {
			t.Errorf("time zone %q: %+v, %v", tz, got, err)
		}
	}
	// A number of milliseconds that a time.Duration cannot hold is not taken for a short one; a long one is taken, and of a
	// boot_timeout no more than the agent's check-config lets through: an agent is down, and counted nowhere, for no longer.
	long := goodConfig()
	long.BootTimeoutMs, long.Jobs[0].RemoteMinIntervalMs = 400*24*3600000, 400*24*3600000
	if got, err := agentConfig(long, "", now); err != nil || time.Duration(got.BootTimeout) != agentconfig.MaxBootTimeout ||
		time.Duration(got.Jobs[0].RemoteMinInterval) != 400*24*time.Hour {
		t.Errorf("400 days: %+v, %v", got, err)
	}
	long.BootTimeoutMs = agentconfig.MaxBootTimeout.Milliseconds()
	if got, err := agentConfig(long, "", now); err != nil || time.Duration(got.BootTimeout) != agentconfig.MaxBootTimeout {
		t.Errorf("a day: %+v, %v", got, err)
	}
	for _, ms := range []int64{1 << 62, 1<<63 - 1, -1} {
		c := goodConfig()
		c.BootTimeoutMs = ms
		if _, err := agentConfig(c, "", now); err == nil {
			t.Errorf("boot_timeout of %d ms was taken", ms)
		}
	}
}

// A boot_timeout that a server up to 0.2.0 stored counts for no more than the longest one either.
func TestStoredBootTimeout(t *testing.T) {
	for _, st := range bothStores(t) {
		for a, d := range map[string]time.Duration{"a.example.com": 87600 * time.Hour, "b.example.com": time.Hour} {
			if err := st.SaveConfig(a, &AgentConfig{Jobs: []JobInfo{}, BootTimeout: Duration(d)}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.Configs()
		if err != nil || time.Duration(got["a.example.com"].BootTimeout) != agentconfig.MaxBootTimeout || time.Duration(got["b.example.com"].BootTimeout) != time.Hour {
			t.Errorf("%T: %+v, %+v, %v", st, got["a.example.com"], got["b.example.com"], err)
		}
	}
}

// The server keeps what an agent said, and forgets it when the agent says nothing or something it cannot take, such as a
// group that it is not in itself.
func TestHeard(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&logs, nil)), now: time.Now, configs: map[string]*AgentConfig{}, said: map[string]string{},
		store: NewMemoryStore()}
	s.heard("a.example.com", &upkeepv1.Hello{Config: goodConfig()})
	if c, _ := s.configOf("a.example.com"); c == nil || c.Group != "lb" {
		t.Fatalf("kept %+v", c)
	}
	if got, _ := s.store.Configs(); got["a.example.com"] == nil {
		t.Error("not kept in the store")
	}
	s.heard("c.example.com", &upkeepv1.Hello{Config: goodConfig()})
	if c, why := s.configOf("c.example.com"); c != nil || !strings.Contains(why, "in group lb, and is not among its members") ||
		!strings.Contains(logs.String(), "in group lb, and is not among its members") {
		t.Errorf("a config of a group without the agent was kept:\n%s", logs.String())
	}
	s.heard("a.example.com", &upkeepv1.Hello{Version: "v0.9"})
	c, why := s.configOf("a.example.com")
	if got, _ := s.store.Configs(); c != nil || got["a.example.com"] != nil || why != "its version, v0.9, does not say what its config is" {
		t.Errorf("what an agent that now says nothing said before was kept, or why not: %q", why)
	}
	s.heard("a.example.com", &upkeepv1.Hello{Config: &upkeepv1.AgentConfig{TooMany: true}})
	if c, why := s.configOf("a.example.com"); c != nil || !strings.Contains(why, "more than 256 jobs or members") {
		t.Errorf("too many: %v, %q", c, why)
	}
}
