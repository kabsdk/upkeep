package agentconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/kabsdk/upkeep/internal/text"
)

// ParseError is every problem found while reading a config's YAML, each at its field where that is known.
type ParseError struct {
	Problems []Problem
}

func (e *ParseError) Error() string {
	s := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		s[i] = p.String()
	}
	return strings.Join(s, "; ")
}

func parseError(msg string, a ...any) *ParseError {
	return &ParseError{Problems: []Problem{{Msg: fmt.Sprintf(msg, a...)}}}
}

// Parse reads a config from data and fills in the defaults. It fails, with a *ParseError, on anything it cannot read
// exactly: an unknown or duplicate key, a key with no value, a second document, a value of the wrong kind. It does not
// check what the values mean; Check does.
func Parse(data []byte) (*Config, error) {
	if len(data) > MaxSize {
		return nil, parseError("the file is %d bytes; a config is at most %d", len(data), MaxSize)
	}
	// First as a tree of nodes, to know which field each line holds; then strictly, into the Config.
	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, parseError("the file is empty")
		}
		return nil, &ParseError{Problems: []Problem{syntaxProblem(err, data)}}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, parseError("the file has more than one YAML document; a config is one")
	}
	w := walker{seen: map[Problem]bool{}}
	w.tags(&root)
	w.check(&root, reflect.TypeFor[Config](), "", use{})
	if len(w.problems) > 0 {
		ps := w.problems
		slices.SortStableFunc(ps, func(a, b Problem) int { return a.Line - b.Line })
		if w.more {
			ps = append(ps, Problem{Msg: fmt.Sprintf("and more; these are the first %d", maxProblems)})
		}
		return nil, &ParseError{Problems: ps}
	}

	// The walk found nothing, so this decode should find nothing either; it is the one that fills in the Config.
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	var c Config
	if err := strict.Decode(&c); err != nil {
		return nil, parseError("%s%s", notWalked, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	c.applyDefaults()
	c.Text = string(data)
	return &c, nil
}

// notWalked starts the message of a problem the walk should have found and did not. FuzzParse looks for it.
const notWalked = "the config cannot be decoded: "

// walker checks a YAML tree against the Go type it is decoded into, and notes every problem at its field: the path
// it walked to get there.
type walker struct {
	problems []Problem
	seen     map[Problem]bool
	visits   int
	more     bool // problems after maxProblems were left out
}

// use is where a node is used: inside an alias, problems are told at the line of the alias, which is where the value
// went wrong, and not at its anchor, which may be right for its own place.
type use struct {
	line  int
	alias string
}

// maxVisits bounds the walk, which follows aliases: a few lines of nested aliases can stand for billions of values,
// and a config stands for a few hundred. maxProblems is more than anyone reads before fixing the first.
const (
	maxVisits   = 100_000
	maxProblems = 50
)

var (
	commandType  = reflect.TypeFor[Command]()
	commandsType = reflect.TypeFor[Commands]()
	runType      = reflect.TypeFor[Run]()
	stepType     = reflect.TypeFor[Step]()
	stepsType    = reflect.TypeFor[[]*Step]()
)

// required are the keys a config cannot leave out, with an example of each.
var required = map[string]string{
	"version":            "1",
	"agent_name":         "ldap01.infra.example.com",
	"upkeep_server":      "{name: upkeep01.infra.example.com}",
	"upkeep_server.name": "upkeep01.infra.example.com",
	"group.name":         "ldap",
	"group.members":      "[ldap01.infra.example.com, ldap02.infra.example.com]",
}

func (w *walker) add(path string, at use, n *yaml.Node, msg string) {
	line := n.Line
	where := fmt.Sprintf(" (line %d)", line)
	if at.line != 0 {
		line = at.line
		where = fmt.Sprintf(" (line %d, through the alias *%s)", line, at.alias)
	}
	w.note(Problem{Field: path, Msg: msg + where, Line: line})
}

// note keeps a problem, once, and no more than maxProblems.
func (w *walker) note(p Problem) {
	switch {
	case w.seen[p]:
	case len(w.problems) >= maxProblems:
		w.more = true
	default:
		w.seen[p] = true
		w.problems = append(w.problems, p)
	}
}

// visit counts a node and says whether to look at it: not after maxVisits, nor after maxProblems.
func (w *walker) visit() bool {
	w.visits++
	if w.visits == maxVisits+1 {
		w.note(Problem{Msg: fmt.Sprintf("the YAML stands for more than %d values, with its aliases followed; "+
			"a config is far smaller", maxVisits)})
	}
	return w.visits <= maxVisits && len(w.problems) < maxProblems
}

// tags notes each tag that is written out, such as !secret or !!binary, also where nothing uses the value. It says that the
// value stands for something else than its text, and the agent would go by the text. !!str says no more than quotes do, and
// !!merge is what some programs write in front of <<.
func (w *walker) tags(n *yaml.Node) {
	if known := n.Kind == yaml.ScalarNode && (n.ShortTag() == "!!str" || n.ShortTag() == "!!merge"); n.Style&yaml.TaggedStyle != 0 && !known {
		w.note(Problem{Msg: fmt.Sprintf("line %d has a tag, which begins with !, and the agent acts on no tags. Whatever writes the config has to "+
			"put the value itself there. If it is a text that begins so, quote it", n.Line), Line: n.Line})
	}
	for _, e := range n.Content {
		w.tags(e)
	}
}

func (w *walker) check(n *yaml.Node, t reflect.Type, path string, at use) {
	if !w.visit() {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 1 {
			w.check(n.Content[0], t, path, at)
		}
		return
	case yaml.AliasNode:
		if at.line == 0 {
			at = use{n.Line, n.Value}
		}
		w.check(n.Alias, t, path, at)
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == commandsType:
		w.commands(n, path, at)
	case t == commandType:
		w.command(n, path, at)
	case t == runType:
		w.run(n, path, at)
	case reflect.PointerTo(t).Implements(reflect.TypeFor[yaml.Unmarshaler]()) || isLeaf(t):
		w.leaf(n, t, path, at)
	case t.Kind() == reflect.Struct || t.Kind() == reflect.Map:
		w.mapping(n, t, path, at)
	case t.Kind() == reflect.Slice:
		if n.Kind != yaml.SequenceNode {
			w.add(path, at, n, "expected "+wanted(t.String())+", got "+got(n.ShortTag(), n.Value))
			return
		}
		names := map[string]bool{}
		for i, e := range n.Content {
			p := fmt.Sprintf("%s[%d]", path, i)
			if isNull(resolveAlias(e)) {
				w.add(p, at, e, "has no value; if you mean the text, quote it")
				continue
			}
			if name := nameOf(e); t == stepsType && stepName.MatchString(name) && !names[name] {
				names[name] = true
				p = fmt.Sprintf("%s[%s]", path, name) // as checkJob names it
			}
			w.check(e, t.Elem(), p, at)
		}
	default:
		w.leaf(n, t, path, at)
	}
}

// nameOf is the value of a mapping's key name, or "".
func nameOf(n *yaml.Node) string {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		return ""
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if v := resolveAlias(n.Content[i+1]); n.Content[i].Value == "name" && v.Kind == yaml.ScalarNode {
			return v.Value
		}
	}
	return ""
}

