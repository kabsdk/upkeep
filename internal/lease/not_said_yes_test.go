package lease

import (
	"slices"
	"strings"
	"testing"
)

// starts is the machine with another process of the agent, as after a new config, and gives what its Start came to.
func (n *net) starts(who string) (*Machine, Out) {
	m := restarted(n.machines[who])
	n.machines[who] = m
	return m, m.Start()
}

// to says whom the Asks in out are for.
func to(out Out) []string {
	var all []string
	for _, msg := range out.Send {
		if msg.Kind == Ask {
			all = append(all, msg.To)
		}
	}
	return all
}

// A machine has the lease when its group gets a member that has the lease of the group that it was in. Neither is sure of
// its own after that. What the member that was there said still counts, and the lease keeps its ID. When the lease of the
// one is over, the other is sure of its own again.
func TestStartWithAMemberThatHasNotSaidYes(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02")
	n.config("other", "ldap03", "ldap04")
	n.got("ldap01")
	n.got("ldap03")
	id := n.machines["ldap01"].State.Mine.ID
	n.config("new", "ldap01", "ldap02", "ldap03")
	n.starts("ldap02")

	one, out := n.starts("ldap01")
	if s := one.State; !out.Changed || out.Got || out.Forgot != nil || s.Held || !s.Again || s.Mine.ID != id || len(s.Instead) > 0 ||
		!slices.Equal(s.Yes, []string{"ldap02"}) || !slices.Equal(to(out), []string{"ldap03"}) {
		t.Fatalf("the one that was there: %+v, %+v", out, s)
	}
	three, out := n.starts("ldap03")
	if s := three.State; !out.Changed || s.Held || !s.Again || len(s.Yes) > 0 || !slices.Equal(to(out), []string{"ldap01", "ldap02"}) {
		t.Fatalf("the one that came: %+v, %+v", out, s)
	}
	if o := n.asks("ldap01"); o.Got || !strings.Contains(o.Refused, "ldap03 has it "+since) || one.State.Held {
		t.Errorf("the one that was there asks the one that came: %+v", o)
	}
	if o := n.asks("ldap03"); o.Got || !strings.Contains(o.Refused, "ldap01 has it "+since) || three.State.Held {
		t.Errorf("the one that came asks the one that was there: %+v", o)
	}
	// Another process of the agent knows as much.
	one, out = n.starts("ldap01")
	if out.Changed || one.State.Held || !slices.Equal(to(out), []string{"ldap03"}) {
		t.Errorf("after another start: %+v, %+v", out, one.State)
	}
	n.done("ldap03")
	if o := n.asks("ldap01"); !o.Got || !one.State.Held || one.State.Again || one.State.Mine.ID != id ||
		!slices.Equal(one.State.Yes, []string{"ldap02", "ldap03"}) {
		t.Errorf("when the other lease is over: %+v, %+v", o, one.State)
	}
	if _, out := n.starts("ldap01"); out.Changed || len(out.Send) > 0 || !n.machines["ldap01"].State.Held {
		t.Errorf("a start with the same members: %+v", out)
	}
}

// A member that was taken out and is put back has not said yes: it may have let go of its note meanwhile. One that was
// alone when it got the lease, or whose file does not say who said yes, asks everybody. The lease keeps its ID, so a member
// that has noted it says yes at once.
func TestStartAsksWhoeverHasNotSaidYes(t *testing.T) {
	n := newNet(t, "ldap01", "ldap02", "ldap03")
	n.got("ldap01")
	id := n.machines["ldap01"].State.Mine.ID
	again := func(what string, asks ...string) {
		t.Helper()
		one, out := n.starts("ldap01")
		if s := one.State; !out.Changed || s.Held || !s.Again || s.Mine.ID != id || !slices.Equal(to(out), asks) {
			t.Fatalf("%s: %+v, %+v", what, out, s)
		}
		if o := n.asks("ldap01"); !o.Got || !one.State.Held || one.State.Mine.ID != id || len(one.State.Yes) != len(one.others()) {
			t.Fatalf("%s, and they answer: %+v, %+v", what, o, one.State)
		}
	}

	n.machines["ldap01"].Group = Group{Members: []string{"ldap01", "ldap02"}, Block: "block"}
	if one, out := n.starts("ldap01"); !out.Changed || !one.State.Held || !slices.Equal(one.State.Yes, []string{"ldap02"}) {
		t.Fatalf("without the third: %+v, %+v", out, one.State)
	}
	n.config("block", "ldap01", "ldap02", "ldap03")
	again("the third is back", "ldap03")

	n.machines["ldap01"].Group = Group{Members: []string{"ldap01"}, Block: "alone"}
	if one, out := n.starts("ldap01"); !out.Changed || !one.State.Held || len(one.State.Yes) > 0 {
		t.Fatalf("alone: %+v, %+v", out, one.State)
	}
	n.config("block", "ldap01", "ldap02", "ldap03")
	again("in the group again", "ldap02", "ldap03")

	n.machines["ldap01"].State.Yes = nil // as an agent wrote it that did not write that down
	again("nothing says who said yes", "ldap02", "ldap03")

	// After a boot nothing that was said counts, as before.
	one := restarted(n.machines["ldap01"])
	one.BootID += "+"
	if out := one.Start(); !out.Changed || one.State.Held || !one.State.Again || one.State.Mine.ID == id || one.State.Yes != nil ||
		!slices.Equal(one.State.Instead, []string{id}) {
		t.Errorf("after a boot: %+v, %+v", out, one.State)
	}
}
