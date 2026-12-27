package lease

import (
	"crypto/mldsa"
	"encoding/json"
	"testing"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// A signature that the same key made for another purpose is not one of a lease message, and one of a lease message is good for nothing
// else: the key signs the agent's connection too.
func TestSignedForSomethingElse(t *testing.T) {
	one, two := newKey(t, "ldap01.example.com"), newKey(t, "ldap02.example.com")
	g := groupOf(one, two)
	m := Message{Kind: Yes, Block: "b", From: two.Name, To: one.Name, ToKey: one.Hash(), Lease: Lease{ID: "abc", Run: runner.RunID{Job: "patch", Number: 7}, By: "kabs"}}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	hash := make([]byte, 48)
	copy(hash, body)
	handshake, err := two.SignHandshake(hash)
	if err != nil {
		t.Fatal(err)
	}
	bare, err := two.Main.Sign(nil, body, &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	older, err := two.Main.Sign(nil, append([]byte("Upkeep lease message, version 1\x00"), body...), &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	public := two.Main.PublicKey()
	for name, sig := range map[string][]byte{"a handshake's": handshake, "one of the bare text": bare, "an older version's": older} {
		if _, err := (Sealed{Body: body, Key: public.Bytes(), Sig: sig}).open(one.Name, g, nil); err == nil {
			t.Errorf("%s signature was taken for a lease message's", name)
		}
	}
	s, err := Seal(m, two)
	if err != nil {
		t.Fatal(err)
	}
	if mldsa.Verify(public, s.Body, s.Sig, nil) == nil {
		t.Error("a lease message's signature is one of the bare text too, which a handshake's could be")
	}
}

func newKey(t *testing.T, name string) *keys.Key {
	t.Helper()
	k, err := keys.New(keys.Agent, name)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// groupOf is the group of those machines, as each of them has it.
func groupOf(all ...*keys.Key) Group {
	g := Group{Block: "b", Keys: map[string]keys.Hash{}}
	for _, k := range all {
		g.Members = append(g.Members, k.Name)
		g.Keys[k.Name] = k.Hash()
	}
	return g
}
