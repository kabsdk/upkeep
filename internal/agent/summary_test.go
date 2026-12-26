package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/link"
)

// The summary has the group and, for each job by name, what the server needs for timing: whether it may start it, whether
// a step needs the lease or reboots, and the remote_limit. Past the limits it has nothing, rather than a Hello too long.
func TestSummary(t *testing.T) {
	yes, no := true, false
	cfg := &agentconfig.Config{
		Group:       &agentconfig.Group{Name: "lb", Members: []string{"a.example.com", "b.example.com"}},
		RebootLimit: agentconfig.RebootLimit{BootTimeout: agentconfig.Duration{Duration: 10 * time.Minute}, Window: "02:00-05:00"},
		Jobs: map[string]*agentconfig.Job{
			"patch": {RemoteLimit: &agentconfig.RemoteLimit{Window: "01:00-05:00", MinInterval: agentconfig.Duration{Duration: 16 * time.Hour}},
				Steps: []*agentconfig.Step{{Name: "pre"}, {Name: "patch", Lease: &yes}, {Name: "reboot", Lease: &yes, Reboot: agentconfig.RebootIfRequested}}},
			"backup":  {Steps: []*agentconfig.Step{{Name: "run", Lease: &no}}},
			"restore": {Remote: &no, Steps: []*agentconfig.Step{{Name: "run"}}},
		},
	}
	t.Setenv("TZ", "Europe/Copenhagen")
	s := summary(cfg)
	want := []link.JobInfo{
		{Name: "backup", Remote: true, Steps: []link.StepInfo{{Name: "run"}}},
		{Name: "patch", Remote: true, Lease: true, Reboot: true, RemoteWindow: "01:00-05:00", RemoteMinInterval: 16 * time.Hour,
			Steps: []link.StepInfo{{Name: "pre"}, {Name: "patch", Lease: true, NoReturn: true}, {Name: "reboot", Lease: true, Reboot: "if_requested"}}},
		{Name: "restore", Steps: []link.StepInfo{{Name: "run"}}},
	}
	if s.Group != "lb" || len(s.Members) != 2 || s.BootTimeout != 10*time.Minute || s.RebootWindow != "02:00-05:00" || s.TimeZone != "Europe/Copenhagen" ||
		fmt.Sprint(s.Jobs) != fmt.Sprint(want) {
		t.Errorf("summary %+v", s)
	}
	if s.File != "" || s.PeerCheck != nil {
		t.Errorf("a file and checks that the config does not have: %+v", s)
	}
	cfg.Text = "group:\n  name: lb\n"
	cfg.Group.PeerCheck = agentconfig.Commands{{"/usr/libexec/check", "{peer}:443", "two words"}}
	cfg.Group.SharedCheck = agentconfig.Commands{{"/usr/libexec/check", "lb:443"}}
	// As sha256sum has it, so that somebody can compare it with the file on the machine.
	if s := summary(cfg); s.FileHash != "16ceeb4fb084bb473dbcb0a740cd28d410f57f19c61375145b1ea83417712373" {
		t.Errorf("the file's hash is %s", s.FileHash)
	}
	if s := summary(cfg); s.File != cfg.Text || !slices.Equal(s.PeerCheck, []string{`/usr/libexec/check {peer}:443 "two words"`}) || !slices.Equal(s.SharedCheck, []string{"/usr/libexec/check lb:443"}) {
		t.Errorf("the file and the checks: %+v", s)
	}
	cfg.Text = strings.Repeat("#", link.MaxConfigFile+1)
	for range 50 {
		cfg.Group.PeerCheck = append(cfg.Group.PeerCheck, agentconfig.Command{strings.Repeat("x", 199)})
	}
	if s := summary(cfg); s.File != "" || s.FileHash != fileHash(cfg) || s.PeerCheck != nil || s.SharedCheck != nil || s.Group != "lb" || len(s.Jobs) != 3 {
		t.Errorf("a long file and long checks: %+v", s)
	}
	cfg.Group.Members[0] = "changed.example.com"
	if s.Members[0] != "a.example.com" {
		t.Error("the summary shares the config's members")
	}
	for range link.MaxConfigSteps {
		cfg.Jobs["restore"].Steps = append(cfg.Jobs["restore"].Steps, &agentconfig.Step{Name: "run"})
	}
	if s := summary(cfg); !s.TooMany || len(s.Jobs) != 0 {
		t.Errorf("more than %d steps: a summary of %d jobs", link.MaxConfigSteps, len(s.Jobs))
	}
	cfg.Jobs["restore"].Steps = nil
	for i := range link.MaxConfigJobs {
		cfg.Jobs[fmt.Sprintf("job-%d", i)] = &agentconfig.Job{}
	}
	if s := summary(cfg); !s.TooMany || s.FileHash != fileHash(cfg) || len(s.Jobs) != 0 || s.Group != "" || s.BootTimeout != 0 {
		t.Errorf("%d jobs: a summary of %+v", len(cfg.Jobs), s)
	}
}
