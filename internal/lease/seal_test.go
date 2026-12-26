package lease

import (
	"crypto/mldsa"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Only the machine that a message says it is from can have made it, whatever the Upkeep server does with it, and only the machine that it
// is for takes it.
func TestSeal(t *testing.T) {
	one, two, three := newKey(t, "ldap01.example.com"), newKey(t, "ldap02.example.com"), newKey(t, "ldap03.example.com")
	stranger, rebuilt := newKey(t, "ldap02.example.com"), newKey(t, "ldap01.example.com")
	g := groupOf(one, two, three)
	l := Lease{ID: "abc", Run: runner.RunID{Job: "patch", Number: 7}, By: "kabs as root", Since: time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)}
	msg := Message{Kind: Yes, Block: "b", From: two.Name, To: one.Name, ToKey: one.Hash(), Lease: l}
	over := msg
	over.Kind = Over
	if _, err := Seal(Message{From: two.Name, To: one.Name}, two); err == nil {
		t.Error("a message for no key was sealed")
	}
	seal := func(k *keys.Key, m Message) Sealed {
		t.Helper()
		x, err := Seal(m, k)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	got, err := seal(two, msg).open(one.Name, g, nil)
	want := msg
	want.Key = two.Hash()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := Seal(Message{From: three.Name, To: one.Name, ToKey: one.Hash()}, two); err == nil {
		t.Error("ldap02 signed as ldap03")
	}
	if k, err := keys.New(keys.Server, two.Name); err != nil {
		t.Fatal(err)
	} else if _, err := Seal(msg, k); err == nil {
		t.Error("the Upkeep server on that machine signed as its agent")
	}

	// What a machine with that key may sign, though no agent would.
	signed := func(k *keys.Key, body string) Sealed {
		sig, err := k.Main.Sign(nil, []byte(body), &mldsa.Options{Context: signedAs})
		if err != nil {
			t.Fatal(err)
		}
		return Sealed{[]byte(body), k.Main.PublicKey().Bytes(), sig}
	}
	text := func(m Message) string {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	change := func(f func(*Sealed)) Sealed {
		s := seal(two, msg)
		f(&s)
		return s
	}
	with := func(f func(*Message)) Message {
		m := msg
		f(&m)
		return m
	}
	unsigned := func(s Sealed) Sealed {
		s.Sig = make([]byte, len(s.Sig))
		return s
	}
	small, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pair := groupOf(one, three) // which ldap02 has left
	noted := map[string]keys.Hash{two.Name: two.Hash()}
	out := groupOf(one, two, three) // which has none for ldap02
	delete(out.Keys, two.Name)
	keyless := groupOf(one, two, three)
	delete(keyless.Keys, one.Name)
	listed := groupOf(rebuilt, three) // and ldap02 is in the list, but in no group with it
	listed.Keys[two.Name] = two.Hash()
	for _, c := range []struct {
		name  string
		s     Sealed
		group Group
		noted map[string]keys.Hash
		want  string // or "" if it is taken
	}{
		{"another member's key", signed(three, text(msg)), g, nil, `says it is from "ldap02.example.com", and has the key ` + three.Hash().Short() + ", which is not that machine's"},
		{"a key that nobody has", signed(stranger, text(msg)), g, nil, "says it is from ldap02.example.com is signed with another key, " + stranger.Hash().Short() + ", than this machine has for it, " + two.Hash().Short()},
		{"a key that nobody has, and no signature", unsigned(signed(stranger, text(msg))), g, nil, "a key that this machine does not know"},
		{"a key that nobody has, on ldap02's message", change(func(s *Sealed) { s.Key = stranger.Main.PublicKey().Bytes() }), g, nil, "a key that this machine does not know"},
		{"a key that nobody has, for this machine before it was rebuilt", signed(stranger, text(msg)), groupOf(rebuilt, two, three), nil, "a key that this machine does not know"},
		{"a key that nobody has, for another machine", signed(stranger, text(with(func(m *Message) { m.To = three.Name }))), g, nil, "signed with a key that this machine does not know, " + stranger.Hash().Short()},
		{"a key that nobody has, in a name that no member has", signed(stranger, text(with(func(m *Message) { m.From = "ldap09.example.com" }))), g, nil, "a key that this machine does not know"},
		{"a key that nobody has, in this machine's name", signed(stranger, text(with(func(m *Message) { m.From = one.Name }))), g, nil, "a key that this machine does not know"},
		{"a key that nobody has, in the name of a member without one", signed(stranger, text(msg)), out, nil, "a key that this machine does not know"},
		{"a key that nobody has, and no message", signed(stranger, "{"), g, nil, "a key that this machine does not know"},
		{"a message of its own", signed(one, text(with(func(m *Message) { m.From = one.Name }))), g, nil, `says it is from "ldap01.example.com"`},
		{"another body", change(func(s *Sealed) { s.Body = []byte(strings.Replace(string(s.Body), `"yes"`, `"over"`, 1)) }), g, nil, "wrong signature"},
		{"another signature", change(func(s *Sealed) { s.Sig = seal(two, over).Sig }), g, nil, "wrong signature"},
		{"no signature", change(func(s *Sealed) { s.Sig = nil }), g, nil, "wrong signature"},
		{"no key", change(func(s *Sealed) { s.Key = nil }), g, nil, "without a key"},
		{"a smaller kind of key", change(func(s *Sealed) { s.Key = small.PublicKey().Bytes() }), g, nil, "without a key"},
		{"ldap03's key on ldap02's message", change(func(s *Sealed) { s.Key = three.Main.PublicKey().Bytes() }), g, nil, "wrong signature"},
		{"too long", change(func(s *Sealed) { s.Body = make([]byte, 1<<20) }), g, nil, "too long"},
		{"for another machine", seal(two, with(func(m *Message) { m.To, m.ToKey = three.Name, three.Hash() })), g, nil, "is for another machine"},
		{"for another's name, with this machine's key", seal(two, with(func(m *Message) { m.To = three.Name })), g, nil, "is for another machine"},
		{"for this machine's name, with another's key", seal(two, with(func(m *Message) { m.ToKey = three.Hash() })), g, nil, "from ldap02.example.com is for another key, " + three.Hash().Short() + ", than this machine has, " + one.Hash().Short()},
		{"for this machine before it was rebuilt", seal(two, msg), groupOf(rebuilt, two, three), nil, "from ldap02.example.com is for another key, " + one.Hash().Short() + ", than this machine has, " + rebuilt.Hash().Short()},
		{"for this machine before it was rebuilt, from one that is not in its group", seal(two, msg), listed, nil, "is for an earlier key of this machine"},
		{"for no key at all", signed(two, text(with(func(m *Message) { m.ToKey = keys.Hash{} }))), g, nil, "is for another key, "},
		{"for no key at all, and this machine has none", signed(two, text(with(func(m *Message) { m.ToKey = keys.Hash{} }))), keyless, nil, "is for another machine"},
		// Go's reader would take the second "from", and another reader may take the first.
		{"the sender twice", signed(two, `{"FROM":"ldap03.example.com",`+text(msg)[1:]), g, nil, "is not written as an agent writes it"},
		{"a space more", signed(two, text(msg)+" "), g, nil, "is not written as an agent writes it"},
		{"something after it", signed(two, text(msg)+"{}"), g, nil, "with something after it"},
		{"a field that nobody knows", signed(two, `{"new":1,`+text(msg)[1:]), g, nil, "cannot be read"},

		// One that left the group may say that its lease is over, with the key that it had when this machine said yes to it, and nothing else.
		{"over, from one that left", seal(two, over), pair, noted, ""},
		{"yes, from one that left", seal(two, msg), pair, noted, `from "ldap02.example.com", which is not in the group any more`},
		{"over, from one that left, with a new key", signed(stranger, text(over)), pair, noted, "a key that this machine does not know"},
		{"over, by a member in the name of one that left", signed(three, text(over)), pair, noted, "which is not that machine's"},
		{"over, from one that left and was never noted", seal(two, over), pair, nil, "a key that this machine does not know"},
		{"over, by one that left in a member's name", signed(two, strings.Replace(text(over), two.Name, three.Name, 1)), pair, noted, "which is not that machine's"},
		{"over, for a key that this machine had", seal(two, over), groupOf(rebuilt, three), noted, "is for an earlier key of this machine"},
		// A member's key is the one that the list has, and none if that says so.
		{"over, from a member that was put out", seal(two, over), out, noted, "which is not that machine's"},
		{"over, from a member's old key", seal(two, over), groupOf(one, stranger, three), noted, "which is not that machine's"},
		{"over, from a member's new key", signed(stranger, text(over)), groupOf(one, stranger, three), noted, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := c.s.open(one.Name, c.group, c.noted)
			if c.want == "" {
				if err != nil || m.Kind != Over || m.From != two.Name {
					t.Errorf("got %+v, %v", m, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
			if !reflect.DeepEqual(m, Message{}) {
				t.Errorf("it gave %+v all the same", m)
			}
		})
	}
	// Who the sender says it is, is shown as text, whatever it is.
	evil := with(func(m *Message) { m.From += "\n\x1b[2K" })
	if _, err := signed(two, text(evil)).open(one.Name, g, nil); err == nil || strings.ContainsAny(err.Error(), "\n\x1b") {
		t.Errorf("got %q", err)
	}
	if _, err := Seal(with(func(m *Message) { m.Lease.By = strings.Repeat("x", maxBody) }), two); err == nil {
		t.Error("a message that nobody takes was sealed")
	}
}