func isLeaf(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int64:
		return true
	}
	return false
}

// saysNothing is about a step's key lease without a value. It cannot be left out.
const saysNothing = "has no value; write true or false"

// mapping checks keys and their values, for a struct (the keys are its fields) or a map (any key).
func (w *walker) mapping(n *yaml.Node, t reflect.Type, path string, at use) {
	if n.Kind != yaml.MappingNode {
		is := got(n.ShortTag(), n.Value)
		// Not which: in another file, or another program's config, it may be a secret. Those have no jobs.
		if n.Kind == yaml.ScalarNode && !isNull(n) && !strings.HasPrefix(path, "jobs") {
			is = "a single value"
		}
		w.add(path, at, n, "expected "+wanted(t.String())+", got "+is+hint(n.ShortTag(), n.Value, t.String()))
		return
	}
	given := map[string]int{} // the line each key was given on, here and not through a merge
	for _, kv := range w.pairs(n, path, at, given) {
		k, v := kv[0], kv[1]
		p := join(path, k.Value)
		var vt reflect.Type
		if t.Kind() == reflect.Map {
			vt = t.Elem()
		} else if f, ok := fieldByTag(t, k.Value); ok {
			vt = f.Type
		} else {
			msg := suggest(k.Value, keysAt(path))
			if _, ok := fieldByTag(stepType, k.Value); ok && t == reflect.TypeFor[Job]() {
				msg = "; it belongs to a step, in the list under steps"
			}
			if k.Value == "metrics" && t == reflect.TypeFor[Config]() {
				msg = "; there is no such setting any more: take it out. Prometheus scrapes the agent once upkeep-metrics.socket is enabled"
			}
			if k.Value == "tls" && t == reflect.TypeFor[Config]() {
				msg = "; there are no certificates any more: take it out. sudo upkeep-agent key makes this machine's key, and says what comes next"
			}
			if k.Value == "undo" && t == stepType {
				msg = "; no step is reverted any more: take it out. A run that stops at a step with the lease leaves the agent blocked, and once somebody has repaired " +
					"the machine, sudo upkeep-agent resume goes on with it. What can say \"not now\", such as a download, belongs in a step before the lease"
			}
			w.add(path, at, k, "unknown key "+text.Key(k.Value)+msg)
			continue
		}
		says := t == stepType && k.Value == "lease" // which every step says itself (decision 93)
		if says && !slices.Contains(n.Content, k) {
			w.add(p, at, n, "comes from another step, through a merge key (<<). Write lease: true or lease: false in this step itself")
			continue
		}
		if isNull(resolveAlias(v)) {
			msg := "has no value; give one, or leave the key out"
			if says {
				msg = saysNothing
			} else if p == "group" {
				msg = "has no value; leave the key out for a single agent, or give the group's name and members"
			} else if ex, ok := required[p]; ok {
				msg = "has no value; give one, such as " + ex
			}
			w.add(p, at, k, msg)
			continue
		}
		if r := resolveAlias(v); (t == stepType || t == reflect.TypeFor[RemoteLimit]()) && r.Kind == yaml.ScalarNode && r.Value == "" {
			msg := "is empty; give a value, or leave the key out"
			if says {
				msg = saysNothing
			}
			w.add(p, at, k, msg)
			continue
		}
		w.check(v, vt, p, at)
	}
}

