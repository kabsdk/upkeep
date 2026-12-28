package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// However the Upkeep server asks, its run keeps the reboot limit. The machine has been up for an hour, and the limit is two.
func TestRequestKeepsTheRebootLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer func() { m.down() }()
		a := m.Requested(1, m.boot, "reboot", "kabs")
		time.Sleep(500 * time.Millisecond) // in pre-check
		m.down()                           // and the agent that comes back keeps it too
		m.up()
		m.Wait()
		if r := m.read(a.Run); a.Refused != "" || r.IgnoreLimit || r.Result != RebootPending || m.cmds.reboots != 0 {
			t.Errorf("%+v: %s, %s, %d reboots", a, r.Result, r.reason(), m.cmds.reboots)
		}
	})
}

// words are arguments that a shell, systemd, YAML or JSON would read as more than text.
var words = []string{"", " ", "a b", "$HOME", "${HOME}", "$$", "%n", "%%", "`x`", "$(x)", ";", "&&", "|", ">", "*", "~", "#", "'", `"`, `\`, `\n`,
	"a\nb", "a\tb", "-", "--", "@x", "+", "!", "<&>", "\u2028", "æ", "null", "{}", "[]", "true", "0x10"}

// A command is the same list of words in the config, in the run's plan, and in the file that an agent which restarts reads.
func TestWordsStayWords(t *testing.T) {
	quoted, err := json.Marshal(append([]string{"/words"}, words...)) // which YAML reads as it is
	if err != nil {
		t.Fatal(err)
	}
	c := testConfig(t, "  words:\n    steps:\n      - {name: say, lease: false, run: "+string(quoted)+"}\n")
	r := newRun(runner.RunID{Job: "words", Number: 1}, c.Jobs["words"], "root", "one", time.Now())
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	var again Run
	if err := json.Unmarshal(b, &again); err != nil {
		t.Fatal(err)
	}
	want := [][]string{slices.Concat([]string{"/words"}, words)}
	for what, got := range map[string][][]string{"the plan": r.Plan.Steps[0].Run, "run.json": again.Plan.Steps[0].Run} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s has\n%q\nwant\n%q", what, got, want)
		}
	}
}
