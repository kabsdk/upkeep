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
	oldWords = regexp.MustCompile(`(?i:\bweb ?pages?\b|\bcentral service\b|\b(?:root|signed in|signs? in|sign-in) (?:on|to) (?:the|this) (?:server|page)\b)|\bUI\b`)
	aPage    = regexp.MustCompile(`(?i)\b(?:the|this|server's|server's own) page\b`)
	itsName  = regexp.MustCompile(`^(?: <em>| \*?[A-Z]| (?:of|that|where) )`)
	server   = regexp.MustCompile(`(?i)\b(?:the|this|your|an?|each|upkeep)[ -](?:upkeep )?server\b`)
	unread   = regexp.MustCompile(`(?s)<h[1-4]\b.*?</h[1-4]>|<pre>.*?</pre>|<svg.*?</svg>|<style>.*?</style>|<script.*?</script>|<nav.*?</nav>`)
	part     = regexp.MustCompile(`<section[^>]*>|<div class="sub"[^>]*>|(?m:^## .*$)`)
	between  = regexp.MustCompile(`</?(?:td|th|li|p|div)\b[^>]*>`)
	comment  = regexp.MustCompile(`(?m)(?:^|\s)// .*$|/\*.*?\*/`)
)

// Where a text has one of these words, and it is right there.
var right = map[string][]string{
	"AGENTS.md":                       {"or the page says that they do not"},
	"CHANGELOG.md":                    {`were "the page", "the UI" and`},
	"docs/outside-security-review.md": {"A malicious web page"},
}

// Texts of a program that go on with one that has the full name, or that only a developer reads.
var goesOn = map[string][]string{
	"internal/guidetest/guidetest.go": {"only a line with a dot goes through the server"},
	"internal/jobs/remote.go":         {"If nobody meant to start that many, the server's journal"},
	"internal/server/held.go":         {"room: the server then writes it down"},
	"internal/server/root.go":         {" on the server's machine"},
	"internal/server/sqlstore.go":     {"If this server has never run before"},
	"internal/server/status.go":       {"the server warns of it once on each stream"},
}

// misnamed is each word in a line that stood for the server, its machine or the web interface before decision 86.
func misnamed(line string) (bad []string) {
	for _, at := range oldWords.FindAllStringIndex(line, -1) {
		if w := line[at[0]:at[1]]; !strings.HasSuffix(w, "server") || !strings.HasPrefix(line[at[1]:], "'s") {
			bad = append(bad, w)
		}
	}
	for _, at := range aPage.FindAllStringIndex(line, -1) {
		if !itsName.MatchString(line[at[1]:]) {
			bad = append(bad, line[at[0]:at[1]])
		}
	}
	return bad
}

// halfNamed is the first mention of the server in a text that is read by itself, if it does not have the full name.
func halfNamed(text string) string {
	if at := server.FindStringIndex(text); at != nil && !strings.Contains(strings.ToLower(text[at[0]:at[1]]), "upkeep") {
		return strings.Join(strings.Fields(text[max(0, at[0]-40):min(len(text), at[1]+40)]), " ")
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
	seen := map[string]bool{}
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
			texts = literals(text)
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
		if name == "website/index.html" || name == "README.md" {
			all := sections(text)
			if len(all) < 4 {
				t.Errorf("%s has %d sections only", name, len(all))
			}
			for _, s := range all {
				if bad := halfNamed(s); bad != "" {
					t.Errorf("%s: %q does not begin with the Upkeep server", name, bad)
				}
			}
		}
		for _, s := range texts {
			for _, q := range right[name] {
				if strings.Count(s, q) != 1 {
					t.Errorf("%s does not say %q once", name, q)
				}
				s = strings.Replace(s, q, "", 1)
			}
			for _, line := range strings.Split(s, "\n") {
				if bad := misnamed(line); len(bad) > 0 {
					t.Errorf("%s: %q in %.200q", name, bad, strings.TrimSpace(line))
				}
			}
		}
	})
	for _, name := range []string{"README.md", "AGENTS.md", "CHANGELOG.md", "website/index.html", "website/demo/demo.js", "internal/server/page/page.js", "internal/server/page/index.html",
		"docs/architecture.md", "docs/agent.yaml", "monitoring/alerts.yml", "dist/packages/upkeep-server.yaml", "cmd/upkeepctl/main.go", "internal/server/sqlstore.go"} {
		if !seen[name] {
			t.Errorf("%s was not looked at", name)
		}
	}
	for in, want := range map[string]int{"on the web page": 1, "The page says so, and the UI too": 2, "ann as root on the server": 1, "one central service": 1, "signed in to the page": 2, "this page, the server's page": 2,
		"the page <em>Activity</em>, the page *Upkeep server*, the page of a run, its page, a run's page": 0, "root on the server's machine": 0, "the Schedules page": 0} {
		if got := misnamed(in); len(got) != want {
			t.Errorf("%q: found %q", in, got)
		}
	}
	for in, bad := range map[string]bool{"The server, an Upkeep server": true, "each <server> that this server has": true, "the Upkeep server, and then the server": false, "upkeep-server key, on the server": false, "a web server": false} {
		if got := halfNamed(in); (got != "") != bad {
			t.Errorf("%q: found %q", in, got)
		}
	}
}
