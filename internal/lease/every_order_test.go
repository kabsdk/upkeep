package lease

import (
	"fmt"
	"maps"
	mathbits "math/bits"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// This test tries every order of events, with the code that the agent runs. The Upkeep server is the worst there can be:
// every message that was ever sent may arrive at any time, any number of times, or never. It cannot make one up, because
// they are signed. The one thing that may never happen is that a machine gets the lease while another is down.
//
// And the group never gets stuck. From every moment that the search meets, once whoever has the lease is healthy again,
// the messages arrive and every member has the same config, the next one that asks gets it. A member that is gone for good
// is taken out of that config, and root on each of the others forgets its lease first (decision 43).
//
// What a machine does depends on nothing but itself and the message, so each node that is ever met, and what each event
// makes of it, is worked out once and has a number. A world is a few numbers then, and there is room for millions.
//
// A message that was sent stays there, and nothing depends on one that was not. So whatever can come of a world can also
// come of one with the same nodes and more messages, and only that one is looked at: see covers. And what only sends
// messages happens at once: see settle.

// world is the group at one moment.
type world struct {
	nodes [3]uint32 // by their number
	rest
}

type rest struct {
	sent   bits // every message ever sent, by its number
	losses int8 // how many more times a machine may lose its State
	boots  int8 // and boot without that
}

// covers says whether everything that can happen with o can happen with r.
func (r rest) covers(o rest) bool {
	return r.sent.plus(o.sent) == r.sent && r.losses >= o.losses && r.boots >= o.boots
}

type bits [4]uint64

func (b *bits) set(n int)     { b[n/64] |= 1 << (n % 64) }
func (b bits) has(n int) bool { return b[n/64]&(1<<(n%64)) != 0 }

func (b bits) plus(o bits) bits {
	for i := range b {
		b[i] |= o[i]
	}
	return b
}

func (b bits) less(o bits) bits {
	for i := range b {
		b[i] &^= o[i]
	}
	return b
}

// take takes one out, or gives -1.
func (b *bits) take() int {
	for i := range b {
		if n := mathbits.TrailingZeros64(b[i]); n < 64 {
			b[i] &^= 1 << n
			return 64*i + n
		}
	}
	return -1
}

// node is one machine, and what its State does not say.
type node struct {
	Machine
	down     bool // in maintenance, whatever its State says
	asked    int
	ids      int // how many leases it has given an ID: the next one is new, also if it has lost its State
	boots    int
	backup   *State
	dead     bool // gone for good: it does nothing any more, and nobody counts on it
	wasAlone bool
}

// trial is one search.
type trial struct {
	asks     []int // how often each member asks at most
	losses   int   // how many times a machine loses its State
	boots    int   // how many times one with the lease boots, and loses nothing
	restores bool  // it gets an older State back then, and not none
	joins    bool  // the last member is new, and each of the others hears of it in a config of its own
	// The last member is taken out of the group, in a config of each of the others' own. It keeps its own: it may be down in
	// the middle of its run, and cannot be reached. It may be gone for good, and then root on the others may forget its lease.
	leaves bool
	// With leaves: the last member gets a config without the others too, while it is in its run, and later one with them
	// again, as when a change is rolled back. Meanwhile it asks for no lease of its own: that would be no group's business.
	flaps bool
	// With joins: the last member comes from another group. The other member of that one is outside this search: it is
	// always well, never asks, and says yes at once. So the last member may have that group's lease, which nobody here has
	// said yes to, when it gets the config of this group. Until then two may be down: one of each group.
	comes bool
	// What breaks the protocol, to see that the search finds it.
	sabotage func(before State, after *Machine, msg Message, out *Out)
}

// outside is the member of another group that is not in the search: see trial.comes.
const outside = "m9"

// most is how many worlds a search may meet, so that one that is too big fails before it takes all the machine's memory:
// this many take about 200 MB, and the searches run beside each other.
const most = 1_000_000

// The events. One from heard on is a message that arrives.
const (
	asks = iota
	healthy
	stops
	backedUp
	loses
	boots
	configured
	takenOut
	alone
	rejoins
	dies
	forgets
	wonders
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
	return fmt.Sprint(name(s.Mine), s.Held, s.Yes, s.Alone, s.Again, s.Forgot, s.Instead, s.BootID, slices.Sorted(slices.Values(s.Past)), notes)
}

func (s *search) number(n node) uint32 {
	key := fmt.Sprint(n.Me, &n.State, slices.Sorted(maps.Keys(n.yes)), n.down, n.asked, n.ids, n.boots, n.BootID, n.backup, n.Group.Block, n.dead, n.wasAlone)
	id, ok := s.numbers[key]
	if !ok {
		id = uint32(len(s.nodes))
		s.numbers[key], s.nodes, s.afters = id, append(s.nodes, n), append(s.afters, nil)
	}
	return id
}

func (s *search) message(m Message) int {
	key := fmt.Sprint(m.Kind, m.From, m.To, m.Lease.ID, m.Instead, m.Block)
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
		n.NewID = func() string { n.ids++; return n.Me[1:] + string(rune('a'+n.ids-1)) }
		before := n.State.clone()
		a = &after{}
		var out Out
		out, a.what, a.possible = s.happens(&n, event)
		if event < heard && s.sabotage != nil {
			s.sabotage(before, &n.Machine, Message{}, &out)
		}
		if mine := n.State.Mine; n.Group.Block == "other" && mine != nil && !n.State.Held { // the one outside says yes
			out.Got = n.Take(Message{Kind: Yes, Block: "other", From: outside, To: n.Me, Lease: *mine}).Got || out.Got
		}
		a.got = out.Got && n.Group.Block != "alone" // one that it gets alone is no group's business
		n.down = n.down || a.got
		a.what = n.Me + " " + a.what
		for _, m := range out.Send {
			if m.Kind != No && m.To != outside { // all that a no does is make a machine give up, and here it may do that at any time
				a.sent.set(s.message(m))
			}
		}
		a.node = s.number(n)
		s.afters[id][event] = a
	}
	return a
}

