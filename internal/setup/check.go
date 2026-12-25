package setup

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
)

// Check says what is wrong with the machine's key and its list, for check-config, which says itself what is wrong with the config. problems
// are those with which a server that runs wouldn't start again, or would let nobody in. The rest are warnings: a deployment tool never holds
// the whole list back for one line, and an agent goes on with root's jobs without any.
func (m Machine) Check() (warnings, problems []string) {
	n, err := m.named()
	if err != nil || n.name == "" {
		return nil, nil
	}
	return m.check(n, false)
}

// check does that for a machine whose name is known. If its key was replaced just now, whoever did that knows that its old line has to go.
func (m Machine) check(n named, replaced bool) (all, problems []string) {
	say := func(format string, a ...any) { all = append(all, fmt.Sprintf(format, a...)) }
	id := m.Identity(n.name)
	switch {
	case id.KeyWhy == nil:
	case m.Kind == keys.Server && (id.keyLost || id.KeyData != nil || errors.Is(id.KeyWhy, errUnusable)):
		problems = append(problems, id.KeyWhy.Error())
	default:
		say("%v", id.KeyWhy)
	}
	if why := id.unread(); why != "" && m.Kind == keys.Server {
		return all, append(problems, why)
	} else if why != "" {
		return append(all, why), nil
	}
	k, list := id.Key, id.List
	odd := append(slices.Clone(list.Bad), list.Odd...)
	for i, p := range odd {
		if i == machines.Most {
			say("%s has %d more lines that aren't right. Is it the list of machines?", m.List, len(odd)-i)
			break
		}
		say("%s, %s", m.List, p)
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
		if len(list.Agents) == 0 {
			if goes := m.goes(); list.Empty() && len(goes) > 0 {
				problems = append(problems, fmt.Sprintf("%s has no line that counts, and the Upkeep server goes on with the list that it had, which has a key for %s. "+
					"Put the file back before the server restarts, or nobody can connect", m.List, some(goes)))
			} else {
				say("%s has no agent that counts, so none can connect. On an agent's machine, sudo upkeep key prints its line", m.List)
			}
		}
		var without []string
		for _, name := range slices.Sorted(maps.Keys(list.Agents)) {
			if list.Agents[name].Key == nil {
				without = append(without, name)
			}
		}
		if len(without) > 0 {
			say("%s has no key (none) for %s: who has none can't connect", m.List, some(without))
		}
		return all, problems
	}
	if n.server != "" && id.NoServer(n.server) != "" {
		say("%s", id.NoServer(n.server))
	}
	for _, o := range list.Servers {
		if n.server != "" && o.Name != n.server {
			say("%s has %s as an Upkeep server, and upkeep_server.name in %s is %s. If it isn't one of yours, take its line out", m.List, o.Name, m.Config, n.server)
		}
	}
	return append(all, id.NoMembers(n.members)...), nil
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
