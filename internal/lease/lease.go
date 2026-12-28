// Package lease lets one member of a group be down at a time (decision 31, and "Groups and leases" in
// docs/architecture.md).
//
// The lease is every other member's yes. Before a machine may go down, it writes down that it wants to, and asks every
// other member. A member says yes only if it neither has the lease nor wants it, and first writes down whom it says yes
// to. When the machine is healthy again, it writes down that its lease is over, and says so to whoever asks.
//
// Until a member has heard that a lease it has noted is over, it says yes to nobody and does not get the lease itself. It
// asks the machine whose lease it is. So a machine that has lost its files hears from any other member that it had the
// lease.
//
// A machine has the lease only as long as it knows that for sure. After a boot it may be one that was restored, and its
// lease long over. So it says no to everybody, and asks them all again.
//
// Machine only decides. It sends and writes nothing itself, so the test that tries every order of events runs the code
// that the agent runs. Use it through Do, which has its State on the disk before anything that it gave is sent or is
// acted on.
//
// What it relies on is in docs/architecture.md too:
//   - A message is from the machine that it says it is from.
//   - From when a machine asks for the lease until it is over, at most one machine of the group loses its State or gets an
//     older one back, and that one boots when it does.
//   - A machine that is taken out of the group while it has the lease still counts for those that said yes to it, until
//     they hear that it is over or root says so (decision 43).
//
// One that comes into the group may have the lease of the group that it was in. A machine is sure of its lease only among
// those that said yes to it, so neither is sure of its own then (decision 58).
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
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Lease is one time that a machine has the lease, or wants it.
type Lease struct {
	ID    string       `json:"id"`  // random: no two are ever the same
	Run   runner.RunID `json:"run"` // what it is for
	By    string       `json:"by"`  // who asked for that run
	Since time.Time    `json:"since"`
}

// Gone says, for a person, that this machine said yes to the lease of o, which is not a member any more (decision 43).
func Gone(o string, l Lease) string {
	return fmt.Sprintf("this machine said yes to the lease of %s since %s, %s, asked for by %s, and has not heard that it is over, and %s is not "+
		"in the group's members any more", o, l.Since.Local().Format(time.DateTime+" MST"), l.Purpose(), l.By, o)
}

// JobByHand is the job of a lease that root took to work on the machine (decision 33). No job in a config has that name.
const JobByHand = "lease"

// ByHand says whether root took the lease to work on the machine (decision 33).
func (l Lease) ByHand() bool { return l.Run.Job == JobByHand }

// Purpose is what a lease is for, as a person reads it.
func (l Lease) Purpose() string {
	if l.ByHand() {
		return "to work on it by hand"
	}
	return "for " + l.Run.Title()
}

// State is what a machine knows about leases, as it is in lease.json. All of it is in one file, so that it is never half
// written.
type State struct {
	Format int    `json:"format"`
	BootID string `json:"boot_id"` // the machine's, when Mine was written
	// The lease that this machine has or wants. While it is here, the machine says no to everybody.
	Mine *Lease `json:"mine,omitempty"`
	// Every other member has said yes to Mine, and the machine has not booted since.
	Held bool `json:"held,omitempty"`
	// Who they were. A member that comes into the group later is not among them: it has not said yes, and may have a lease
	// of its own. Until it has, the machine is not sure of Mine, and these still count: they have noted it.
	Yes []string `json:"yes,omitempty"`
	// The machine was in no group when it got Mine, so nobody has said yes to it.
	Alone bool `json:"alone,omitempty"`
	// The machine had the lease, or may have had it, before it booted or lost its files, and asks for it again. It may be
	// half changed, so it does not give up.
	Again bool `json:"again,omitempty"`
	// The IDs that Mine had before that. They are not over until Mine is, also once the machine has Mine: if it loses its
	// files now, a member that has noted one of them is the only one to know.
	Instead []string `json:"instead,omitempty"`
	// The machine had forgotten Mine, or one of those, and another member told it. So Mine is not of the run that it names,
	// even if that is going on: a machine that was restored uses the same numbers again.
	Forgot bool `json:"forgot,omitempty"`
	// The IDs of this machine's last leases that are over, the newest last.
	Past []string `json:"past,omitempty"`
	// The last lease of each other member that this machine said yes to, until it has heard that it is over.
	Notes map[string]Lease `json:"notes,omitempty"`
	// The key that each of them had when it asked. Once such a machine has left the group, only this one says that it is
	// that machine that ends its lease.
	Keys map[string]keys.Hash `json:"keys,omitempty"`
}

