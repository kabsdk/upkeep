package setup

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"slices"
	"strconv"
	"strings"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/scrape"
)

// Agent is the machine as its agent sees it. InUse is missing.
func Agent() Machine {
	m := Machine{Program: "upkeep-agent", Kind: keys.Agent, Config: agentconfig.DefaultPath, Other: ServerConfig, Files: agentconfig.Machine,
		AgentKey: keys.AgentFile, ServerKey: keys.ServerFile, List: machines.Path, Lock: Lock}
	m.Runs = func() (bool, error) { return scrape.Active(context.Background(), service(m.Kind)+".service") }
	if u, err := user.Lookup(keys.ServerUser); err == nil { // the server is on this machine too
		if id, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			m.ServerUser = uint32(id)
		}
	}
	return m
}

// Server is the machine as its Upkeep server sees it, which runs as that user.
func Server(config string, uid uint32) Machine {
	m := Agent()
	m.Program, m.Kind, m.Config, m.Other, m.ServerUser = "upkeep-server", keys.Server, config, agentconfig.DefaultPath, uid
	m.Runs = func() (bool, error) { return scrape.Active(context.Background(), service(m.Kind)+".service") }
	m.InUse = func() error { return nil } // the agents wait for it
	return m
}

// Identity is who this machine is, and whom it believes, as its two files say.
type Identity struct {
	Key  *keys.Key      // nil if there is none that can be used
	List *machines.List // with nobody in it if the file cannot be read
	// Why there is no key, and why the list could not be read, or nil. That there is no list says ErrNotExist of agentconfig's.
	KeyWhy, ListWhy error
	// The server's key is gone, or was never made here, and there are or were agents that may know this server by it.
	keyLost bool
	// The files as they were read, or nil.
	KeyData, ListData []byte

	path string // the list's
}

// Identity reads them. name is the one in the config. Nothing that is wrong with them keeps a program from starting.
func (m Machine) Identity(name string) Identity {
	id := Identity{List: machines.Read(nil), path: m.List}
	id.Key, id.KeyData, id.KeyWhy = m.readKey(name)
	id.ListData, id.ListWhy = m.ReadList()
	if id.ListWhy == nil {
		id.List = machines.Read(id.ListData)
	}
	if id.Key != nil || id.KeyWhy != nil {
		return id
	}
	id.KeyWhy = fmt.Errorf("there is no %s: sudo %s key makes it, and prints this machine's line for the others", m.keyFile(), m.Program)
	if m.Kind != keys.Server {
		return id
	}
	may := "agents may know this Upkeep server by the key that it had"
	if len(id.List.Agents) == 0 && len(of(id.List.Servers, name)) == 0 { // then the list may be lost too
		known, err := m.knows()
		if err == nil && len(known.Agents) == 0 {
			return id
		} else if err != nil {
			may = "this cannot tell whether agents know this Upkeep server by a key that it had: " + err.Error()
		}
	}
	id.keyLost, id.KeyWhy = true, fmt.Errorf("there is no %[1]s, and %[2]s. Put the copy of that key back: "+
		"sudo install -m 0600 -o upkeep-server -g upkeep-server COPY %[1]s. If there is no copy, or this Upkeep server never had a key: sudo %[3]s key --new, "+
		"and each agent needs the line that it prints", m.keyFile(), may, m.Program)
	return id
}

// ReadList reads the list as it is now.
func (m Machine) ReadList() ([]byte, error) {
	data, err := m.Files.ReadFile(m.List)
	if err == nil && len(data) > machines.MaxSize {
		data, err = nil, fmt.Errorf("%s is longer than %d MB", m.List, machines.MaxSize>>20)
	}
	return data, err
}

// unread is why the list cannot be read, or empty if it can be or is not there: then whoever is looked for in it is missing, which says more.
func (id Identity) unread() string {
	if id.ListWhy == nil || errors.Is(id.ListWhy, agentconfig.ErrNotExist) {
		return ""
	}
	return id.ListWhy.Error()
}

// Servers are the keys of the Upkeep server of that name.
func (id Identity) Servers(name string) (all []keys.Hash) {
	for _, m := range of(id.List.Servers, name) {
		all = append(all, *m.Key)
	}
	return all
}

// Agents are the keys by which this machine knows the agents, itself by the one that it has.
func (id Identity) Agents() map[string]keys.Hash {
	all := map[string]keys.Hash{}
	for name, m := range id.List.Agents {
		if m.Key != nil {
			all[name] = *m.Key
		}
	}
	if k := id.Key; k != nil {
		all[k.Name] = k.Hash()
	}
	return all
}

// Uses is what an agent of the group with these others takes from the list, to see whether a change of the file is one for it.
func (id Identity) Uses(server string, others []string) string {
	if id.unread() != "" {
		return id.unread()
	}
	return uses(id.List, server, others)
}

func uses(l *machines.List, server string, others []string) string {
	var all []string
	for _, o := range of(l.Servers, server) {
		all = append(all, o.String())
	}
	for _, name := range others {
		if o, ok := l.Agents[name]; ok {
			all = append(all, o.String())
		}
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

// NoServer says why the agent cannot tell the Upkeep server of that name from anybody else, or nothing if it can.
func (id Identity) NoServer(name string) string {
	switch {
	case id.unread() != "":
		return id.unread()
	case len(of(id.List.Servers, name)) == 0:
		return fmt.Sprintf("%s has no line that counts for the Upkeep server, %s. On that machine, sudo upkeep-server key prints it", id.path, name)
	}
	return ""
}

// NoMembers says why the others in the agent's group cannot all be asked for the lease, or nothing if they can.
func (id Identity) NoMembers(others []string) (all []string) {
	if len(others) > 0 && id.unread() != "" {
		return []string{id.unread()}
	}
	var missing, without []string
	for _, o := range others {
		if l, ok := id.List.Agents[o]; !ok {
			missing = append(missing, o)
		} else if l.Key == nil {
			without = append(without, o)
		}
	}
	const until = "Until then nobody in the group gets the lease"
	if len(missing) > 0 {
		all = append(all, fmt.Sprintf("%s has no line that counts for %s, from this machine's group. On each machine, sudo upkeep-agent key prints its line. %s",
			id.path, some(missing), until))
	}
	if len(without) > 0 {
		all = append(all, fmt.Sprintf("%s has no key (none) for %s, from this machine's group. %s", id.path, some(without), until))
	}
	return all
}
