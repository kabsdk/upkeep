// Package link is the protocol on the local socket between the agent and upkeep-connect (decision 32): one JSON object
// on each line, of a few kinds, each line with a limit. The agent's root process reads it, so it is small and strict:
// a line that is too long, a field that isn't known, or a kind that this end doesn't take ends the connection.
package link

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kabsdk/upkeep/internal/sealed"
)

// Socket is where the agent listens for upkeep-connect. The agent takes a caller there only with User's user ID.
const (
	Socket = "/run/upkeep/connect.sock"
	User   = "upkeep-connect"
)

// The longest line that each end reads. The agent's settings carry the CA's certificates and the CRL, so upkeep-connect
// takes more than the agent does.
const (
	ToAgent   = 256 << 10
	ToConnect = 4 << 20
)

// Msg is one line. Exactly one of its fields is set.
type Msg struct {
	Settings *Settings `json:"settings,omitempty"` // to upkeep-connect: whom to connect to, and as whom
	Lease    *Lease    `json:"lease,omitempty"`    // both ways: a lease message
	State    *State    `json:"state,omitempty"`    // to the agent: whether upkeep-connect is connected
}

// Settings are all that upkeep-connect knows. It reads no file of Upkeep's: the agent gives it these when it connects, and
// again when they change.
type Settings struct {
	Name    string `json:"name"`    // this agent's name, as in its certificate
	BootID  string `json:"boot_id"` // the boot it is in
	Server  string `json:"server"`  // the Upkeep server's name, as in its certificate
	Address string `json:"address"` // host:port to dial
	// PEM: the connection's certificate and key, the CA's certificates, and what the CA has revoked.
	Cert string `json:"cert"`
	Key  string `json:"key"`
	CA   string `json:"ca"`
	CRL  string `json:"crl"`
	// How often to ping the server, and how long to wait before connecting again: at random between the two, longer each
	// time.
	Keepalive    time.Duration `json:"keepalive"`
	ReconnectMin time.Duration `json:"reconnect_min"`
	ReconnectMax time.Duration `json:"reconnect_max"`
}

// Lease is a sealed lease message. From the agent, To says where it goes. To the agent, To is the agent itself, as the
// server says: the agent believes only what the seal says.
type Lease struct {
	To string `json:"to"`
	sealed.Message
}

// MaxWhy is the longest reason a State may give.
const MaxWhy = 2 << 10

// State says whether upkeep-connect has a stream to the Upkeep server, and if not, why.
type State struct {
	Up  bool   `json:"up"`
	Why string `json:"why,omitempty"`
}

// Kind is which of a Msg's fields is set.
type Kind int

// The kinds of Msg.
const (
	KindSettings Kind = 1 << iota
	KindLease
	KindState
)

func (m Msg) kind() Kind {
	var k Kind
	if m.Settings != nil {
		k |= KindSettings
	}
	if m.Lease != nil {
		k |= KindLease
	}
	if m.State != nil {
		k |= KindState
	}
	return k
}

// Reader reads one end's lines.
type Reader struct {
	r     *bufio.Reader
	max   int
	takes Kind
}

// NewReader reads lines of at most max bytes, of the kinds in takes.
func NewReader(r io.Reader, max int, takes Kind) *Reader {
	return &Reader{bufio.NewReaderSize(r, 64<<10), max, takes}
}

// ErrTooLong is a line longer than the reader takes.
var ErrTooLong = errors.New("a line that is too long")

// Read gives the next message. After an error, the connection is to be closed.
func (r *Reader) Read() (Msg, error) {
	var line []byte
	for {
		part, err := r.r.ReadSlice('\n')
		if len(line)+len(part) > r.max+1 {
			return Msg{}, ErrTooLong
		}
		line = append(line, part...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return Msg{}, io.ErrUnexpectedEOF
			}
			return Msg{}, err
		}
	}
	var m Msg
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return Msg{}, fmt.Errorf("a line that can't be read: %w", err)
	}
	if d.More() {
		return Msg{}, errors.New("a line with more than one message")
	}
	switch k := m.kind(); {
	case k == 0:
		return Msg{}, errors.New("a line with no message")
	case k&(k-1) != 0:
		return Msg{}, errors.New("a line with more than one message")
	case k&r.takes == 0:
		return Msg{}, errors.New("a message of a kind that this end doesn't take")
	}
	if m.Lease != nil && (m.Lease.TooLong() || m.Lease.To == "") {
		return Msg{}, errors.New("a lease message that is too long, or for nobody")
	}
	if m.State != nil && len(m.State.Why) > MaxWhy {
		return Msg{}, fmt.Errorf("a state whose reason is longer than %d bytes", MaxWhy)
	}
	// Only as Write writes it. Go's reader takes keys in any case, the last of two, and a } too many at the end, where
	// another reader may not: then the two would read two things in one line.
	if again, err := json.Marshal(m); err != nil || !bytes.Equal(again, bytes.TrimSuffix(line, []byte("\n"))) {
		return Msg{}, errors.New("a line that isn't written as this protocol writes it")
	}
	return m, nil
}

// Write writes one message as a line.
func Write(w io.Writer, m Msg) error {
	if k := m.kind(); k == 0 || k&(k-1) != 0 {
		return errors.New("a message has exactly one kind")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