const (
	// Format is that of the State that this version of the agent writes.
	Format = 1
	// maxPast is how many leases a machine remembers, also those that it asked for and did not get. If another member is
	// away while this one asks more often than that, it may still have noted an older one. Then this machine takes that
	// for one that it has forgotten, which is safe, and a nuisance.
	maxPast = 1000
	// maxInstead is how many IDs State.Instead has at most. A machine gets one more with each boot, until its lease is over.
	// If another member has noted an older one, it asks about that, and then that is in Instead again.
	maxInstead = 100
	// maxBy is how long the name of whoever asked may be, in bytes.
	maxBy = 200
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
	// The receiver's key, so that a message to a machine from before it was rebuilt with another key says nothing to it now.
	ToKey keys.Hash `json:"to_key"`
	Lease Lease     `json:"lease"` // the one that it is about; for Yes and No the one that was asked for
	// Ask: the IDs that the same lease had before: see State.Instead.
	Instead []string `json:"instead,omitempty"`

	// No: the lease that stands in the way, and whose it is. Either the sender has or wants it, and Held says which; or
	// the sender has noted it. Without one, the sender's group block is another.
	Has   *Lease `json:"has,omitempty"`
	Whose string `json:"whose,omitempty"`
	Held  bool   `json:"held,omitempty"`

	// The key that it was signed with, which was found to be the sender's.
	Key keys.Hash `json:"-"`
}

