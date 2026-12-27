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

// since is that moment as the messages tell it, with this machine's zone, whichever it is.
var since = "since " + night.Format(time.DateTime+" MST")

// net is a group whose messages arrive in order, but for those that a test drops.
type net struct {
	t        *testing.T
	machines map[string]*Machine
	drop     func(Message) bool
	asked    int
	ids      int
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
			n.machines[m] = &Machine{Me: m, BootID: "boot", NewID: func() string { n.ids++; return fmt.Sprint("id", n.ids) }}
		}
		n.machines[m].Group = Group{Members: members, Block: block}
	}
}

// rebuilt is a machine that has lost its files.
func (n *net) rebuilt(who string) *Machine {
	n.machines[who].State = State{}
	n.boots(who)
	return n.machines[who]
}

// boots is the machine after a boot, and gives what came of it.
func (n *net) boots(who string) Out {
	m := restarted(n.machines[who])
	m.BootID += "+"
	n.machines[who] = m
	out := m.Start()
	if o := n.pass(out.Send); out.Forgot == nil {
		return o
	}
	return out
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
		if o.Got || o.Refused != "" || o.Forgot != nil {
			got = o
		}
	}
	return got
}

// wants has a machine ask for a while, or until it hears that it has the lease, or cannot have it.
func (n *net) wants(who string) Out {
	n.asked++
	m := n.machines[who]
	m.Want(runner.RunID{Job: "patch", Number: uint64(n.asked)}, "kabs", night)
	return n.asks(who)
}

func (n *net) asks(who string) Out {
	for range 5 {
		if o := n.pass(n.machines[who].Asks()); o.Got || o.Refused != "" || o.Forgot != nil {
			return o
		}
	}
	return Out{Refused: n.machines[who].Waits()}
}

// restarted is the machine with another process of the agent, before its Start.
func restarted(m *Machine) *Machine {
	return &Machine{Me: m.Me, BootID: m.BootID, Group: m.Group, State: m.State, NewID: m.NewID}
}

