// Package link is the protocol on the local socket between the agent and upkeep-connect (decision 32): one JSON object
// on each line, of a few kinds, each line with a limit. The agent's root process reads it, so it is small and strict:
// a line that is too long, a field that is not known, or a kind that this end does not take ends the connection.
package link

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/sealed"
)

// Socket is where the agent listens for upkeep-connect. The agent takes a caller there only with User's user ID.
const (
	Socket = "/run/upkeep/connect.sock"
	User   = "upkeep-connect"
)

// The longest line that each end reads. The agent's settings carry its config, so upkeep-connect takes more than the
// agent does.
const (
	ToAgent   = 256 << 10
	ToConnect = 1 << 20
)

// Msg is one line. Exactly one of its fields is set.
type Msg struct {
	Settings *Settings `json:"settings,omitempty"` // to upkeep-connect: whom to connect to, and as whom
	Lease    *Lease    `json:"lease,omitempty"`    // both ways: a lease message
	State    *State    `json:"state,omitempty"`    // to the agent: whether upkeep-connect is connected
	Request  *Request  `json:"request,omitempty"`  // to the agent: run a job
	Abort    *Abort    `json:"abort,omitempty"`    // to the agent: abort a run
	Ack      *Ack      `json:"ack,omitempty"`      // to the agent: the server has a run's messages up to here
	Sign     *Sign     `json:"sign,omitempty"`     // to the agent: sign a handshake with the Upkeep server
	Signed   *Signed   `json:"signed,omitempty"`   // to upkeep-connect: the signature
	Answer   *Answer   `json:"answer,omitempty"`   // to upkeep-connect: what became of a request
	Runs     *Runs     `json:"runs,omitempty"`     // to upkeep-connect: what happened in a run
	Status   *Status   `json:"status,omitempty"`   // to upkeep-connect: the agent's own state, for the server
}

// Sign asks the agent, which alone has the machine's key, to sign upkeep-connect's part of a TLS handshake. Hash is that of the
// handshake so far.
type Sign struct {
	Hash []byte `json:"hash"`
}

// Signed is the answer, for the same Hash: the signature, or why there is none.
type Signed struct {
	Hash []byte `json:"hash"`
	Sig  []byte `json:"sig,omitempty"`
	Why  string `json:"why,omitempty"`
}

