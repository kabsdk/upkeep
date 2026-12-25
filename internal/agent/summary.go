package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/zone"
)

// summary is what the server may know of the agent's config, which the Hello tells it (decision 44): enough to show it,
// and to time a schedule's runs. Nothing in it decides what runs or whether it is safe. Past the limits, only that.
func summary(cfg *agentconfig.Config) *link.AgentConfig {
	steps := 0
	for _, j := range cfg.Jobs {
		steps += len(j.Steps)
	}
	if len(cfg.Jobs) > link.MaxConfigJobs || steps > link.MaxConfigSteps || cfg.Group != nil && len(cfg.Group.Members) > link.MaxConfigMembers {
		return &link.AgentConfig{Jobs: []link.JobInfo{}, TooMany: true, FileHash: fileHash(cfg)}
	}
	s := &link.AgentConfig{Jobs: []link.JobInfo{}, BootTimeout: cfg.RebootLimit.BootTimeout.Duration, TimeZone: zone.Name(),
		RebootWindow: cfg.RebootLimit.Window, FileHash: fileHash(cfg)}
	if len(cfg.Text) <= link.MaxConfigFile {
		s.File = strings.ToValidUTF8(cfg.Text, "?")
	}
	if g := cfg.Group; g != nil {
		s.Group, s.Members = g.Name, slices.Clone(g.Members)
		for _, m := range g.Members {
			key := "none"
			if k, ok := cfg.Keys[m]; ok {
				key = k.String()
			}
			s.MemberKeys = append(s.MemberKeys, key)
		}
		if s.PeerCheck, s.SharedCheck = shown(g.PeerCheck), shown(g.SharedCheck); size(s.PeerCheck)+size(s.SharedCheck) > link.MaxConfigChecks ||
			len(s.PeerCheck)+len(s.SharedCheck) > link.MaxConfigCheckLines {
			s.PeerCheck, s.SharedCheck = nil, nil // the file has them, and so has the machine
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Jobs)) {
		j := cfg.Jobs[name]
		info := link.JobInfo{Name: name, Remote: j.Remote == nil || *j.Remote}
		noReturn := j.NoReturn()
		for i, st := range j.Steps {
			info.Lease = info.Lease || st.NeedsLease()
			info.Reboot = info.Reboot || st.Reboot != ""
			info.Steps = append(info.Steps, link.StepInfo{Name: st.Name, Lease: st.NeedsLease(), Reboot: string(st.Reboot), NoReturn: i == noReturn})
		}
		if l := j.RemoteLimit; l != nil {
			info.RemoteWindow, info.RemoteMinInterval = l.Window, l.MinInterval.Duration
		}
		s.Jobs = append(s.Jobs, info)
	}
	return s
}

// fileHash names a version of the config file.
func fileHash(cfg *agentconfig.Config) string {
	h := sha256.Sum256([]byte(cfg.Text))
	return hex.EncodeToString(h[:])
}

// shown is each command as the job log shows it.
func shown(commands agentconfig.Commands) (all []string) {
	for _, c := range commands {
		all = append(all, strings.ToValidUTF8(jobs.ShowArgv(c), "?"))
	}
	return all
}

func size(all []string) (n int) {
	for _, s := range all {
		n += len(s)
	}
	return n
}
