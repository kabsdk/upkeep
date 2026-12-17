package lease

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

var night = time.Date(2026, 12, 17, 2, 0, 0, 0, time.Local)

// net is a group whose messages arrive in order, but for those that a test drops.
type net struct {
	t        *testing.T
	machines map[string]*Machine
	drop     func(Message) bool
	asked    int
}

func newNet(t *testing.T, members ...string) *net {
	n := &net{t: t, machines: map[string]*Machine{}}
	n.config("block", members...)
	return n
}

// config gives the members a config, and those that are new their first one.
func (n *net) config(block string, members ...string) {
	for _, m := range members {
		if n.machines[m] == nil {
			n.machines[m] = &Machine{Me: m, BootID: "boot"}
		}
		n.machines[m].Group = Group{Members: members, Block: block}
	}
}

// rebuilt is a machine that has lost its files.
func (n *net) rebuilt(who string) *Machine {
	m := n.machines[who]
	m.State, m.yes, m.BootID = State{}, nil, m.BootID+"+"
	n.pass(m.Start().Send)
	return m
}

// pass passes messages on until there are none left, and gives what came of them that a run would hear.
func (n *net) pass(queue []Message) (got Out) {
	for len(queue) > 0 {
		msg := queue[0]
		queue = queue[1:]
		to, ok := n.machines[msg.To]
		if !ok || n.drop != nil && n.drop(msg) {
			continue
		}
		o := to.Take(msg)
		queue = append(queue, o.Send...)
		if o.Got || o.Refused != "" || o.Forgot {
			got = o
		}
	}
	return got
}

// wants has a machine ask for a while, or until it hears that it has the lease, or can't have it.
func (n *net) wants(who string) Out {
	n.asked++
	m := n.machines[who]
	m.Want(fmt.Sprint("id", n.asked), runner.RunID{Job: "patch", Number: uint64(n.asked)}, "kabs", night)
	return n.asks(who)
}

func (n *net) asks(who string) Out {
	for range 5 {
		if o := n.pass(n.machines[who].Asks()); o.Got || o.Refused != "" || o.Forgot {
			return o
		}
	}
	return Out{Refused: n.machines[who].Waits()}
}

// restarted is the machine with another process of the agent.
func restarted(m *Machine) *Machine {
	now := &Machine{Me: m.Me, BootID: m.BootID, Group: m.Group, State: m.State}
	now.Start()
	return now
}

func (n *net) got(who string) {
	n.t.Helper()
	if o := n.wants(who); !o.Got || !n.machines[who].State.Held {
		n.t.Fatalf("%s didn't get the lease: %+v", who, o)
	}
}

func (n *net) refused(who, why string) {
	n.t.Helper()
	if o := n.wants(who); o.Got || !strings.Contains(o.Refused, why) {
		n.t.Fatalf("%s asked, and got %+v, want a refusal with %q", who, o, why)
	}
	n.done(who)
}

func (n *net) done(who string) { n.pass(n.machines[who].Done().Send) }

// lost drops every message while something happens.
func (n *net) lost(what func()) {
	drop := n.drop
	n.drop = func(Message) bool { return true }
	what()
	n.drop = drop
}

func TestOneAfterTheOther(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.got("ldap01")
	n.refused("ldap02", "ldap01 has it since 2026-12-17 02:00:00, for patch #1, asked for by kabs")
	n.done("ldap01")
	n.got("ldap02")
	n.done("ldap02")
	for name, m := range n.machines {
		if len(m.State.Notes) > 0 {
			t.Errorf("%s still has notes: %v", name, m.State.Notes)
		}
	}
	n.machines["ldap03"].Want("hand", runner.RunID{Job: ByHand, Number: 3}, "kabs as root", night)
	n.asks("ldap03")
	n.refused("ldap01", "ldap03 has it since 2026-12-17 02:00:00, to work on it by hand, asked for by kabs as root")
}

