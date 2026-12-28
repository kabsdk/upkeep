package agentconfig

import (
	"strings"
	"testing"
)

// YAML reads some names as something else than text. The decoder does not take such a key for the same one as its text, so a job
// that overrides one from a merge would not.
func TestJobNamesAreText(t *testing.T) {
	const job = "\n    steps: [{name: list, lease: false, run: [/usr/bin/true]}]\n"
	const head = "version: 1\nagent_name: app01.example.com\nupkeep_server: {name: upkeep01.example.com}\njobs:\n"
	for text, good := range map[string]bool{
		"  nightly:" + job:   true,
		"  \"false\":" + job: true,
		"  false:" + job:     false,
		"  true:" + job:      false,
		"  <<: {false: {steps: [{name: other, lease: false, run: [/usr/bin/false]}]}}\n  \"false\":" + job: false,
		"  <<: {false: {steps: [{name: other, lease: false, run: [/usr/bin/false]}]}}\n  false:" + job:     false,
	} {
		_, err := Parse([]byte(head + text))
		if good != (err == nil) || !good && !strings.Contains(err.Error(), "quote it: \"") {
			t.Errorf("%s\n%v", text, err)
		}
	}
}
