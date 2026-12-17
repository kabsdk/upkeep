package lease

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// This test tries every order of events, with the code that the agent runs. The Upkeep server is the worst there can be:
// every message that was ever sent may arrive at any time, any number of times, or never. It can't make one up, because
// they are signed. The one thing that may never happen is that a machine gets the lease while another is down.

// world is the group at one moment.
type world struct {
	machines []node
	sent     []uint16 // every message ever sent, by its number, sorted
	losses   int      // how many more times a machine may lose its State
}

type node struct {
	Machine
	down   bool // in maintenance, whatever its State says
	asked  int
	boots  int
	backup *State
}

// trial is one search.
type trial struct {
	asks     []int // how often each member asks at most
	losses   int   // how many times a machine loses its State
	restores bool  // it gets an older State back then, and not none
	most     int   // stop after so many worlds; 0 for never
	// What breaks the protocol, to see that the search finds it.
	sabotage func(before State, after *Machine, msg Message, out *Out)
}

type id [12]byte // of a world: most of its SHA-256

type step struct {
	before id
	event  uint16
}

type search struct {
	trial
	mu       sync.Mutex // guards what follows
	messages []Message
	numbers  map[string]uint16
	events   []string
	named    map[string]uint16
	seen     map[id]step
}

var group = []string{"m1", "m2", "m3", "m4"}

func (s State) clone() State {
	if s.Mine != nil {
		l := *s.Mine
		s.Mine = &l
	}
	s.Notes, s.Past = maps.Clone(s.Notes), slices.Clone(s.Past)
	return s
}

func (w *world) clone() world {
	c := world{sent: w.sent, losses: w.losses, machines: slices.Clone(w.machines)}
	for i := range c.machines {
		n := &c.machines[i]
		n.State, n.yes = n.State.clone(), maps.Clone(n.yes)
	}
	return c
}

func (s *State) key(b *bytes.Buffer) {
	if s == nil {
		b.WriteByte('-')
		return
	}
	if s.Mine != nil {
		fmt.Fprint(b, s.Mine.ID, s.Held, s.BootID)
	}
	b.WriteByte('p')
	for _, p := range slices.Sorted(slices.Values(s.Past)) {
		b.WriteString(p)
	}
	for _, m := range group {
		if l, ok := s.Notes[m]; ok {
			b.WriteString(m + l.ID)
		}
	}
	b.WriteByte('|')
}

func (w *world) key() id {
	var b bytes.Buffer
	b.WriteByte(byte(w.losses))
	for i := range w.machines {
		n := &w.machines[i]
		n.State.key(&b)
		for _, m := range group {
			if n.yes[m] {
				b.WriteString(m)
			}
		}
		if n.down {
			b.WriteByte('d')
		}
		b.Write([]byte{'/', byte(n.asked), byte(n.boots)})
		n.backup.key(&b)
	}
	for _, m := range w.sent {
		_ = binary.Write(&b, binary.BigEndian, m)
	}
	sum := sha256.Sum256(b.Bytes())
	return id(sum[:12])
}

func number[T any](s *search, of map[string]uint16, all *[]T, key string, v T) uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := of[key]
	if !ok {
		n = uint16(len(*all))
		of[key], *all = n, append(*all, v)
	}
	return n
}

func (s *search) send(w *world, all []Message) {
	for _, m := range all {
		if m.Kind == No && m.Note == nil {
			continue // all that it does is make a machine give up, and here it may do that at any time
		}
		n := number(s, s.numbers, &s.messages, fmt.Sprint(m.Kind, m.From, m.To, m.Lease.ID, m.Held, name(m.Note)), m)
		if i, ok := slices.BinarySearch(w.sent, n); !ok {
			w.sent = slices.Insert(slices.Clone(w.sent), i, n)
		}
	}
}

func name(l *Lease) string {
	if l == nil {
		return "-"
	}
	return l.ID
}

// found is a world that is reached from another.
type found struct {
	world
	id     id
	by     step
	broken bool
}

