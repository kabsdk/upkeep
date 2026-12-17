package lease

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// This test tries every order of events, with the code that the agent runs. The Upkeep server is the worst there can be:
// every message that was ever sent may arrive at any time, any number of times, or never. It can't make one up, because
// they are signed. The one thing that may never happen is that a machine gets the lease while another is down.
//
// And the group never gets stuck. From every moment that the search meets, once whoever has the lease is healthy again,
// the messages arrive and every member has the same config, the next one that asks gets it.
//
// What a machine does depends on nothing but itself and the message, so each node that is ever met, and what each event
// makes of it, is worked out once and has a number. A world is a few numbers then, and there is room for millions.

// world is the group at one moment.
type world struct {
	nodes  [3]uint32 // by their number
	sent   bits      // every message ever sent, by its number
	losses int8      // how many more times a machine may lose its State
}

type bits [4]uint64

func (b *bits) set(n int)     { b[n/64] |= 1 << (n % 64) }
func (b bits) has(n int) bool { return b[n/64]&(1<<(n%64)) != 0 }

// node is one machine, and what its State doesn't say.
type node struct {
	Machine
	down   bool // in maintenance, whatever its State says
	late   bool // it was restored, and says that it has the lease
	agains int
	asked  int
	boots  int
	backup *State
}

// trial is one search.
type trial struct {
	asks     []int // how often each member asks at most
	losses   int   // how many times a machine loses its State
	restores bool  // it gets an older State back then, and not none
	joins    bool  // the last member is new, and each of the others hears of it in a config of its own
	// What breaks the protocol, to see that the search finds it.
	sabotage func(before State, after *Machine, msg Message, out *Out)
	trusts   bool // a machine that was restored believes that it still has the lease
}

// most is how many worlds a search may meet, so that one that is too big fails before it takes all the machine's memory:
// this many take about 1.5 GB.
const most = 5_000_000

// The events. One from heard on is a message that arrives.
const (
	asks = iota
	healthy
	stops
	backedUp
	loses
	configured
	wonders
	carriesOn
	heard
)

// after is what an event makes of a node.
type after struct {
	possible bool
	node     uint32
	sent     bits
	got      bool // it begins its maintenance
	what     string
}

type search struct {
	trial
	nodes    []node
	numbers  map[string]uint32 // of the nodes
	afters   [][]*after        // of each node, by event
	messages []Message
	named    map[string]int // the messages' numbers
}

var group = []string{"m1", "m2", "m3"}

func (n node) clone() node {
	n.State, n.yes = n.State.clone(), maps.Clone(n.yes)
	return n
}

func (s *State) String() string {
	if s == nil {
		return "-"
	}
	notes := ""
	for _, m := range group {
		if l, ok := s.Notes[m]; ok {
			notes += m + l.ID
		}
	}
	return fmt.Sprint(name(s.Mine), s.Held, s.Again, s.BootID, slices.Sorted(slices.Values(s.Past)), notes)
}

func (s *search) number(n node) uint32 {
	key := fmt.Sprint(n.Me, &n.State, slices.Sorted(maps.Keys(n.yes)), n.down, n.asked, n.boots, n.BootID, n.backup, n.Group.Block, n.late, n.agains)
	id, ok := s.numbers[key]
	if !ok {
		id = uint32(len(s.nodes))
		s.numbers[key], s.nodes, s.afters = id, append(s.nodes, n), append(s.afters, nil)
	}
	return id
}

func (s *search) message(m Message) int {
	key := fmt.Sprint(m.Kind, m.From, m.To, m.Lease.ID, m.Block)
	id, ok := s.named[key]
	if !ok {
		id = len(s.messages)
		if id == 64*len(bits{}) {
			panic("more messages than fit in bits")
		}
		s.named[key], s.messages = id, append(s.messages, m)
	}
	return id
}

func name(l *Lease) string {
	if l == nil {
		return "-"
	}
	return l.ID
}

// after is what an event makes of a node.
func (s *search) after(id uint32, event int) *after {
	for len(s.afters[id]) <= event {
		s.afters[id] = append(s.afters[id], nil)
	}
	a := s.afters[id][event]
	if a == nil {
		n := s.nodes[id].clone()
		a = &after{}
		var out Out
		out, a.what, a.possible = s.happens(&n, event)
		a.got, a.what = out.Got, n.Me+" "+a.what
		for _, m := range out.Send {
			if m.Kind != No { // all that one does is make a machine give up, and here it may do that at any time
				a.sent.set(s.message(m))
			}
		}
		a.node = s.number(n)
		s.afters[id][event] = a
	}
	return a
}