// pairs lists a mapping's keys and values, with those of its merge keys (<<) that it does not give itself, as YAML
// merges them. A key given twice here is a problem; given again through a merge, it is overridden.
func (w *walker) pairs(n *yaml.Node, path string, at use, given map[string]int) [][2]*yaml.Node {
	var out, merged [][2]*yaml.Node
	mergeLine := 0
	for i := 0; i+1 < len(n.Content); i += 2 {
		if !w.visit() { // each pair, merged ones too: a merge can bring in a mapping's keys many times over
			return nil
		}
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind == yaml.AliasNode {
			k = resolveAlias(k)
		}
		switch {
		case k.ShortTag() == "!!merge":
			if mergeLine != 0 {
				w.add(path, at, k, fmt.Sprintf("a second merge key (<<), after the one on line %d; give one, with a "+
					"list of what it merges: <<: [*a, *b]", mergeLine))
				continue
			}
			mergeLine = k.Line
			merged = append(merged, w.merge(v, path, at, true)...)
			continue
		case k.Kind != yaml.ScalarNode:
			w.add(path, at, k, "a key is a single value, not a list or keys")
			continue
		case isNull(k):
			w.add(path, at, k, "a key with no name; if you mean the text, quote it")
			continue
		case k.ShortTag() != "!!str":
			if path == "" {
				w.add(path, at, k, "a key that is not text; the keys here are "+strings.Join(keysAt(path), ", "))
				continue
			}
			// The decoder does not take such a key for the same one as its text, so what overrides what would be another than here.
			w.add(join(path, k.Value), at, k, fmt.Sprintf("YAML does not read the key %s as text, but as %s; quote it: %q", k.Value, got(k.ShortTag(), k.Value), k.Value))
			continue
		}
		if first, ok := given[k.Value]; ok {
			w.add(join(path, text.Key(k.Value)), at, k, fmt.Sprintf("the key %s is given twice, here and on line %d", text.Key(k.Value), first))
			continue
		}
		given[k.Value] = k.Line
		out = append(out, [2]*yaml.Node{k, v})
	}
	for _, kv := range merged {
		if _, ok := given[kv[0].Value]; !ok {
			given[kv[0].Value] = kv[0].Line
			out = append(out, kv)
		}
	}
	return out
}

