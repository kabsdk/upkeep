package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// An acknowledgement of more than was sent acknowledges only what was, and never deletes anything.
func TestAcknowledgesTooMuch(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	var got uint64
	takes := 1
	o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool {
		if takes == 0 {
			return false
		}
		takes--
		got = m.Runs.First + uint64(len(m.Runs.Msgs)) - 1
		return true
	})
	for range 599 {
		o.Event(jobs.Event{Run: id, Text: "x"})
	}
	o.Event(jobs.Event{Run: id, Text: "over", Result: jobs.Succeeded})
	o.flush()
	o.acknowledged(&link.Ack{Run: "patch-1", Upto: 1<<64 - 1})
	if b := o.boxes["patch-1"]; b == nil || b.acked != got || b.n != 600 {
		t.Fatalf("sent up to %d, and the box is %+v", got, b)
	}
	takes = 10
	if o.flush(); got != 600 {
		t.Errorf("sent up to %d, want all 600", got)
	}
	o.acknowledged(&link.Ack{Run: "patch-1", Upto: 1<<64 - 1})
	if fi, err := os.Stat(o.file("patch-1")); err != nil || fi.Size() == 0 {
		t.Errorf("the run's file: %v", err)
	}
}
