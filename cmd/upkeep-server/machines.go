package main

import (
	"context"
	"fmt"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/scrape"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

// thisMachine is what key and add work on. Tests replace it.
var thisMachine = func() (setup.Machine, error) {
	a, ok := serverAccount()
	if !ok {
		return setup.Machine{}, fmt.Errorf("there is no user %s, which the service runs as and whose the key is: make it, a system user and group "+
			"with no shell and no home", server.User)
	}
	files := checking()
	files.KeyOwner = nil
	return setup.Machine{Program: "upkeep-server", Kind: keys.Server, Config: installed, Other: agentconfig.DefaultPath, Files: files, AgentKey: keys.AgentFile,
		ServerKey: keys.ServerFile, List: machines.Path, Lock: setup.Lock, ServerUser: a.uid,
		InUse: func() error { return nil }, // the agents wait for it
		Runs:  func() (bool, error) { return scrape.Active(context.Background(), "upkeep-server.service") },
	}, nil
}
