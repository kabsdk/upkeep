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

// The server may acknowledge a batch before the agent goes on after sending it: that counts, and nothing is sent twice.
func TestAcknowledgedAtOnce(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	var o *outbox
	sends := 0
	o = newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool {
		sends++
		o.acknowledged(&link.Ack{Run: m.Runs.Run, Upto: m.Runs.First - 1 + uint64(len(m.Runs.Msgs))})
		return true
	})
	for range 599 {
		o.Event(jobs.Event{Run: id, Text: "x"})
	}
	o.Event(jobs.Event{Run: id, Text: "over", Result: jobs.Succeeded})
	o.flush()
	if o.waiting() != 0 || sends != 3 {
		t.Errorf("%d batches sent, and the box is %+v", sends, o.boxes["patch-1"])
	}
}

// A batch that upkeep-connect does not take counts as not sent, unless the server has it already: from a copy that was sent before,
// whose acknowledgement comes only now.
func TestNotTaken(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	var o *outbox
	var acks uint64
	takes := 0
	o = newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(link.Msg) bool {
		if acks > 0 {
			o.acknowledged(&link.Ack{Run: "patch-1", Upto: acks})
		}
		takes--
		return takes >= 0
	})
	for range 600 {
		o.Event(jobs.Event{Run: id, Text: "x"})
	}
	b := o.boxes["patch-1"]
	is := func(what string, acked, sent uint64, marks int) {
		t.Helper()
		at, err := o.offset("patch-1", sent)
		if err != nil {
			t.Fatal(err)
		}
		if b.acked != acked || b.sent != sent || b.sentAt != at || len(b.marks) != marks || b.waiting.IsZero() != (acked == sent) {
			t.Errorf("%s: acked %d, sent %d at %d with %d marks, waiting since %v; want %d, %d at %d with %d", what,
				b.acked, b.sent, b.sentAt, len(b.marks), b.waiting, acked, sent, at, marks)
		}
	}
	o.flush()
	is("none is taken", 0, 0, 0)
	takes = 1
	o.flush()
	is("the first is taken", 0, 256, 1)
	takes, acks = 0, 256
	o.flush()
	is("the second is not, and the first is acknowledged meanwhile", 256, 256, 0)
	takes, acks = 1, 0
	o.flush()
	is("the second is taken", 256, 512, 1)
	o.again()
	takes, acks = 0, 512
	o.flush()
	is("its copy is not, and the second is acknowledged meanwhile", 512, 512, 0)
}