// Nothing has to arrive for a lease to be over, so the group never waits for a message that was lost.
func TestLostOver(t *testing.T) {
	for _, next := range []string{"ldap01", "ldap02", "ldap03"} {
		n := newNet(t, "ldap01", "ldap02", "ldap03")
		n.got("ldap01")
		n.lost(func() { n.done("ldap01") })
		if len(n.machines["ldap02"].State.Notes) != 1 {
			t.Fatal("ldap02 heard that the lease is over, and the test is for when it doesn't")
		}
		n.got(next)
	}
	// And without another lease: the members ask now and then.
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	two := n.machines["ldap02"]
	n.pass(two.Opens())
	if len(two.State.Notes) != 1 {
		t.Error("ldap02 took a lease for over that isn't")
	}
	n.lost(func() { n.done("ldap01") })
	n.pass(two.Opens())
	if len(two.State.Notes) != 0 || len(two.Opens()) != 0 {
		t.Errorf("ldap02 still has %v", two.State.Notes)
	}
}

func TestNobodyAnswers(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.drop = func(m Message) bool { return m.From != "ldap01" }
	n.refused("ldap01", "ldap02 and ldap03 didn't answer")
	n.drop = func(m Message) bool { return m.From == "ldap03" }
	if o := n.wants("ldap01"); o.Got || o.Refused != "ldap03 didn't answer" {
		t.Errorf("got %+v", o)
	}
	n.drop = nil
	if o := n.asks("ldap01"); !o.Got {
		t.Errorf("asked again, and got %+v", o)
	}
}

// Two that ask at once don't keep each other waiting: the first in members goes on.
func TestBothAsk(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.lost(func() { n.wants("ldap01") })
	n.refused("ldap02", "ldap01 asks for it too, for patch #1, and comes first")
	if o := n.asks("ldap01"); !o.Got {
		t.Errorf("ldap01 went on asking, and got %+v", o)
	}
	n = newNet(t, "ldap01", "ldap02")
	n.lost(func() { n.wants("ldap02") })
	if o := n.wants("ldap01"); o.Got || n.machines["ldap01"].State.Mine == nil {
		t.Errorf("ldap01 asks while ldap02 does, and got %+v", o)
	}
	if o := n.asks("ldap02"); !strings.Contains(o.Refused, "comes first") {
		t.Errorf("ldap02 got %+v", o)
	}
	n.done("ldap02")
	if o := n.asks("ldap01"); !o.Got {
		t.Errorf("ldap01 went on asking, and got %+v", o)
	}
}

// A machine that was rebuilt while it had the lease hears of it, has it again, and nobody else gets it until somebody has
// looked.
func TestForgotten(t *testing.T) {
	for name, hears := range map[string]func(*net) Out{
		"as soon as it is back":           func(n *net) Out { return n.pass(n.machines["ldap02"].Opens()) },
		"when it asks":                    func(n *net) Out { return n.wants("ldap01") },
		"when another asks":               func(n *net) Out { return n.wants("ldap02") },
		"when one asks that wasn't there": func(n *net) Out { n.config("new", "ldap01", "ldap02", "ldap03"); return n.wants("ldap03") },
	} {
		n := newNet(t, "ldap01", "ldap02")
		n.got("ldap01")
		one := n.rebuilt("ldap01")
		if o := hears(n); o.Got {
			t.Fatalf("%s: somebody got the lease: %+v", name, o)
		}
		if one.State.Mine == nil || !one.State.Held || one.State.Mine.ID != "id1" || one.State.Mine.Run.Title() != "patch #1" {
			t.Fatalf("%s: ldap01 has %+v", name, one.State.Mine)
		}
		for who := range n.machines {
			if who != "ldap01" {
				n.done(who)
				n.refused(who, "ldap01 has it since")
			}
		}
		n.done("ldap01") // somebody has looked
		n.got("ldap02")
		n.done("ldap02")
		n.got("ldap01")
	}
}

