// Package sealed is what can be known of a lease message without opening it: its three parts, and how long each may be.
// What passes lease messages on, upkeep-connect and the Upkeep server, uses this and links nothing else of the agent's.
// Opening one is internal/lease's.
package sealed

// Message is a lease message as it travels. Whatever passes it on can keep it, double it or lose it, and can't change it.
type Message struct {
	Body []byte `json:"body"` // what it says, as JSON
	Cert []byte `json:"cert"` // the sender's certificate for lease messages
	Sig  []byte `json:"sig"`  // the sender's signature over Body
}

// The longest each part may be.
const (
	MaxBody = 64 << 10
	MaxCert = 8 << 10
	MaxSig  = 256
)

// TooLong says whether a message is longer than any that is opened. Whatever passes one on drops such a one.
func (m Message) TooLong() bool {
	return len(m.Body) > MaxBody || len(m.Cert) > MaxCert || len(m.Sig) > MaxSig
}
