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

	"go.yaml.in/yaml/v3"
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

// Parse reads a config from data and fills in the defaults. It fails, with a *ParseError, on anything it can't read
// exactly: an unknown or duplicate key, a key with no value, a second document, a value of the wrong kind. It doesn't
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
	w := walker{shallow: map[int]string{}, deep: map[int]string{}}
	w.walk(&root, "")

	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	var c Config
	if err := strict.Decode(&c); err != nil {
		w.decodeProblems(err)
	}
	if len(w.problems) > 0 {
		ps := dedupe(w.problems)
		slices.SortStableFunc(ps, func(a, b Problem) int { return a.Line - b.Line })
		return nil, &ParseError{Problems: ps}
	}
	c.applyDefaults()
	return &c, nil
}

// walker notes the fields each line of the file holds, and every key that has no value. A line can hold several:
// a block mapping's first key is on the same line as the mapping. shallow keeps the outermost, for problems with a
// whole value; deep the innermost, for problems with a key or a single value.
type walker struct {
	shallow, deep map[int]string
	problems      []Problem
}

func (w *walker) note(line int, path string) {
	if _, ok := w.shallow[line]; !ok {
		w.shallow[line] = path
	}
	w.deep[line] = path
}

func (w *walker) walk(n *yaml.Node, path string) {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			w.walk(c, path)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Value == "<<" { // a merge key: its keys are this mapping's
				w.walk(v, path)
				continue
			}
			p := join(path, k.Value)
			w.note(k.Line, p)
			w.note(v.Line, p)
			if isNull(v) {
				msg := "has no value; give one, or leave the key out"
				if p == "group" {
					msg = "has no value; leave the key out for a single agent, or give the group's name and members"
				}
				w.problems = append(w.problems, Problem{p, fmt.Sprintf("%s (line %d)", msg, k.Line), k.Line})
				continue
			}
			w.walk(v, p)
		}
	case yaml.SequenceNode:
		w.note(n.Line, path)
		for i, c := range n.Content {
			p := fmt.Sprintf("%s[%d]", path, i)
			w.note(c.Line, p)
			if isNull(c) {
				w.problems = append(w.problems, Problem{p, fmt.Sprintf(
					"has no value; if you mean the text, quote it (line %d)", c.Line), c.Line})
				continue
			}
			w.walk(c, p)
		}
	}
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
	lineMsg      = regexp.MustCompile(`^line (\d+): (.*)$`)
	unknownField = regexp.MustCompile(`^field (.+) not found in type \S+$`)
	cannot       = regexp.MustCompile("^cannot unmarshal (!!\\w+)(?: `(.*)`)? into (\\S+)$")
	alreadyDef   = regexp.MustCompile(`^mapping key "(.*)" already defined at line (\d+)$`)
)

// decodeProblems turns the errors of the strict decode into problems at their fields.
func (w *walker) decodeProblems(err error) {
	var te *yaml.TypeError
	if errors.As(err, &te) {
		for _, e := range te.Errors {
			w.problems = append(w.problems, w.problemAt(e))
		}
		return
	}
	w.problems = append(w.problems, w.problemAt(strings.TrimPrefix(err.Error(), "yaml: ")))
}

// problemAt turns one of the YAML library's messages, "line N: what", into a problem at the field on line N, in
// plain words.
func (w *walker) problemAt(e string) Problem {
	m := lineMsg.FindStringSubmatch(e)
	if m == nil {
		return Problem{Msg: e}
	}
	line, _ := strconv.Atoi(m[1])
	msg := m[2]
	at := fmt.Sprintf(" (line %d)", line)
	if u := unknownField.FindStringSubmatch(msg); u != nil {
		key, parent := u[1], parentOf(w.deep[line])
		return Problem{parent, "unknown key " + key + suggest(key, keysAt(parent)) + at, line}
	}
	if d := alreadyDef.FindStringSubmatch(msg); d != nil {
		return Problem{w.deep[line], fmt.Sprintf("the key %s is given twice, here and on line %s", d[1], d[2]) + at, line}
	}
	if c := cannot.FindStringSubmatch(msg); c != nil {
		field := w.deep[line]
		if c[1] == "!!seq" || c[1] == "!!map" {
			field = w.shallow[line]
		}
		return Problem{field, "expected " + wanted(c[3]) + ", got " + got(c[1], c[2]) + hint(c[1], c[2], c[3]) + at, line}
	}
	if strings.HasPrefix(msg, listOfCommands) || strings.HasPrefix(msg, oneCommand) {
		return Problem{w.shallow[line], msg + at, line}
	}
	return Problem{w.deep[line], msg + at, line}
}

// parentOf drops the last key or index from a path: jobs.patch.run is in jobs.patch, and run[0] in run.
func parentOf(path string) string {
	if i := strings.LastIndexAny(path, ".["); i >= 0 {
		return path[:i]
	}
	return ""
}

// syntaxProblem is a problem with the YAML itself, before any field can be told.
func syntaxProblem(err error, data []byte) Problem {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	if m := lineMsg.FindStringSubmatch(msg); m != nil {
		n, _ := strconv.Atoi(m[1])
		lines := bytes.Split(data, []byte("\n"))
		if n >= 1 && n <= len(lines) && bytes.ContainsRune(lines[n-1], '\t') {
			return Problem{Msg: fmt.Sprintf("line %d has a tab; indent with spaces, never tabs", n)}
		}
		return Problem{Msg: fmt.Sprintf("the YAML can't be read on line %d: %s", n, m[2])}
	}
	return Problem{Msg: "the YAML can't be read: " + msg}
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
		return "a job: its keys, such as run and disruptive"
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

func dedupe(ps []Problem) []Problem {
	var out []Problem
	for _, p := range ps {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}
