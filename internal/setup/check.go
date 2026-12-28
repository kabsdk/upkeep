package setup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
)

// Check says what is wrong with the machine's key and its list, for check-config, which says itself what is wrong with the config. problems
// are those with which a server that runs would not start again, or would let nobody in. The rest are warnings: a deployment tool never holds
// the whole list back for one line, and an agent goes on with root's jobs without any.
func (m Machine) Check() (warnings, problems []string) {
	n, err := m.named()
	if err != nil || n.name == "" {
		return nil, nil
	}
	return m.check(n, false, nil)
}

// check does that for a machine whose name is known. If its key was replaced just now, whoever did that knows that its old line has to go.
// Of the agents that the server refuses all the same, it names those in lines, or all if that is nil.
func (m Machine) check(n named, replaced bool, lines []machines.Machine) (all, problems []string) {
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
	var refused []string
	for i, p := range odd {
		if i == machines.Most {
			say("%s has %d more lines that are not right. Is it the list of machines?", m.List, len(odd)-i)
			break
		}
		say("%s, %s", m.List, p)
	}
	// This machine's own line is not needed here. But the others may have got it from the same place.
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
		known, err := m.knows()
		if err != nil && !list.Empty() {
			say("this cannot tell whom the Upkeep server refuses because of a quarantine: %v", err)
		}
		if len(list.Agents) == 0 {
			agents, now := known.Agents, known.Now
			if list.Empty() && err != nil {
				say("%s has no line that counts, and this cannot tell whether the Upkeep server had agents before: %v", m.List, err)
			}
			if list.Empty() && len(agents) > 0 && now {
				problems = append(problems, fmt.Sprintf("%s has no line that counts, and the Upkeep server goes on with the list that it had, which has a key for %s. "+
					"Put the file back before the Upkeep server restarts, or nobody can connect", m.List, some(agents)))
			} else if list.Empty() && len(agents) > 0 {
				problems = append(problems, fmt.Sprintf("%s has no line that counts, and the last one that the Upkeep server could use had a key for %s. "+
					"Put the file back, or nobody can connect", m.List, some(agents)))
			} else {
				say("%s has no agent whose line counts, so none can connect. An agent's machine prints the command that adds it here when it registers, and later with sudo upkeep-agent key", m.List)
			}
		}
		var without []string
		for _, name := range slices.Sorted(maps.Keys(list.Agents)) {
			if list.Agents[name].Key == nil {
				without = append(without, name)
			}
		}
		if len(without) > 0 {
			say("%s has no key (none) for %s: who has none cannot connect", m.List, some(without))
		}
		more, out := 0, map[keys.Hash][]PutOut{}
		for _, o := range known.Out {
			out[o.Key] = append(out[o.Key], o)
		}
		for _, name := range slices.Sorted(maps.Keys(list.Agents)) {
			key := list.Agents[name].Key
			if key == nil {
				continue
			}
			if o := Refuses(name, out[*key]); o == nil {
				continue
			} else if lines != nil && !slices.ContainsFunc(lines, func(l machines.Machine) bool { return l.Kind == keys.Agent && l.Name == name }) {
				more++
			} else {
				refused = append(refused, fmt.Sprintf("the Upkeep server refuses %s: %s", name, o.Why(onClock)))
			}
		}
		if n := len(refused) - machines.Most; n > 0 {
			refused, more = refused[:machines.Most], more+n
		}
		all = append(all, refused...)
		if more > 0 && lines == nil {
			say("the Upkeep server refuses %d more in the same way", more)
		} else if more > 0 {
			say("the Upkeep server refuses %d more of the list's agents, whose keys a quarantine put out. sudo %s check-config names them", more, m.Program)
		}
		return all, problems
	}
	if n.server != "" && id.NoServer(n.server) != "" {
		say("%s", id.NoServer(n.server))
	}
	for _, o := range list.Servers {
		if n.server != "" && o.Name != n.server {
			say("%s has %s as an Upkeep server, and upkeep_server.name in %s is %s. If it is not one of yours, take its line out", m.List, o.Name, m.Config, n.server)
		}
	}
	return append(all, id.NoMembers(n.members)...), nil
}

// CheckKey says whether a file would be this machine's key, and whether that key has a hash: 0 and one line if so, 1 and why if not, and
// 2 if it cannot tell. words are the file and the hash. The file is not in place yet, as when a deployment tool has it in a directory of its
// own, so this looks at what is in it and not at whose it is, and changes nothing. What it says has the key's name and its hash, and nothing
// else of the file.
func (m Machine) CheckKey(words []string, stdout, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "%s: %s\n", m.Program, fmt.Sprintf(format, a...))
		return code
	}
	if len(words) != 2 || strings.HasPrefix(words[0], "-") {
		return fail(2, "check-key takes FILE and HASH, and HASH is the last word of the machine's line")
	}
	path := words[0]
	want, err := keys.ParseHash(words[1])
	if err != nil { // without what was given: it may be the key
		return fail(1, "HASH: %v", err)
	}
	n, err := m.whose()
	if errors.Is(err, fs.ErrPermission) {
		return fail(2, "%s cannot be read as user %d; run this as root: sudo %s check-key FILE HASH", m.Config, os.Geteuid(), m.Program)
	}
	if err != nil {
		return fail(2, "%v", err)
	}
	data, _, err := m.Files.FS.ReadHead(path, keys.MaxFile+1)
	if pe := (*fs.PathError)(nil); errors.Is(err, syscall.ELOOP) {
		err = errors.New("it is a symbolic link")
	} else if errors.As(err, &pe) {
		err = pe.Err
	}
	if err != nil {
		return fail(2, "%s cannot be read: %v", path, err)
	}
	other := keys.Server
	if m.Kind == keys.Server {
		other = keys.Agent
	}
	k, err := keys.Read(data, m.Kind, n.name)
	another := (*keys.OtherMachineError)(nil)
	switch {
	case errors.As(err, &another):
		return fail(1, "%s is the key of the %s %s, and this machine is %s, as %s in %s says", path, called(m.Kind), another.Made, n.name, m.nameField(), m.Config)
	case err != nil:
		// The name in a first line is said only of a file that is a key.
		if made := keys.Made(data, other); made != "" {
			if _, err := keys.Read(data, other, made); err == nil {
				return fail(1, "%s is the key of the %s %s, which %s check-key checks: this is %s", path, called(other), made, service(other), m.Program)
			}
		}
		return fail(1, "%s: %v", path, err)
	case k.Hash() != want:
		return fail(1, "%s is the key of the %s %s, and its hash is %s, not %s", path, called(m.Kind), n.name, k.Hash(), want)
	}
	fmt.Fprintf(stdout, "%s: ok, the key of the %s %s with that hash\n", path, called(m.Kind), n.name)
	return 0
}

// called is what a machine is to the others, in a sentence.
func called(k keys.Kind) string {
	if k == keys.Server {
		return "Upkeep server"
	}
	return "agent"
}

func onClock(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04") }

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
