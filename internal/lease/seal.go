package lease

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/sealed"
)

// Sealed is a lease message as it travels: through the part of the agent that talks to the network, the Upkeep server,
// and the same on the other side. All of them can keep it, double it or lose it, and none can change it. Those that
// pass it on have it as a sealed.Message, which is the same.
type Sealed struct {
	Body []byte // a Message, as JSON
	Key  []byte // the sender's public key
	Sig  []byte // the sender's, over Body
}

const (
	maxBody = sealed.MaxBody
	// signedAs is part of every signature of a lease message, and of no other that such a key makes, so none ever means
	// something else. The ones of a TLS handshake have none (RFC 9881's way to use ML-DSA).
	signedAs = "Upkeep lease message, version 2"
)

// TooLong says whether a sealed message is longer than any that is opened.
func (s Sealed) TooLong() bool { return sealed.Message(s).TooLong() }

// Seal signs a message with this machine's key.
func Seal(m Message, key *keys.Key) (Sealed, error) {
	if key.Kind != keys.Agent || m.From != key.Name {
		return Sealed{}, fmt.Errorf("a message from %s cannot be signed as %s %s", m.From, key.Kind, key.Name)
	}
	if m.ToKey == (keys.Hash{}) {
		return Sealed{}, fmt.Errorf("%s has no key in this machine's list, so nothing is sent to it", m.To)
	}
	body, err := json.Marshal(m)
	if err != nil {
		return Sealed{}, err
	}
	if len(body) > maxBody {
		return Sealed{}, fmt.Errorf("the message has %d KiB, and at most %d are taken", len(body)>>10, maxBody>>10)
	}
	sig, err := key.Main.Sign(nil, body, &mldsa.Options{Context: signedAs})
	return Sealed{body, key.Main.PublicKey().Bytes(), sig}, err
}

// open says what a message says, if it is from the machine that it says it is from, and for this one. What it cannot say
// is whether it is new: the protocol does without that (decision 31).
//
// noted are the keys that State has. One of a machine that has left the group counts for one thing: to say that its lease
// is over.
func (s Sealed) open(me string, g Group, noted map[string]keys.Hash) (Message, error) {
	none := Message{}
	if s.TooLong() {
		return none, errors.New("a lease message that is too long")
	}
	public, err := mldsa.NewPublicKey(mldsa.MLDSA87(), s.Key)
	if err != nil {
		return none, errors.New("a lease message without a key that can be read")
	}
	key, err := keys.Of(public)
	if err != nil {
		return none, err
	}
	is := func(k keys.Hash) bool { return k == key }
	known, signed := anyOf(g.Keys, is) || anyOf(noted, is), mldsa.Verify(public, s.Body, s.Sig, &mldsa.Options{Context: signedAs}) == nil
	if !known {
		// Nobody vouches for what it says. But a member that got another key says so like this, and somebody has to hear of it.
		if m, err := read(s.Body); signed && err == nil && m.From != me && m.To == me && m.ToKey == g.Keys[me] && slices.Contains(g.Members, m.From) {
			if has, ok := g.Keys[m.From]; ok {
				return none, &OtherKeyError{Member: m.From, Shown: key, Known: has}
			}
		}
		return none, fmt.Errorf("a lease message signed with a key that this machine does not know, %s", key.Short())
	}
	if !signed {
		return none, errors.New("a lease message with a wrong signature")
	}
	// Whoever signed it has that key. Whose it is, the list says. Until then nothing of what it says is to be believed, or
	// shown.
	m, err := read(s.Body)
	if err != nil {
		return none, err
	}
	m.Key = key
	switch {
	case m.From != me && g.Keys[m.From] == key:
	case m.From != me && noted[m.From] == key && !slices.Contains(g.Members, m.From):
		if m.Kind != Over {
			return none, fmt.Errorf("a lease message from %q, which is not in the group any more, and may only say that its lease is over", m.From)
		}
	default:
		return none, fmt.Errorf("a lease message that says it is from %q, and has the key %s, which is not that machine's", m.From, key.Short())
	}
	mine, ok := g.Keys[me]
	if !ok || m.To != me {
		return none, fmt.Errorf("a lease message from %q that is for another machine", m.From)
	}
	if m.ToKey != mine && !slices.Contains(g.Members, m.From) {
		return none, fmt.Errorf("a lease message from %q that is for an earlier key of this machine", m.From)
	} else if m.ToKey != mine {
		return none, &OtherKeyError{Member: m.From, Mine: true, Shown: m.ToKey, Known: mine}
	}
	return m, nil
}

// OtherKeyError is a message that counts for nothing because one of two lists has another key. Either it says that it is from Member, and is
// signed with a key that this machine does not have for it: Member has a new one, or somebody else made the message. Or, with Mine, it is from
// Member for sure, and for another key than this machine has.
type OtherKeyError struct {
	Member       string
	Mine         bool
	Shown, Known keys.Hash
}

func (e *OtherKeyError) Error() string {
	if e.Mine {
		return fmt.Sprintf("a lease message from %s is for another key, %s, than this machine has, %s. If %[1]s still has that one for this machine, sudo upkeep-agent key here "+
			"prints the line for it, and there: sudo upkeep-agent add --new, and a restart of the agent", e.Member, e.Shown.Short(), e.Known.Short())
	}
	return fmt.Sprintf("a lease message that says it is from %s is signed with another key, %s, than this machine has for it, %s. If it has a new one, sudo upkeep-agent key "+
		"there prints its line, and here: sudo upkeep-agent add --new, and a restart of the agent", e.Member, e.Shown.Short(), e.Known.Short())
}

func anyOf(all map[string]keys.Hash, is func(keys.Hash) bool) bool {
	for _, k := range all {
		if is(k) {
			return true
		}
	}
	return false
}

// read reads a message's body, only as Seal writes it. Go's reader takes a key in any case, and the last of two, where
// another reader may take the first: then two readers would see two senders.
func read(body []byte) (m Message, err error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, errors.New("a lease message that cannot be read")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("a lease message with something after it")
	}
	if again, err := json.Marshal(m); err != nil || !bytes.Equal(again, body) {
		return m, errors.New("a lease message that is not written as an agent writes it")
	}
	return m, nil
}