// What a member has noted about another keeps it from saying yes to a third.
func TestNoted(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.got("ldap01")
	n.rebuilt("ldap01")
	n.drop = func(m Message) bool { return m.Kind == Open } // so ldap01 never hears of it
	delete(n.machines["ldap03"].State.Notes, "ldap01")
	if o := n.wants("ldap03"); o.Got || o.Refused != "ldap02 hasn't heard whether the lease that ldap01 got for patch #1 is over" {
		t.Errorf("ldap03 got %+v", o)
	}
	n.done("ldap03")
	if o := n.wants("ldap02"); o.Got || !strings.Contains(o.Refused, "ldap01 didn't say whether its lease for patch #1 is over") {
		t.Errorf("ldap02 got %+v", o)
	}
}

// A machine that is rebuilt while it asks hears of each of its leases once, and not after every unblock.
func TestForgottenOnce(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.drop = func(m Message) bool { return m.To == "ldap03" }
	n.wants("ldap01") // ldap02 has noted id1
	n.drop = func(m Message) bool { return m.To == "ldap02" }
	n.rebuilt("ldap01")
	n.wants("ldap01") // ldap03 has noted id2
	n.drop = nil
	looked := 0
	for o := n.asks("ldap01"); !o.Got; o = n.wants("ldap01") {
		if looked++; !o.Forgot || looked > 1 {
			t.Fatalf("after somebody has looked %d times: %+v", looked-1, o)
		}
		n.done("ldap01")
	}
	if looked != 1 {
		t.Error("it never heard that it had asked before")
	}
}

// One that is rebuilt when it has no lease needs nobody.
func TestRebuiltInPeace(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.done("ldap01")
	n.rebuilt("ldap01")
	n.got("ldap02")
	n.done("ldap02")
	n.got("ldap01")
}

// A member that is gone for good is taken out of the group. What others noted about it doesn't count any more.
func TestGone(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.got("ldap03")
	n.drop = func(m Message) bool { return m.To == "ldap03" }
	n.refused("ldap01", "ldap02 hasn't heard whether the lease that ldap03 got for patch #1 is over")
	n.config("new", "ldap01", "ldap02")
	n.got("ldap01")
}

func TestStart(t *testing.T) {
	asking := func() *Machine {
		n := newNet(t, "ldap01", "ldap02")
		n.lost(func() { n.wants("ldap01") })
		return n.machines["ldap01"]
	}
	m := asking()
	if o := m.Start(); !o.Changed || o.Forgot || m.State.Mine != nil || !slices.Equal(m.State.Past, []string{"id1"}) {
		t.Errorf("after a restart of the agent: %+v, %+v", o, m.State)
	}
	// It may be a backup of the machine from that moment, and it may have had the lease later on.
	m = asking()
	m.BootID = "another"
	if o := m.Start(); !o.Changed || !o.Forgot || !m.State.Held {
		t.Errorf("after a boot: %+v, %+v", o, m.State)
	}
	if o := m.Start(); o.Changed || o.Forgot {
		t.Errorf("after the next one: %+v", o)
	}
}

// A machine that was away for long asks for its lease again. Until it has it, and whatever happens, no other gets it.
func TestAgain(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap02")
	two := n.machines["ldap02"]
	backup := two.State.clone()
	two.BootID = "another"
	if o := two.Start(); o.Changed || !two.State.Held {
		t.Errorf("after the boot: %+v", o)
	}
	n.lost(func() { two.Again("fresh") })
	two = restarted(two) // while it asks
	n.machines["ldap02"] = two
	if o := two.Take(Message{Kind: Yes, Block: "block", From: "ldap01", To: "ldap02", Lease: *two.State.Mine}); o.Changed {
		t.Errorf("a late yes: %+v", o)
	}
	if o := n.wants("ldap01"); o.Got || two.State.Mine == nil {
		t.Errorf("ldap01 got %+v; ldap02 has %+v", o, two.State.Mine)
	}
	n.done("ldap01")
	two.Again("fresher")
	if o := n.asks("ldap02"); !o.Got || two.State.Again {
		t.Errorf("ldap02 asked again, and got %+v", o)
	}
	n.done("ldap02")

	// This time it was restored, while another has the lease.
	n.got("ldap01")
	two.State, two.BootID = backup, "a third"
	two.Start()
	two.Again("freshest")
	if o := n.asks("ldap02"); o.Got || !strings.Contains(o.Refused, "ldap01 has it since") {
		t.Errorf("the restored ldap02 got %+v", o)
	}
	n.done("ldap01")
	n.refused("ldap01", "ldap02") // until somebody has looked at ldap02
	n.done("ldap02")
	n.got("ldap01")
}

