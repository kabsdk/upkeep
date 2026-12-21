package agent

import (
	"fmt"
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
		RebootLimit: agentconfig.RebootLimit{BootTimeout: agentconfig.Duration{Duration: 10 * time.Minute}},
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
			Steps: []link.StepInfo{{Name: "pre"}, {Name: "patch", Lease: true}, {Name: "reboot", Lease: true, Reboot: "if_requested"}}},
		{Name: "restore", Steps: []link.StepInfo{{Name: "run"}}},
	}
	if s.Group != "lb" || len(s.Members) != 2 || s.BootTimeout != 10*time.Minute || s.TimeZone != "Europe/Copenhagen" ||
		fmt.Sprint(s.Jobs) != fmt.Sprint(want) {
		t.Errorf("summary %+v", s)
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
	if s := summary(cfg); !s.TooMany || len(s.Jobs) != 0 || s.Group != "" || s.BootTimeout != 0 {
		t.Errorf("%d jobs: a summary of %+v", len(cfg.Jobs), s)
	}
}
