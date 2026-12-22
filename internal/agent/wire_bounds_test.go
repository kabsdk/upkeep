package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/link"
)

// An upkeep-connect that reads nothing and says nothing holds nobody up: neither the engine, which sends and asks, nor the
// next upkeep-connect.
func TestWireSilentPeer(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" })
	start := time.Now()
	for range 2 * wireQueue {
		w.Send(ask(a.name, "b.example.com"))
		w.post(link.Msg{Runs: &link.Runs{Run: "patch-1", First: 1, Msgs: []link.RunMsg{{Text: strings.Repeat("x", 1000)}}}})
		w.Connection()
	}
	if took := time.Since(start); took > wireWrite/2 {
		t.Errorf("it took %s", took)
	}
	g := dialWire(t, w.path)
	if g.read().Settings == nil {
		t.Error("the next one doesn't get the settings")
	}
}

// And the agent ends its connection once a write has waited for wireWrite.
func TestWireEndsSilentPeer(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	a := newMember(t, ca, "a.example.com")
	w := newWired(t, a, "upkeep.example.com:8443")
	f := dialWire(t, w.path)
	f.read()
	f.send(link.Msg{State: &link.State{Up: true}})
	eventually(t, "connected", func() bool { return w.Down() == "" })
	big := link.Msg{Runs: &link.Runs{Run: "patch-1", First: 1, Msgs: []link.RunMsg{{Text: strings.Repeat("x", 100<<10)}}}}
	for deadline := time.Now().Add(wireWrite + 5*time.Second); w.Connection().Up; time.Sleep(10 * time.Millisecond) {
		w.post(big)
		if time.Now().After(deadline) {
			t.Fatal("the agent goes on with an upkeep-connect that reads nothing")
		}
	}
	if c := w.Connection(); !strings.Contains(c.Why, "upkeep-connect read nothing for 10s") {
		t.Error(c.Why)
	}
}

// A line that is written as the protocol writes it, but is of a kind for the other end, or longer than the agent takes, ends
// the connection too.
func TestWireRefusesWellWritten(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	w := newWired(t, newMember(t, ca, "a.example.com"), "upkeep.example.com:8443")
	for name, m := range map[string]link.Msg{
		"settings":  {Settings: &link.Settings{Name: "x"}},
		"an answer": {Answer: &link.Answer{Seq: 1, Job: "patch"}},
		"too long":  {Lease: &link.Lease{To: strings.Repeat("a", link.ToAgent)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := dialWire(t, w.path)
			f.read()
			f.send(m)
			f.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := f.r.Read(); err == nil {
				t.Fatal("the connection goes on")
			}
			w.downSays(t, "the agent ended the connection, as upkeep-connect sent ")
			if name == "too long" && !strings.Contains(w.Down(), link.ErrTooLong.Error()) {
				t.Error(w.Down())
			}
		})
	}
}