// happens is the event itself. It says false if it can't happen to this node.
func (s *search) happens(n *node, event int) (Out, string, bool) {
	mine := n.State.Mine
	switch event {
	case asks:
		if mine != nil || n.asked == s.asks[slices.Index(group, n.Me)] {
			return Out{}, "", false
		}
		n.asked++
		id := fmt.Sprint(n.Me[1:], string(rune('a'+n.asked-1)))
		return n.Want(id, runner.RunID{Job: "patch", Number: uint64(n.asked)}, "root", time.Time{}), "asks for the lease " + id, true
	case healthy:
		if mine == nil || !n.State.Held && !n.State.Again {
			return Out{}, "", false
		}
		n.down, n.late = false, false
		return n.Done(), "is healthy, and its lease is over", true
	case stops:
		if mine == nil || n.State.Held {
			return Out{}, "", false
		}
		n.late = n.State.Again
		return n.Start(), "stops asking, or its agent restarts", true
	case backedUp:
		if !s.restores || n.backup != nil {
			return Out{}, "", false
		}
		b := n.State.clone()
		n.backup = &b
		return Out{}, "is backed up", true
	case loses:
		if s.restores && n.backup == nil {
			return Out{}, "", false
		}
		what := "loses its files"
		n.boots++
		n.State, n.yes, n.BootID = State{}, nil, fmt.Sprint(n.boots)
		if s.restores {
			what, n.State = "is restored from its backup", n.backup.clone()
		}
		if n.down {
			what += " while it is down"
		}
		n.late = n.State.Held
		return n.Start(), what, true
	case carriesOn: // the agent blocks itself after any other boot
		if !n.late || n.agains == 4-len(s.asks) { // twice in a group of two, once in one of three
			return Out{}, "", false
		}
		n.late = false
		if s.trusts {
			n.down = true
			return Out{Got: true}, "is back after a long reboot, and goes on", true
		}
		n.agains++
		return n.Again(n.Me[1:] + string(rune('z'-n.agains))), "is back after a long reboot, and asks for its lease again", true
	case configured:
		if !s.joins || n.Group.Block == "new" {
			return Out{}, "", false
		}
		n.Group = Group{Members: group[:len(s.asks)], Block: "new"}
		n.yes = nil
		return n.Start(), "gets the config with the new member, and its agent restarts", true
	case wonders:
		opens := n.Opens()
		return Out{Send: opens}, "asks about the leases it has noted", len(opens) > 0
	}
	msg := s.messages[event-heard]
	if msg.To != n.Me {
		return Out{}, "", false
	}
	out := s.take(&n.Machine, msg)
	n.down = n.down || out.Got
	return out, fmt.Sprintf("hears from %s: %s, about the lease %s", msg.From, msg.Kind, msg.Lease.ID), true
}

func (s *search) take(m *Machine, msg Message) Out {
	before := m.State.clone()
	out := m.Take(msg)
	if s.sabotage != nil {
		s.sabotage(before, m, msg, &out)
	}
	return out
}

const stuck = "and then nobody gets the lease any more, or only after somebody has looked at the same machine again and again"

// goesOn says whether a member gets the lease, from this moment on, once nothing goes wrong any more. It may hear once from
// each other member that it has forgotten a lease.
func (s *search) goesOn(nodes [3]uint32, members []string) bool {
	group := map[string]*Machine{}
	for i, me := range members {
		n := s.nodes[nodes[i]].clone()
		n.Group, n.yes = Group{Members: members, Block: "new"}, nil
		n.Done() // and its message was lost
		group[me] = &n.Machine
	}
	who := group[members[len(members)-1]]
	want := func(n int) []Message {
		return who.Want(fmt.Sprint("last", n), runner.RunID{Job: "patch", Number: 9}, "root", time.Time{}).Send
	}
	queue, looked := want(0), 0
	for range 10 {
		for len(queue) > 0 {
			to := group[queue[0].To]
			out := s.take(to, queue[0])
			if out.Got {
				return to == who
			}
			if out.Forgot { // somebody looks at it
				out.Send = append(out.Send, to.Done().Send...)
				if to == who {
					if looked++; looked == len(members) {
						return false
					}
					out.Send = append(out.Send, want(looked)...)
				}
			}
			queue = append(queue[1:], out.Send...)
		}
		queue = who.Asks() // after a few seconds
	}
	return false
}