// merge is what a merge key brings in: a mapping, an alias of one, or, at the top only, a list of them, the first
// winning. That is all YAML merges.
func (w *walker) merge(v *yaml.Node, path string, at use, top bool) [][2]*yaml.Node {
	if !w.visit() {
		return nil
	}
	if v.Kind == yaml.AliasNode {
		if at.line == 0 {
			at = use{v.Line, v.Value}
		}
		return w.merge(v.Alias, path, at, top)
	}
	switch {
	case v.Kind == yaml.MappingNode:
		return w.pairs(v, path, at, map[string]int{})
	case v.Kind == yaml.SequenceNode && top:
		var out [][2]*yaml.Node
		for _, e := range v.Content {
			out = append(out, w.merge(e, path, at, false)...)
		}
		return out
	}
	w.add(path, at, v, "a merge key (<<) takes keys and their values, an alias of them, or a list of those")
	return nil
}

// leaf checks a single value by decoding it, so that what is accepted is exactly what the decode accepts.
func (w *walker) leaf(n *yaml.Node, t reflect.Type, path string, at use) {
	if n.Kind != yaml.ScalarNode {
		// It is refused whatever is in it, and the library would first compare each of its keys with every other one.
		n = &yaml.Node{Kind: n.Kind, Tag: n.Tag, Line: n.Line, Column: n.Column}
	}
	if k := t.Kind(); (k == reflect.Int || k == reflect.Int64) && n.ShortTag() == "!!float" { // the library would leave out what is after the point
		w.add(path, at, n, "a whole number")
		return
	}
	err := n.Decode(reflect.New(t).Interface())
	var te *yaml.TypeError
	if err == nil || !errors.As(err, &te) {
		if err != nil {
			w.add(path, at, n, err.Error())
		}
		return
	}
	for _, e := range te.Errors {
		msg := e
		if m := lineMsg.FindStringSubmatch(e); m != nil {
			msg = m[2]
		}
		if c := cannot.FindStringSubmatch(msg); c != nil {
			msg = "expected " + wanted(c[3]) + ", got " + got(c[1], c[2]) + hint(c[1], c[2], c[3])
		} else if strings.HasPrefix(msg, "cannot unmarshal ") { // the tag, which is a problem already
			msg = "is not what belongs there"
		}
		w.add(path, at, n, msg)
	}
}

// commands checks a list of commands, such as peer_check, and says so when one is written as a single command or as
// strings.
func (w *walker) commands(n *yaml.Node, path string, at use) {
	if n.Kind != yaml.SequenceNode {
		w.add(path, at, n, "a list of commands, each one a list such as [/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:636\"]; "+
			"a string is never split into words")
		return
	}
	scalars, spaces := len(n.Content) > 0, false
	for _, e := range n.Content {
		e = resolveAlias(e)
		if e.Kind != yaml.ScalarNode || isNull(e) {
			scalars = false
			break
		}
		spaces = spaces || strings.ContainsAny(e.Value, " \t")
	}
	switch {
	case scalars && (spaces || n.Style&yaml.FlowStyle == 0):
		// Strings, one per line: each was meant as a command.
		w.add(path, at, n, "each command is a list, the program and then its arguments, never a string: write the first as - ["+
			listed(strings.Fields(resolveAlias(n.Content[0]).Value), nil)+"]")
	case scalars:
		w.add(path, at, n, "this is one command, and a list of commands is needed: write it as - ["+listed(nil, n.Content)+"]")
	default:
		for i, e := range n.Content {
			w.check(e, commandType, fmt.Sprintf("%s[%d]", path, i), at)
		}
	}
}

