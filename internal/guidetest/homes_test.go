package guidetest

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// AGENTS.md says which section explains which topic. A row that leads nowhere, or a topic with two rows, is how a second explanation begins.
func TestTopicsHaveAHome(t *testing.T) {
	b, err := os.ReadFile("../../AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(b), "\n| Topic | Its home |\n| --- | --- |\n")
	table, _, _ = strings.Cut(table, "\n\n")
	guide, topics, homes := All(t), map[string]bool{}, map[string]string{}
	for _, row := range strings.Split(strings.TrimSpace(table), "\n") {
		m := regexp.MustCompile("^\\| ([^|]+) \\| (`#[a-z0-9-]+`(?:, `#[a-z0-9-]+`)*) \\|$").FindStringSubmatch(row)
		if m == nil {
			t.Errorf("this row does not have a topic, and the ids of its sections: %s", row)
			continue
		}
		if topics[m[1]] {
			t.Errorf("%q has two rows", m[1])
		}
		topics[m[1]] = true
		for _, id := range regexp.MustCompile(`[a-z0-9-]+`).FindAllString(m[2], -1) {
			if !strings.Contains(guide, ` id="`+id+`"`) {
				t.Errorf("%q has its home in #%s, which the guide does not have", m[1], id)
			}
			if homes[id] != "" {
				t.Errorf("#%s is the home of %q and of %q: make them one row", id, homes[id], m[1])
			}
			homes[id] = m[1]
		}
	}
	if len(topics) < 50 {
		t.Errorf("found %d topics only", len(topics))
	}
}