// run searches, and gives the events that led to two machines being down, or nothing.
func (t trial) run(tt *testing.T) (worlds int, story []string) {
	s := search{trial: t, numbers: map[string]uint16{}, named: map[string]uint16{}, seen: map[id]step{}}
	first := world{losses: t.losses}
	for _, me := range group[:len(t.asks)] {
		first.machines = append(first.machines, node{Machine: Machine{Me: me, BootID: "0", Group: Group{Name: "g", Members: group[:len(t.asks)], Block: "h"}}})
	}
	start := first.key()
	s.seen[start] = step{}
	for now := []world{first}; len(now) > 0; {
		// All that can be reached with one more event.
		parts := make([][]found, runtime.GOMAXPROCS(0))
		var all sync.WaitGroup
		for p := range parts {
			all.Go(func() {
				for i := p; i < len(now); i += len(parts) {
					s.after(&now[i], &parts[p])
				}
			})
		}
		all.Wait()
		now = now[:0:0]
		for _, part := range parts {
			for _, f := range part {
				if _, ok := s.seen[f.id]; ok && !f.broken {
					continue
				}
				s.seen[f.id] = f.by
				if f.broken {
					for k := f.id; k != start; k = s.seen[k].before {
						story = append([]string{s.events[s.seen[k].event]}, story...)
					}
					return len(s.seen), story
				}
				now = append(now, f.world)
			}
		}
		if t.most > 0 && len(s.seen) > t.most {
			tt.Logf("stopped early, %d worlds further on", len(now))
			break
		}
	}
	return len(s.seen), nil
}

// after finds the worlds that are one event further on.
func (s *search) after(w *world, to *[]found) {
	before := w.key()
	for i := range w.machines {
		n := &w.machines[i]
		try := func(how func(*world, *node) (Out, bool), what string, a ...any) {
			c := w.clone()
			out, begins := how(&c, &c.machines[i])
			s.send(&c, out.Send)
			f := found{world: c, id: c.key()}
			f.broken = begins && slices.ContainsFunc(c.machines, func(o node) bool { return o.down && o.Me != n.Me })
			if _, ok := s.seen[f.id]; ok && !f.broken { // only read here
				return
			}
			what = n.Me + " " + fmt.Sprintf(what, a...)
			f.by = step{before, number(s, s.named, &s.events, what, what)}
			*to = append(*to, f)
		}
		s.events1(w, n, try)
	}
}

// events1 is all that can happen to one machine.
func (s *search) events1(w *world, n *node, try func(how func(*world, *node) (Out, bool), what string, a ...any)) {
	mine := n.State.Mine
	switch {
	case mine == nil && n.asked < s.asks[slices.Index(group, n.Me)]:
		try(func(_ *world, n *node) (Out, bool) {
			n.asked++
			return n.Want(fmt.Sprint(n.Me[1:], string(rune('a'+n.asked-1))), runner.RunID{Job: "patch", Number: uint64(n.asked)}, "root", time.Time{}), false
		}, "asks for the lease")
	case mine != nil && n.State.Held:
		try(func(_ *world, n *node) (Out, bool) {
			n.down = false
			return n.Done(), false
		}, "is healthy, and its lease is over")
	case mine != nil:
		try(func(_ *world, n *node) (Out, bool) { return n.Start(), false }, "stops asking, or its agent restarts")
	}
	if s.restores && n.backup == nil && w.losses > 0 {
		try(func(_ *world, n *node) (Out, bool) {
			b := n.State.clone()
			n.backup = &b
			return Out{}, false
		}, "is backed up")
	}
	if w.losses > 0 && (!s.restores || n.backup != nil) {
		what := "loses its files"
		if s.restores {
			what = "is restored from its backup"
		}
		if n.down {
			what += " while it is down"
		}
		try(func(w *world, n *node) (Out, bool) {
			w.losses--
			n.boots++
			n.State, n.yes, n.BootID = State{}, nil, fmt.Sprint(n.boots)
			if s.restores {
				n.State = n.backup.clone()
			}
			return n.Start(), false
		}, what)
	}
	for _, number := range w.sent {
		s.mu.Lock()
		msg := s.messages[number]
		s.mu.Unlock()
		if msg.To != n.Me {
			continue
		}
		try(func(_ *world, n *node) (Out, bool) {
			old := n.State.clone()
			out := n.Take(msg)
			if s.sabotage != nil {
				s.sabotage(old, &n.Machine, msg, &out)
			}
			n.down = n.down || out.Got
			return out, out.Got
		}, "hears from %s: %s, about its lease %s, note %s", msg.From, msg.Kind, msg.Lease.ID, name(msg.Note))
	}
}

func TestEveryOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		trial
		long bool
	}{
		{"two members", trial{asks: []int{2, 2}}, false},
		{"three members", trial{asks: []int{1, 1, 1}}, false},
		{"two members, one loses its files", trial{asks: []int{2, 1}, losses: 1}, false},
		{"two members, one is restored", trial{asks: []int{2, 1}, losses: 1, restores: true}, false},
		{"three members, one loses its files", trial{asks: []int{2, 1, 0}, losses: 1}, true},
		{"three members, one is restored", trial{asks: []int{2, 1, 0}, losses: 1, restores: true}, true},
		{"two members that ask twice, one loses its files", trial{asks: []int{2, 2}, losses: 1}, true},
		{"three members, all ask, one loses its files", trial{asks: []int{1, 1, 1}, losses: 1}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.long && os.Getenv("UPKEEP_LONG_TESTS") == "" {
				t.Skip("takes long: set UPKEEP_LONG_TESTS=1")
			}
			c.most = 12_000_000
			began := time.Now()
			n, story := c.run(t)
			t.Logf("%d worlds in %s", n, time.Since(began).Round(time.Millisecond))
			if story != nil {
				t.Errorf("a machine got the lease while another was down:\n%s", strings.Join(story, "\n"))
			}
		})
	}
}

// TestEveryOrderFinds breaks the protocol in ways that somebody might think harmless. The search has to notice each.
func TestEveryOrderFinds(t *testing.T) {
	for _, c := range []struct {
		name     string
		trial    trial
		sabotage func(before State, after *Machine, msg Message, out *Out)
	}{
		{"a member says yes while it asks itself", trial{asks: []int{1, 1}}, func(before State, after *Machine, msg Message, out *Out) {
			if msg.Kind == Ask && before.Mine != nil && !before.Held {
				out.Send = []Message{after.message(Yes, msg.From, msg.Lease)}
			}
		}},
		{"a member doesn't write down whom it said yes to", trial{asks: []int{2, 1}, losses: 1}, func(_ State, after *Machine, msg Message, _ *Out) {
			if msg.Kind == Ask {
				after.State.Notes = nil
			}
		}},
		{"a machine that has lost its files says yes to whoever noted a lease of its own", trial{asks: []int{2, 1}, losses: 1},
			func(before State, after *Machine, msg Message, out *Out) {
				if out.Forgot {
					after.State = before
					*out = Out{Send: []Message{after.message(Yes, msg.From, msg.Lease)}}
				}
			}},
		{"a yes to another lease counts", trial{asks: []int{2, 2}}, func(_ State, after *Machine, msg Message, out *Out) {
			if m := after.State.Mine; msg.Kind == Yes && m != nil && !after.State.Held && m.ID != msg.Lease.ID {
				msg.Lease.ID = m.ID
				*out = after.Take(msg)
			}
		}},
		{"two machines lose their files", trial{asks: []int{2, 1}, losses: 2}, nil}, // which it doesn't promise to survive
	} {
		t.Run(c.name, func(t *testing.T) {
			c.trial.sabotage, c.trial.most = c.sabotage, 3_000_000
			n, story := c.trial.run(t)
			if story == nil {
				t.Fatalf("nothing found in %d worlds", n)
			}
			t.Logf("found after %d worlds:\n%s", n, strings.Join(story, "\n"))
		})
	}
}
