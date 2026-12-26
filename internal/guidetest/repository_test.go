package guidetest

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// What Upkeep 0.1.0 wrote, in the files that have to know it.
var quoted = map[string]string{
	"internal/server/one_agent_test.go": "what came here isn\u0027t kept: ",
	"internal/server/page/page.js":      "|weren\u0027t) sent ",
	"internal/agent/runs_wire_test.go":  "lines of output weren\u0027t sent ",
	"test/page/ui_test.js":              "lines of output weren\u0027t sent ",
	"website/demo/page.js":              "|weren\u0027t) sent ",
}

// AGENTS.md: no text has a contraction, whether a person reads it in the guide, on the page, from a program or in the code.
func TestNoContractions(t *testing.T) {
	seen := map[string]bool{}
	Repository(t, func(name, text string) {
		seen[name] = true
		if q := quoted[name]; q != "" {
			if strings.Count(text, q) != 1 {
				t.Errorf("%s does not quote %q once", name, q)
			}
			text = strings.Replace(text, q, "", 1)
		}
		for i, line := range strings.Split(text, "\n") {
			if c := Contractions(line); len(c) > 0 {
				t.Errorf("%s:%d: write %s in full", name, i+1, strings.Join(c, ", "))
			}
		}
	})
	for _, name := range []string{"README.md", "website/index.html", "website/jobs.html", "website/guide.js", "website/demo/demo.js", "internal/server/page/page.js", "internal/jobs/run.go", "docs/agent.yaml",
		"monitoring/alerts.yml", "proto/upkeep/v1/upkeep.proto", "dist/packages/upkeep-agent.postinstall", "test/packages/run.sh", ".github/workflows/ci.yml"} {
		if !seen[name] {
			t.Errorf("%s was not looked at", name)
		}
	}
	for _, mark := range []string{"'", `\'`, "’", "&rsquo;", "&#39;", "&#x27;", "&#8217;", "&#x2019;", "&apos;"} { // for the #, or this file had some itself
		in := func(s string) string { return strings.ReplaceAll(s, "#", mark) }
		want := []string{in("Don#t"), in("can#t"), in("It#s"), in("there#s"), in("they#re"), in("we#ve"), in("I#ll"), in("I#d"), in("Why#s"), in("must#ve")}
		if got := Contractions(in("Don#t, can#t; It#s and <b>there#s</b> (they#re we#ve I#ll I#d) Why#s it must#ve")); !slices.Equal(got, want) {
			t.Errorf("found %q, want %q", got, want)
		}
		if got := Contractions(in("the agent#s config, somebody#s, one#s own, its, cannot, #it# and don")); len(got) > 0 {
			t.Errorf("%q is no contraction", got)
		}
	}
}

// A version such as @v5 can be moved to other code by whoever has the action's repository, and that code then runs with what the
// workflow may do. A commit cannot.
func TestActionsArePinned(t *testing.T) {
	commit, version, n := regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`), regexp.MustCompile(`^# v\d+\.\d+\.\d+$`), 0
	var look func(name string, at *yaml.Node)
	look = func(name string, at *yaml.Node) {
		for i, x := range at.Content {
			if at.Kind == yaml.MappingNode && i%2 == 0 && x.Value == "uses" {
				n++
				if v := at.Content[i+1]; !commit.MatchString(v.Value) || !version.MatchString(v.LineComment) {
					t.Errorf("%s:%d: %s: name the commit, and its version behind it as # v1.2.3", name, x.Line, v.Value)
				}
			}
			look(name, x)
		}
	}
	Repository(t, func(name, text string) {
		if ext := filepath.Ext(name); strings.HasPrefix(name, ".github/") && (ext == ".yml" || ext == ".yaml") {
			var all yaml.Node
			if err := yaml.Unmarshal([]byte(text), &all); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			look(name, &all)
		}
	})
	if n < 5 {
		t.Errorf("found %d actions", n)
	}
}

// Each push to a draft would start every job, and many of them fail (decision 60).
func TestDraftsStartNothing(t *testing.T) {
	Repository(t, func(name, text string) {
		if name != ".github/workflows/ci.yml" {
			return
		}
		var ci struct {
			On struct {
				PullRequest struct{ Types []string } `yaml:"pull_request"`
				Push        struct{ Branches []string }
			}
			Concurrency struct {
				Group string
				Stops bool `yaml:"cancel-in-progress"`
			}
			Jobs map[string]struct{ If string }
		}
		if err := yaml.Unmarshal([]byte(text), &ci); err != nil {
			t.Fatal(err)
		}
		for job, j := range ci.Jobs {
			if j.If != "${{ !github.event.pull_request.draft }}" {
				t.Errorf("the job %s runs for a draft too", job)
			}
		}
		if len(ci.Jobs) == 0 || !ci.Concurrency.Stops || !strings.Contains(ci.Concurrency.Group, "github.event.pull_request.number") ||
			!slices.Contains(ci.On.PullRequest.Types, "ready_for_review") || !slices.Equal(ci.On.Push.Branches, []string{"main"}) {
			t.Errorf("CI starts on something else than decision 60 says: %+v", ci)
		}
	})
}

// The repository is public. A machine in it has a name of the guide's or the demo's kind, such as app or ldap with a number from 01 to 19.
// In the tests there may be others. A real name without such a number is for the reviewer to find.
func TestMachinesAreMadeUp(t *testing.T) {
	others := []string{"debian", "el", "int", "uint", "utf"} // with a number they are no machines
	host := regexp.MustCompile(`\b([a-z]{2,}(?:-[a-z]+)*)(?:0[1-9]|1[0-9])\b`)
	made, seen := map[string]bool{}, 0
	Repository(t, func(name, text string) {
		if name == "website/demo/demo.js" || strings.HasPrefix(name, "website/") && strings.Count(name, "/") == 1 && filepath.Ext(name) == ".html" {
			for _, m := range host.FindAllStringSubmatch(text, -1) {
				made[m[1]] = true
			}
		}
	})
	Repository(t, func(name, text string) {
		if strings.Contains(name, "_test.") || strings.HasPrefix(name, "test/") && filepath.Ext(name) != ".yml" {
			return
		}
		for i, line := range strings.Split(text, "\n") {
			for _, m := range host.FindAllStringSubmatch(line, -1) {
				if seen++; !made[m[1]] && !slices.Contains(others, m[1]) {
					t.Errorf("%s:%d: no machine of the guide or the demo has a name like %s. If it is no machine, put the word into this test", name, i+1, m[0])
				}
			}
		}
	})
	if seen < 500 || !made["ldap"] || len(made) > 25 {
		t.Errorf("found %d names, and in the guide and the demo %v", seen, made)
	}
}
