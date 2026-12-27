package server

import (
	"testing"
	"testing/synctest"
	"time"
)

// endsAs is what the server makes of the word with which an agent ends a run.
func endsAs(word string) string {
	m := event(5, "ended", word)
	tidy(m, time.UnixMilli(1e12))
	return m.GetEvent().GetResult()
}

// The words for what the server itself says of a turn, or of a schedule's run, are no result of an agent's. Those of an agent stay, also one
// that only a newer agent knows.
func TestResultWordsOfAnAgent(t *testing.T) {
	for _, word := range []string{"waiting", "asking", "running", "skipped", "refused", "stopped", "incomplete", "waiting ", "succeeded ", "nothing  to do"} {
		if got := endsAs(word); got != "unknown" {
			t.Errorf("a run that ended as %q is stored as %q", word, got)
		}
	}
	for _, word := range []string{"", "succeeded", "nothing to do", "reboot pending", "failed", "blocked", "deferred", "aborted", "lost", "timed out"} {
		if got := endsAs(word); got != word {
			t.Errorf("a run that ended as %q is stored as %q", word, got)
		}
	}
	o := newOneAgent(t, NewMemoryStore())
	o.send("patch-1", 1, event(1000, "started", ""), event(1001, "ended", "waiting"))
	if r, _, err := o.st.Run("a.example.com", "patch-1"); err != nil || r.Result != "unknown" {
		t.Errorf("the store has %q, %v", r.Result, err)
	}
}

// An agent that says of its run what the server says of a turn has had its turn: it is not asked again, and the others get theirs.
func TestAgentCannotKeepItsTurn(t *testing.T) {
	for _, word := range []string{turnWaiting, turnAsking, turnRunning, turnSkipped, turnRefused, "stopped", "incomplete"} {
		synctest.Test(t, func(t *testing.T) {
			f := newFleet()
			w := newSched(t, f, NewMemoryStore())
			w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00"})
			time.Sleep(2 * time.Hour)
			w.expect("lb", 1, "a running, b waiting, c waiting")
			f.end(t, "a.example.com", "patch-1", endsAs(word))
			w.expect("lb", 1, "a unknown, b running, c waiting")
			f.end(t, "b.example.com", "patch-1", "succeeded")
			f.end(t, "c.example.com", "patch-1", "succeeded")
			if r := w.expect("lb", 1, "a unknown, b succeeded, c succeeded"); r.Result != "incomplete" || r.Ended == 0 {
				t.Errorf("%s: the schedule's run ended as %q, at %d", word, r.Result, r.Ended)
			}
			if n := f.began("a.example.com"); n != 1 {
				t.Errorf("%s: asked %d times", word, n)
			}
		})
	}
}
