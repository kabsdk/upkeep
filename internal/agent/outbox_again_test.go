package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// What the outbox says again, and what it still knows after a restart.

// The local queue accepts the message but it never reaches the server.
// No disconnect and no ACK. Compare the ordinary and missing-file paths.
func TestLostEndIsSentAgain(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "ordinary"
		if missing {
			name = "lost"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			id := runner.RunID{Job: "patch", Number: 1}
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int64
				o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool {
					if m.Runs.Run == id.String() && m.Runs.First == 2 && len(m.Runs.Msgs) == 1 && m.Runs.Msgs[0].Result != "" {
						sends.Add(1)
					}
					return true
				})
				if !missing {
					if err := os.Mkdir(filepath.Join(dir, id.String()), 0700); err != nil {
						t.Fatal(err)
					}
					o.Event(jobs.Event{Run: id, At: time.Now(), Text: "start"})
					o.flush()
					o.acknowledged(&link.Ack{Run: id.String(), Upto: 1})
					o.Event(jobs.Event{Run: id, At: time.Now(), Result: jobs.Failed, Text: "failed"})
				}
				o.acknowledged(&link.Ack{Run: id.String(), Upto: 1, Unended: true})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go o.run(ctx)
				synctest.Wait()
				if sends.Load() != 1 {
					t.Fatalf("first sends %d", sends.Load())
				}
				time.Sleep(2 * ackWithin)
				synctest.Wait()
				if sends.Load() < 2 {
					t.Errorf("after %v without ACK: %d end sent, want a retry", 2*ackWithin, sends.Load())
				}
			})
		})
	}
}

func TestCutOutputAfterRestart(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.Mkdir(filepath.Join(dir, id.String()), 0700); err != nil {
		t.Fatal(err)
	}
	var out []link.RunMsg
	makeBox := func() *outbox {
		return newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool { out = append(out, m.Runs.Msgs...); return true })
	}
	o := makeBox()
	o.Event(jobs.Event{Run: id, At: time.UnixMilli(1000), Text: "started"})
	for i := 1; i <= 128; i++ {
		o.Output(id, 1, runner.Line{At: time.UnixMilli(1010), Next: int64(i * 8193), Text: strings.Repeat("x", 8192)})
	}
	o.Event(jobs.Event{Run: id, At: time.UnixMilli(1100), Text: "command 1 finished"})
	if o.boxes[id.String()].cut.Lines == 0 {
		t.Fatal("setup did not reach output limit")
	}
	// Restart after command 1, so its output is no longer being followed.
	o = makeBox()
	o.load()
	o.end = func(runner.RunID) (jobs.Event, bool) { return jobs.Event{}, false }
	o.finish()
	o.Event(jobs.Event{Run: id, At: time.UnixMilli(2000), Text: "succeeded", Result: jobs.Succeeded})
	o.flush()
	lines := 0
	for _, m := range out {
		if m.Command > 0 {
			lines++
		}
		if strings.Contains(m.Text, "runs.max_output") {
			return
		}
	}
	if len(out) == 0 || out[len(out)-1].Result != "succeeded" {
		t.Fatal("no ending received")
	}
	if lines < 128 {
		t.Errorf("sent %d/128 output lines but no runs.max_output notice", lines)
	}
}
