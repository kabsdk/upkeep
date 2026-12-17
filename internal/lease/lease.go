// Package lease lets one member of a group be down at a time (decision 31, and "Groups and leases" in
// docs/architecture.md).
//
// The lease is every other member's yes. Before a machine may go down, it writes down that it wants to, and asks every
// other member. A member says yes only if it neither has the lease nor wants it, and first writes down whom it says yes
// to. When the machine is healthy again, it writes down that its lease is over. Nobody has to be told: the next one that
// asks hears it from the machine itself.
//
// Machine only decides. It does nothing by itself: whoever uses it writes its State to disk before anything that it gave
// is sent, or is acted on. So the test that tries every order of events runs the code that the agent runs.
//
// What it relies on: a message is from the member that it says it is from, and while one machine of the group has lost
// its State, or got an older one back, no other does. It relies on nothing else. Messages may be lost, late, doubled or
// in any order, because the Upkeep server passes them on, and that may be in somebody else's hands.
package lease

import (
	"fmt"
	"slices"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// Lease is one time that a machine has the lease, or wants it.
type Lease struct {
	ID    string       `json:"id"`  // random: no two are ever the same
	Run   runner.RunID `json:"run"` // what it is for
	By    string       `json:"by"`  // who asked for that run
	Since time.Time    `json:"since"`
}

// State is what a machine knows about leases, as it is in lease.json. All of it is in one file, so that it is never half
// written.
type State struct {
	Format int    `json:"format"`
	BootID string `json:"boot_id"` // the machine's, when Mine was written
	// The lease that this machine has, or only wants as long as it isn't Held. While it is here, the machine says no to
	// everybody.
	Mine *Lease `json:"mine,omitempty"`
	Held bool   `json:"held,omitempty"`
	// The IDs of this machine's last leases that are over, the newest last.
	Past []string `json:"past,omitempty"`
	// The last lease of each other member that this machine said yes to, as long as it hasn't heard that it is over.
	Notes map[string]Lease `json:"notes,omitempty"`
}

const (
	// Format is that of the State that this version of the agent writes.
	Format = 1
	// maxPast is how many leases a machine remembers. Another member can have a note of an older one only if it has
	// answered none of the machine's questions since, and then the machine has had no lease either.
	maxPast = 500
)

// Kind says what a Message is.
type Kind string

// The kinds of messages.
const (
	Ask  Kind = "ask"  // may I have the lease?
	Yes  Kind = "yes"  // the answer to one Ask
	No   Kind = "no"   // the same
	Over Kind = "over" // my lease is over, so you don't have to keep a note of it
)

// Message is what one member tells another.
type Message struct {
	Kind  Kind   `json:"kind"`
	Group string `json:"group"`
	Block string `json:"block"` // the hash of the sender's group block
	From  string `json:"from"`
	To    string `json:"to"`
	Lease Lease  `json:"lease"` // the one that is asked for, answered or over

	Has  *Lease `json:"has,omitempty"`  // No: the one that the sender has or wants itself
	Held bool   `json:"held,omitempty"` // No: it has it
	Why  string `json:"why,omitempty"`  // No: another reason
	// Ask and No: the lease of the receiver's that the sender said yes to, and hasn't heard is over. A machine that has
	// lost its State hears from this that it had the lease.
	Note *Lease `json:"note,omitempty"`
}

// Group is what a machine has to know about its group.
type Group struct {
	Name    string
	Members []string
	Block   string // the hash of the group block
}

// Machine is one member of a group.
type Machine struct {
	Me     string
	BootID string
	Group  Group
	State  State
	yes    map[string]bool // who has said yes to State.Mine, as far as this process has heard
}

// Out is what comes of something: what to write down, then what to send.
type Out struct {
	Changed bool // State has to be written down before anything else happens
	Send    []Message
	Got     bool   // the machine has the lease now
	Refused string // why it can't have it now; it goes on asking until Done is called
	// Another member has noted a lease of this machine's that this one doesn't know. It had the lease, or may have had it,
	// when it lost its State. So it has it again, until somebody has looked at the machine.
	Forgot bool
}

func (m *Machine) others() []string {
	return slices.DeleteFunc(slices.Clone(m.Group.Members), func(o string) bool { return o == m.Me })
}

// message starts one about a lease.
func (m *Machine) message(k Kind, to string, l Lease) Message {
	return Message{Kind: k, Group: m.Group.Name, Block: m.Group.Block, From: m.Me, To: to, Lease: l}
}

// note is what this machine noted about another, or nil.
func (m *Machine) note(about string) *Lease {
	if l, ok := m.State.Notes[about]; ok {
		return &l
	}
	return nil
}

// Start is for a process that has just read the State. The machine asks for nothing any more: what it heard is gone, and
// whoever wants the lease asks anew. But if the machine has booted since it asked, it may be one that was restored from a
// backup of that moment, and that had the lease later on. Then it has it, until somebody has looked.
func (m *Machine) Start() Out {
	switch {
	case m.State.Mine == nil || m.State.Held:
		return Out{}
	case m.State.BootID != m.BootID:
		m.State.Held = true
		return Out{Changed: true, Forgot: true}
	}
	return m.Done()
}

// Want begins to ask for the lease. The machine may not have it or want it already. id has to be new and random.
func (m *Machine) Want(id string, run runner.RunID, by string, now time.Time) Out {
	m.State.Mine = &Lease{ID: id, Run: run, By: by, Since: now}
	m.State.Held, m.State.BootID, m.yes = false, m.BootID, map[string]bool{}
	return Out{Changed: true, Send: m.Asks()}
}

// Asks is what to send, again and again until there is an answer: an Ask to every member that hasn't said yes.
func (m *Machine) Asks() []Message {
	if m.State.Mine == nil || m.State.Held {
		return nil
	}
	var all []Message
	for _, o := range m.Silent() {
		all = append(all, m.ask(o))
	}
	return all
}

func (m *Machine) ask(whom string) Message {
	ask := m.message(Ask, whom, *m.State.Mine)
	ask.Note = m.note(whom)
	return ask
}

// Silent are the members that haven't said yes.
func (m *Machine) Silent() []string {
	return slices.DeleteFunc(m.others(), func(o string) bool { return m.yes[o] })
}

// Done says that the machine's lease is over, or that it doesn't want it any more. Only call it for a lease that it had
// once the machine is known to be healthy.
func (m *Machine) Done() Out {
	if m.State.Mine == nil {
		return Out{}
	}
	was := *m.State.Mine
	past := append(slices.Clone(m.State.Past), was.ID)
	m.State.Past = past[max(0, len(past)-maxPast):]
	m.State.Mine, m.State.Held, m.yes = nil, false, nil
	out := Out{Changed: true}
	for _, o := range m.others() {
		out.Send = append(out.Send, m.message(Over, o, was))
	}
	return out
}

// Take takes in a message from another member.
func (m *Machine) Take(msg Message) Out {
	if msg.To != m.Me || msg.From == m.Me || msg.Group != m.Group.Name || !slices.Contains(m.Group.Members, msg.From) {
		return Out{}
	}
	switch msg.Kind {
	case Ask:
		return m.asked(msg)
	case Yes, No:
		return m.answered(msg)
	case Over:
		if l := m.note(msg.From); l != nil && l.ID == msg.Lease.ID {
			delete(m.State.Notes, msg.From)
			return Out{Changed: true}
		}
	}
	return Out{}
}

// forgot says whether a lease that another member noted is one that this machine doesn't know. Then it takes it on.
func (m *Machine) forgot(note *Lease) bool {
	if note == nil || slices.Contains(m.State.Past, note.ID) || m.State.Mine != nil && m.State.Mine.ID == note.ID {
		return false
	}
	l := *note
	m.State.Mine, m.State.Held, m.State.BootID, m.yes = &l, true, m.BootID, nil
	return true
}

func (m *Machine) asked(msg Message) Out {
	no := m.message(No, msg.From, msg.Lease)
	if msg.Block != m.Group.Block {
		no.Why = "its group block isn't the same as the one in the config of " + msg.From
		return Out{Send: []Message{no}}
	}
	forgot := m.forgot(msg.Note)
	note := m.note(msg.From)
	if m.State.Mine != nil || note != nil && note.ID != msg.Lease.ID {
		no.Has, no.Held, no.Note = m.State.Mine, m.State.Held, note
		return Out{Send: []Message{no}, Changed: forgot, Forgot: forgot}
	}
	if note == nil {
		if m.State.Notes == nil {
			m.State.Notes = map[string]Lease{}
		}
		m.State.Notes[msg.From] = msg.Lease
	}
	return Out{Changed: note == nil, Send: []Message{m.message(Yes, msg.From, msg.Lease)}}
}

func (m *Machine) answered(msg Message) Out {
	mine := m.State.Mine
	if mine == nil || m.State.Held || mine.ID != msg.Lease.ID || m.yes[msg.From] {
		return Out{} // the answer to another question, or an old one
	}
	if msg.Block != m.Group.Block {
		return Out{Refused: "the group block of " + msg.From + " isn't the same as this machine's"}
	}
	if msg.Kind == No {
		return m.refused(msg)
	}
	m.yes[msg.From] = true
	out := Out{}
	if m.note(msg.From) != nil { // the Ask named it, and only a machine that knows it to be over says yes to that
		delete(m.State.Notes, msg.From)
		out.Changed = true
	}
	if len(m.Silent()) == 0 {
		m.State.Held, out.Changed, out.Got = true, true, true
	}
	return out
}

func (m *Machine) refused(msg Message) Out {
	was := msg.Note
	switch {
	case m.forgot(was):
		return Out{Changed: true, Forgot: true, Refused: fmt.Sprintf("%s says that this machine has it already, since %s for %s, and this machine "+
			"has forgotten that", msg.From, was.Since.Local().Format(time.DateTime), was.Run.Title())}
	case msg.Has != nil && msg.Held:
		return Out{Refused: fmt.Sprintf("%s has it since %s, for %s, asked for by %s", msg.From, msg.Has.Since.Local().Format(time.DateTime),
			msg.Has.Run.Title(), msg.Has.By)}
	case msg.Has != nil && slices.Index(m.Group.Members, m.Me) > slices.Index(m.Group.Members, msg.From):
		return Out{Refused: fmt.Sprintf("%s asks for it too, for %s, and comes first in the group's members", msg.From, msg.Has.Run.Title())}
	case msg.Why != "":
		return Out{Refused: msg.From + " says no: " + msg.Why}
	case was != nil && was.ID != m.State.Mine.ID: // it hasn't heard that one is over
		return Out{Send: []Message{m.message(Over, msg.From, *was), m.ask(msg.From)}}
	}
	return Out{} // both ask, and this machine comes first: it goes on, and the other one gives up
}
