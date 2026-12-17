// Package lease lets one member of a group be down at a time (decision 31, and "Groups and leases" in
// docs/architecture.md).
//
// The lease is every other member's yes. Before a machine may go down, it writes down that it wants to, and asks every
// other member. A member says yes only if it neither has the lease nor wants it, and first writes down whom it says yes
// to. When the machine is healthy again, it writes down that its lease is over, and says so to whoever asks.
//
// Until a member has heard that a lease it has noted is over, it says yes to nobody and doesn't get the lease itself. It
// asks the machine whose lease it is. So a machine that has lost its files hears from any other member that it had the
// lease.
//
// Machine only decides. It sends and writes nothing itself, so the test that tries every order of events runs the code
// that the agent runs. Use it through Do, which has its State on the disk before anything that it gave is sent or is
// acted on.
//
// What it relies on is in docs/architecture.md too:
//   - A message is from the machine that it says it is from.
//   - From when a machine asks for the lease until it is over, at most one machine of the group loses its State or gets an
//     older one back, and that one boots when it does.
//   - While a machine has the lease, it stays in the group, and no other that has one comes in.
//
// It relies on nothing else. Messages may be lost, late, doubled or in any order, because the Upkeep server passes them
// on, and that may be in somebody else's hands.
package lease

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/runner"
)

// Lease is one time that a machine has the lease, or wants it.
type Lease struct {
	ID    string       `json:"id"`  // random: no two are ever the same
	Run   runner.RunID `json:"run"` // what it is for
	By    string       `json:"by"`  // who asked for that run
	Since time.Time    `json:"since"`
}

// ByHand is the job of a lease that root took to work on the machine (decision 33).
const ByHand = "lease"

// purpose is what a lease is for, as a person reads it.
func (l Lease) purpose() string {
	if l.Run.Job == ByHand {
		return "to work on it by hand"
	}
	return "for " + l.Run.Title()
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
	// The machine had the lease before it booted, and asks for it Again.
	Again bool `json:"again,omitempty"`
	// The IDs of this machine's last leases that are over, the newest last.
	Past []string `json:"past,omitempty"`
	// The last lease of each other member that this machine said yes to, until it has heard that it is over.
	Notes map[string]Lease `json:"notes,omitempty"`
}

const (
	// Format is that of the State that this version of the agent writes.
	Format = 1
	// maxPast is how many leases a machine remembers, also those that it asked for and didn't get. If another member is
	// away while this one asks more often than that, it may still have noted an older one. Then this machine takes that
	// for one that it has forgotten, which is safe, and a nuisance.
	maxPast = 1000
)

// Kind says what a Message is.
type Kind string

// The kinds of messages.
const (
	Ask  Kind = "ask"  // may I have this lease?
	Yes  Kind = "yes"  // the answer to one Ask
	No   Kind = "no"   // the same
	Open Kind = "open" // I have noted this lease of yours; is it over?
	Over Kind = "over" // this lease of mine is over
)

// Message is what one member tells another.
type Message struct {
	Kind  Kind   `json:"kind"`
	Block string `json:"block"` // the hash of the sender's group block
	From  string `json:"from"`
	To    string `json:"to"`
	Lease Lease  `json:"lease"` // the one that it is about; for Yes and No the one that was asked for

	// No: the lease that stands in the way, and whose it is. Either the sender has or wants it, and Held says which; or
	// the sender has noted it. Without one, the sender's group block is another.
	Has   *Lease `json:"has,omitempty"`
	Whose string `json:"whose,omitempty"`
	Held  bool   `json:"held,omitempty"`
}

