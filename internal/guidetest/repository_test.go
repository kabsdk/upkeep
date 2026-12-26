package guidetest

import (
	"slices"
	"strings"
	"testing"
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