func (n *net) got(who string) {
	n.t.Helper()
	if o := n.wants(who); !o.Got || !n.machines[who].State.Held {
		n.t.Fatalf("%s did not get the lease: %+v", who, o)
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
	n.refused("ldap02", "ldap01 has it "+since+", for patch #1, asked for by kabs")
	n.done("ldap01")
	n.got("ldap02")
	n.done("ldap02")
	for name, m := range n.machines {
		if len(m.State.Notes) > 0 {
			t.Errorf("%s still has notes: %v", name, m.State.Notes)
		}
	}
	n.machines["ldap03"].Want(runner.RunID{Job: JobByHand, Number: 3}, "kabs as root", night)
	n.asks("ldap03")
	n.refused("ldap01", "ldap03 has it "+since+", to work on it by hand, asked for by kabs as root")
}

// A machine in no group is the only member of its own, and asks nobody.
func TestAlone(t *testing.T) {
	n := newNet(t, "storage01")
	one := n.machines["storage01"]
	if o := one.Want(runner.RunID{Job: "patch", Number: 1}, "kabs", night); !o.Got || !o.Changed || !one.State.Held {
		t.Errorf("%+v, %+v", o, one.State)
	}
	one.BootID = "another"
	if o := one.Start(); !o.Got || o.Forgot != nil || !one.State.Held || len(one.State.Instead) != 1 || len(one.State.Past) > 0 { // until it is over
		t.Errorf("after a boot: %+v, %+v", o, one.State)
	}
	one.Done()
	if one.State.Mine != nil || len(one.State.Past) != 2 {
		t.Errorf("when it is over: %+v", one.State)
	}
}

// Nothing has to arrive for a lease to be over, so the group never waits for a message that was lost.
func TestLostOver(t *testing.T) {
	for _, next := range []string{"ldap01", "ldap02", "ldap03"} {
		n := newNet(t, "ldap01", "ldap02", "ldap03")
		n.got("ldap01")
		n.lost(func() { n.done("ldap01") })
		if len(n.machines["ldap02"].State.Notes) != 1 {
			t.Fatal("ldap02 heard that the lease is over, and the test is for when it does not")
		}
		n.got(next)
	}
	// And without another lease: the members ask now and then.
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	two := n.machines["ldap02"]
	n.pass(two.Opens())
	if len(two.State.Notes) != 1 {
		t.Error("ldap02 took a lease for over that is not")
	}
	n.lost(func() { n.done("ldap01") })
	n.pass(two.Opens())
	if len(two.State.Notes) != 0 || len(two.Opens()) != 0 {
		t.Errorf("ldap02 still has %v", two.State.Notes)
	}
}

// One that does not answer while it has the lease may be down in the middle of its run: the others say so, as somebody may
// think of taking it out of the group.
func TestHolderSilent(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.drop = func(m Message) bool { return m.From == "ldap01" }
	if o := n.wants("ldap02"); o.Got || o.Refused != "ldap01 did not answer; this machine noted that ldap01 has the lease "+since+
		", for patch #1, asked for by kabs, and has not heard that it is over" {
		t.Errorf("got %+v", o)
	}
	n.done("ldap02")
	n.drop = nil
	n.done("ldap01")
	n.pass(n.machines["ldap02"].Opens())
	if o := n.wants("ldap02"); !o.Got {
		t.Errorf("after the lease was over: %+v", o)
	}
}

func TestNobodyAnswers(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.drop = func(m Message) bool { return m.From != "ldap01" }
	n.refused("ldap01", "ldap02 and ldap03 did not answer")
	n.drop = func(m Message) bool { return m.From == "ldap03" }
	if o := n.wants("ldap01"); o.Got || o.Refused != "ldap03 did not answer" {
		t.Errorf("got %+v", o)
	}
	n.drop = nil
	if o := n.asks("ldap01"); !o.Got {
		t.Errorf("asked again, and got %+v", o)
	}
}

// Two that ask at once do not keep each other waiting: the first in members goes on.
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

// A machine that was rebuilt while it had the lease hears of it, asks for it again, and nobody else gets it until somebody
// has looked.
func TestForgotten(t *testing.T) {
	for name, hears := range map[string]func(*net) Out{
		"as soon as it is back":            func(n *net) Out { return n.pass(n.machines["ldap02"].Opens()) },
		"when it asks":                     func(n *net) Out { return n.wants("ldap01") },
		"when another asks":                func(n *net) Out { return n.wants("ldap02") },
		"when one asks that was not there": func(n *net) Out { n.config("new", "ldap01", "ldap02", "ldap03"); return n.wants("ldap03") },
	} {
		n := newNet(t, "ldap01", "ldap02")
		n.got("ldap01")
		one := n.rebuilt("ldap01")
		hears(n)
		for who, m := range n.machines {
			if who != "ldap01" && m.State.Held {
				t.Fatalf("%s: %s got the lease", name, who)
			}
		}
		if l := one.State.Mine; l == nil || !one.State.Held && !slices.Contains(one.State.Instead, "id1") || l.ID == "id1" || l.Run.Title() != "patch #1" {
			t.Fatalf("%s: ldap01 has %+v", name, one.State)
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
	if o := n.wants("ldap03"); o.Got || o.Refused != "ldap02 has not heard whether the lease that ldap01 got for patch #1 is over" {
		t.Errorf("ldap03 got %+v", o)
	}
	n.done("ldap03")
	if o := n.wants("ldap02"); o.Got || !strings.Contains(o.Refused, "ldap01 did not say whether its lease for patch #1 is over") {
		t.Errorf("ldap02 got %+v", o)
	}
}

// A machine that is rebuilt while it asks hears of each of its leases once, and not after every resume.
func TestForgottenOnce(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.drop = func(m Message) bool { return m.To == "ldap03" }
	n.wants("ldap01") // ldap02 has noted id1
	n.drop = func(m Message) bool { return m.To == "ldap02" }
	n.rebuilt("ldap01")
	n.wants("ldap01") // ldap03 has noted id2
	n.drop = nil
	var forgot []string
	one := n.machines["ldap01"]
	queue := append(one.Asks(), n.machines["ldap02"].Opens()...)
	for len(queue) > 0 {
		o := n.machines[queue[0].To].Take(queue[0])
		if queue = append(queue[1:], o.Send...); o.Forgot != nil {
			forgot = append(forgot, one.State.Mine.Run.Title())
		}
	}
	if !slices.Equal(forgot, []string{"patch #1"}) || !one.State.Held {
		t.Fatalf("it has forgotten %v; %+v", forgot, one.State)
	}
	n.done("ldap01") // somebody has looked
	n.got("ldap01")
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

// A member that is gone for good is taken out of the group. What others noted about it does not count any more.
// A member that is taken out of the group while it has the lease still counts for those that said yes to it: it may be
// down in the middle of its run. It is over when it says so, or when root on each of them says that it is gone for good
// (decision 43).
func TestGone(t *testing.T) {
	const a, b, c, d = "ldap01.infra.example.com", "ldap02.infra.example.com", "ldap03.infra.example.com", "ldap04.infra.example.com"
	noted := "this machine said yes to the lease of " + c + " " + since + ", for patch #1, asked for by kabs, and has not heard that " +
		"it is over, and " + c + " is not in the group's members any more"
	held := func(o string) string {
		return o + " has not heard whether the lease that " + c + " got for patch #1 is over"
	}
	start := func() *net {
		n := newNet(t, a, b, c)
		n.got(c)
		n.drop = func(m Message) bool { return m.To == c || m.From == c } // it is down
		n.config("new", a, b)
		return n
	}

	n := start()
	if o := n.wants(a); o.Got || !strings.Contains(o.Refused, held(b)) || !strings.Contains(o.Refused, noted) {
		t.Fatalf("got %+v", o)
	}
	n.done(a)
	// A machine that comes in for it hears why from the others, though it never knew the one that has the lease.
	n.config("new", a, b, d)
	n.refused(d, held(a))

	// Put back in the group, it is a member like any other: its lease is over when it says so.
	n = start()
	n.config("block", a, b, c)
	n.drop = nil
	n.done(c)
	n.got(a)

	// It was down when it was taken out, so it still has the others among its members. When it is healthy again, it says
	// that its lease is over, and they go on.
	n = start()
	n.drop = nil
	n.done(c)
	if len(n.machines[a].State.Notes)+len(n.machines[b].State.Notes) > 0 {
		t.Fatalf("still noted: %v, %v", n.machines[a].State.Notes, n.machines[b].State.Notes)
	}
	n.got(a)

	// If that is lost, they ask it again, as they ask a member.
	n = start()
	n.drop = nil
	n.lost(func() { n.done(c) })
	if len(n.machines[a].State.Notes)+len(n.machines[b].State.Notes) != 2 {
		t.Fatalf("heard it all the same: %v, %v", n.machines[a].State.Notes, n.machines[b].State.Notes)
	}
	n.got(a)

	// Only the end of the lease that was noted counts.
	n = start()
	n.drop = nil
	l := n.machines[a].State.Notes[c]
	l.ID = "id99"
	if o := n.machines[a].Take(n.machines[c].message(Over, a, l)); o.Changed || len(n.machines[a].State.Notes) != 1 {
		t.Fatalf("took the end of another lease: %+v, %v", o, n.machines[a].State.Notes)
	}

	// It was in no group for a while in its run, and booted then: it had the lease again, alone. Put back in the group, it
	// asks for it again. The lease that was noted is not over until its run is, though it is not the one that it has now.
	n = start()
	n.drop = nil
	n.machines[c].Group = Group{Members: []string{c}}
	if o := n.boots(c); !n.machines[c].State.Held {
		t.Fatalf("alone after the boot: %+v", o)
	}
	n.machines[c].Group = Group{Members: []string{a, b, c}, Block: "block"}
	n.pass(n.machines[c].Start().Send)
	n.pass(append(n.machines[a].Opens(), n.machines[b].Opens()...))
	n.refused(a, noted)
	n.done(c)
	n.got(a)

	// Or root on each of the others says that it is gone for good: each one's own note holds it back.
	n = start()
	if o := n.machines[a].Forget(d); o.Changed {
		t.Errorf("forgot a lease that it had not noted: %+v", o)
	}
	if o := n.machines[b].Forget(c); !o.Changed || len(n.machines[b].State.Notes) != 0 {
		t.Fatalf("did not forget: %+v, %v", o, n.machines[b].State.Notes)
	}
	if o := n.wants(a); o.Got || o.Refused != noted {
		t.Fatalf("got %+v", o)
	}
	n.done(a)
	n.machines[a].Forget(c)
	n.got(a)
}

func TestStart(t *testing.T) {
	asking := func() *Machine {
		n := newNet(t, "ldap01", "ldap02")
		n.lost(func() { n.wants("ldap01") })
		return n.machines["ldap01"]
	}
	m := asking()
	if o := m.Start(); !o.Changed || o.Forgot != nil || m.State.Mine != nil || !slices.Equal(m.State.Past, []string{"id1"}) {
		t.Errorf("after a restart of the agent: %+v, %+v", o, m.State)
	}
	// It may be a backup of the machine from that moment, and it may have had the lease later on.
	m = asking()
	for i, forgot := range []bool{true, false} {
		m.BootID = fmt.Sprint(i)
		if o := m.Start(); !o.Changed || o.Forgot != nil != forgot || m.State.Held || !m.State.Again || len(m.State.Instead) != i+1 {
			t.Errorf("after boot %d: %+v, %+v", i+1, o, m.State)
		}
	}
	if o := m.Start(); o.Changed || o.Forgot != nil || len(o.Send) != 1 || !m.State.Again {
		t.Errorf("after a restart of the agent since: %+v, %+v", o, m.State)
	}
}

// A machine that has booted asks for its lease again. Until it has it, and whatever happens, no other gets it.
func TestAgain(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap02")
	backup := n.machines["ldap02"].State.clone()
	if o := n.boots("ldap02"); !o.Got || !n.machines["ldap02"].State.Held {
		t.Fatalf("after a boot: %+v", o)
	}
	n.lost(func() { n.boots("ldap02") })
	n.lost(func() { n.boots("ldap02") })
	two := restarted(n.machines["ldap02"]) // while it asks
	n.machines["ldap02"] = two
	n.lost(func() { n.pass(two.Start().Send) })
	old := *two.State.Mine
	old.ID = backup.Mine.ID
	if o := two.Take(Message{Kind: Yes, Block: "block", From: "ldap01", To: "ldap02", Lease: old}); o.Changed || two.State.Held {
		t.Errorf("a yes from before the boots: %+v", o)
	}
	// The others say no to each other all the while, and whoever wants the lease itself does not keep it from this machine.
	if o := n.wants("ldap01"); o.Got || !strings.Contains(o.Refused, "ldap02 has it "+since+", for patch #1") {
		t.Errorf("ldap01 got %+v", o)
	}
	if o := n.asks("ldap02"); o.Got || o.Refused != "ldap01 did not answer" && o.Refused != "" {
		t.Errorf("while ldap01 asks too, ldap02 got %+v", o)
	}
	if !two.State.Again || len(n.machines["ldap01"].State.Notes) != 1 {
		t.Errorf("ldap02 has %+v, ldap01 noted %+v", two.State, n.machines["ldap01"].State.Notes)
	}
	n.done("ldap01")
	if o := n.asks("ldap02"); !o.Got || two.State.Again || len(two.State.Instead) == 0 || len(two.State.Past) > 0 { // until it is over
		t.Errorf("ldap02 asked again, and got %+v, %+v", o, two.State)
	}
	n.done("ldap02")
	if l := n.machines["ldap01"].State.Notes; len(l) > 0 {
		t.Errorf("ldap01 still has %+v", l)
	}

	// This time it was restored, while another has the lease.
	n.got("ldap01")
	two.State = backup
	if o := n.boots("ldap02"); o.Got || !strings.Contains(o.Refused, "ldap01 has it since") {
		t.Errorf("the restored ldap02 got %+v", o)
	}
	n.done("ldap01")
	n.refused("ldap01", "ldap02 has it since") // until somebody has looked at ldap02
	n.done("ldap02")
	n.got("ldap01")
}

// What the others said before does not count once the machine asks them anew.
func TestAnew(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	m := n.machines["ldap02"]
	if o := m.Anew(); len(o.Send) > 0 || m.State.Mine != nil {
		t.Errorf("without a lease: %+v, %+v", o, m.State)
	}
	n.got("ldap02")
	was := m.State.Mine.ID
	o := m.Anew()
	if m.State.Held || m.State.Mine.ID == was || len(o.Send) == 0 {
		t.Errorf("%+v, %+v", o, m.State)
	}
	if n.pass(o.Send); !m.State.Held {
		t.Errorf("after the others have said yes: %+v", m.State)
	}
}

// The lease from before the boot is not over because the machine asks for it again: if it loses its files then, a member
// that has noted the old one is the only one to know.
func TestAgainAndForgotten(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap02")
	n.lost(func() { n.boots("ldap02") })
	n.pass(n.machines["ldap01"].Opens())
	if l := n.machines["ldap01"].State.Notes["ldap02"]; l.ID != "id1" {
		t.Fatalf("ldap01 has noted %+v", l)
	}
	n.rebuilt("ldap02")
	if o := n.wants("ldap01"); o.Got {
		t.Error("ldap01 got the lease, and nobody has looked at ldap02")
	}
	if !n.machines["ldap02"].State.Again {
		t.Errorf("ldap02 has %+v", n.machines["ldap02"].State)
	}
}

// A lease by hand, or one that a machine only knows of from others, is no surer after a boot than any other.
func TestNothingIsSureAfterABoot(t *testing.T) {
	for name, gets := range map[string]func(*net){
		"by hand": func(n *net) {
			n.machines["ldap02"].Want(runner.RunID{Job: JobByHand, Number: 1}, "root", night)
			n.asks("ldap02")
		},
		"forgotten": func(n *net) { n.got("ldap02"); n.rebuilt("ldap02"); n.pass(n.machines["ldap01"].Opens()) },
	} {
		n := newNet(t, "ldap01", "ldap02")
		gets(n)
		two := n.machines["ldap02"]
		backup := two.State.clone()
		if !two.State.Held {
			t.Fatalf("%s: ldap02 has %+v", name, two.State)
		}
		n.done("ldap02")
		n.got("ldap01")
		two.State = backup
		if o := n.boots("ldap02"); o.Got || o.Refused == "" || n.machines["ldap02"].State.Held {
			t.Errorf("%s: after a restore, ldap02 got %+v", name, o)
		}
	}
}

func TestOtherBlock(t *testing.T) {
	for name, other := range map[string]Group{
		"another check":      {Members: []string{"ldap01", "ldap02"}, Block: "another"},
		"not a member of it": {Members: []string{"ldap02", "ldap03"}, Block: "another"},
	} {
		n := newNet(t, "ldap01", "ldap02")
		n.machines["ldap02"].Group = other
		n.refused("ldap01", "the group block in the config of ldap02, or the key of a member in its list of machines, is not the same as here. `upkeep-agent check-config` shows")
		if len(n.machines["ldap02"].State.Notes) > 0 {
			t.Errorf("%s: ldap02 noted it all the same", name)
		}
	}
	// After a boot it may have the lease still: the other block does not say that anybody else has it.
	again := newNet(t, "ldap01", "ldap02")
	again.got("ldap01")
	again.machines["ldap02"].Group.Block = "another"
	again.boots("ldap01")
	if one := again.machines["ldap01"]; !strings.Contains(one.Waits(), "group block") || one.Third() != "" {
		t.Errorf("it waits for %q, and a third one: %q", one.Waits(), one.Third())
	}
	// A lease that was noted with the old block is still noted, and a machine hears of it also with another.
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.machines["ldap02"].Group.Block = "another"
	n.refused("ldap02", "group block")
	one := n.rebuilt("ldap01")
	n.pass(n.machines["ldap02"].Opens())
	if !one.State.Again {
		t.Error("ldap01 did not hear of its lease")
	}
}

func TestNotForThisMachine(t *testing.T) {
	fresh := func() *Machine {
		return &Machine{Me: "ldap01", Group: Group{Members: []string{"ldap01", "ldap02"}, Block: "block"}, NewID: func() string { return "x" }}
	}
	lease := Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}, By: "kabs"}
	ask := Message{Kind: Ask, Block: "block", From: "ldap02", To: "ldap01", Lease: lease}
	for what, change := range map[string]func(*Message){
		"for another machine":                  func(m *Message) { m.To = "ldap02" },
		"from itself":                          func(m *Message) { m.From = "ldap01" },
		"of no known kind":                     func(m *Message) { m.Kind = "grant" },
		"without an ID":                        func(m *Message) { m.Lease.ID = "" },
		"with a long ID":                       func(m *Message) { m.Lease.ID = strings.Repeat("a", 65) },
		"for a job with no name":               func(m *Message) { m.Lease.Run.Job = "" },
		"by a terminal's escape":               func(m *Message) { m.Lease.By = "kabs\x1b[2J" },
		"by somebody with a line of their own": func(m *Message) { m.Lease.By = "kabs\nok" },
		"by what is not text":                  func(m *Message) { m.Lease.By = "kabs\x9b2J" },
		"a lease from a machine outside":       func(m *Message) { m.Kind, m.From = Open, "web01" },
		"for a run numbered 0":                 func(m *Message) { m.Lease.Run.Number = 0 },
		"for a run past the highest number":    func(m *Message) { m.Lease.Run.Number = runner.MaxNumber + 1 },
		"for a run whose number would wrap":    func(m *Message) { m.Kind, m.Lease.Run.Number = Open, 1<<64-1 },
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
		asking.Want(lease.Run, "kabs", night)
		no.Kind, no.Block, no.From, no.To, no.Lease = No, "block", "ldap02", "ldap01", lease
		if o := asking.Take(no); o.Refused != "" || asking.Waits() != "ldap02 did not answer" {
			t.Errorf("%s: %+v, %s", what, o, asking.Waits())
		}
	}
	// One that is not a member, or has another config, hears no.
	m, msg := fresh(), ask
	msg.From = "web01"
	if o := m.Take(msg); o.Changed || len(o.Send) != 1 || o.Send[0].Kind != No {
		t.Errorf("from a machine outside: %+v", o)
	}
	if o := m.Take(ask); len(o.Send) != 1 || o.Send[0].Kind != Yes {
		t.Errorf("and one that is for it: %+v", o)
	}
}

// Only what is on the disk counts. If it cannot be written, nothing has happened, and the next time is not taken for a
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
				return m.Want(runner.RunID{Job: "patch", Number: 1}, "kabs", time.Time{})
			}).Send)
			pass(m.Asks())
			if i == 1 && who == "a" {
				m.BootID = "another"
				pass(check(m, "Start", m.Start).Send)
			}
			if !m.State.Held {
				t.Fatalf("%s did not get it: %s", who, m.Waits())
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
	ids := -1
	m := &Machine{Me: "a", Group: Group{Members: []string{"a", "b"}}, NewID: func() string { ids++; return fmt.Sprint(ids) }}
	for range maxPast + 10 {
		m.Want(runner.RunID{Job: "patch", Number: 1}, "kabs", time.Time{})
		m.Done()
	}
	if len(m.State.Past) != maxPast || m.State.Past[maxPast-1] != fmt.Sprint(maxPast+9) {
		t.Errorf("%d, the last is %s", len(m.State.Past), m.State.Past[len(m.State.Past)-1])
	}
}

