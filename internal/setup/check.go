package setup

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
)

// Check says what is wrong with the machine's key and its list, for check-config, which says itself what is wrong with the config. None of
// it keeps the program from starting, so they are warnings: a deployment tool never holds the whole list back for one line.
func (m Machine) Check() []string {
	n, err := m.named()
	if err != nil || n.name == "" {
		return nil
	}
	return m.check(n, false, false)
}

// check does that for a machine whose name is known. Without a list nobody has begun to set it up, unless begun says so. If its key was
// replaced just now, whoever did that knows that its old line has to go.
func (m Machine) check(n named, begun, replaced bool) []string {
	var all []string
	say := func(format string, a ...any) { all = append(all, fmt.Sprintf(format, a...)) }
	k, kerr := m.key(n.name)
	if kerr != nil {
		say("%v", kerr)
	}
	data, err := m.Files.ReadFile(m.List)
	switch {
	case errors.Is(err, agentconfig.ErrNotExist) && !begun:
		return all
	case err != nil && !errors.Is(err, agentconfig.ErrNotExist):
		say("%v", err)
		return all
	case len(data) > machines.MaxSize:
		say("%s is longer than %d MB", m.List, machines.MaxSize>>20)
		return all
	}
	list := machines.Read(data)
	odd := append(slices.Clone(list.Bad), list.Odd...)
	for i, p := range odd {
		if i == machines.Most {
			say("%s has %d more lines that aren't right. Is it the list of machines?", m.List, len(odd)-i)
			break
		}
		say("%s, %s", m.List, p)
	}
	if k == nil && kerr == nil {
		say("there is no %s: sudo %s key makes it, and prints this machine's line for the others", m.keyFile(), m.Program)
	}
	// This machine's own line isn't needed here. But the others may have got it from the same place.
	var own []machines.Machine
	if o, ok := list.Agents[n.name]; ok && m.Kind == keys.Agent && o.Key == nil {
		say("%s has no key (none) for this machine, %s. Whoever has the same line believes nothing that it says", m.List, n.name)
	} else if ok && m.Kind == keys.Agent {
		own = append(own, o)
	} else if m.Kind == keys.Server {
		own = of(list.Servers, n.name)
	}
	if k != nil && !replaced && len(own) > 0 && !slices.ContainsFunc(own, func(o machines.Machine) bool { return *o.Key == k.Hash() }) {
		say("%s has another key for this machine, %s, than %s has. sudo %s key prints the right line", m.List, n.name, m.keyFile(), m.Program)
	}
	if m.Kind == keys.Server {
		var without []string
		for _, name := range slices.Sorted(maps.Keys(list.Agents)) {
			if list.Agents[name].Key == nil {
				without = append(without, name)
			}
		}
		if len(without) > 0 {
			say("%s has no key (none) for %s: who has none can't connect", m.List, some(without))
		}
		return all
	}
	if n.server != "" && len(of(list.Servers, n.server)) == 0 {
		say("%s has no line that counts for the Upkeep server, %s. On that machine, sudo upkeep-server key prints it", m.List, n.server)
	}
	for _, o := range list.Servers {
		if n.server != "" && o.Name != n.server {
			say("%s has %s as an Upkeep server, and upkeep_server.name in %s is %s. If it isn't one of yours, take its line out", m.List, o.Name, m.Config, n.server)
		}
	}
	var missing, without []string
	for _, o := range n.members {
		if l, ok := list.Agents[o]; !ok {
			missing = append(missing, o)
		} else if l.Key == nil {
			without = append(without, o)
		}
	}
	const until = "Until then nobody in the group gets the lease"
	if len(missing) > 0 {
		say("%s has no line that counts for %s, from this machine's group. On each machine, sudo upkeep key prints its line. %s", m.List, some(missing), until)
	}
	if len(without) > 0 {
		say("%s has no key (none) for %s, from this machine's group. %s", m.List, some(without), until)
	}
	return all
}

// some are names, and how many more there are.
func some(names []string) string {
	if more := len(names) - machines.Most; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:machines.Most], ", "), more)
	}
	return and(names)
}

func of(all []machines.Machine, name string) []machines.Machine {
	var own []machines.Machine
	for _, o := range all {
		if o.Name == name {
			own = append(own, o)
		}
	}
	return own
}