// run checks what a step runs: one command, or a list of commands. A command whose first part has a space in it was
// meant as a string, which is never split into words.
func (w *walker) run(n *yaml.Node, path string, at use) {
	if isCommandList(n) {
		w.commands(n, path, at)
		return
	}
	if n.Kind == yaml.SequenceNode && len(n.Content) > 0 {
		if first := resolveAlias(n.Content[0]); strings.ContainsAny(first.Value, " \t") {
			w.add(path, at, n, "a command is a list, the program and then its arguments, never a string: write it as ["+
				listed(strings.Fields(first.Value), nil)+"], and several commands as a list of such lists")
			return
		}
	}
	w.command(n, path, at)
}

// command checks one command: a list of single values.
func (w *walker) command(n *yaml.Node, path string, at use) {
	if n.Kind != yaml.SequenceNode {
		w.add(path, at, n, "a command is a list, the program and then its arguments, such as "+
			"[/usr/libexec/upkeep/checks/tcp, \"127.0.0.1:636\"]; a string is never split into words")
		return
	}
	for i, e := range n.Content {
		if !w.visit() {
			return
		}
		p := fmt.Sprintf("%s[%d]", path, i)
		inner := at
		if e.Kind == yaml.AliasNode && inner.line == 0 {
			inner = use{e.Line, e.Value}
		}
		e = resolveAlias(e)
		switch {
		case isNull(e):
			w.add(p, inner, e, "has no value; if you mean the text, quote it")
		case e.Kind != yaml.ScalarNode:
			w.add(p, inner, e, "each part of a command is a single value, not a list or keys")
		}
	}
}

// listed writes the parts of a command as a YAML flow list would have them: words, or nodes as they were written.
func listed(words []string, nodes []*yaml.Node) string {
	var out []string
	for _, s := range words {
		out = append(out, plainOrQuoted(s))
	}
	for _, n := range nodes {
		n = resolveAlias(n)
		switch {
		case n.Style&yaml.DoubleQuotedStyle != 0:
			out = append(out, strconv.Quote(n.Value))
		case n.Style&yaml.SingleQuotedStyle != 0:
			out = append(out, "'"+strings.ReplaceAll(n.Value, "'", "''")+"'")
		default:
			out = append(out, plainOrQuoted(n.Value))
		}
	}
	return strings.Join(out, ", ")
}

var plainWord = regexp.MustCompile(`^[A-Za-z_./@%+=-][A-Za-z0-9_./@%+=-]*$`)

// plainOrQuoted quotes a part that YAML, in version 1.1 too, as some deployment tools read it, might read as something other than this text.
func plainOrQuoted(s string) string {
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null", "~":
		return strconv.Quote(s)
	}
	if plainWord.MatchString(s) {
		return s
	}
	return strconv.Quote(s)
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

var (
	lineMsg       = regexp.MustCompile(`^line (\d+): (.*)$`)
	cannot        = regexp.MustCompile("^cannot unmarshal (!!\\w+)(?: `(.*)`)? into (\\S+)$")
	comment       = regexp.MustCompile(`(^|\s)#`)
	unknownAnchor = regexp.MustCompile(`(?s)^unknown anchor '(.*)' referenced$`)
)

// syntaxProblem is a problem with the YAML itself, before any field can be told.
func syntaxProblem(err error, data []byte) Problem {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	if m := lineMsg.FindStringSubmatch(msg); m != nil {
		n, _ := strconv.Atoi(m[1])
		lines := bytes.Split(data, []byte("\n"))
		for i := max(n, 1); i <= min(n+1, len(lines)); i++ { // the line it names, or the one after
			if bytes.ContainsRune(lines[i-1], '\t') {
				return Problem{Msg: fmt.Sprintf("line %d has a tab; indent with spaces, never tabs", i)}
			}
		}
		return Problem{Msg: fmt.Sprintf("the YAML cannot be read on line %d: %s", n, m[2])}
	}
	if a := unknownAnchor.FindStringSubmatch(msg); a != nil {
		alias := regexp.MustCompile(`\*` + regexp.QuoteMeta(a[1]) + `($|[\s,\]}])`)
		for i, l := range bytes.Split(data, []byte("\n")) {
			at := alias.FindIndex(l)
			if at != nil && !comment.Match(l[:at[0]]) {
				return Problem{Msg: fmt.Sprintf("line %d: what begins with * is an alias, and this one names no anchor; write & and its name on "+
					"the value first. If it is a text that begins so, quote it", i+1), Line: i + 1}
			}
		}
	}
	return Problem{Msg: "the YAML cannot be read: " + NoAlias(msg)}
}