// What a machine remembers of its leases from before each boot has an end, and so has what it takes from another one. If a
// member has noted one that is too old, the machine hears of it again.
func TestInsteadIsShort(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.got("ldap01")
	n.lost(func() {
		for range maxInstead + 10 {
			n.boots("ldap01")
		}
	})
	one, two := n.machines["ldap01"], n.machines["ldap02"]
	if got := one.State.Instead; len(got) != maxInstead || slices.Contains(got, "id1") || two.State.Notes["ldap01"].ID != "id1" {
		t.Fatalf("%d: %v", len(got), got)
	}
	n.pass(two.Opens())
	if n.pass(one.Asks()); !one.State.Held {
		t.Errorf("it does not get its lease again: %s", one.Waits())
	}
	n.done("ldap01")
	n.got("ldap02")
	n.done("ldap02")

	ask := Message{Kind: Ask, Block: one.Group.Block, From: "ldap01", To: "ldap02", Lease: Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}}}
	for what, instead := range map[string][]string{"too many": slices.Repeat([]string{"a"}, maxInstead+1), "no ID": {"A\x1b"}} {
		ask.Instead = instead
		if o := two.Take(ask); o.Changed || len(o.Send) > 0 {
			t.Errorf("%s: %+v", what, o)
		}
	}
	if ask.Instead = slices.Repeat([]string{"a"}, maxInstead); !two.Take(ask).Changed {
		t.Error("as many as there may be are refused")
	}
}
