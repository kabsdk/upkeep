package guidetest

import (
	"go/scanner"
	"go/token"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	oldWords = regexp.MustCompile(`(?i:\bweb ?pages?\b|\bcentral service\b|\bclosing checks?\b|\b(?:root|signed in|signs? in|sign-in) (?:on|to) (?:the|this) (?:server|page)\b)|\bUI\b`)
	aPage    = regexp.MustCompile(`(?i)\b(?:the|this|server's|server's own) page\b`)
	itsName  = regexp.MustCompile(`^(?: <em>| \*?[A-Z]| (?:of|that|where) )`)
	server   = regexp.MustCompile(`(?i)\b(?:the|this|your|an?|each|upkeep)[ -](?:upkeep )?server\b`)
	unread   = regexp.MustCompile(`(?s)<h[1-4]\b.*?</h[1-4]>|<pre>.*?</pre>|<svg.*?</svg>|<style>.*?</style>|<script.*?</script>|<nav.*?</nav>`)
	part     = regexp.MustCompile(`<section[^>]*>|<div class="sub"[^>]*>|(?m:^## .*$)`)
	between  = regexp.MustCompile(`</?(?:td|th|li|p|div)\b[^>]*>`)
	computer = regexp.MustCompile(`\b(?:[Oo]n (?:the|this|your) server|On (?:the|this|your) Upkeep server)\b`)
	alert    = regexp.MustCompile(`(?s)annotations:\n(.*?)(?:\n\s*\n|\n\s*#|\z)`)
	echoed   = regexp.MustCompile(`echo "(.*?[^\\])"`)
	newLine  = regexp.MustCompile(`\s*\n\s*(?:(?:#|//|\*|-) )?\s*`) // also that of a comment or a list
	comment  = regexp.MustCompile(`(?m)(?:^|\s)// .*$|/\*.*?\*/`)
)

// Where a text has one of these words, and it is right there.
var right = map[string][]string{
	"AGENTS.md":                       {"or the page says that they do not"},
	"CHANGELOG.md":                    {`were "the page", "the UI" and`, `"signed in to the page"`, `"root on the server"`},
	"docs/outside-security-review.md": {"A malicious web page"},
}

// Texts of a program that go on with one that has the full name, or that only a developer reads.
var goesOn = map[string][]string{
	"internal/guidetest/guidetest.go": {"only a line with a dot goes through the server"},
	"internal/jobs/remote.go":         {"If nobody meant to start that many, the server's journal"},
	"internal/server/held.go":         {"room: the server then writes it down"},
	"internal/server/agentinfo.go":    {"it has not connected since the server started keeping that"},
	"internal/server/root.go":         {" on the server's machine"},
	"internal/server/sqlstore.go":     {"If this server has never run before"},
	"internal/server/status.go":       {"the server warns of it once on each stream"},
}

// misnamed is each word in a text that stood for the server, its machine or the web interface before decision 86, or for the last step before decision 85. If told, somebody is told where to do something,
// so "on the server" is the computer.
func misnamed(line string, told bool) (bad []string) {
	for _, at := range oldWords.FindAllStringIndex(line, -1) {
		if !strings.HasSuffix(line[:at[1]], "server") || !strings.HasPrefix(line[at[1]:], "'s") {
			bad = append(bad, around(line, at))
		}
	}
	for _, at := range aPage.FindAllStringIndex(line, -1) {
		if !itsName.MatchString(line[at[1]:]) {
			bad = append(bad, around(line, at))
		}
	}
	for _, at := range computer.FindAllStringIndex(line, -1) {
		if told && !strings.HasPrefix(line[at[1]:], "'s") {
			bad = append(bad, around(line, at))
		}
	}
	return bad
}

func around(s string, at []int) string {
	return strings.Join(strings.Fields(s[max(0, at[0]-40):min(len(s), at[1]+40)]), " ")
}

// halfNamed is the first mention of the server in a text that is read by itself, if it does not have the full name.
func halfNamed(text string) string {
	if at := server.FindStringIndex(text); at != nil && !strings.Contains(strings.ToLower(text[at[0]:at[1]]), "upkeep") {
		return around(text, at)
	}
	return ""
}

