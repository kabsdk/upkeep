package jobs

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

var update = flag.Bool("update", false, "write test/page/tries.json anew")

// test/page/tries.json is what the agent says of steps with many tries, for make page-test: the page reads in these sentences where a try
// ends and what differs in it, to fold those that say the same.
func TestTriesJSON(t *testing.T) {
	const file = "../../test/page/tries.json"
	type line struct {
		Step   string `json:"step,omitempty"`
		Text   string `json:"text"`
		Bad    bool   `json:"bad,omitempty"`
		Result Result `json:"result,omitempty"`
	}
	all := map[string]any{"made by": "go test ./internal/jobs -run TestTriesJSON -update"}
	for name, exits := range map[string][]int{
		"passes": {1, 1, 1, 1, 2, 1, 1, 1, 1, timedOut, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // two for each try of which the first command passes
		"fails":  slices.Repeat([]int{1}, 20),
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cfg = testConfig(t, `  long:
    steps:
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [[/first, a], [/post-check]], retry: {every: 30s, for: 10m, stable: 2m}}
`)
			m.cmds.exits["post-check"] = exits
			m.cmds.starts = func(*fakeCommand) { m.cmds.takes = m.cmds.takes%(3*time.Second) + time.Second } // a try is the same whatever time it takes
			m.up()
			defer m.down()
			m.start("long")
			time.Sleep(time.Second)
			m.Wait()
			lines := []line{}
			for _, e := range m.seen.events {
				lines = append(lines, line{e.Step, e.Text, e.Bad, e.Result})
			}
			all[name] = lines
		})
	}
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(all); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(file, want.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(file); err != nil {
		t.Error(err)
	} else if !bytes.Equal(got, want.Bytes()) {
		t.Error("test/page/tries.json is not what the agent says. Run: go test ./internal/jobs -run TestTriesJSON -update, and make page-test, " +
			"which says whether the page still finds the tries in it")
	}
}
