package lease

import (
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// sealedNet is a group whose members seal and open each message, as the agents do, through a server that delivers all of them.
type sealedNet struct {
	t       *testing.T
	dir     string
	keys    map[string]*keys.Key
	members map[string]*Member
	queue   []Sealed
	to      []string
	errs    []error
}

type sender struct {
	n  *sealedNet
	me string
}

func (s sender) Down() string { return "" }
func (s sender) Send(m Message) {
	if x, err := Seal(m, s.n.keys[s.me]); err != nil {
		s.n.errs = append(s.n.errs, err)
	} else {
		s.n.queue, s.n.to = append(s.n.queue, x), append(s.n.to, m.To)
	}
}

// start is a machine's agent that starts, with that group and those keys of it.
func (n *sealedNet) start(me string, members []string, list ...*keys.Key) *Member {
	g := Group{Block: strings.Join(members, " "), Members: members, Keys: map[string]keys.Hash{me: n.keys[me].Hash()}}
	for _, k := range list {
		g.Keys[k.Name] = k.Hash()
	}
	m, err := Join(filepath.Join(n.dir, me), me, "1", g, sender{n, me}, slog.New(slog.DiscardHandler), func(Lease, string) error { return nil })
	if err != nil {
		n.t.Fatal(err)
	}
	n.members[me] = m
	return m
}

// pass delivers what was sent, and what comes of it. It gives why some of it was not taken.
func (n *sealedNet) pass() error {
	errs := n.errs
	n.errs = nil
	for len(n.queue) > 0 {
		s, to := n.queue[0], n.members[n.to[0]]
		n.queue, n.to = n.queue[1:], n.to[1:]
		if to == nil {
			continue
		}
		if m, err := to.Open(s); err != nil {
			errs = append(errs, err)
		} else {
			to.Receive(m)
		}
	}
	return errors.Join(append(errs, n.errs...)...)
}

func TestKeys(t *testing.T) {
	const a, b, c = "app01.example.com", "app02.example.com", "app03.example.com"
	n := &sealedNet{t: t, dir: t.TempDir(), keys: map[string]*keys.Key{}, members: map[string]*Member{}}
	for _, name := range []string{a, b, c} {
		n.keys[name] = newKey(t, name)
	}
	ka, kb, kc := n.keys[a], n.keys[b], n.keys[c]
	all := []string{a, b, c}
	for _, name := range all {
		n.start(name, all, ka, kb, kc)
	}
	want := func(who string, held bool, refused string) {
		t.Helper()
		if err := n.members[who].Want(runner.RunID{Job: "patch", Number: 1}, "root"); err != nil {
			t.Fatal(err)
		}
		n.members[who].Connected()
		err := n.pass()
		if held != n.members[who].View().Held || (err == nil) != (refused == "") || err != nil && !strings.Contains(err.Error(), refused) {
			t.Fatalf("%s has it: %v; %v", who, n.members[who].View().Held, err)
		}
	}
	over := func(who string) error {
		t.Helper()
		if err := n.members[who].Over(func(Lease) bool { return true }); err != nil {
			t.Fatal(err)
		}
		return n.pass()
	}

	want(c, true, "")
	if v := n.members[a].View(); v.Keys[c] != kc.Hash() || len(v.Keys) != 1 {
		t.Errorf("app01 noted the keys %v", v.Keys)
	}
	// It leaves the group in its run. The others have its line no more, and hear by the key that they noted that its lease is over.
	pair := all[:2]
	n.start(a, pair, ka, kb)
	n.start(b, pair, ka, kb)
	if err := over(c); err != nil {
		t.Fatal(err)
	}
	if v := n.members[a].View(); len(v.Notes)+len(v.Keys) != 0 {
		t.Errorf("app01 still has %v, %v", v.Notes, v.Keys)
	}
	want(a, true, "")
	if err := over(a); err != nil {
		t.Fatal(err)
	}

	// If that message is lost, they ask it, by that key too.
	for _, name := range all {
		n.start(name, all, ka, kb, kc)
	}
	want(c, true, "")
	n.start(a, pair, ka, kb)
	n.start(b, pair, ka, kb)
	if n.members[c].Over(func(Lease) bool { return true }); len(n.queue) != 2 {
		t.Fatalf("%d messages", len(n.queue))
	}
	n.queue, n.to = nil, nil
	n.members[a].Connected()
	if err := n.pass(); err != nil || len(n.members[a].View().Notes) != 0 {
		t.Errorf("app01 asked, and has %v; %v", n.members[a].View().Notes, err)
	}
	n.members[b].Connected()
	if err := n.pass(); err != nil {
		t.Fatal(err)
	}

	// It is rebuilt while it has the lease, and has its files back but for the key: it asks with the new one, once the others have that.
	for _, name := range all {
		n.start(name, all, ka, kb, kc)
	}
	want(c, true, "")
	n.keys[c] = newKey(t, c)
	n.start(c, all, ka, kb)
	n.members[c].Keep(runner.RunID{Job: "patch", Number: 1}, "root", n.members[c].View().Mine.Since)
	if err := over(c); err == nil || !strings.Contains(err.Error(), "is signed with another key") || len(n.members[a].View().Notes) != 1 {
		t.Errorf("app01 believed a key that nobody gave it: %v", err)
	}
	n.start(a, all, ka, kb, n.keys[c])
	n.start(b, all, ka, kb, n.keys[c])
	n.members[a].Connected()
	n.members[b].Connected()
	if err := n.pass(); err != nil || len(n.members[a].View().Notes)+len(n.members[b].View().Notes) != 0 {
		t.Errorf("with the new line they still have %v; %v", n.members[a].View().Notes, err)
	}

	// One without a key gets no message, and nobody believes one that names it.
	n.start(a, all, ka, kb)
	want(a, false, "app03.example.com has no key")
}

// A member that asks again for the same lease with another key was put back from a backup and got a new one: that one ends the lease then.
func TestNewKeyForTheSameLease(t *testing.T) {
	m := &Machine{Me: "a", BootID: "1", Group: Group{Members: []string{"a", "b"}, Block: "b"}}
	ask := Message{Kind: Ask, Block: "b", From: "b", To: "a", Key: keys.Hash{1}, Lease: Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}}}
	for _, c := range []struct {
		key     keys.Hash
		changed bool
	}{{keys.Hash{1}, true}, {keys.Hash{1}, false}, {keys.Hash{2}, true}, {keys.Hash{2}, false}} {
		ask.Key = c.key
		if o := m.Take(ask); o.Changed != c.changed || len(o.Send) != 1 || o.Send[0].Kind != Yes || m.State.Keys["b"] != c.key {
			t.Errorf("%v: %+v, and noted %v", c.key, o, m.State.Keys)
		}
	}
	// Nothing goes to a member that has no key in the list, also not to the one that it had. Only who has left the group is known by that.
	if key := m.message(Yes, "b", ask.Lease).ToKey; key != (keys.Hash{}) {
		t.Errorf("a message to a member without a key is for %s", key.Short())
	}
	m.Group.Members = []string{"a"}
	if key := m.message(Yes, "b", ask.Lease).ToKey; key != (keys.Hash{2}) {
		t.Errorf("a message to one that has left the group is for %s", key.Short())
	}
}
