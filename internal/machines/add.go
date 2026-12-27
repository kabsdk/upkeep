package machines

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/keys"
)

// Own is a key that this machine has itself.
type Own struct {
	Kind keys.Kind
	Name string
	Key  keys.Hash
	New  bool // it was made just now, and is in no file and no list yet
}

// Here is what Add has to know of this machine.
type Here struct {
	Own []Own
	// It is the Upkeep server's and an agent's, and both go by the one list.
	Both bool
}

// Change is what became of one line that was to be added.
type Change struct {
	Machine
	Same  bool     // it was there already, and nothing has changed
	Alone bool     // it was there already, and now it is the only one of its name
	Was   []string // what is gone: the beginning of a key, or what kind of line it was
	Also  []string // the beginnings of the keys that its name still has beside it
}

// What a line is called that is gone and had no key.
const (
	noKey   = "a line without a key (none)"
	badLine = "a line that cannot be read"
)

// RefusedError says why nothing was added: one line of text for each reason.
type RefusedError struct {
	Why []string
	// With --new it could be done, if that is meant.
	New bool
}

func (e *RefusedError) Error() string { return strings.Join(e.Why, "\n") }

// ParseLines reads the lines that are to be added: args are the words of a command line, which may be several lines' words.
func ParseLines(args []string) ([]Machine, error) {
	var lines []string
	for _, w := range strings.Fields(strings.Join(args, " ")) {
		if w == string(keys.Agent) || w == string(keys.Server) || len(lines) == 0 {
			lines = append(lines, w)
		} else {
			lines[len(lines)-1] += " " + w
		}
	}
	return parse(lines, false)
}

// ParseText reads them from a text, such as standard input.
func ParseText(text string) ([]Machine, error) {
	return parse(strings.Split(strings.TrimPrefix(text, mark), "\n"), true)
}

func parse(lines []string, number bool) ([]Machine, error) {
	var all []Machine
	var bad []string
	seen := map[string]bool{}
	for i, l := range lines {
		if s := strings.TrimSpace(l); s == "" || number && s[0] == '#' { // as arguments, a remark can only be what another program printed
			continue
		}
		m, err := ParseLine(l)
		if err != nil {
			why := err.Error()
			if number {
				why = Problem{Line: i + 1, Msg: why}.String()
			}
			bad = append(bad, why)
			continue
		}
		if !seen[m.String()] {
			all, seen[m.String()] = append(all, m), true
		}
	}
	if more := len(bad) - Most; more > 0 {
		bad = append(bad[:Most], fmt.Sprintf("and %d more lines that are not right", more))
	}
	if len(bad) == 0 && len(all) == 0 {
		bad = []string{"there is no line"}
	}
	if len(bad) > 0 {
		return nil, &RefusedError{Why: bad}
	}
	return all, nil
}

const header = "# Who takes part, and by which key. See https://kabsdk.github.io/upkeep/#machines\n"