// NoAlias is an error of the YAML library's without the name of an alias: it may be a password that begins with *.
func NoAlias(msg string) string {
	return unknownAnchor.ReplaceAllString(msg, "what begins with * is an alias, and one names no anchor; quote a text that begins so")
}

// wanted says in words what a Go type, as the YAML library names it, is in the config.
func wanted(goType string) string {
	switch t := strings.TrimPrefix(goType, "*"); t {
	case "int":
		return "a number"
	case "string":
		return "a single value"
	case "bool":
		return "true or false"
	case "[]string":
		return "a list"
	case "agentconfig.Job":
		return "a job: its steps, under the key steps"
	case "agentconfig.Step":
		return "a step: its keys, such as name and run"
	case "[]*agentconfig.Step":
		return "a list of steps, each with a name and run or reboot"
	case "agentconfig.Retry":
		return "how often to try again and for how long, such as {every: 30s, for: 1h}"
	case "map[string]*agentconfig.Job":
		return "the jobs: each one's name, and under it its keys"
	case "agentconfig.Config":
		return "the config's keys, as docs/agent.yaml shows them"
	default:
		if strings.HasPrefix(t, "agentconfig.") {
			return "keys and their values"
		}
		return t
	}
}

// got says in words what the YAML had, from its tag and value.
func got(tag, value string) string {
	if len(value) > 80 || strings.Contains(value, "\n") { // it may be a secret, such as a key where its file's path belongs
		return fmt.Sprintf("a text of %d characters", utf8.RuneCountInString(value))
	}
	switch tag {
	case "!!seq":
		return "a list"
	case "!!map":
		return "keys and their values"
	case "!!str":
		return strconv.Quote(value)
	case "!!int", "!!float":
		return "the number " + value
	case "!!bool":
		return value
	case "!!null":
		return "nothing"
	default:
		if value != "" {
			return strconv.Quote(value)
		}
		return tag
	}
}

func hint(tag, value, goType string) string {
	_, isInt := strconv.Atoi(value)
	switch {
	case tag == "!!str" && goType == "int" && isInt == nil,
		tag == "!!str" && (goType == "bool" || goType == "*bool") && (value == "true" || value == "false"):
		return "; write it without quotes"
	case tag == "!!seq" && goType == "agentconfig.Job":
		return "; is it indented one level too little?"
	}
	return ""
}

// keysAt lists the keys allowed in the mapping at path, such as jobs.patch.
func keysAt(path string) []string {
	t := reflect.TypeOf(Config{})
	if path != "" {
		for _, seg := range strings.Split(path, ".") {
			name, _, _ := strings.Cut(seg, "[")
			for t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			switch t.Kind() {
			case reflect.Struct:
				f, ok := fieldByTag(t, name)
				if !ok {
					return nil
				}
				t = f.Type
			case reflect.Map:
				t = t.Elem()
			default:
				return nil
			}
			for strings.Contains(seg, "[") && (t.Kind() == reflect.Slice || t.Kind() == reflect.Pointer) {
				t = t.Elem()
				seg = seg[strings.Index(seg, "]")+1:]
			}
		}
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var keys []string
	for i := range t.NumField() {
		if tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); tag != "" && tag != "-" {
			keys = append(keys, tag)
		}
	}
	return keys
}

func fieldByTag(t reflect.Type, name string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); tag == name {
			return t.Field(i), true
		}
	}
	return reflect.StructField{}, false
}

// suggest names the closest known key, or lists them all.
func suggest(key string, known []string) string {
	if len(known) == 0 {
		return ""
	}
	best, dist := "", 3
	for _, k := range known {
		if d := distance(key, k); d < dist {
			best, dist = k, d
		}
	}
	if best != "" {
		return "; did you mean " + best + "?"
	}
	return "; the keys here are " + strings.Join(known, ", ")
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