// happens is the event itself. It says false if it cannot happen to this node.
func (s *search) happens(n *node, event int) (Out, string, bool) {
	mine, last := n.State.Mine, group[len(s.asks)-1]
	if n.dead {
		return Out{}, "", false
	}
	switch event {
	case asks:
		if mine != nil || n.asked == s.asks[slices.Index(group, n.Me)] || n.Group.Block == "alone" {
			return Out{}, "", false
		}
		n.asked++
		out := n.Want(runner.RunID{Job: "patch", Number: uint64(n.asked)}, "root", time.Time{})
		return out, "asks for the lease " + name(n.State.Mine), true
	case healthy:
		if mine == nil || !n.State.Held && !n.State.Again {
			return Out{}, "", false
		}
		n.down = false
		return n.Done(), "is healthy, and its lease is over", true
	case stops:
		if mine == nil || n.State.Held {
			return Out{}, "", false
		}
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
		return n.Start(), what, true
	case boots:
		if mine == nil {
			return Out{}, "", false
		}
		n.boots++
		n.BootID = fmt.Sprint(n.boots)
		return n.Start(), "boots", true
	case configured:
		if !s.joins || n.Group.Block == "new" {
			return Out{}, "", false
		}
		n.Group = Group{Members: group[:len(s.asks)], Block: "new"}
		n.yes = nil
		return n.Start(), "gets the config with the new member, and its agent restarts", true
	case takenOut:
		if !s.leaves || n.Me == last || n.Group.Block == "less" {
			return Out{}, "", false
		}
		n.Group = Group{Members: group[:len(s.asks)-1], Block: "less"}
		n.yes = nil
		return n.Start(), "gets a config without " + last + ", and its agent restarts", true
	case alone:
		if !s.flaps || n.Me != last || mine == nil || n.wasAlone {
			return Out{}, "", false
		}
		n.Group, n.yes, n.wasAlone = Group{Members: []string{last}, Block: "alone"}, nil, true
		return n.Start(), "gets a config without the others in its run, and its agent restarts", true
	case rejoins:
		if n.Group.Block != "alone" {
			return Out{}, "", false
		}
		n.Group, n.yes = Group{Members: group[:len(s.asks)], Block: "new"}, nil
		return n.Start(), "gets the config with the others again, and its agent restarts", true
	case dies:
		if !s.leaves || n.Me != last {
			return Out{}, "", false
		}
		n.dead, n.down = true, false
		return Out{}, "is gone for good", true
	case forgets: // only once that one is gone for good: see run
		if !slices.Contains(n.dropped(), last) {
			return Out{}, "", false
		}
		return n.Forget(last), "forgets the lease of " + last + " on root's word", true
	case wonders:
		opens := n.Opens()
		return Out{Send: opens}, "asks about the leases it has noted", len(opens) > 0
	}
	msg := s.messages[event-heard]
	if msg.To != n.Me {
		return Out{}, "", false
	}
	return s.take(&n.Machine, msg), fmt.Sprintf("hears from %s: %s, about the lease %s", msg.From, msg.Kind, msg.Lease.ID), true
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
	last := len(members) - 1
	gone := s.nodes[nodes[last]].dead
	if gone {
		members = members[:last]
	}
	group := map[string]*Machine{}
	for i, me := range members {
		n, ids := s.nodes[nodes[i]].clone(), 0
		n.Group, n.yes = Group{Members: members, Block: "new"}, nil
		n.NewID = func() string { ids++; return fmt.Sprint("last", me, ids) }
		n.Done() // and its message was lost
		if gone {
			n.Forget(s.nodes[nodes[last]].Me)
		}
		group[me] = &n.Machine
	}
	who := group[members[len(members)-1]]
	want := func() []Message { return who.Want(runner.RunID{Job: "patch", Number: 9}, "root", time.Time{}).Send }
	queue, looked := want(), 0
	if who.State.Held { // it is the only one left
		return true
	}
	for range 10 {
		for len(queue) > 0 {
			to := group[queue[0].To]
			out := s.take(to, queue[0])
			if out.Got {
				return to == who
			}
			if out.Forgot != nil { // somebody looks at it
				out.Send = append(out.Send, to.Done().Send...)
				if to == who {
					if looked++; looked == len(members) {
						return false
					}
					out.Send = append(out.Send, want()...)
				}
			}
			queue = append(queue[1:], out.Send...)
		}
		queue = who.Asks() // after a few seconds
	}
	return false
}