// run searches, and gives the events that led to two machines being down, or to nobody getting the lease any more, or
// nothing.
func (t trial) run(tt *testing.T) (worlds int, story []string) {
	s := search{trial: t, numbers: map[string]uint32{}, named: map[string]int{}}
	goes := map[[3]uint32]bool{}
	first := world{losses: int8(t.losses)}
	members := group[:len(t.asks)]
	for i, me := range members {
		g := Group{Members: members, Block: "new"}
		if t.joins && i < len(members)-1 {
			g = Group{Members: members[:len(members)-1], Block: "old"}
		}
		first.nodes[i] = s.number(node{Machine: Machine{Me: me, BootID: "0", Group: g}})
	}
	type step struct{ from, node, event uint32 }
	seen, all, steps := map[world]struct{}{first: {}}, []world{first}, []step{{}}
	for at := 0; at < len(all); at++ {
		w := all[at]
		for i := range members {
			for event := range heard + len(s.messages) {
				if (event == loses || event == backedUp) && w.losses == 0 || event >= heard && !w.sent.has(event-heard) {
					continue
				}
				a := s.after(w.nodes[i], event)
				if !a.possible {
					continue
				}
				next := w
				next.nodes[i] = a.node
				for b := range next.sent {
					next.sent[b] |= a.sent[b]
				}
				if event == loses {
					next.losses--
				}
				broken := false
				if _, ok := goes[next.nodes]; !ok {
					goes[next.nodes] = s.goesOn(next.nodes, members)
					broken = !goes[next.nodes]
				}
				for j := range members {
					broken = broken || a.got && j != i && s.nodes[w.nodes[j]].down
				}
				if _, ok := seen[next]; ok && !broken {
					continue
				}
				if len(all) == most {
					tt.Fatalf("more than %d worlds", most)
				}
				seen[next], all, steps = struct{}{}, append(all, next), append(steps, step{uint32(at), w.nodes[i], uint32(event)})
				if broken {
					for k := len(all) - 1; k > 0; k = int(steps[k].from) {
						story = append([]string{s.after(steps[k].node, int(steps[k].event)).what}, story...)
					}
					if !goes[next.nodes] {
						story = append(story, stuck)
					}
					return len(all), story
				}
			}
		}
	}
	tt.Logf("%d worlds, of %d states of a machine and %d messages", len(all), len(s.nodes), len(s.messages))
	return len(all), nil
}

func TestEveryOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		trial
	}{
		{"two members", trial{asks: []int{2, 2}}},
		{"three members", trial{asks: []int{1, 1, 1}}},
		{"two members, one loses its files", trial{asks: []int{2, 2}, losses: 1}},
		{"three members, one loses its files", trial{asks: []int{1, 1, 1}, losses: 1}},
		{"three members, one loses its files and asks again", trial{asks: []int{2, 1, 0}, losses: 1}},
		{"two members, one is restored", trial{asks: []int{2, 1}, losses: 1, restores: true}},
		{"three members, one is restored", trial{asks: []int{1, 1, 0}, losses: 1, restores: true}},
		{"a third member joins", trial{asks: []int{1, 1, 1}, joins: true}},
		{"a third member joins, and one loses its files", trial{asks: []int{2, 0, 1}, losses: 1, joins: true}},
		{"a third member joins, and one is restored", trial{asks: []int{1, 0, 1}, losses: 1, restores: true, joins: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, story := c.run(t); story != nil {
				t.Errorf("two machines were down, or nobody can get the lease any more:\n%s", strings.Join(story, "\n"))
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
		{"a machine says of a lease that it doesn't know that it is over", trial{asks: []int{2, 1}, losses: 1},
			func(before State, after *Machine, msg Message, out *Out) {
				if out.Forgot {
					after.State, after.yes, after.waits = before, map[string]bool{}, map[string]string{}
					*out = Out{Send: []Message{after.message(Over, msg.From, msg.Lease)}}
				}
			}},
		{"a yes to another lease counts", trial{asks: []int{2, 2}}, func(_ State, after *Machine, msg Message, out *Out) {
			if m := after.State.Mine; msg.Kind == Yes && m != nil && !after.State.Held && m.ID != msg.Lease.ID {
				msg.Lease.ID = m.ID
				*out = after.Take(msg)
			}
		}},
		{"a member doesn't wait to hear that another one's lease is over", trial{asks: []int{1, 1}, losses: 1}, func(_ State, after *Machine, msg Message, out *Out) {
			if msg.Kind == Yes && after.State.Mine != nil && !after.State.Held && len(after.silent()) == 0 {
				after.State.Notes = nil
				*out = after.all()
			}
		}},
		{"a member says yes although it has noted the lease of a third one", trial{asks: []int{1, 0, 1}, losses: 1, joins: true},
			func(before State, after *Machine, msg Message, out *Out) {
				if msg.Kind == Ask && before.Mine == nil && msg.Block == after.Group.Block {
					out.Send = []Message{after.message(Yes, msg.From, msg.Lease)}
				}
			}},
		{"a machine that was restored while it had the lease goes on", trial{asks: []int{1, 1}, losses: 1, restores: true, trusts: true}, nil},
		{"a machine forgets the lease that it only asked for", trial{asks: []int{2, 1, 1}, losses: 1}, func(before State, after *Machine, msg Message, out *Out) {
			if out.Forgot && before.Mine != nil {
				after.State.Past = before.Past
			}
		}},
		{"two machines lose their files", trial{asks: []int{2, 1}, losses: 2}, nil}, // which it doesn't promise to survive
	} {
		t.Run(c.name, func(t *testing.T) {
			c.trial.sabotage = c.sabotage
			n, story := c.trial.run(t)
			if story == nil {
				t.Fatalf("nothing found in %d worlds", n)
			}
			if got, want := story[len(story)-1] == stuck, strings.Contains(c.name, "forgets"); got != want {
				t.Errorf("it isn't what was to be found")
			}
			t.Logf("found after %d worlds:\n%s", n, strings.Join(story, "\n"))
		})
	}
}
