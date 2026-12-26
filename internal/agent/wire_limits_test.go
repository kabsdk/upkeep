package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
)

// The agent's job log is the record of what ran and who asked. What the Upkeep server and upkeep-connect can cause in it without end
// has a limit, and what is over that is counted.

// askedAgent is an agent whose upkeep-connect passes on what the server asks.
func askedAgent(t *testing.T) (*wired, *fakeConnect, *fakeJobs) {
	w := newWired(t, newMember(t, newKnown(t), "a.example.com"), "upkeep.example.com:8443")
	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	requests := make(chan *link.Request, 16)
	go answer(t.Context(), f, requests, w.post, w.log)
	w.serveServer(requests, func(a *link.Abort) { w.log.Info("the Upkeep server asks to abort " + a.Run) }, func(*link.Ack) {}, func() {}, f.lastSeq)
	c := dialWire(t, w.path)
	c.read() // the settings
	return w, c, f
}

// Job requests and aborts beyond what an honest server asks are dropped before the agent looks at them. Neither uses up the other's
// allowance. An honest server asks again, and the same number gets its answer then.
func TestRequestsWithoutEnd(t *testing.T) {
	w, c, f := askedAgent(t)
	for range 5 * askedBurst {
		c.send(link.Msg{Request: &link.Request{Seq: 7, Job: "patch", BootID: "b", By: "kabs", Reason: "x"}}) // 7 is not the next one
	}
	c.send(link.Msg{Request: &link.Request{Seq: 1, Job: "patch", BootID: "b", By: "kabs", Reason: "x"}})
	for range 2 * askedBurst {
		c.send(link.Msg{Abort: &link.Abort{Run: "patch-1", By: "kabs", Reason: "x"}})
	}
	c.send(link.Msg{Sign: &link.Sign{Hash: make([]byte, 32)}}) // nor that of the signatures
	var s *link.Signed
	for s == nil { // behind the answers
		s = c.read().Signed
	}
	if s.Why != "" {
		t.Errorf("after too many requests: %s", s.Why)
	}
	c.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "all were read", func() bool { return w.Connection().Up })
	w.report()
	l := w.logs.String()
	if n := strings.Count(l, "the Upkeep server asks for patch, for kabs"); n > askedBurst || n == 0 {
		t.Errorf("%d requests at one moment gave %d lines in the log, want at most %d", 5*askedBurst+1, n, askedBurst)
	}
	if n := strings.Count(l, "the Upkeep server asks to abort patch-1"); n != askedBurst {
		t.Errorf("%d aborts at one moment gave %d lines in the log, want %d", 2*askedBurst, n, askedBurst)
	}
	for _, says := range []string{
		fmt.Sprintf("dropped %d job requests from the Upkeep server; the last because the agent takes 60 of them at once, and then 20 a minute", 4*askedBurst+1),
		fmt.Sprintf("dropped %d aborts from the Upkeep server; the last because", askedBurst)} {
		if !strings.Contains(l, says) {
			t.Errorf("the log does not say %q", says)
		}
	}
	if f.lastSeq() != 0 {
		t.Fatal("the request that was one too many was answered")
	}
	eventually(t, "the agent has taken all from its queue", func() bool { // a full one drops the next
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.requests) == 0
	})
	w.later.Store(int64(10 * time.Second)) // when the server asks again
	c.send(link.Msg{Request: &link.Request{Seq: 1, Job: "patch", BootID: "b", By: "kabs", Reason: "x"}})
	eventually(t, "answered, once it is asked again", func() bool { return f.lastSeq() == 1 })
}

// Whatever upkeep-connect says, and however often, the agent's log gets only so many lines of it, and says how it is now.
func TestWireLogsOnlySoMuch(t *testing.T) {
	const times = 300
	for _, c := range []struct {
		name string
		say  func(w *wired, f *fakeConnect)
		most int
		now  string
	}{
		{"connected and not, in turn", func(w *wired, f *fakeConnect) {
			for range times {
				f.send(link.Msg{State: &link.State{Up: true}})
				f.send(link.Msg{State: &link.State{Why: "x"}})
			}
			f.send(link.Msg{State: &link.State{Why: "the last"}})
			w.downSays(t, "the last")
		}, wireChanges, ". Now this machine is not connected to the Upkeep server: the last"},
		{"connections", func(w *wired, f *fakeConnect) {
			for range times {
				f = dialWire(t, w.path)
				f.read()
			}
			f.send(link.Msg{State: &link.State{Up: true}})
			eventually(t, "connected", func() bool { return w.Connection().Up })
		}, wireChanges, ". Now this machine is connected to the Upkeep server"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, f, _ := askedAgent(t)
			c.say(w, f)
			l := w.logs.String()
			if n := strings.Count(l, "\n"); n > c.most {
				t.Errorf("%d lines in the log, want at most %d:\n%.2000s", n, c.most, l)
			}
			w.report()
			if l = w.logs.String(); !strings.Contains(l, "the connection comes and goes: ") || !strings.Contains(l, c.now) {
				t.Errorf("report does not say how many more, and how it is now:\n%s", l[strings.LastIndex(strings.TrimSpace(l), "\n")+1:])
			}
		})
	}
}