// Add puts lines into the file with this data, all of them or none, and says what became of each. It touches no line of another name.
// replace allows what may be a mistake or worse: another key for a name, and a second server.
func Add(data []byte, add []Machine, here Here, replace bool) ([]byte, []Change, error) {
	var why, ask []string // what is refused in any case, and what is not with replace
	var done []Change
	var lines []string
	for l := range strings.Lines(strings.TrimPrefix(string(data), mark)) {
		lines = append(lines, l)
	}
	if n := len(lines); n > 0 && !strings.HasSuffix(lines[n-1], "\n") {
		lines[n-1] += "\n"
	}
	type of struct {
		kind keys.Kind
		name string
	}
	where, given := map[of][]int{}, map[of]bool{}
	for i, l := range lines {
		if kind, name := about(l); name != "" && strings.TrimSpace(l)[0] != '#' {
			where[of{kind, name}] = append(where[of{kind, name}], i)
		}
	}
	before := Read(data)
	var servers []string // that are there so far
	for _, o := range before.Servers {
		servers = append(servers, o.Name)
	}
	for _, m := range add {
		id := of{m.Kind, m.Name}
		if given[id] {
			why = append(why, m.Name+" is given twice, with two keys")
			continue
		}
		given[id] = true
		if p := notOurs(m, here.Own); p != "" {
			why = append(why, p)
			continue
		}
		at := where[id]
		if len(at) == 0 {
			if m.Kind == keys.Server {
				if i := slices.IndexFunc(servers, func(o string) bool { return o != m.Name }); i >= 0 {
					ask = append(ask, fmt.Sprintf("%s would be a second Upkeep server beside %s, and each may start every job that this machine allows",
						m.Name, servers[i]))
				}
				servers = append(servers, m.Name)
			}
			lines = append(lines, m.String()+"\n")
			done = append(done, Change{Machine: m})
			continue
		}
		c := Change{Machine: m}
		var in []int
		var has, odd []string // the keys here, and what is to be said of the other lines
		was := func(what string) {
			if !slices.Contains(c.Was, what) {
				c.Was = append(c.Was, what)
			}
		}
		keep := at[0]
		for _, i := range at {
			in = append(in, i+1)
			switch o, err := ParseLine(lines[i]); {
			case err != nil:
				odd = append(odd, fmt.Sprintf("%s has a line here that cannot be read, line %d: %v", m.Name, i+1, err))
				was(badLine)
			case o.same(m):
				c.Alone, keep = true, i
			case o.Key == nil:
				odd = append(odd, fmt.Sprintf("%s is here without a key (none), line %d: it is not set up yet, or somebody put it out", m.Name, i+1))
				was(noKey)
			case !slices.Contains(has, o.Key.Short()):
				has = append(has, o.Key.Short())
				was(o.Key.Short())
			}
		}
		// Of an agent with several lines none counts, and of a server each.
		if c.Alone && (len(at) == 1 || m.Kind == keys.Server && !replace) {
			done = append(done, Change{Machine: m, Same: true, Also: has})
			continue
		}
		if more := len(odd) - Most; more > 0 {
			odd = append(odd[:Most], fmt.Sprintf("and %d more such lines of %s", more, m.Name))
		}
		mine := slices.ContainsFunc(here.Own, func(o Own) bool { return o.Kind == m.Kind && o.Name == m.Name && m.Key != nil })
		rightOne := fmt.Sprintf(". On that machine, sudo %s key prints the right one", program(m.Kind))
		switch {
		case len(at) == 1 && mine && !here.Both && c.Was[0] == noKey: // nobody else can have made this key, and here nobody goes by the line
		case len(at) > 1 && m.Kind == keys.Agent:
			if len(odd) > 0 || m.Key == nil {
				rightOne = ""
			}
			ask = append(ask, fmt.Sprintf("%s has %d lines here, lines %s, so none of them counts%s", m.Name, len(at), and(in), rightOne))
			ask = append(ask, odd...)
		case len(has) == 0:
			ask = append(ask, odd...)
		case m.Key == nil:
			ask = append(ask, fmt.Sprintf("%s has the key %s here, and with none it would be out", m.Name, has[0]))
		default:
			the := "key "
			if len(has) > 1 {
				the = "keys "
			}
			ask = append(append(ask, odd...), fmt.Sprintf("%s has the %s here, and the new line has %s%s", m.Name, the+and(has), m.Key.Short(), rightOne))
		}
		for _, i := range at {
			lines[i] = ""
		}
		lines[keep] = m.String() + "\n"
		done = append(done, c)
	}
	switch {
	case len(why) > 0:
		return nil, nil, &RefusedError{Why: append(why, ask...)}
	case len(ask) > 0 && !replace:
		return nil, nil, &RefusedError{Why: ask, New: true}
	case !slices.ContainsFunc(done, func(c Change) bool { return !c.Same }):
		return data, done, nil
	}
	if len(data) == 0 {
		lines = append([]string{header}, lines...)
	}
	out := []byte(strings.Join(lines, ""))
	if len(out) > MaxSize {
		return nil, nil, &RefusedError{Why: []string{fmt.Sprintf("the list would be longer than %d MB", MaxSize>>20)}}
	}
	// Each line has to count, and none that counted may stop: an agent and a server cannot have the same key. Two agents with one would both be
	// out once somebody quarantines one of them.
	after := Read(out)
	has := map[keys.Hash][]string{}
	for name, o := range after.Agents {
		if o.Key != nil {
			has[*o.Key] = append(has[*o.Key], name)
		}
	}
	var twice []string
	for _, c := range done {
		if c.Same || c.Kind != keys.Agent || c.Key == nil || len(has[*c.Key]) < 2 {
			continue
		}
		names := slices.Sorted(slices.Values(has[*c.Key]))
		last := names[len(names)-1]
		if more := len(names) - Most; more > 0 {
			names, last = names[:Most+1], fmt.Sprintf("%d more", more)
		}
		twice = append(twice, fmt.Sprintf("%s and %s would have the same key here, and each machine has one of its own. On each of them, sudo upkeep-agent key prints the right one: give all their lines to a single add --new",
			strings.Join(names[:len(names)-1], ", "), last))
		delete(has, *c.Key)
	}
	if more := len(twice) - Most; more > 0 {
		twice = append(twice[:Most], fmt.Sprintf("and %d more keys that several machines would have", more))
	}
	why = append(why, twice...)
	for _, m := range add {
		if o, ok := after.Agents[m.Name]; m.Kind == keys.Agent && (!ok || !o.same(m)) {
			why = append(why, m.Name+"'s line has the key of the Upkeep server in it")
		}
	}
	for name := range before.Agents {
		if _, ok := after.Agents[name]; !ok && len(why) == 0 {
			why = append(why, "that is the key of "+name+", which is an agent here")
		}
	}
	if len(why) > 0 {
		return nil, nil, &RefusedError{Why: why}
	}
	return out, done, nil
}

// program is what root types on a machine of that kind.
func program(k keys.Kind) string {
	if k == keys.Server {
		return "upkeep-server"
	}
	return "upkeep-agent"
}

// notOurs says why a line cannot be right because of a key that this machine has itself, or nothing.
func notOurs(m Machine, own []Own) string {
	for _, o := range own {
		it := "this machine's own key"
		if o.Kind == keys.Server {
			it = "the key of the Upkeep server on this machine"
		}
		switch mine := m.Key != nil && *m.Key == o.Key; {
		case m.Kind == o.Kind && m.Name == o.Name && !mine && m.Key != nil: // with none it is from a list that went to several machines
			has := "the line does not have " + it + ", which begins with " + o.Key.Short()
			if o.New {
				has = "it has no key yet, so the line is of an earlier one"
			}
			return fmt.Sprintf("%s is this machine, and %s. Leave the line out here, and give the others what sudo %s key prints", m.Name, has, program(m.Kind))
		case mine && (m.Kind != o.Kind || m.Name != o.Name):
			return fmt.Sprintf("the line of %s %s has %s, which is %s %s", m.Kind, m.Name, it, o.Kind, o.Name)
		}
	}
	return ""
}