func TestOtherBlock(t *testing.T) {
	for name, other := range map[string]Group{
		"another check":      {Members: []string{"ldap01", "ldap02"}, Block: "another"},
		"not a member of it": {Members: []string{"ldap02", "ldap03"}, Block: "another"},
	} {
		n := newNet(t, "ldap01", "ldap02")
		n.machines["ldap02"].Group = other
		n.refused("ldap01", "the group block in the config of ldap02 isn't the same as this machine's. `upkeep-agent check-config` shows")
		if len(n.machines["ldap02"].State.Notes) > 0 {
			t.Errorf("%s: ldap02 noted it all the same", name)
		}
	}
	// A lease that was noted with the old block is still noted, and a machine hears of it also with another.
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.machines["ldap02"].Group.Block = "another"
	n.refused("ldap02", "group block")
	one := n.rebuilt("ldap01")
	n.pass(n.machines["ldap02"].Opens())
	if !one.State.Held {
		t.Error("ldap01 didn't hear of its lease")
	}
}

func TestNotForThisMachine(t *testing.T) {
	fresh := func() *Machine {
		return &Machine{Me: "ldap01", Group: Group{Members: []string{"ldap01", "ldap02"}, Block: "block"}}
	}
	lease := Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}, By: "kabs"}
	ask := Message{Kind: Ask, Block: "block", From: "ldap02", To: "ldap01", Lease: lease}
	for what, change := range map[string]func(*Message){
		"for another machine":                         func(m *Message) { m.To = "ldap02" },
		"from itself":                                 func(m *Message) { m.From = "ldap01" },
		"of no known kind":                            func(m *Message) { m.Kind = "grant" },
		"without an ID":                               func(m *Message) { m.Lease.ID = "" },
		"with a long ID":                              func(m *Message) { m.Lease.ID = strings.Repeat("a", 65) },
		"for a job with no name":                      func(m *Message) { m.Lease.Run.Job = "" },
		"by a terminal's escape":                      func(m *Message) { m.Lease.By = "kabs\x1b[2J" },
		"by somebody with a line of their own":        func(m *Message) { m.Lease.By = "kabs\nok" },
		"a lease from a machine outside":              func(m *Message) { m.Kind, m.From = Open, "web01" },
	} {
		m, msg := fresh(), ask
		change(&msg)
		if o := m.Take(msg); o.Changed || len(o.Send) > 0 || o.Refused != "" {
			t.Errorf("%s: %+v", what, o)
		}
	}
	// Nothing of such an answer reaches the run's reason either.
	for what, no := range map[string]Message{
		"with another lease that has no ID":           {Has: &Lease{}, Whose: "ldap02", Held: true},
		"with the lease of somebody not in the group": {Has: &lease, Whose: "web01\nok"},
	} {
		asking := fresh()
		asking.Want("x", lease.Run, "kabs", night)
		no.Kind, no.Block, no.From, no.To, no.Lease = No, "block", "ldap02", "ldap01", lease
		if o := asking.Take(no); o.Refused != "" || asking.Waits() != "ldap02 didn't answer" {
			t.Errorf("%s: %+v, %s", what, o, asking.Waits())
		}
	}
	// One that isn't a member, or has another config, hears no.
	m, msg := fresh(), ask
	msg.From = "web01"
	if o := m.Take(msg); o.Changed || len(o.Send) != 1 || o.Send[0].Kind != No {
		t.Errorf("from a machine outside: %+v", o)
	}
	if o := m.Take(ask); len(o.Send) != 1 || o.Send[0].Kind != Yes {
		t.Errorf("and one that is for it: %+v", o)
	}
}

