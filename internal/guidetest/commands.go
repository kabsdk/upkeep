package guidetest

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	code     = regexp.MustCompile(`(?s)<code>(.*?)</code>`)
	argument = regexp.MustCompile(`"[^"]*"|[^\s"]+`)
	optional = regexp.MustCompile(`--[a-z-]+`)
	literal  = regexp.MustCompile(`^[a-z][a-z-]*$`)
	variable = regexp.MustCompile(`\b[A-Z]{2,}\b`)
	takes    = regexp.MustCompile(`^ +--[a-z-]+ [A-Z]{2,}\b`) // a flag's line, whose flag has a value
)

// tableOf is the section with the table of a program's commands, which stand there without its name.
var tableOf = map[string]string{"upkeepctl": "commands", "upkeep-agent": "machine", "upkeep-server": "server-commands"}

// Unknown are the commands of a program in the guide that its usage does not have, or has without one of their flags, and how many commands
// the guide has of it. The table of them has each one that somebody types.
func Unknown(t testing.TB, program, usage string) (bad []string, n int) {
	t.Helper()
	type command struct {
		words []string // such as schedule run
		flags []string
		more  bool // it takes something else than flags
	}
	var known []command
	for l := range strings.Lines(usage) {
		flags := optional.FindAllString(l, -1)
		if rest, ok := strings.CutPrefix(l, "  "+program+" "); ok {
			c := command{flags: flags}
			head, _, _ := strings.Cut(rest, "  ")
			c.more = variable.MatchString(head)
			for _, w := range strings.Fields(head) {
				if !literal.MatchString(w) {
					break
				}
				c.words = append(c.words, w)
			}
			known = append(known, c)
		} else if len(known) > 0 {
			last := &known[len(known)-1]
			last.flags, last.more = append(last.flags, flags...), last.more || takes.MatchString(l)
		}
	}
	var shown []string
	for _, c := range code.FindAllStringSubmatch(All(t), -1) {
		shown = append(shown, Shown(c[1]))
	}
	table, _, _ := strings.Cut(Section(t, tableOf[program]), "</table>")
	_, table, _ = strings.Cut(table, "<table>")
	var listed []string
	for _, c := range code.FindAllStringSubmatch(table, -1) {
		listed = append(listed, Shown(c[1]))
		shown = append(shown, program+" "+Shown(c[1]))
	}
	services := []string{"daemon", "metrics", "unit run", "version", "only"} // these need no row: the services run them, or a test added them to the usage
	for _, c := range known {
		if name := strings.Join(c.words, " "); !slices.Contains(services, name) && !slices.Contains(listed, name) {
			t.Errorf("the guide's table of the commands of %s does not have %s", program, name)
		}
	}
	called := regexp.MustCompile(`(?m)(?:^|[\s(])(?:/usr/bin/)?` + program + ` ([^\n;&|<>)]+)`)
	for _, c := range shown {
		for _, m := range called.FindAllStringSubmatch(c, -1) {
			args := argument.FindAllString(m[1], -1)
			if i := slices.IndexFunc(args, func(a string) bool { return strings.HasSuffix(a, ",") }); i >= 0 { // the sentence goes on
				args = args[:i+1]
				args[i] = strings.TrimSuffix(args[i], ",")
			}
			if !literal.MatchString(args[0]) { // --help, or what a program prints
				continue
			}
			n++
			var has []string // the flags of the commands with the most words that begin this one
			most, more, begins := 0, false, false
			for _, k := range known {
				begins = begins || len(args) < len(k.words) && slices.Equal(args, k.words[:len(args)]) // the guide names a family of commands
				if len(k.words) > len(args) || !slices.Equal(k.words, args[:len(k.words)]) || len(k.words) < most {
					continue
				}
				if len(k.words) > most {
					most, more, has = len(k.words), false, nil
				}
				has, more = append(has, k.flags...), more || k.more
			}
			if begins || most > 0 && !slices.ContainsFunc(args[most:], func(a string) bool {
				return !slices.Contains(has, a) && (!more || strings.HasPrefix(a, "--"))
			}) {
				continue
			}
			bad = append(bad, program+" "+strings.TrimSpace(m[1]))
		}
	}
	return bad, n
}
