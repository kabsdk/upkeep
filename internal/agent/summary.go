package agent

import (
	"maps"
	"slices"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/zone"
)

// summary is what the server may know of the agent's config, which the Hello tells it (decision 44): enough to show it,
// and to time a schedule's runs. Nothing in it decides what runs or whether it is safe. Past the limits, only that.
func summary(cfg *agentconfig.Config) *link.AgentConfig {
	if len(cfg.Jobs) > link.MaxConfigJobs || cfg.Group != nil && len(cfg.Group.Members) > link.MaxConfigMembers {
		return &link.AgentConfig{Jobs: []link.JobInfo{}, TooMany: true}
	}
	s := &link.AgentConfig{Jobs: []link.JobInfo{}, BootTimeout: cfg.RebootLimit.BootTimeout.Duration, TimeZone: zone.Name()}
	if g := cfg.Group; g != nil {
		s.Group, s.Members = g.Name, slices.Clone(g.Members)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Jobs)) {
		j := cfg.Jobs[name]
		info := link.JobInfo{Name: name, Remote: j.Remote == nil || *j.Remote}
		for _, st := range j.Steps {
			info.Lease = info.Lease || st.Lease != nil && *st.Lease
			info.Reboot = info.Reboot || st.Reboot != ""
		}
		if l := j.RemoteLimit; l != nil {
			info.RemoteWindow, info.RemoteMinInterval = l.Window, l.MinInterval.Duration
		}
		s.Jobs = append(s.Jobs, info)
	}
	return s
}