// Only what is on the disk counts. If it can't be written, nothing has happened, and the next time isn't taken for a
// repetition.
func TestDo(t *testing.T) {
	m := &Machine{Me: "ldap01", Group: Group{Members: []string{"ldap01", "ldap02"}, Block: "block"}}
	ask := Message{Kind: Ask, Block: "block", From: "ldap02", To: "ldap01", Lease: Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}}}
	take := func(m *Machine) Out { return m.Take(ask) }
	full := errors.New("no space left on device")
	for range 2 {
		if o, err := m.Do(take, func(State) error { return full }); err != full || len(o.Send) > 0 || len(m.State.Notes) > 0 {
			t.Fatalf("with a full disk: %+v, %v; %+v", o, err, m.State)
		}
	}
	written := 0
	write := func(s State) error {
		if written++; s.Notes["ldap02"].ID != "x" {
			t.Errorf("wrote %+v", s)
		}
		return nil
	}
	for range 2 { // the second time it has nothing to write
		if o, err := m.Do(take, write); err != nil || len(o.Send) != 1 || o.Send[0].Kind != Yes || written != 1 {
			t.Errorf("with room on the disk: %+v, %v, written %d times", o, err, written)
		}
	}
}

// Whatever a machine forgets to say about a change is a yes that may not be on the disk.
func TestChanged(t *testing.T) {
	n := newNet(t, "a", "b", "c")
	check := func(m *Machine, what string, do func() Out) Out {
		before := m.State.clone()
		o := do()
		if same := reflect.DeepEqual(before, m.State) || len(before.Notes)+len(m.State.Notes) == 0 && reflect.DeepEqual(clean(before), clean(m.State)); same == o.Changed {
			t.Errorf("%s of %s: changed %v\n%+v\n%+v", what, m.Me, o.Changed, before, m.State)
		}
		return o
	}
	var pass func(queue []Message)
	pass = func(queue []Message) {
		for _, msg := range queue {
			pass(check(n.machines[msg.To], string(msg.Kind), func() Out { return n.machines[msg.To].Take(msg) }).Send)
		}
	}
	for i := range 3 {
		for _, who := range slices.Sorted(maps.Keys(n.machines)) {
			m := n.machines[who]
			pass(check(m, "Want", func() Out {
				return m.Want(fmt.Sprint(who, i), runner.RunID{Job: "patch", Number: 1}, "kabs", time.Time{})
			}).Send)
			pass(m.Asks())
			if i == 1 && who == "a" {
				pass(check(m, "Again", func() Out { return m.Again("again") }).Send)
				pass(m.Asks())
			}
			if !m.State.Held {
				t.Fatalf("%s didn't get it: %s", who, m.Waits())
			}
			pass(check(m, "Done", m.Done).Send)
		}
	}
}

func clean(s State) State {
	s.Notes = nil
	return s
}

func TestPastIsShort(t *testing.T) {
	m := &Machine{Me: "a", Group: Group{Members: []string{"a", "b"}}}
	for i := range maxPast + 10 {
		m.Want(fmt.Sprint(i), runner.RunID{Job: "patch", Number: 1}, "kabs", time.Time{})
		m.Done()
	}
	if len(m.State.Past) != maxPast || m.State.Past[maxPast-1] != fmt.Sprint(maxPast+9) {
		t.Errorf("%d, the last is %s", len(m.State.Past), m.State.Past[len(m.State.Past)-1])
	}
}
