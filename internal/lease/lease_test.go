package lease

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// net is a group whose messages arrive in order, but for those that a test drops.
type net struct {
	t        *testing.T
	machines map[string]*Machine
	drop     func(Message) bool
	last     Out // what came of the last message that changed something for whoever asked
	asked    int
}

func newNet(t *testing.T, members ...string) *net {
	n := &net{t: t, machines: map[string]*Machine{}}
	for _, m := range members {
		n.machines[m] = &Machine{Me: m, BootID: "boot", Group: Group{Name: "ldap", Members: members, Block: "block"}}
	}
	return n
}

// pass passes messages on until there are none left.
func (n *net) pass(out Out) Out {
	last := out
	for queue := out.Send; len(queue) > 0; {
		msg := queue[0]
		queue = queue[1:]
		to, ok := n.machines[msg.To]
		if !ok || n.drop != nil && n.drop(msg) {
			continue
		}
		o := to.Take(msg)
		queue = append(queue, o.Send...)
		if o.Got || o.Refused != "" || o.Forgot {
			last = o
		}
	}
	return last
}

func (n *net) wants(who string) Out {
	n.asked++
	return n.pass(n.machines[who].Want(fmt.Sprint("id", n.asked), runner.RunID{Job: "patch", Number: uint64(n.asked)}, "kabs", time.Time{}))
}

func (n *net) got(who string) {
	n.t.Helper()
	if o := n.wants(who); !o.Got || !n.machines[who].State.Held {
		n.t.Fatalf("%s didn't get the lease: %+v", who, o)
	}
}

func (n *net) refused(who, why string) {
	n.t.Helper()
	o := n.wants(who)
	if o.Got || !strings.Contains(o.Refused, why) {
		n.t.Fatalf("%s asked, and got %+v, want a refusal with %q", who, o, why)
	}
}

func (n *net) done(who string) { n.pass(n.machines[who].Done()) }

func TestOneAfterTheOther(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.got("ldap01")
	n.refused("ldap02", "ldap01 has it since")
	n.done("ldap02")
	n.done("ldap01")
	n.got("ldap02")
	n.done("ldap02")
	for name, m := range n.machines {
		if len(m.State.Notes) > 0 {
			t.Errorf("%s still has notes: %v", name, m.State.Notes)
		}
	}
}

// Nothing has to be sent for a lease to be over, so the group never waits for a message that was lost.
func TestLostOver(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.drop = func(m Message) bool { return true }
	n.done("ldap01")
	n.drop = nil
	if n.machines["ldap02"].State.Notes["ldap01"].ID != "id1" {
		t.Fatal("ldap02 heard that the lease is over, and the test is for when it doesn't")
	}
	n.got("ldap02")
	n.done("ldap02")
	n.got("ldap01")
}

// The same, and it is the machine whose message was lost that asks next.
func TestLostOverAsksAgain(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.drop = func(m Message) bool { return true }
	n.done("ldap01")
	n.drop = nil
	n.got("ldap01")
}

func TestNobodyAnswers(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.drop = func(m Message) bool { return m.From == "ldap03" }
	if o := n.wants("ldap01"); o.Got || o.Refused != "" {
		t.Fatalf("got %+v", o)
	}
	m := n.machines["ldap01"]
	if s := m.Silent(); !slices.Equal(s, []string{"ldap03"}) {
		t.Errorf("silent: %v", s)
	}
	n.drop = nil
	if o := n.pass(Out{Send: m.Asks()}); !o.Got {
		t.Errorf("asked again, and got %+v", o)
	}
}

// Two that ask at once don't keep each other waiting: the first in members goes on.
func TestBothAsk(t *testing.T) {
	for _, late := range []bool{false, true} {
		n := newNet(t, "ldap01", "ldap02")
		one, two := n.machines["ldap01"], n.machines["ldap02"]
		a := one.Want("a", runner.RunID{Job: "patch", Number: 1}, "kabs", time.Time{})
		b := two.Want("b", runner.RunID{Job: "patch", Number: 7}, "kabs", time.Time{})
		if late {
			a, b = b, a
		}
		n.pass(a)
		if o := n.pass(b); !late && (o.Got || !strings.Contains(o.Refused, "comes first")) {
			t.Fatalf("ldap02 got %+v", o)
		}
		if one.State.Held || two.State.Held {
			t.Fatal("one has it while the other asks")
		}
		n.done("ldap02")
		if o := n.pass(Out{Send: one.Asks()}); !o.Got {
			t.Errorf("ldap01 asked again, and got %+v", o)
		}
	}
}

// A machine that was rebuilt while it had the lease has it again, and nobody else gets it until somebody has looked.
func TestForgotten(t *testing.T) {
	for _, first := range []string{"ldap01", "ldap02"} { // the one that asks first afterwards
		n := newNet(t, "ldap01", "ldap02")
		n.got("ldap01")
		m := n.machines["ldap01"]
		m.State, m.yes, m.BootID = State{}, nil, "another"
		n.pass(m.Start())
		o := n.wants(first)
		if o.Got || m.State.Mine == nil || !m.State.Held || m.State.Mine.ID != "id1" || m.State.Mine.Run.Title() != "patch #1" {
			t.Fatalf("%s asked, and got %+v; ldap01 has %+v", first, o, m.State.Mine)
		}
		if want := map[string]string{"ldap01": "this machine has forgotten that", "ldap02": "ldap01 has it since"}[first]; !strings.Contains(o.Refused, want) {
			t.Errorf("%s was refused with %q, want %q", first, o.Refused, want)
		}
		n.done("ldap02")
		n.done("ldap01") // somebody has looked
		n.got("ldap02")
	}
}

// One that is rebuilt when it has no lease needs nobody.
func TestRebuiltInPeace(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.done("ldap01")
	m := n.machines["ldap01"]
	m.State, m.yes, m.BootID = State{}, nil, "another"
	n.got("ldap02")
	n.done("ldap02")
	n.got("ldap01")
}

func TestStart(t *testing.T) {
	asking := func() *Machine {
		n := newNet(t, "ldap01", "ldap02")
		n.drop = func(Message) bool { return true }
		n.wants("ldap01")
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

func TestOtherBlock(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.machines["ldap02"].Group.Block = "another"
	n.refused("ldap01", "group block")
	if len(n.machines["ldap02"].State.Notes) > 0 {
		t.Error("ldap02 noted it all the same")
	}
	// A lease that was noted with the old block is still noted.
	n = newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.machines["ldap01"].Group.Block = "another"
	n.refused("ldap02", "group block")
}

func TestNotForThisMachine(t *testing.T) {
	m := &Machine{Me: "ldap01", Group: Group{Name: "ldap", Members: []string{"ldap01", "ldap02"}, Block: "block"}}
	ask := Message{Kind: Ask, Group: "ldap", Block: "block", From: "ldap02", To: "ldap01", Lease: Lease{ID: "x"}}
	for what, change := range map[string]func(*Message){
		"another group":          func(m *Message) { m.Group = "db" },
		"for another machine":    func(m *Message) { m.To = "ldap02" },
		"from itself":            func(m *Message) { m.From = "ldap01" },
		"from a machine outside": func(m *Message) { m.From = "web01" },
		"of no known kind":       func(m *Message) { m.Kind = "grant" },
	} {
		msg := ask
		change(&msg)
		if o := m.Take(msg); o.Changed || len(o.Send) > 0 {
			t.Errorf("%s: %+v", what, o)
		}
	}
	if o := m.Take(ask); len(o.Send) != 1 || o.Send[0].Kind != Yes {
		t.Errorf("and one that is for it: %+v", o)
	}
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