var (
	leaseID = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
	jobName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

// sound says whether a lease that came in a message is one that a machine can have made. What is in it is shown to
// people, and what a script or a terminal could take for more than text has no place there.
//
// The run's number counts too: a machine that has forgotten its lease numbers its next run of that job past it.
func (l Lease) sound() bool {
	return leaseID.MatchString(l.ID) && jobName.MatchString(l.Run.Job) && l.Run.Number >= 1 && l.Run.Number <= runner.MaxNumber &&
		len(l.By) <= maxBy && utf8.ValidString(l.By) && !strings.ContainsFunc(l.By, func(c rune) bool { return !unicode.IsPrint(c) })
}

// sound says the same of a message that came in, beside whom it is from and to. A lease that stands in the way may be of
// a machine that this one does not know as a member: one that the sender still has noted, though it was taken out of the
// group. Its name is shown, so it has to be one that a member can have.
func (msg Message) sound(members []string) bool {
	return msg.Lease.sound() && (msg.Has == nil || msg.Has.sound() && (slices.Contains(members, msg.Whose) || keys.NameProblem(msg.Whose) == "")) &&
		len(msg.Instead) <= maxInstead && !slices.ContainsFunc(msg.Instead, func(id string) bool { return !leaseID.MatchString(id) })
}

// Group is what a machine has to know about its group.
type Group struct {
	Members []string
	Block   string // the hash of the group block, with its name, its members and their keys
	// The keys of the agents that this machine's list has, and its own as it is in its file. A member that is not here has
	// none: nothing is sent to it, and nothing that says it is from it is taken.
	Keys map[string]keys.Hash
}

// Machine is one member of a group.
type Machine struct {
	Me     string
	BootID string
	Group  Group
	State  State
	NewID  func() string     // gives the next lease its ID: random, and never the same twice
	yes    map[string]bool   // who has said yes to State.Mine, as far as this process has heard
	waits  map[string]string // what each of the others that said no waits for
	third  map[string]bool   // which of them wait for the lease of a third member
}

// Do changes a machine, such as with Take, and has write put its State on the disk if that has changed. If it cannot,
// nothing has happened: the message is lost, and whoever sent it sends it again.
func (m *Machine) Do(what func(*Machine) Out, write func(State) error) (Out, error) {
	was := *m
	was.State, was.yes, was.waits, was.third = m.State.clone(), maps.Clone(m.yes), maps.Clone(m.waits), maps.Clone(m.third)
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
	s.Notes, s.Keys = maps.Clone(s.Notes), maps.Clone(s.Keys)
	s.Past, s.Instead, s.Yes = slices.Clone(s.Past), slices.Clone(s.Instead), slices.Clone(s.Yes)
	return s
}

// Out is what comes of something: what to write down, then what to send.
type Out struct {
	Changed bool // State has to be written down before anything else happens: see Do
	Send    []Message
	Got     bool // the machine has the lease now
	// Why it cannot have it now. If it only wants it, it gives up, and whoever uses it calls Done. If it asks Again, another
	// member has it, and nothing more may run on this one until somebody has looked.
	Refused string
	// A lease that the machine had when it lost its State, or may have had. So it asks for it Again, and nothing may run on
	// it until somebody has looked. It need not be Mine: see again.
	Forgot *Lease
	// The member that told of it, or nothing if the machine's own State did.
	Told string
	// The machine whose lease this one has stopped waiting for on root's word: see Forget. Whoever asked says so, and it
	// is not said to be over.
	Unnoted string
}

func (m *Machine) others() []string {
	return slices.DeleteFunc(slices.Clone(m.Group.Members), func(o string) bool { return o == m.Me })
}

// message starts one about a lease.
func (m *Machine) message(k Kind, to string, l Lease) Message {
	key, ok := m.Group.Keys[to]
	if !ok && !slices.Contains(m.Group.Members, to) {
		key = m.State.Keys[to]
	}
	return Message{Kind: k, Block: m.Group.Block, From: m.Me, To: to, ToKey: key, Lease: l}
}

// note keeps the lease that o asked for with that key.
func (m *Machine) note(o string, l Lease, key keys.Hash) {
	if m.State.Notes == nil {
		m.State.Notes = map[string]Lease{}
	}
	if m.State.Keys == nil {
		m.State.Keys = map[string]keys.Hash{}
	}
	m.State.Notes[o], m.State.Keys[o] = l, key
}

func (m *Machine) unnote(o string) {
	delete(m.State.Notes, o)
	delete(m.State.Keys, o)
}

// open are the members with a lease that this machine has noted, and has not heard is over. Those that were taken out of
// the group are dropped.
func (m *Machine) open() []string {
	return slices.DeleteFunc(m.others(), func(o string) bool { _, ok := m.State.Notes[o]; return !ok })
}

// Dropped are the machines whose leases this machine has noted, and has not heard are over, that are not among members:
// they were taken out of the group meanwhile, or the group out of the config. Each may be down in the middle of its run,
// so until it says that its lease is over, or root forgets it, this machine says no to everybody and does not get the lease
// itself (decision 43).
func (s State) Dropped(members []string) []string {
	var all []string
	for o := range s.Notes {
		if !slices.Contains(members, o) {
			all = append(all, o)
		}
	}
	slices.Sort(all)
	return all
}

func (m *Machine) dropped() []string { return m.State.Dropped(m.Group.Members) }

// Forget is root's word that a machine whose lease this one noted is gone for good, or that its lease is over (decision
// 43). This machine then says yes to the others again, and may get the lease itself, as far as it is up to it. A member
// that is forgotten is asked all the same, as long as it is in the group.
func (m *Machine) Forget(o string) Out {
	if _, ok := m.State.Notes[o]; !ok {
		return Out{}
	}
	m.unnote(o)
	out := m.all()
	out.Changed, out.Unnoted = true, o
	return out
}

// Opens asks the other members about their leases that this machine has noted. Send them now and then, and when the agent
// has connected: a message may have been lost, and a machine that was rebuilt while it had the lease hears of it so. Those
// that were dropped are asked too: one that still has this machine among its members says when its lease is over.
func (m *Machine) Opens() []Message {
	var all []Message
	for _, o := range append(m.open(), m.dropped()...) {
		all = append(all, m.message(Open, o, m.State.Notes[o]))
	}
	return all
}

// Start is for a process that has just read the State.
//
// Within one boot, a machine that has the lease still has it, unless a member is in its group now that has not said yes to
// it: the machine was in no group then, or the group has got a member since, or it is another group. That member may have
// a lease of its own, from the group that it was in. One that only wanted the lease does not any more: what it heard is
// gone, and whoever wants the lease asks anew.
//
// After a boot the State may be from a backup, and the lease long over. So the machine asks for it Again. If it only
// wanted it, it may have got it after that backup, so somebody has to look.
func (m *Machine) Start() Out {
	switch {
	case m.State.Mine == nil:
		return Out{}
	case m.State.BootID != m.BootID:
		had, l := m.State.Held || m.State.Again, *m.State.Mine
		out := m.again(l)
		if !had {
			out.Forgot = &l
		}
		return out
	}
	// One that said yes and is not a member any more has not said it, should it be one again: it may have let go of its note.
	yes := slices.DeleteFunc(slices.Clone(m.State.Yes), func(o string) bool { return !slices.Contains(m.others(), o) })
	out := Out{Changed: len(yes) != len(m.State.Yes)}
	m.State.Yes = yes
	switch {
	case m.State.Held && len(yes) < len(m.others()):
		// It has not booted, so nobody can have had the lease since, and those that said yes have noted it: it keeps its ID,
		// and their yes. Until the new member has said yes too, the machine is not sure, as after a boot.
		m.State.Held, m.State.Alone, m.State.Again = false, false, true
		m.said()
		return Out{Changed: true, Send: m.Asks()}
	case m.State.Held:
		return out
	case m.State.Again:
		m.said()
		got := m.all() // the others may have been taken out of the group since, and then there is nobody to ask
		got.Changed, got.Send = got.Changed || out.Changed, m.Asks()
		return got
	}
	return m.Done()
}

// said is ask for a process that has just read the State: what the others said to the process before it is gone, but for
// the yes of those in State.Yes, which is written down.
func (m *Machine) said() {
	m.ask()
	for _, o := range m.State.Yes {
		m.yes[o] = true
	}
}

// Want begins to ask for the lease. The machine may not have it or want it already.
func (m *Machine) Want(run runner.RunID, by string, now time.Time) Out {
	return m.want(Lease{Run: run, By: by, Since: now})
}

func (m *Machine) want(l Lease) Out {
	l.ID = m.NewID()
	m.State.Mine, m.State.Held, m.State.Yes, m.State.Alone, m.State.BootID = &l, false, nil, false, m.BootID
	m.ask()
	out := m.all() // there may be nobody to ask
	out.Changed, out.Send = true, m.Asks()
	return out
}

// ask forgets what the others have said: they are asked anew.
func (m *Machine) ask() {
	m.yes, m.waits, m.third = map[string]bool{}, map[string]string{}, map[string]bool{}
}

// again asks anew for a lease that the machine had, or may have had. Others may have had the lease since, so the answers
// that it got then do not count, and it gets a new ID. Until it is over, the machine says no to everybody.
//
// If it had two, they are one from now on. It is root's if one of them was: only root knows when that is over. The agent
// knows itself of the one that a job had, because that blocks it.
func (m *Machine) again(l Lease) Out {
	was, ids := m.State.Mine, m.State.Instead
	if was != nil && was.ID != l.ID {
		ids = append(ids, was.ID)
	}
	if l.ID != "" {
		ids = append(ids, l.ID)
	}
	if was != nil && was.ByHand() && m.State.Again {
		l = *was
	}
	m.State.Again, m.State.Instead = true, ids[max(0, len(ids)-maxInstead):]
	return m.want(l)
}

// Keep is for a machine that may be down or half changed, and whose State does not say that it has the lease: somebody
// deleted its file, or it was in no group when that began. It says no to everybody, and asks for the lease.
func (m *Machine) Keep(run runner.RunID, by string, since time.Time) Out {
	if m.State.Mine != nil {
		return Out{}
	}
	return m.again(Lease{Run: run, By: by, Since: since})
}

// Anew is for a machine that is to go on after nobody looked at it for a while: what the others said before that does not count.
func (m *Machine) Anew() Out {
	if m.State.Mine == nil {
		return Out{}
	}
	return m.again(*m.State.Mine)
}

// Asks is what to send, again and again until the machine has the lease or gives up: an Ask to every member that has not
// said yes, and Opens.
func (m *Machine) Asks() []Message {
	if m.State.Mine == nil || m.State.Held {
		return nil
	}
	all := m.Opens()
	for _, o := range m.silent() {
		ask := m.message(Ask, o, *m.State.Mine)
		ask.Instead = slices.Clone(m.State.Instead)
		all = append(all, ask)
	}
	return all
}

// silent are the members that have not said yes.
func (m *Machine) silent() []string {
	return slices.DeleteFunc(m.others(), func(o string) bool { return m.yes[o] })
}

// mute are the members that have not said anything since the machine has asked.
func (m *Machine) mute() []string {
	return slices.DeleteFunc(m.silent(), func(o string) bool { return m.waits[o] != "" })
}

// Third says which other members have noted the lease of a third one, and have not heard that it is over. So that one may
// have got it since this machine had it.
func (m *Machine) Third() string {
	var all []string
	for _, o := range m.silent() {
		if m.third[o] {
			all = append(all, m.waits[o])
		}
	}
	return strings.Join(all, "; ")
}

// Waits says what the machine still waits for while it asks, for a run that gives up.
func (m *Machine) Waits() string {
	var all []string
	for _, o := range m.silent() {
		if why := m.waits[o]; why != "" {
			all = append(all, why)
		}
	}
	if mute := m.mute(); len(mute) > 0 {
		said := []string{strings.Join(mute, " and ") + " did not answer"}
		// One that is silent may be down in the middle of its own run. Whoever reads this may think of taking it out of the
		// group, and needs to know that first.
		for _, o := range mute {
			if l, ok := m.State.Notes[o]; ok {
				said = append(said, fmt.Sprintf("this machine noted that %s has the lease since %s, %s, asked for by %s, and has not "+
					"heard that it is over", o, l.Since.Local().Format(time.DateTime+" MST"), l.Purpose(), l.By))
			}
		}
		all = slices.Insert(all, 0, said...)
	}
	for _, o := range m.open() {
		if m.yes[o] {
			all = append(all, fmt.Sprintf("%s did not say whether its lease %s is over", o, m.State.Notes[o].Purpose()))
		}
	}
	for _, o := range m.dropped() {
		all = append(all, Gone(o, m.State.Notes[o]))
	}
	return strings.Join(all, "; ")
}

// Done says that the machine's lease is over, or that it does not want it any more. Only call it for a lease that it had
// once the machine is known to be healthy.
func (m *Machine) Done() Out {
	if m.State.Mine == nil {
		return Out{}
	}
	out, l, ids := Out{Changed: true}, *m.State.Mine, append(slices.Clone(m.State.Instead), m.State.Mine.ID)
	m.over(ids)
	m.State = State{Format: m.State.Format, BootID: m.State.BootID, Past: m.State.Past, Notes: m.State.Notes, Keys: m.State.Keys}
	m.yes, m.waits, m.third = nil, nil, nil
	for _, o := range m.others() {
		for _, l.ID = range ids {
			out.Send = append(out.Send, m.message(Over, o, l))
		}
	}
	return out
}

// over notes that leases of this machine's are over.
func (m *Machine) over(ids []string) {
	past := append(slices.Clone(m.State.Past), ids...)
	m.State.Past = past[max(0, len(past)-maxPast):]
}

// Take takes in a message from another machine.
func (m *Machine) Take(msg Message) Out {
	if msg.To != m.Me || msg.From == m.Me || !msg.sound(m.Group.Members) {
		return Out{}
	}
	member := slices.Contains(m.Group.Members, msg.From)
	switch {
	case msg.Kind == Ask:
		return m.asked(msg, member)
	case msg.Kind == Over: // also from one that was dropped: it is over all the same
		if l, ok := m.State.Notes[msg.From]; ok && l.ID == msg.Lease.ID {
			m.unnote(msg.From)
			out := m.all()
			out.Changed = true
			return out
		}
	case !member:
	case msg.Kind == Yes || msg.Kind == No:
		return m.answered(msg)
	case msg.Kind == Open:
		return m.askedAbout(msg)
	}
	return Out{}
}

func (m *Machine) asked(msg Message, member bool) Out {
	no := m.message(No, msg.From, msg.Lease)
	if !member || msg.Block != m.Group.Block {
		return Out{Send: []Message{no}}
	}
	if m.State.Mine != nil {
		no.Has, no.Whose, no.Held = m.State.Mine, m.Me, m.State.Held || m.State.Again
		return Out{Send: []Message{no}}
	}
	if m.State.Notes[msg.From].ID == msg.Lease.ID { // it asks again
		out := Out{Changed: m.State.Keys[msg.From] != msg.Key, Send: []Message{m.message(Yes, msg.From, msg.Lease)}}
		if out.Changed { // it was restored, with another key
			m.note(msg.From, msg.Lease, msg.Key)
		}
		return out
	}
	same := func(o string) bool { return o == msg.From && slices.Contains(msg.Instead, m.State.Notes[o].ID) }
	if open := slices.DeleteFunc(m.open(), same); len(open) > 0 {
		l := m.State.Notes[open[0]]
		no.Has, no.Whose = &l, open[0]
		return Out{Send: append([]Message{no}, m.Opens()...)}
	}
	if gone := m.dropped(); len(gone) > 0 {
		l := m.State.Notes[gone[0]]
		no.Has, no.Whose = &l, gone[0]
		return Out{Send: append([]Message{no}, m.Opens()...)}
	}
	m.note(msg.From, msg.Lease, msg.Key)
	return Out{Changed: true, Send: []Message{m.message(Yes, msg.From, msg.Lease)}}
}

func (m *Machine) answered(msg Message) Out {
	mine := m.State.Mine
	if mine == nil || m.State.Held || mine.ID != msg.Lease.ID || m.yes[msg.From] {
		return Out{} // the answer to another question
	}
	if msg.Kind == Yes {
		m.yes[msg.From] = true
		return m.all()
	}
	has := msg.Has
	switch {
	case has == nil:
		why := fmt.Sprintf("the group block in the config of %s, or the key of a member in its list of machines, is not the same as here. `upkeep-agent check-config` shows "+
			"one hash of both, to compare; an agent uses new ones once it has been restarted", msg.From)
		if !m.State.Again {
			return Out{Refused: why}
		}
		m.waits[msg.From], m.third[msg.From] = why, false // this does not say that another one has the lease
	case msg.Whose != msg.From:
		m.third[msg.From] = true
		m.waits[msg.From] = fmt.Sprintf("%s has not heard whether the lease that %s got %s is over", msg.From, msg.Whose, has.Purpose())
	case msg.Held:
		return Out{Refused: fmt.Sprintf("%s has it since %s, %s, asked for by %s", msg.From, has.Since.Local().Format(time.DateTime+" MST"), has.Purpose(), has.By)}
	case !m.State.Again && slices.Index(m.Group.Members, m.Me) > slices.Index(m.Group.Members, msg.From):
		return Out{Refused: fmt.Sprintf("%s asks for it too, %s, and comes first in the group's members", msg.From, has.Purpose())}
	}
	return Out{} // if both ask, this machine comes first, or had it already: it goes on, and the other one gives up
}

// all gives the machine the lease if everybody has said yes, and it knows of no other lease that is not over.
func (m *Machine) all() Out {
	if m.State.Mine == nil || m.State.Held || len(m.silent()) > 0 || len(m.open()) > 0 || len(m.dropped()) > 0 {
		return Out{}
	}
	// Instead stays until Done. Whoever asks about one of them hears that it is over only once the run is: a machine that was
	// taken out of the group, and noted one, has nobody else to wait for (decision 43).
	m.State.Held, m.State.Yes, m.State.Alone, m.State.Again = true, m.others(), len(m.others()) == 0, false
	return Out{Changed: true, Got: true}
}

// askedAbout is for a member that has noted a lease of this machine's.
func (m *Machine) askedAbout(msg Message) Out {
	l, mine := msg.Lease, m.State.Mine
	if slices.Contains(m.State.Past, l.ID) {
		return Out{Send: []Message{m.message(Over, msg.From, l)}}
	}
	if mine != nil && (mine.ID == l.ID || m.State.Held || slices.Contains(m.State.Instead, l.ID)) {
		return Out{} // it is not over, or the question is an old one: everybody has said yes to Mine since
	}
	out := m.again(l)
	out.Forgot, out.Told, m.State.Forgot = &l, msg.From, true
	return out
}