// settle sends what the members send without any change of their own, after member i has changed. was is what had been sent
// before that.
func (s *search) settle(w *world, members []string, i int, was bits) {
	todo := [3]bits{}
	for j := range members {
		todo[j] = w.sent.less(was)
	}
	todo[i] = w.sent
	happens := func(j, event int) {
		if a := s.after(w.nodes[j], event); a.possible && a.node == w.nodes[j] {
			fresh := a.sent.less(w.sent)
			w.sent = w.sent.plus(fresh)
			for k := range members {
				todo[k] = todo[k].plus(fresh)
			}
		}
	}
	happens(i, wonders)
	for left := true; left; {
		left = false
		for j := range members {
			for n := todo[j].take(); n >= 0; n = todo[j].take() {
				happens(j, heard+n)
				left = true
			}
		}
	}
}

// run searches, and gives the events that led to two machines being down, or to nobody getting the lease any more, or
// nothing.
func (t trial) run(tt *testing.T) (worlds int, story []string) {
	s := search{trial: t, numbers: map[string]uint32{}, named: map[string]int{}}
	goes := map[[3]uint32]bool{}
	first := world{rest: rest{losses: int8(t.losses), boots: int8(t.boots)}}
	members := group[:len(t.asks)]
	for i, me := range members {
		g := Group{Members: members, Block: "new"}
		if t.joins && i < len(members)-1 {
			g = Group{Members: members[:len(members)-1], Block: "old"}
		}
		if t.comes && i == len(members)-1 {
			g = Group{Members: []string{me, outside}, Block: "other"}
		}
		first.nodes[i] = s.number(node{Machine: Machine{Me: me, BootID: "0", Group: g}})
	}
	type step struct{ from, node, event uint32 }
	seen, all, steps := map[[3]uint32][]rest{first.nodes: {first.rest}}, []world{first}, []step{{}}
	for at := 0; at < len(all); at++ {
		w := all[at]
		for i := range members {
			for event := range heard + len(s.messages) {
				if (event == loses || event == backedUp) && w.losses == 0 || event == boots && w.boots == 0 || event >= heard && !w.sent.has(event-heard) ||
					event == forgets && !s.nodes[w.nodes[len(members)-1]].dead {
					continue
				}
				a := s.after(w.nodes[i], event)
				if !a.possible {
					continue
				}
				next := w
				next.nodes[i], next.sent = a.node, w.sent.plus(a.sent)
				switch event {
				case loses:
					next.losses--
				case boots:
					next.boots--
				}
				broken := false
				if _, ok := goes[next.nodes]; !ok {
					goes[next.nodes] = s.goesOn(next.nodes, members)
					broken = !goes[next.nodes]
				}
				for j := range members {
					if j == i {
						continue
					}
					if !t.comes {
						broken = broken || a.got && s.nodes[w.nodes[j]].down
						continue
					}
					// One of each group may be down. But no machine is sure of the lease, now or from before, while a
					// machine that its own config has as a member is down.
					a, b := s.nodes[a.node], s.nodes[w.nodes[j]]
					broken = broken || a.State.Held && b.down && slices.Contains(a.Group.Members, b.Me) ||
						b.State.Held && a.down && slices.Contains(b.Group.Members, a.Me)
				}
				s.settle(&next, members, i, w.sent)
				if slices.ContainsFunc(seen[next.nodes], func(r rest) bool { return r.covers(next.rest) }) && !broken {
					continue
				}
				if len(all) == most {
					tt.Fatalf("more than %d worlds", most)
				}
				seen[next.nodes] = append(slices.DeleteFunc(seen[next.nodes], next.covers), next.rest)
				all, steps = append(all, next), append(steps, step{uint32(at), w.nodes[i], uint32(event)})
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
		{"two members that boot", trial{asks: []int{2, 2}, boots: 2}},
		{"three members that boot", trial{asks: []int{1, 1, 1}, boots: 1}},
		{"two members, one boots and loses its files", trial{asks: []int{1, 1}, losses: 1, boots: 1}},
		{"three members, one boots and loses its files", trial{asks: []int{1, 1, 0}, losses: 1, boots: 1}},
		{"two members, one is restored", trial{asks: []int{2, 1}, losses: 1, restores: true}},
		{"two members, one boots and is restored", trial{asks: []int{1, 1}, losses: 1, boots: 1, restores: true}},
		{"three members, one is restored", trial{asks: []int{1, 1, 0}, losses: 1, restores: true}},
		{"a third member joins", trial{asks: []int{1, 1, 1}, joins: true}},
		{"a third member joins, and one loses its files", trial{asks: []int{2, 0, 1}, losses: 1, joins: true}},
		{"a third member joins, and one boots and loses its files", trial{asks: []int{1, 0, 1}, losses: 1, boots: 1, joins: true}},
		// Not if it loses its files: nobody else knows of the lease that it had alone.
		{"a single and another one become a group", trial{asks: []int{2, 2}, boots: 2, joins: true}},
		{"a third member joins, and one is restored", trial{asks: []int{1, 0, 1}, losses: 1, restores: true, joins: true}},
		// Finding 23 of the security review: a member that has the lease of the group that it was in.
		{"a third member comes from another group", trial{asks: []int{1, 1, 1}, joins: true, comes: true}},
		{"a third member comes from another group, and one boots", trial{asks: []int{1, 0, 1}, boots: 1, joins: true, comes: true}},
		{"a third member comes from another group, and asks twice", trial{asks: []int{1, 0, 2}, joins: true, comes: true}},
		{"a single and one from another group become a group", trial{asks: []int{2, 2}, boots: 1, joins: true, comes: true}},
		{"a third member is taken out", trial{asks: []int{1, 1, 1}, leaves: true}},
		{"a third member is taken out, and one loses its files", trial{asks: []int{1, 0, 1}, losses: 1, leaves: true}},
		{"a third member is taken out, and one boots", trial{asks: []int{1, 1, 1}, boots: 1, leaves: true}},
		// Not if it loses its files: as a single, it asks nobody, and nobody else knows that it said yes.
		{"one of two is taken out", trial{asks: []int{2, 2}, leaves: true}},
		{"one of two is taken out, and one boots", trial{asks: []int{2, 2}, boots: 2, leaves: true}},
		{"one of two is taken out, and is alone for a while in its run", trial{asks: []int{1, 1}, boots: 1, leaves: true, flaps: true}},
		{"a third member is taken out, and is alone for a while in its run", trial{asks: []int{1, 0, 1}, boots: 1, leaves: true, flaps: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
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
			if msg.Kind == Ask && before.Mine != nil && !before.Held && !before.Again {
				out.Send = []Message{after.message(Yes, msg.From, msg.Lease)}
			}
		}},
		{"a member does not write down whom it said yes to", trial{asks: []int{2, 1}, losses: 1}, func(_ State, after *Machine, msg Message, _ *Out) {
			if msg.Kind == Ask {
				after.State.Notes = nil
			}
		}},
		{"a machine says of a lease that it does not know that it is over", trial{asks: []int{2, 1}, losses: 1},
			func(before State, after *Machine, msg Message, out *Out) {
				if out.Forgot != nil && msg.Kind == Open {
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
		{"a member does not wait to hear that another one's lease is over", trial{asks: []int{1, 1}, losses: 1}, func(_ State, after *Machine, msg Message, out *Out) {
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
		{"a machine that was restored while it had the lease goes on", trial{asks: []int{1, 1}, losses: 1, restores: true}, func(_ State, after *Machine, msg Message, out *Out) {
			if msg.Kind == "" && after.State.Again {
				after.State.Held, after.State.Again, out.Got = true, false, true
			}
		}},
		{"a lease is over once the machine asks for it again after a boot", trial{asks: []int{1, 1}, losses: 1, boots: 1}, func(_ State, after *Machine, msg Message, _ *Out) {
			if len(after.State.Instead) > 0 {
				after.over(after.State.Instead)
				after.State.Instead = nil
			}
		}},
		{"a yes from before the boot counts", trial{asks: []int{1, 1}, losses: 1, restores: true}, func(before State, after *Machine, msg Message, out *Out) {
			if n := len(after.State.Instead); msg.Kind == "" && n > len(before.Instead) {
				after.State.Mine.ID, after.State.Instead = after.State.Instead[n-1], after.State.Instead[:n-1]
				out.Send = after.Asks()
			}
		}},
		{"a machine forgets the lease that it only asked for", trial{asks: []int{2, 1, 1}, losses: 1}, func(before State, after *Machine, msg Message, out *Out) {
			if out.Forgot != nil && msg.Kind == Open && before.Mine != nil {
				after.State.Instead = slices.DeleteFunc(after.State.Instead, func(id string) bool { return id == before.Mine.ID })
				out.Send = after.Asks()
			}
		}},
		{"a member does not count one that was taken out", trial{asks: []int{1, 1, 1}, leaves: true}, func(_ State, after *Machine, _ Message, _ *Out) {
			for _, o := range after.dropped() {
				delete(after.State.Notes, o)
			}
		}},
		{"the end of another lease of one that was taken out counts", trial{asks: []int{1, 2}, leaves: true}, func(before State, after *Machine, msg Message, out *Out) {
			if l, ok := before.Notes[msg.From]; ok && msg.Kind == Over && l.ID != msg.Lease.ID && !slices.Contains(after.Group.Members, msg.From) {
				msg.Lease.ID = l.ID
				*out = after.Take(msg)
			}
		}},
		{"the leases that a machine had before a boot are over once it has the lease again", trial{asks: []int{1, 1}, boots: 1, leaves: true, flaps: true},
			func(before State, after *Machine, _ Message, _ *Out) {
				if after.State.Held && !before.Held && len(after.State.Instead) > 0 {
					after.over(after.State.Instead)
					after.State.Instead = nil
				}
			}},
		{"a machine stays sure of its lease when a member comes that has not said yes to it", trial{asks: []int{1, 1, 1}, joins: true, comes: true},
			func(before State, after *Machine, msg Message, out *Out) {
				if msg.Kind == "" && before.Held && !before.Alone && after.State.Mine != nil && !after.State.Held {
					after.State, after.yes, *out = before, map[string]bool{}, Out{}
				}
			}},
		{"two machines lose their files", trial{asks: []int{2, 1}, losses: 2}, nil}, // which it does not promise to survive
	} {
		t.Run(c.name, func(t *testing.T) {
			c.trial.sabotage = c.sabotage
			n, story := c.trial.run(t)
			if story == nil {
				t.Fatalf("nothing found in %d worlds", n)
			}
			if got, want := story[len(story)-1] == stuck, strings.Contains(c.name, "forgets"); got != want {
				t.Errorf("it is not what was to be found")
			}
			t.Logf("found after %d worlds:\n%s", n, strings.Join(story, "\n"))
		})
	}
}