// Request asks the agent to run a job, by name, as the Upkeep server's JobRequest does. It has no field for anything
// else.
type Request struct {
	Seq    uint64 `json:"seq"`
	Job    string `json:"job"`
	BootID string `json:"boot_id"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// Abort asks the agent to abort a run, such as "patch-15".
type Abort struct {
	Run    string `json:"run"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// Ack says that the server has stored a run's messages up to Upto. Unended, at a connection, says that it has no end of it.
type Ack struct {
	Run     string `json:"run"`
	Upto    uint64 `json:"upto"`
	Unended bool   `json:"unended,omitempty"`
}

// Answer is what became of request Seq, which was for Job: the run it is, or why it was refused. Last is the agent's
// last request number. Started is when the run began, in Unix milliseconds, as its first message says.
type Answer struct {
	Seq     uint64 `json:"seq"`
	Job     string `json:"job"`
	Run     string `json:"run,omitempty"`
	Refused string `json:"refused,omitempty"`
	Last    uint64 `json:"last"`
	Started int64  `json:"started,omitempty"`
}

// Runs are a run's messages, numbered from First. Began is when the run began, in Unix milliseconds, as its first message says, and Config
// the FileHash of the config that it began with, or empty if the agent does not know it.
type Runs struct {
	Run    string   `json:"run"`
	Began  int64    `json:"began,omitempty"`
	Config string   `json:"config,omitempty"`
	First  uint64   `json:"first"`
	Msgs   []RunMsg `json:"msgs"`
}

// RunMsg is an event of a run, or, with Command, a line that its command number Command wrote.
type RunMsg struct {
	At      int64  `json:"at"` // Unix milliseconds
	Command int    `json:"command,omitempty"`
	Step    string `json:"step,omitempty"`
	Text    string `json:"text"`
	Bad     bool   `json:"bad,omitempty"`
	Result  string `json:"result,omitempty"`
	By      string `json:"by,omitempty"`
	// With Result, whether the run may have changed the machine; nil if the agent cannot tell.
	Changed *bool `json:"changed,omitempty"`
	// Only in what 0.1.0 wrote and did not send: on each event of a run that only unblocked the agent, the run that had blocked it.
	Unblocks string `json:"unblocks,omitempty"`
	// The facts that the step has just reported.
	Facts []Fact `json:"facts,omitempty"`
	// LeaseTaken when the run has got the group's lease, and LeaseOver when the machine does not have it any more.
	Lease string `json:"lease,omitempty"`
}

// What a RunMsg says of the group's lease.
const (
	LeaseTaken = "taken"
	LeaseOver  = "over"
)

// Fact is a value that a step reported.
type Fact struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// The longest each part of a request or an abort may be, in bytes.
const (
	MaxName   = 128 // a job's or a run's
	MaxBy     = 256
	MaxReason = 1 << 10
)

// Settings are all that upkeep-connect knows. It reads no file of Upkeep's: the agent gives it these when it connects, and
// again when they change.
type Settings struct {
	Name    string `json:"name"`    // this agent's
	BootID  string `json:"boot_id"` // the boot it is in
	Server  string `json:"server"`  // the Upkeep server's name
	Address string `json:"address"` // host:port to dial
	// The certificate around this machine's public key, in DER, and the server's keys. The private key stays with the agent.
	Certificate []byte      `json:"certificate"`
	ServerKeys  []keys.Hash `json:"server_keys"`
	// How often to ping the server, and how long to wait before connecting again: at random between the two, longer each
	// time.
	Keepalive    time.Duration `json:"keepalive"`
	ReconnectMin time.Duration `json:"reconnect_min"`
	ReconnectMax time.Duration `json:"reconnect_max"`
	// The number of the last job request that the agent answered, for the Hello. Each answer says it again.
	LastSeq uint64 `json:"last_seq"`
	// What the Hello tells the server of the agent's config (decision 44).
	Config *AgentConfig `json:"config,omitempty"`
}

// The most members, jobs and steps, of all its jobs together, that the agent tells the server of (decision 44). They keep
// its Hello well within what the server reads; an agent with more tells it only that, rather than lose its stream.
const (
	MaxConfigMembers = 256
	MaxConfigJobs    = 256
	MaxConfigSteps   = 1024
	// Of the config file, and of the group's checks together, in bytes.
	MaxConfigFile   = 64 << 10
	MaxConfigChecks = 8 << 10
	// And the most of those commands.
	MaxConfigCheckLines = 64
)

// AgentConfig is what the server may know of the agent's config, to show it and to time its schedules: its group, the
// group's members in their order, its jobs, and its boot_timeout. Nothing in it decides what runs.
type AgentConfig struct {
	Group       string        `json:"group,omitempty"`
	Members     []string      `json:"members,omitempty"`
	Jobs        []JobInfo     `json:"jobs"`
	BootTimeout time.Duration `json:"boot_timeout"`
	TimeZone    string        `json:"time_zone,omitempty"`
	// reboot_limit.window, for the server's page to show, or empty for any time.
	RebootWindow string `json:"reboot_window,omitempty"`
	TooMany      bool   `json:"too_many,omitempty"` // more jobs, steps or members than it tells; only FileHash is set beside it
	// For the server's page to show, and nothing else (decision 50): the config file's text, unless it is too long, and what
	// the group's members check, each command as the job log shows it.
	File        string   `json:"file,omitempty"`
	PeerCheck   []string `json:"peer_check,omitempty"`
	SharedCheck []string `json:"shared_check,omitempty"`
	// The keys by which the agent knows the members, in their order, or none.
	MemberKeys []string `json:"member_keys,omitempty"`
	FileHash   string   `json:"file_hash,omitempty"` // SHA-256 of the file as the agent read it, in hex, also of one that is too long to send
}

// JobInfo is one of the agent's jobs, as far as the server's schedules need it.
type JobInfo struct {
	Name              string        `json:"name"`
	Remote            bool          `json:"remote,omitempty"` // the server may ask for it
	Lease             bool          `json:"lease,omitempty"`  // a step has lease: true
	Reboot            bool          `json:"reboot,omitempty"` // a step reboots
	RemoteWindow      string        `json:"remote_window,omitempty"`
	RemoteMinInterval time.Duration `json:"remote_min_interval,omitempty"`
	Steps             []StepInfo    `json:"steps,omitempty"`
}

// StepInfo is one of a job's steps, for the server's page to show: its name, and never what it runs (decision 49).
type StepInfo struct {
	Name   string `json:"name"`
	Lease  bool   `json:"lease,omitempty"`
	Reboot string `json:"reboot,omitempty"` // if_requested or always, for one that reboots
}

// Lease is a sealed lease message. From the agent, To says where it goes. To the agent, To is the agent itself, as the
// server says: the agent believes only what the seal says.
type Lease struct {
	To string `json:"to"`
	sealed.Message
}

// Status is what the agent says of its own state, as upkeep-agent status does: whether it is blocked, needs a reboot, has the
// lease or asks for it, and whether it has just asked for the machine's reboot (decision 47).
// Times are Unix milliseconds. upkeep-connect keeps the last one, and sends it after each Welcome of a server that takes
// it.
type Status struct {
	Blocked     []Blocked   `json:"blocked,omitempty"`      // at most MaxBlocked
	MoreBlocked int         `json:"more_blocked,omitempty"` // how many more there are
	Reboot      *Reboot     `json:"reboot,omitempty"`
	Lease       *LeaseState `json:"lease,omitempty"`
	Rebooting   int64       `json:"rebooting,omitempty"` // when the agent asked systemd for the reboot, in the run going on
	Again       []Again     `json:"again,omitempty"`     // at most MaxConfigJobs, each job once
	NoLease     string      `json:"no_lease,omitempty"`  // why no run may have the lease now
}

// Again is from when the agent lets the server start a job again: 0 if neither remote_limit.min_interval nor the most that it
// takes in an hour is in the way. Run is the one that min_interval counts from, or none if it is for the starts of the last hour.
type Again struct {
	Job  string `json:"job"`
	From int64  `json:"from,omitempty"`
	Run  string `json:"run,omitempty"`
}

// Blocked is a run that blocked the agent.
type Blocked struct {
	Run   string `json:"run"`
	Step  string `json:"step,omitempty"` // that failed, if one did
	Why   string `json:"why"`
	Since int64  `json:"since"`
	Then  string `json:"then,omitempty"` // what to do about it, if there is no run to resume
}

// Reboot is the reboot that a step of a run asked for, and that has not happened.
type Reboot struct {
	Run   string `json:"run"`
	Step  string `json:"step"`
	Since int64  `json:"since"`
}

// LeaseState is the lease that this machine has in its group, or asks for, and then what it waits for.
type LeaseState struct {
	Run   string `json:"run"`
	Held  bool   `json:"held,omitempty"`
	Since int64  `json:"since"`
	Waits string `json:"waits,omitempty"`
	// Of one that root took: ChecksRun or ChecksCut as long as the other members' checks have not passed.
	Checks string `json:"checks,omitempty"`
}

// The values of LeaseState.Checks.
const (
	ChecksRun = "running"
	ChecksCut = "cut off" // the run ended before they had passed, as when the machine went down, or cannot be read
)

// The most a Status tells: blocked runs, of the many a machine with many jobs may have, and the bytes of a reason, which
// the agent cuts.
const (
	MaxBlocked    = 16
	MaxStatusText = 1 << 10
)

// MaxWhy is the longest reason that a State or a Signed may give, and MaxHash the longest hash of a handshake.
const (
	MaxWhy  = 2 << 10
	MaxHash = 64
)

// State says whether upkeep-connect has a stream to the Upkeep server, and if not, why.
type State struct {
	Up  bool   `json:"up"`
	Why string `json:"why,omitempty"`
	// The server ended the connection once it had seen this machine's key, and before it took a stream: most often its list has not got it.
	Refused bool `json:"refused,omitempty"`
}

// Kind is which of a Msg's fields is set.
type Kind int

// The kinds of Msg.
const (
	KindSettings Kind = 1 << iota
	KindLease
	KindState
	KindRequest
	KindAbort
	KindAck
	KindAnswer
	KindRuns
	KindStatus
	KindSign
	KindSigned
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
	for _, f := range []struct {
		set  bool
		kind Kind
	}{{m.Request != nil, KindRequest}, {m.Abort != nil, KindAbort}, {m.Ack != nil, KindAck}, {m.Answer != nil, KindAnswer},
		{m.Runs != nil, KindRuns}, {m.Status != nil, KindStatus}, {m.Sign != nil, KindSign}, {m.Signed != nil, KindSigned}} {
		if f.set {
			k |= f.kind
		}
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
		return Msg{}, fmt.Errorf("a line that cannot be read: %w", err)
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
		return Msg{}, errors.New("a message of a kind that this end does not take")
	}
	if err := m.Check(); err != nil {
		return Msg{}, err
	}
	// Only as Write writes it. Go's reader takes keys in any case, the last of two, and a } too many at the end, where
	// another reader may not: then the two would read two things in one line.
	if again, err := json.Marshal(m); err != nil || !bytes.Equal(again, bytes.TrimSuffix(line, []byte("\n"))) {
		return Msg{}, errors.New("a line that is not written as this protocol writes it")
	}
	return m, nil
}

// Check says what is wrong with a message that has its one kind, as Read reads it: a part that is missing or too long.
func (m Msg) Check() error {
	if m.Lease != nil && (m.Lease.TooLong() || m.Lease.To == "") {
		return errors.New("a lease message that is too long, or for nobody")
	}
	if m.State != nil && len(m.State.Why) > MaxWhy {
		return fmt.Errorf("a state whose reason is longer than %d bytes", MaxWhy)
	}
	if q := m.Request; q != nil && (q.Seq == 0 || q.Job == "" || len(q.Job) > MaxName || len(q.BootID) > MaxName ||
		len(q.By) > MaxBy || len(q.Reason) > MaxReason) {
		return errors.New("a job request without a number or a job, or with a part that is too long")
	}
	if a := m.Abort; a != nil && (a.Run == "" || len(a.Run) > MaxName || len(a.By) > MaxBy || len(a.Reason) > MaxReason) {
		return errors.New("an abort without a run, or with a part that is too long")
	}
	if a := m.Ack; a != nil && (a.Run == "" || len(a.Run) > MaxName) {
		return errors.New("an acknowledgement without a run, or with one that is too long")
	}
	if s := m.Sign; s != nil && len(s.Hash) > MaxHash {
		return errors.New("a handshake to sign with a hash that is too long")
	}
	if s := m.Signed; s != nil && (len(s.Hash) > MaxHash || len(s.Sig) > sealed.SigSize || len(s.Why) > MaxWhy) {
		return errors.New("a signature with a part that is too long")
	}
	if s := m.Status; s != nil {
		return s.Check()
	}
	return nil
}

// Check says what is wrong with a Status: a part that is missing, too long or one too many. The server checks it again,
// and more.
func (s *Status) Check() error {
	bad := func(what string) error { return errors.New("a status with " + what) }
	if len(s.Blocked) > MaxBlocked || s.MoreBlocked < 0 || s.MoreBlocked > 0 && len(s.Blocked) < MaxBlocked {
		return bad(fmt.Sprintf("more than %d blocked runs, or a count of more that does not fit", MaxBlocked))
	}
	for _, b := range s.Blocked {
		if b.Run == "" || len(b.Run) > MaxName || len(b.Step) > MaxName || len(b.Why) > MaxStatusText || len(b.Then) > MaxStatusText {
			return bad("a blocked run without a name, or with a part that is too long")
		}
	}
	if r := s.Reboot; r != nil && (r.Run == "" || len(r.Run) > MaxName || len(r.Step) > MaxName) {
		return bad("a reboot without a run, or with a part that is too long")
	}
	if l := s.Lease; l != nil && (l.Run == "" || len(l.Run) > MaxName || len(l.Waits) > MaxStatusText) {
		return bad("a lease without a run, or with a part that is too long")
	}
	if len(s.NoLease) > MaxStatusText {
		return bad("a reason for no lease that is too long")
	}
	if len(s.Again) > MaxConfigJobs {
		return bad(fmt.Sprintf("more than %d jobs that may start again", MaxConfigJobs))
	}
	for _, a := range s.Again {
		if a.Job == "" || len(a.Job) > MaxName || len(a.Run) > MaxName {
			return bad("a job that may start again without a name, or with a part that is too long")
		}
	}
	return nil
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
