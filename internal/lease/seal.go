package lease

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/sealed"
)

// Sealed is a lease message as it travels: through the part of the agent that talks to the network, the Upkeep server,
// and the same on the other side. All of them can keep it, double it or lose it, and none can change it. Those that
// pass it on have it as a sealed.Message, which is the same.
type Sealed struct {
	Body []byte // a Message, as JSON
	Cert []byte // the sender's certificate for lease messages
	Sig  []byte // the sender's, over Body
}

const (
	maxBody = sealed.MaxBody
	// signedAs is in everything that is signed with such a key, so that no signature ever means something else.
	signedAs = "Upkeep lease message, version 1\x00"
)

// TooLong says whether a sealed message is longer than any that is opened.
func (s Sealed) TooLong() bool { return sealed.Message(s).TooLong() }

func digest(body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(signedAs))
	h.Write(body)
	return h.Sum(nil)
}

// Signer signs this machine's lease messages.
type Signer struct {
	me   string
	key  *ecdsa.PrivateKey
	cert []byte
}

// NewSigner gives the one who signs for that machine.
func NewSigner(me string, cert *x509.Certificate, key *ecdsa.PrivateKey) (*Signer, error) {
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, errors.New("the certificate is for another key")
	}
	return &Signer{me, key, cert.Raw}, nil
}

// Seal signs a message.
func (s *Signer) Seal(m Message) (Sealed, error) {
	if m.From != s.me {
		return Sealed{}, fmt.Errorf("a message from %s can't be signed as %s", m.From, s.me)
	}
	body, err := json.Marshal(m)
	if err != nil {
		return Sealed{}, err
	}
	if len(body) > maxBody {
		return Sealed{}, fmt.Errorf("the message has %d KiB, and at most %d are taken", len(body)>>10, maxBody>>10)
	}
	sig, err := ecdsa.SignASN1(rand.Reader, s.key, digest(body))
	return Sealed{body, s.cert, sig}, err
}

// Open says what a message says, if it is from the machine that it says it is from, and for this one. What it can't say
// is whether it is new: the protocol does without that (decision 31).
func (s Sealed) Open(ca *identity.CA, me string, now time.Time) (Message, error) {
	m, err := s.open(ca, me, now)
	if err != nil {
		return Message{}, err
	}
	return m, nil
}

func (s Sealed) open(ca *identity.CA, me string, now time.Time) (m Message, err error) {
	if s.TooLong() {
		return m, errors.New("a lease message that is too long")
	}
	c, err := x509.ParseCertificate(s.Cert)
	if err != nil {
		return m, errors.New("a lease message without a certificate that can be read")
	}
	key, ok := c.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() || !ecdsa.VerifyASN1(key, digest(s.Body), s.Sig) {
		return m, errors.New("a lease message with a wrong signature")
	}
	// Whoever signed it has that key. Whose it is, the certificate says, if the CA signed that. Until then nothing of what it
	// says is to be believed, or shown.
	d := json.NewDecoder(bytes.NewReader(s.Body))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, errors.New("a lease message that can't be read")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("a lease message with something after it")
	}
	// Only as Seal writes it. Go's reader takes a key in any case, and the last of two, where another reader may take the
	// first: then two readers would see two senders.
	if again, err := json.Marshal(m); err != nil || !bytes.Equal(again, s.Body) {
		return m, errors.New("a lease message that isn't written as an agent writes it")
	}
	if err := ca.Check(c, m.From, identity.LeaseMessages, now); err != nil {
		return m, fmt.Errorf("a lease message whose certificate isn't good: %w", err)
	}
	if err := ca.SaysWhatItRevoked(c); err != nil {
		return m, fmt.Errorf("a lease message from %q: %w", m.From, err)
	}
	if m.To != me {
		return m, fmt.Errorf("a lease message from %q that is for another machine", m.From)
	}
	return m, nil
}
