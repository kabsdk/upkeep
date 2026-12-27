package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// The server hears with all of a run's messages which config the run began with, also those that go to it once the agent has started again
// with another. The agent never names one that it does not know: of a run that an older version began, or whose first events could not be kept.
func TestRunSaysItsConfig(t *testing.T) {
	dir := t.TempDir()
	var sent []link.Runs
	start := func(file string) *outbox {
		sent = nil
		cfg := withLimit(1 << 20)
		cfg.Text = file
		o := newOutbox(dir, cfg, slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, *m.Runs); return true })
		o.load()
		return o
	}
	said := func(o *outbox, want ...string) {
		t.Helper()
		o.flush()
		var got []string
		for _, r := range sent {
			got = append(got, r.Config)
		}
		for i, file := range want {
			if file != "" {
				want[i] = fileHash(&agentconfig.Config{Text: file})
			}
		}
		if sent = nil; !slices.Equal(got, want) {
			t.Errorf("the server heard %q, want %q", got, want)
		}
	}
	run := func(n uint64) runner.RunID {
		id := runner.RunID{Job: "patch", Number: n}
		if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
			t.Fatal(err)
		}
		return id
	}
	o := start("one")
	o.Event(jobs.Event{Run: run(1), Begins: true, Text: "started"})
	said(o, "one")
	o = start("two")
	o.Event(jobs.Event{Run: run(1), Text: "ended", Result: jobs.Succeeded})
	said(o, "one")

	// Its first event cannot be written, as its folder is not there, and the next one can.
	o.Event(jobs.Event{Run: runner.RunID{Job: "patch", Number: 2}, Begins: true, Text: "started"})
	o.Output(run(2), 1, runner.Line{Text: "a line comes first", Next: 9})
	o.Event(jobs.Event{Run: run(2), Text: "a step"})
	o.Event(jobs.Event{Run: run(2), Text: "another"})
	said(o, "two")
	if b, err := os.ReadFile(filepath.Join(dir, "patch-2", "server.jsonl")); err != nil || strings.Count(string(b), "config") != 1 {
		t.Errorf("%v, written more than once:\n%s", err, b)
	}
	o = start("three")
	said(o, "one", "two")

	// Nothing of it could be written until the agent started again, or an older version began it.
	o.Event(jobs.Event{Run: run(3), Text: "a step"})
	said(o, "")
	o = start("four")
	said(o, "one", "two", "")
}

// withLimit is a config that lets the server have so many bytes of a run's output.
func withLimit(n int64) *agentconfig.Config {
	return &agentconfig.Config{Runs: agentconfig.Runs{MaxOutput: agentconfig.Size{Bytes: n}}}
}
