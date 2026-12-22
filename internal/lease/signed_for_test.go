package lease

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
	"github.com/kabsdk/upkeep/internal/runner"
)

// A signature that the key for lease messages made over the same bytes for another purpose isn't a lease message.
func TestSignedForSomethingElse(t *testing.T) {
	now := identitytest.Now
	c := identitytest.New("Upkeep CA")
	ca, err := identity.ReadCA(identitytest.PEM(c.Cert))
	if err != nil {
		t.Fatal(err)
	}
	if err := ca.ReadCRL(c.Revoke()); err != nil {
		t.Fatal(err)
	}
	key := identitytest.Key()
	cert := c.Issue("ldap02.example.com", &key.PublicKey, identitytest.ForLeases)
	body, err := json.Marshal(Message{Kind: Yes, Block: "b", From: "ldap02.example.com", To: "ldap01.example.com",
		Lease: Lease{ID: "abc", Run: runner.RunID{Job: "patch", Number: 7}, By: "kabs", Since: now}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Sealed{Body: body, Cert: cert.Raw, Sig: sig}).Open(ca, "ldap01.example.com", now); err == nil {
		t.Error("it was taken for a lease message")
	}
}