// sections are the texts of a guide's or README's sections, without their headings and what is shown of a file or a program.
func sections(text string) (all []string) {
	at := part.FindAllStringIndex(text, -1)
	for i, a := range at {
		end := len(text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		all = append(all, Shown(between.ReplaceAllString(unread.ReplaceAllString(text[a[1]:end], ""), " | ")))
	}
	return all
}

func literals(src string) (all []string) {
	var s scanner.Scanner
	s.Init(token.NewFileSet().AddFile("", -1, len(src)), []byte(src), nil, 0)
	for {
		switch _, tok, lit := s.Scan(); tok {
		case token.EOF:
			return all
		case token.STRING:
			all = append(all, lit)
		}
	}
}

func TestWordsForTheServer(t *testing.T) {
	seen, inGuide := map[string]bool{}, 0
	Repository(t, func(name, text string) {
		texts := []string{text}
		switch {
		case slices.Contains([]string{"docs/decisions.md", "docs/roadmap.md", "docs/lab.md", "docs/first-pair.md", "docs/outside-review.md"}, name), strings.HasPrefix(name, "test/"):
			return // what was, and what a test expects
		case name == "CHANGELOG.md":
			texts[0], _, _ = strings.Cut(text, "\n## 0.")
		case strings.HasSuffix(name, "_test.go"), strings.HasSuffix(name, ".pb.go"):
			return
		case strings.HasSuffix(name, ".go"):
			texts = slices.DeleteFunc(literals(text), func(s string) bool { return s == `"closing check"` }) // 0.1.0 wrote that into a run
			for _, s := range texts {
				is := func(q string) bool { return strings.Contains(s, q) }
				if bad := halfNamed(s); bad != "" && !strings.Contains(s, "CREATE TABLE") && !slices.ContainsFunc(goesOn[name], is) {
					t.Errorf("%s: %q does not begin with the Upkeep server", name, bad)
				}
			}
		case strings.HasSuffix(name, ".js"):
			texts[0] = comment.ReplaceAllString(text, "")
		case strings.HasSuffix(name, ".html"):
			texts[0] = regexp.MustCompile(`(?s)<style>.*?</style>`).ReplaceAllString(text, "")
		case !strings.HasSuffix(name, ".md") && !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") && !strings.HasPrefix(name, "dist/"):
			return
		}
		seen[name] = true
		var alone []string // the texts that are read by themselves
		script := strings.HasPrefix(name, "dist/packages/") && !strings.HasSuffix(name, ".yaml")
		switch {
		case strings.HasPrefix(name, "website/") && !strings.HasPrefix(name, "website/demo/") && strings.HasSuffix(name, ".html"):
			alone = sections(text)
			inGuide += len(alone)
		case name == "README.md":
			alone = sections(text)
		case name == "monitoring/alerts.yml":
			for _, m := range alert.FindAllStringSubmatch(text, -1) {
				alone = append(alone, m[1])
			}
		case script:
			for _, m := range echoed.FindAllStringSubmatch(text, -1) {
				alone = append(alone, m[1])
			}
		}
		if least := map[string]int{"README.md": 4, "monitoring/alerts.yml": 17, "dist/packages/upkeep-server.postinstall": 4}[name]; len(alone) < least {
			t.Errorf("%s has %d texts only", name, len(alone))
		}
		for _, s := range alone { // there upkeep-server is the package, the service or the command
			if bad := halfNamed(strings.ReplaceAll(s, "upkeep-server", "")); bad != "" {
				t.Errorf("%s: %q does not begin with the Upkeep server", name, bad)
			}
		}
		told := len(alone) > 0 || strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".js")
		for _, s := range texts {
			for _, q := range right[name] {
				if strings.Count(s, q) != 1 {
					t.Errorf("%s does not say %q once", name, q)
				}
				s = strings.Replace(s, q, "", 1)
			}
			if bad := misnamed(newLine.ReplaceAllString(s, " "), told); len(bad) > 0 {
				t.Errorf("%s: %q", name, bad)
			}
		}
	})
	for _, name := range []string{"README.md", "AGENTS.md", "CHANGELOG.md", "website/index.html", "website/trouble.html", "website/demo/demo.js", "internal/server/page/page.js", "internal/server/page/index.html",
		"docs/architecture.md", "docs/agent.yaml", "monitoring/alerts.yml", "dist/packages/upkeep-server.yaml", "cmd/upkeepctl/main.go", "internal/server/sqlstore.go"} {
		if !seen[name] {
			t.Errorf("%s was not looked at", name)
		}
	}
	if inGuide < 100 {
		t.Errorf("the guide has %d sections only", inGuide)
	}
	terms := map[string]string{}
	for _, row := range Table(t, "words") {
		terms[row[0]] = row[1]
	}
	for term, is := range map[string]string{ // as the owner decided them
		"Upkeep server":       `The program upkeep-server, or "the server" for short.`,
		"Server's machine":    "The computer that the Upkeep server runs on, such as upkeep01.",
		"Web interface":       "Everything that the Upkeep server shows in a browser.",
		"Page":                "One view in the web interface, such as the page Schedules, or the page of a run.",
		"Agent":               "The program upkeep-agent on a machine,",
		"Machine":             "A computer that Upkeep maintains.",
		"Web server, website": "Only in the examples: nginx on app01, and what it serves.",
	} {
		if !strings.HasPrefix(terms[term], is) {
			t.Errorf("the list of terms says of %s: %q", term, terms[term])
		}
	}
	for in, want := range map[string]int{"on the web page": 1, "The page says so, and the UI too": 2, "ann as root on the server": 2, "one central service": 1, "signed in to the page": 2, "this page, the server's page": 2,
		"the page <em>Activity</em>, the page *Upkeep server*, the page of a run, its page, a run's page": 0, "root on the server's machine": 0, "the Schedules page": 0, "On the server, run this": 1, "On the Upkeep server, sudo": 1, "it is quarantined on the Upkeep server": 0} {
		if got := misnamed(in, true); len(got) != want {
			t.Errorf("%q: found %q", in, got)
		}
	}
	for in, bad := range map[string]bool{"The server, an Upkeep server": true, "each <server> that this server has": true, "the Upkeep server, and then the server": false, "upkeep-server key, on the server": false, "a web server": false} {
		if got := halfNamed(in); (got != "") != bad {
			t.Errorf("%q: found %q", in, got)
		}
	}
}
