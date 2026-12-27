// Package machines has the list of who may take part, and by which key: the file machines, which says whom the server lets in, and
// whom an agent believes (decision 81).
//
// Each line is a machine's, by its kind, its name and its key's hash:
//
//	server upkeep01.infra.example.com sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0=
//	agent  app01.infra.example.com    sha256//ycXLu20u81LGFsaAnmUwkXeOBHLOEEEn+vBqfVvlRdU=
//	agent  app02.infra.example.com    none
//
// A name and a key count only as a pair, so whoever shows somebody else's key harms nobody but themselves. What is wrong with one
// line never keeps another from counting.
package machines

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/keys"
)

const (
	// Path is where the list is.
	Path = "/etc/upkeep/machines"
	// MaxSize is how long it may be, as every file of Upkeep's: about 12,000 lines.
	MaxSize = 1 << 20

	mark = "\ufeff" // what some editors put before a text
	none = "none"   // the machine belongs here, and no key of it counts: it is not set up yet, or was put out
)

// Machine is what one line says.
type Machine struct {
	Kind keys.Kind
	Name string
	Key  *keys.Hash // nil for none
}

func (m Machine) String() string {
	key := none
	if m.Key != nil {
		key = m.Key.String()
	}
	return fmt.Sprintf("%s %s %s", m.Kind, m.Name, key)
}

func (m Machine) same(o Machine) bool {
	return m.Kind == o.Kind && m.Name == o.Name && (m.Key == nil) == (o.Key == nil) && (m.Key == nil || *m.Key == *o.Key)
}

// ParseLine reads one line.
func ParseLine(line string) (Machine, error) {
	f := strings.Fields(line)
	switch {
	case len(f) > 0 && f[0] != string(keys.Agent) && f[0] != string(keys.Server):
		if keys.NameProblem(f[0]) == "" {
			return Machine{}, fmt.Errorf("a line begins with agent or server, and this one with %s", f[0])
		}
		return Machine{}, errors.New("a line begins with agent or server") // and this one may be of a private key
	case len(f) < 3:
		return Machine{}, fmt.Errorf("a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has %d", len(f))
	case len(f) > 3:
		return Machine{}, fmt.Errorf("a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has %d. In the file, a remark goes on a line of its own, with # first", len(f))
	}
	if why := keys.NameProblem(f[1]); why != "" {
		return Machine{}, errors.New(why)
	}
	m := Machine{Kind: keys.Kind(f[0]), Name: f[1]}
	if f[2] == none {
		if m.Kind == keys.Server {
			return Machine{}, errors.New("an Upkeep server's line needs a key: leave the line out if there is none")
		}
		return m, nil
	}
	h, err := keys.ParseHash(f[2])
	if err != nil {
		return Machine{}, err
	}
	m.Key = &h
	return m, nil
}

// Problem is what is wrong with some line.
type Problem struct {
	Line int // counted from 1
	Msg  string
	// The machine whose line it is, if that can be read. It is no name that somebody has shown to be theirs.
	Name string
}

// Most is how many of a kind are told one by one: another file may have been taken for the list.
const Most = 10

func (p Problem) String() string { return fmt.Sprintf("line %d: %s", p.Line, p.Msg) }

// List is what the file says.
type List struct {
	Servers []Machine          // in the file's order
	Agents  map[string]Machine // by name
	Bad     []Problem          // the lines that count for nobody
	Odd     []Problem          // those that count, and look like a mistake
}

// Read reads the file.
func Read(data []byte) *List {
	l := &List{Agents: map[string]Machine{}}
	type at struct {
		Machine
		line int
	}
	var agents []at
	byName, servers, pairs := map[string][]int{}, map[keys.Hash]int{}, map[string]int{}
	n := 0
	for line := range strings.Lines(strings.TrimPrefix(string(data), mark)) {
		n++
		if s := strings.TrimSpace(line); s == "" || s[0] == '#' {
			continue
		}
		m, err := ParseLine(line)
		switch {
		case err != nil:
			kind, name := about(line)
			l.Bad = append(l.Bad, Problem{Line: n, Msg: err.Error(), Name: name})
			// Somebody may have wanted to put that agent out with this line, so an older one must not let it in.
			if kind == keys.Agent && name != "" {
				byName[name] = append(byName[name], n)
			}
		case m.Kind == keys.Server:
			if first, ok := pairs[m.String()]; ok {
				l.Odd = append(l.Odd, Problem{n, fmt.Sprintf("the same server and key as in line %d", first), m.Name})
				continue
			}
			pairs[m.String()] = n
			l.Servers = append(l.Servers, m)
			if _, ok := servers[*m.Key]; !ok {
				servers[*m.Key] = n
			}
		default:
			agents = append(agents, at{m, n})
			byName[m.Name] = append(byName[m.Name], n)
		}
	}
	byKey := map[keys.Hash]at{}
	for _, m := range agents {
		if len(byName[m.Name]) > 1 {
			continue
		}
		if m.Key != nil {
			if n, ok := servers[*m.Key]; ok {
				l.Bad = append(l.Bad, Problem{m.line, fmt.Sprintf("it gives %s the key of the Upkeep server in line %d, which is no agent's", m.Name, n), m.Name})
				continue
			}
			if o, ok := byKey[*m.Key]; ok {
				l.Odd = append(l.Odd, Problem{m.line, fmt.Sprintf("%s has the same key as %s in line %d. Each machine has one of its own: was one of them copied from the other?",
					m.Name, o.Name, o.line), m.Name})
			} else {
				byKey[*m.Key] = m
			}
		}
		l.Agents[m.Name] = m.Machine
	}
	for name, lines := range byName {
		if len(lines) > 1 {
			l.Bad = append(l.Bad, Problem{lines[0], fmt.Sprintf("%s has %d lines, so none of them counts: lines %s", name, len(lines), and(lines)), name})
		}
	}
	slices.SortStableFunc(l.Bad, func(a, b Problem) int { return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Msg, b.Msg)) })
	return l
}

// about is the machine that a line is about, also one that cannot be read: the first word in it that is a name, also in capitals, in
// quotes or with a dot after it. It is an agent, unless the line says otherwise.
func about(line string) (keys.Kind, string) {
	kind, words := keys.Agent, strings.Fields(line)
	if len(words) > 0 && words[0] == string(keys.Server) {
		kind = keys.Server
	}
	for _, w := range words {
		if w = strings.ToLower(strings.Trim(w, `.,;:"'`)); keys.NameProblem(w) == "" {
			return kind, w
		}
	}
	return kind, ""
}

// and names some of them, and says how many more there are.
func and[T any](of []T) string {
	var all []string
	for _, o := range of[:min(len(of), Most)] {
		all = append(all, fmt.Sprint(o))
	}
	if more := len(of) - len(all); more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(all, ", "), more)
	}
	last := len(all) - 1
	if last == 0 {
		return all[0]
	}
	return strings.Join(all[:last], ", ") + " and " + all[last]
}

// Empty says that no line of it counts.
func (l *List) Empty() bool { return len(l.Servers)+len(l.Agents) == 0 }

// Has says whether that machine's key is the one with this hash.
func (l *List) Has(kind keys.Kind, name string, key keys.Hash) bool {
	if kind == keys.Server {
		return slices.ContainsFunc(l.Servers, Machine{kind, name, &key}.same)
	}
	m, ok := l.Agents[name]
	return ok && m.Key != nil && *m.Key == key
}