var (
	leaseID = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
	jobName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

// sound says whether a lease that came in a message is one that a machine can have made. What is in it is shown to
// people, and what a script or a terminal could take for more than text has no place there.
func (l Lease) sound() bool {
	return leaseID.MatchString(l.ID) && jobName.MatchString(l.Run.Job) && len(l.By) <= 200 && !strings.ContainsFunc(l.By, func(c rune) bool { return !unicode.IsPrint(c) })
}

// Group is what a machine has to know about its group.
type Group struct {
	Members []string
	Block   string // the hash of the group block, with its name and its members
}

// Machine is one member of a group.
type Machine struct {
	Me     string
	BootID string
	Group  Group
	State  State
	yes    map[string]bool   // who has said yes to State.Mine, as far as this process has heard
	waits  map[string]string // what each of the others that said no waits for
}

// Do changes a machine, such as with Take, and has write put its State on the disk if that has changed. If it can't,
// nothing has happened: the message is lost, and whoever sent it sends it again.
func (m *Machine) Do(what func(*Machine) Out, write func(State) error) (Out, error) {
	was := *m
	was.State, was.yes, was.waits = m.State.clone(), maps.Clone(m.yes), maps.Clone(m.waits)
	out := what(m)
	if out.Changed {
		if err := write(m.State); err != nil {
			*m = was
			return Out{}, err
		}
	}
	return out, nil
}

func (s State) clone() State {
	if s.Mine != nil {
		l := *s.Mine
		s.Mine = &l
	}
	s.Notes, s.Past = maps.Clone(s.Notes), slices.Clone(s.Past)
	return s
}

// Out is what comes of something: what to write down, then what to send.
type Out struct {
	Changed bool // State has to be written down before anything else happens: see Do
	Send    []Message
	Got     bool   // the machine has the lease now
	Refused string // why it can't have it now: it gives up, and whoever uses it calls Done
	// Another member has noted a lease of this machine's that this one doesn't know. It had the lease, or may have had it,
	// when it lost its State. So it has it again, until somebody has looked at the machine.
	Forgot bool
}

func (m *Machine) others() []string {
	return slices.DeleteFunc(slices.Clone(m.Group.Members), func(o string) bool { return o == m.Me })
}

// message starts one about a lease.
func (m *Machine) message(k Kind, to string, l Lease) Message {
	return Message{Kind: k, Block: m.Group.Block, From: m.Me, To: to, Lease: l}
}

// open are the members with a lease that this machine has noted, and hasn't heard is over. One that was taken out of the
// group doesn't count: whoever did that says that it is gone, or has no lease.
func (m *Machine) open() []string {
	return slices.DeleteFunc(m.others(), func(o string) bool { _, ok := m.State.Notes[o]; return !ok })
}

// Opens asks the other members about their leases that this machine has noted. Send them now and then, and when the agent
// has connected: a message may have been lost, and a machine that was rebuilt while it had the lease hears of it so.
func (m *Machine) Opens() []Message {
	var all []Message
	for _, o := range m.open() {
		all = append(all, m.message(Open, o, m.State.Notes[o]))
	}
	return all
}

// Start is for a process that has just read the State. The machine asks for nothing any more: what it heard is gone, and
// whoever wants the lease asks anew. But if the machine has booted since it asked, it may be one that was restored from a
// backup of that moment, and that had the lease later on. Then it has it, until somebody has looked.
//
// A machine that has the lease still has it. If it has booted, that may be from a backup too, and its lease long over. So
// no step runs after a boot that the agent didn't ask for, and after one that took long only when it has the lease Again.
func (m *Machine) Start() Out {
	switch {
	case m.State.Mine == nil || m.State.Held:
		return Out{}
	case m.State.BootID != m.BootID:
		m.State.Held, m.State.Again = true, false
		return Out{Changed: true, Forgot: true}
	case m.State.Again:
		return Out{}
	}
	return m.Done()
}

// Want begins to ask for the lease. The machine may not have it or want it already. id has to be new and random.
func (m *Machine) Want(id string, run runner.RunID, by string, now time.Time) Out {
	m.State.Mine = &Lease{ID: id, Run: run, By: by, Since: now}
	m.State.Held, m.State.Again, m.State.BootID, m.yes, m.waits = false, false, m.BootID, map[string]bool{}, map[string]string{}
	return Out{Changed: true, Send: m.Asks()}
}

// Again asks for the lease anew for a machine that may have been restored from a backup of a moment when it had it. Others
// may have had the lease since. Until everybody has said yes again, the machine says no to them, whatever comes of it: it
// may be half changed. So it doesn't give up, and Done is only for when somebody has looked at it.
func (m *Machine) Again(id string) Out {
	was := *m.State.Mine
	m.over(was)
	out := m.Want(id, was.Run, was.By, was.Since)
	m.State.Again = true
	return out
}

// Asks is what to send, again and again until the machine has the lease or gives up: an Ask to every member that hasn't
// said yes, and Opens.
func (m *Machine) Asks() []Message {
	if m.State.Mine == nil || m.State.Held {
		return nil
	}
	all := m.Opens()
	for _, o := range m.silent() {
		all = append(all, m.message(Ask, o, *m.State.Mine))
	}
	return all
}

// silent are the members that haven't said yes.
func (m *Machine) silent() []string {
	return slices.DeleteFunc(m.others(), func(o string) bool { return m.yes[o] })
}

// Waits says what the machine still waits for while it asks, for a run that gives up.
func (m *Machine) Waits() string {
	var all, mute []string
	for _, o := range m.silent() {
		if why := m.waits[o]; why != "" {
			all = append(all, why)
		} else {
			mute = append(mute, o)
		}
	}
	if len(mute) > 0 {
		all = slices.Insert(all, 0, strings.Join(mute, " and ")+" didn't answer")
	}
	for _, o := range m.open() {
		if m.yes[o] {
			all = append(all, fmt.Sprintf("%s didn't say whether its lease %s is over", o, m.State.Notes[o].purpose()))
		}
	}
	return strings.Join(all, "; ")
}

// Done says that the machine's lease is over, or that it doesn't want it any more. Only call it for a lease that it had
// once the machine is known to be healthy.
func (m *Machine) Done() Out {
	if m.State.Mine == nil {
		return Out{}
	}
	was := *m.State.Mine
	m.over(was)
	m.State.Mine, m.State.Held, m.State.Again, m.yes, m.waits = nil, false, false, nil, nil
	out := Out{Changed: true}
	for _, o := range m.others() {
		out.Send = append(out.Send, m.message(Over, o, was))
	}
	return out
}

// over notes that a lease of this machine's is over.
func (m *Machine) over(l Lease) {
	past := append(slices.Clone(m.State.Past), l.ID)
	m.State.Past = past[max(0, len(past)-maxPast):]
}

// Take takes in a message from another machine.
func (m *Machine) Take(msg Message) Out {
	if msg.To != m.Me || msg.From == m.Me || !msg.Lease.sound() ||
		msg.Has != nil && !(msg.Has.sound() && slices.Contains(m.Group.Members, msg.Whose)) {
		return Out{}
	}
	member := slices.Contains(m.Group.Members, msg.From)
	if msg.Kind == Ask {
		return m.asked(msg, member)
	}
	if !member {
		return Out{}
	}
	switch msg.Kind {
	case Yes, No:
		return m.answered(msg)
	case Open:
		return m.askedAbout(msg)
	case Over:
		if l, ok := m.State.Notes[msg.From]; ok && l.ID == msg.Lease.ID {
			delete(m.State.Notes, msg.From)
			out := m.all()
			out.Changed = true
			return out
		}
	}
	return Out{}
}

func (m *Machine) asked(msg Message, member bool) Out {
	no := m.message(No, msg.From, msg.Lease)
	if !member || msg.Block != m.Group.Block {
		return Out{Send: []Message{no}}
	}
	if m.State.Mine != nil {
		no.Has, no.Whose, no.Held = m.State.Mine, m.Me, m.State.Held
		return Out{Send: []Message{no}}
	}
	if m.State.Notes[msg.From].ID == msg.Lease.ID { // it asks again
		return Out{Send: []Message{m.message(Yes, msg.From, msg.Lease)}}
	}
	if open := m.open(); len(open) > 0 {
		l := m.State.Notes[open[0]]
		no.Has, no.Whose = &l, open[0]
		return Out{Send: append([]Message{no}, m.Opens()...)}
	}
	if m.State.Notes == nil {
		m.State.Notes = map[string]Lease{}
	}
	m.State.Notes[msg.From] = msg.Lease
	return Out{Changed: true, Send: []Message{m.message(Yes, msg.From, msg.Lease)}}
}

func (m *Machine) answered(msg Message) Out {
	mine := m.State.Mine
	if mine == nil || m.State.Held || mine.ID != msg.Lease.ID || m.yes[msg.From] || m.yes == nil {
		return Out{} // the answer to another question, or to one from before this process began
	}
	if msg.Kind == Yes {
		m.yes[msg.From] = true
		return m.all()
	}
	has := msg.Has
	switch {
	case has == nil:
		return Out{Refused: fmt.Sprintf("the group block in the config of %s isn't the same as this machine's. `upkeep-agent check-config` shows "+
			"each one's hash; an agent uses a new config once it has been restarted", msg.From)}
	case msg.Whose != msg.From:
		m.waits[msg.From] = fmt.Sprintf("%s hasn't heard whether the lease that %s got %s is over", msg.From, msg.Whose, has.purpose())
	case msg.Held:
		return Out{Refused: fmt.Sprintf("%s has it since %s, %s, asked for by %s", msg.From, has.Since.Local().Format(time.DateTime), has.purpose(), has.By)}
	case slices.Index(m.Group.Members, m.Me) > slices.Index(m.Group.Members, msg.From):
		return Out{Refused: fmt.Sprintf("%s asks for it too, %s, and comes first in the group's members", msg.From, has.purpose())}
	}
	return Out{} // if both ask, this machine comes first: it goes on, and the other one gives up
}

// all gives the machine the lease if everybody has said yes, and it knows of no other lease that isn't over.
func (m *Machine) all() Out {
	if m.State.Mine == nil || m.State.Held || len(m.silent()) > 0 || len(m.open()) > 0 {
		return Out{}
	}
	m.State.Held, m.State.Again = true, false
	return Out{Changed: true, Got: true}
}

// askedAbout is for a member that has noted a lease of this machine's.
func (m *Machine) askedAbout(msg Message) Out {
	l, mine := msg.Lease, m.State.Mine
	if slices.Contains(m.State.Past, l.ID) {
		return Out{Send: []Message{m.message(Over, msg.From, l)}}
	}
	if mine != nil && (mine.ID == l.ID || m.State.Held) {
		return Out{} // it isn't over
	}
	if mine != nil { // it only asked for that one
		m.over(*mine)
	}
	m.State.Mine, m.State.Held, m.State.Again, m.State.BootID, m.yes, m.waits = &l, true, false, m.BootID, nil, nil
	return Out{Changed: true, Forgot: true}
}
