package agent

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/link"
)

// The engine asks the wire whether it is connected while it holds its own lock: Engine.State, Status, Start and Take do. So
// the wire mustn't ask the engine for its last request with the wire's lock held, or each waits for the other for ever, when
// upkeep-connect connects at that moment.
func TestWireDoesNotWaitForEngineWithItsLock(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	w := newWired(t, newMember(t, ca, "a.example.com"), "upkeep.example.com:8443")
	var engine sync.Mutex // jobs.Engine's
	asked := make(chan struct{})
	var once sync.Once
	w.serveServer(make(chan *link.Request, 16), func(*link.Abort) {}, func(*link.Ack) {}, func() {}, func() uint64 { // Engine.LastRequest
		once.Do(func() { close(asked) })
		engine.Lock()
		defer engine.Unlock()
		return 7
	})

	engine.Lock() // as Engine.State does
	dialWire(t, w.path)
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		engine.Unlock()
		t.Fatal("the wire never asked for the last request")
	}
	said := make(chan string, 1)
	go func() { said <- w.Down() }() // as Engine.State does next, still with its lock
	select {
	case <-said:
	case <-time.After(3 * time.Second):
		t.Error("the engine waits for the wire's lock, and the wire for the engine's: neither ever goes on")
	}
	engine.Unlock() // which the engine never gets to
}

// While the engine's lock is held for long, as when the disk hangs, connections wait for it, and only so many: the agent runs as root,
// and upkeep-connect doesn't.
func TestWireTakesFewConnections(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	w := newWired(t, newMember(t, ca, "a.example.com"), "upkeep.example.com:8443")
	var asks atomic.Int32
	free := make(chan struct{})
	w.serveServer(make(chan *link.Request, 16), func(*link.Abort) {}, func(*link.Ack) {}, func() {}, func() uint64 {
		asks.Add(1)
		<-free
		return 7
	})
	var last net.Conn
	for range 5 * wireConns {
		c, err := net.Dial("unix", w.path)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		last = c
	}
	last.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := last.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("one too many isn't refused: %v", err)
	}
	if n := asks.Load(); n > wireConns {
		t.Errorf("%d connections wait", n)
	}
	close(free)
	eventually(t, "a place is free again", func() bool {
		c, err := net.Dial("unix", w.path)
		if err != nil {
			return false
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(time.Second))
		_, err = c.Read(make([]byte, 1))
		return err == nil
	})
}
