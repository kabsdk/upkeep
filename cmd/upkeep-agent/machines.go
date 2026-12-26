package main

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/setup"
)

// thisMachine is what key and add work on. Tests replace it.
var thisMachine = func() setup.Machine {
	m := setup.Agent()
	m.InUse = func() error { return inUse(agentconfig.Machine, agentconfig.StateDir) }
	return m
}

// inUse says why this machine cannot have another key now. Until the others have its new line they believe nothing that it says: if it had
// the lease, nobody would hear that it is over, and if another member has it, this machine could not be asked about it. It goes by what the
// agent wrote down in dir, so the agent need not run.
func inUse(files agentconfig.Files, dir string) error {
	path := filepath.Join(dir, "agent.json")
	data, err := files.ReadFile(path)
	run := ""
	if err == nil {
		run, err = jobs.GoingOn(data)
	}
	switch {
	case errors.Is(err, agentconfig.ErrNotExist): // the agent has not run yet
	case err != nil:
		return fmt.Errorf("whether a job is running cannot be read: %w", err)
	case run != "":
		return fmt.Errorf("%s is running. Wait for its end", run)
	}
	path = filepath.Join(dir, "lease.json")
	data, err = files.ReadFile(path)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return nil
	}
	var s lease.State
	if err == nil {
		s, err = lease.ReadState(path, data)
	}
	switch {
	case err != nil:
		return fmt.Errorf("whether the lease is in use cannot be read: %w", err)
	case s.Mine != nil:
		return errors.New("this machine has its group's lease, or asks for it. See sudo upkeep-agent lease")
	case len(s.Notes) > 0:
		return fmt.Errorf("%s has the group's lease, or may have it. See sudo upkeep-agent lease", strings.Join(slices.Sorted(maps.Keys(s.Notes)), ", "))
	}
	return nil
}
