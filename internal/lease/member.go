package lease

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Wire takes messages to the other members of the group, through the Upkeep server.
type Wire interface {
	// Send sends a message, or does not: any may get lost, and is sent again. It never waits.
	Send(Message)
	// Down says why this machine cannot send any now, or nothing if it can.
	Down() string
}

// Member is this machine in its group. It keeps its State in a file, which is written before anything that follows from it
// is sent or is heard of.
type Member struct {
	path   string
	wire   Wire
	log    *slog.Logger
	forgot func(l Lease, told string) error
	me     string
	group  Group // as it was when the member joined, and not to be changed
	alone  bool  // there is nobody to ask

	mu      sync.Mutex // guards what follows
	machine Machine
	refused string
	unsaid  time.Time // when it was last logged that the file cannot be written
	lost    string    // why the last change could not be written down, or nothing if it could
	strange map[string]Strange

	view atomic.Pointer[View]
}

// View is what a member knows at one moment.
type View struct {
	State          // not to be changed
	Refused string // why another member says no to Mine, if that is no use waiting for
	Waits   string // what it waits for otherwise, as long as it asks
	// Those that have not answered, as long as it asks.
	Mute []string
	// Those that have noted the lease of a third one, which may have got it since this machine had it. See Machine.Third.
	Third string
	// Why the file cannot be written, or nothing if it can. Until it can, the machine answers nobody.
	Lost string
	// Those whose leases this machine has noted, and that are not members any more: see State.Dropped. Nobody gets the
	// lease from this machine while there are any (decision 43).
	Gone []string
	// The members whose last message counted for nothing, as one of the two has another key for the other, by name.
	Strange map[string]Strange
	Changed <-chan struct{}

	changed chan struct{}
}

// Strange is such a message: see OtherKeyError.
type Strange struct {
	Key  keys.Hash
	Mine bool // Key is the one that it has for this machine
	At   time.Time
}

const (
	askEvery  = 5 * time.Second // messages may get lost
	openEvery = 5 * time.Minute // as in "Groups and leases" in docs/architecture.md
)

// ReadState reads a State from data, which was read from path, as Join does.
func ReadState(path string, data []byte) (State, error) {
	var s State
	err := durable.DecodeJSON(path, data, &s)
	return s, usable(path, s, err)
}

// usable says what is wrong with a State that was read from path, and what to do about that, or nothing if it can be used.
func usable(path string, s State, err error) error {
	switch {
	case err == nil && s.Format != Format:
		err = fmt.Errorf("%s has format %d, and this version of the agent knows %d", path, s.Format, Format)
	case err == nil && !s.sound():
		err = fmt.Errorf("%s makes no sense", path)
	}
	if err != nil {
		return fmt.Errorf("%w. This file says whether this machine has its group's lease, and whose it said yes to. If a newer version of "+
			"the agent wrote it, install that one. If it is damaged, look at the machine first, and see with sudo upkeep-agent lease on the others "+
			"that none of them has the lease, also one that was taken out of the group. Then delete the file: if this machine had the lease, "+
			"the other members tell it", err)
	}
	return nil
}

// Join reads a member's State, and takes in that the agent has started. A machine in no group is the only member of its own.
//
// forgot is called when it turns out that the machine had a lease that it has forgotten, or may have had it, before that is
// written down. told is the member that says so, or nothing if the machine's own file does. Nothing may take the machine down
// then, until somebody has looked at it. It may be called at any time, and must not call the Member.
func Join(path, me, bootID string, g Group, w Wire, log *slog.Logger, forgot func(l Lease, told string) error) (*Member, error) {
	m := &Member{path: path, wire: w, log: log, forgot: forgot, me: me, group: g,
		machine: Machine{Me: me, BootID: bootID, Group: g, NewID: func() string { return strings.ToLower(rand.Text()) }}}
	m.alone = len(m.machine.others()) == 0
	s := &m.machine.State
	err := durable.ReadJSON(path, s)
	if errors.Is(err, fs.ErrNotExist) {
		*s, err = State{Format: Format}, nil
	}
	if err := usable(path, *s, err); err != nil {
		return nil, err
	}
	m.publish()
	return m, m.do((*Machine).Start)
}

func (s State) sound() bool {
	for _, l := range s.Notes {
		if !l.sound() {
			return false
		}
	}
	return s.Mine == nil && !s.Held && !s.Again && !s.Forgot && len(s.Instead) == 0 && len(s.Yes) == 0 ||
		s.Mine != nil && s.Mine.sound() && !(s.Held && s.Again)
}

// Run sends again what may have got lost, until ctx ends.
func (m *Member) Run(ctx context.Context) {
	tick, last := time.NewTicker(askEvery), time.Now()
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			m.mend()
			if now.Sub(last) >= openEvery {
				last = now
				m.Connected()
			} else {
				m.send((*Machine).Asks)
			}
		}
	}
}

// mend finds out whether the file can be written again, if it could not.
func (m *Member) mend() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lost != "" && durable.WriteJSON(m.path, m.machine.State) == nil {
		m.lost = ""
		m.publish()
	}
}

// Connected is for when messages can be sent again: other members may have waited for that.
func (m *Member) Connected() {
	m.send((*Machine).Asks)
	m.send((*Machine).Opens)
}

func (m *Member) send(what func(*Machine) []Message) {
	m.mu.Lock()
	all := what(&m.machine)
	m.mu.Unlock()
	for _, msg := range all {
		m.wire.Send(msg)
	}
}

// Open says what a sealed message says, if it is from the machine that it says it is from, and for this one.
func (m *Member) Open(s Sealed) (Message, error) {
	msg, err := s.open(m.me, m.group, m.View().Keys)
	if other, ok := errors.AsType[*OtherKeyError](err); ok {
		m.shows(other.Member, &Strange{other.Shown, other.Mine, time.Now()})
	} else if err == nil {
		m.shows(msg.From, nil)
	}
	return msg, err
}

// shows notes that a member's message could not count, as one of the two has another key for the other, or, with nil, that one did.
func (m *Member) shows(member string, other *Strange) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, was := m.strange[member]; other == nil && !was {
		return
	}
	all := map[string]Strange{}
	maps.Copy(all, m.strange) // a View has the one before
	delete(all, member)
	if other != nil {
		all[member] = *other
	}
	m.strange = all
	m.publish()
}

// Receive takes in a message from another member. If it cannot be written down, it is as good as lost.
func (m *Member) Receive(msg Message) {
	err := m.do(func(x *Machine) Out { return x.Take(msg) })
	if err == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.unsaid) >= time.Minute {
		m.unsaid = time.Now()
		m.log.Warn("a message about the lease is lost, because it could not be written down", "from", msg.From, "error", err)
	}
}

// Want begins to ask for the lease, unless the machine has it or wants it already: see View.
func (m *Member) Want(run runner.RunID, by string) error {
	return m.do(func(x *Machine) Out {
		if x.State.Mine != nil {
			return Out{}
		}
		return x.Want(run, plain(by), time.Now())
	})
}

// Keep is for a machine that may be down or half changed. If it knows of no lease of its own, it says no to everybody from
// now on, and asks for it.
func (m *Member) Keep(run runner.RunID, by string, since time.Time) error {
	return m.do(func(x *Machine) Out { return x.Keep(run, plain(by), since) })
}

// Anew asks the others again for the lease that this machine has. What they said before does not count.
func (m *Member) Anew() error { return m.do((*Machine).Anew) }

// Over ends this machine's lease if it is that one: it is known to be healthy, or has changed nothing.
func (m *Member) Over(that func(Lease) bool) error {
	return m.do(func(x *Machine) Out {
		if x.State.Mine == nil || !that(*x.State.Mine) {
			return Out{}
		}
		return x.Done()
	})
}

// Forget ends this machine's note of the lease of o, on root's word: see Machine.Forget. It says which lease that was, and
// false if there was none.
func (m *Member) Forget(o string) (Lease, bool, error) {
	var l Lease
	var ok bool
	err := m.do(func(x *Machine) Out {
		l, ok = x.State.Notes[o]
		return x.Forget(o)
	})
	return l, ok, err
}

// plain is a name as sound takes it.
func plain(by string) string {
	by = strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return '?'
		}
		return c
	}, strings.ToValidUTF8(by, "?"))
	for len(by) > maxBy {
		by = strings.ToValidUTF8(by[:maxBy], "")
	}
	return by
}

// Down says why this machine cannot ask the others now, or nothing if it can, or if there are none.
func (m *Member) Down() string {
	if m.Alone() {
		return ""
	}
	return m.wire.Down()
}

// Alone says whether there is nobody to ask. It takes no lock, so it reads nothing in machine: Machine.Do writes all of
// it back when a change cannot be written down.
func (m *Member) Alone() bool { return m.alone }

// View is what the member knows now. It never waits.
func (m *Member) View() View { return *m.view.Load() }

func (m *Member) publish() {
	v := &View{State: m.machine.State.clone(), Refused: m.refused, Lost: m.lost, Gone: m.machine.dropped(), Strange: m.strange, changed: make(chan struct{})}
	v.Changed = v.changed
	if v.Mine != nil && !v.Held {
		v.Waits, v.Mute, v.Third = m.machine.Waits(), m.machine.mute(), m.machine.Third()
	}
	if was := m.view.Swap(v); was != nil {
		close(was.changed)
	}
}

// do changes the machine, and makes known what came of it.
func (m *Member) do(what func(*Machine) Out) error {
	m.mu.Lock()
	var out Out
	was := m.View()
	_, err := m.machine.Do(func(x *Machine) Out {
		out = what(x)
		return out
	}, func(s State) error {
		if out.Forgot != nil {
			if err := m.forgot(*out.Forgot, out.Told); err != nil {
				return err
			}
		}
		return durable.WriteJSON(m.path, s)
	})
	if err != nil {
		m.lost = err.Error()
		m.publish()
		m.mu.Unlock()
		return err
	}
	if out.Changed {
		m.lost = ""
	}
	now := m.machine.State
	if out.Refused != "" {
		m.refused = out.Refused
	} else if now.Mine == nil || now.Held || was.Mine == nil || was.Mine.ID != now.Mine.ID {
		m.refused = ""
	}
	if out.Changed {
		m.say(was.State, now, out)
	}
	m.publish()
	m.mu.Unlock()
	for _, msg := range out.Send {
		m.wire.Send(msg)
	}
	return nil
}

// say logs what has changed, for whoever wants to know later who had the lease when.
func (m *Member) say(was, now State, out Out) {
	for _, o := range slices.Sorted(maps.Keys(now.Notes)) {
		if l := now.Notes[o]; was.Notes[o].ID != l.ID {
			m.log.Info("said yes: "+o+" may have the lease "+l.Purpose(), "member", o, "lease", l.ID, "by", l.By)
		}
	}
	for _, o := range slices.Sorted(maps.Keys(was.Notes)) {
		if _, ok := now.Notes[o]; !ok && o != out.Unnoted { // whoever asked root's word says so
			m.log.Info("the lease of "+o+" "+was.Notes[o].Purpose()+" is over", "member", o, "lease", was.Notes[o].ID)
		}
	}
	if m.Alone() {
		return
	}
	mine := now.Mine
	switch {
	case out.Forgot != nil:
		says := ""
		if out.Told != "" {
			says = out.Told + " says so. "
		}
		m.log.Warn("this machine had the lease "+out.Forgot.Purpose()+", or may have had it, and does not know how that ended. "+says+"It asks for it again",
			"lease", mine.ID, "by", out.Forgot.By, "member", out.Told)
	case now.Held && !was.Held:
		m.log.Info("this machine has the lease "+mine.Purpose(), "lease", mine.ID, "by", mine.By)
	case now.Again && (was.Mine == nil || was.Mine.ID != mine.ID):
		m.log.Info("this machine had the lease "+mine.Purpose()+", and asks for it again", "lease", mine.ID, "by", mine.By)
	case now.Again && was.Held:
		m.log.Warn("this machine has the lease "+mine.Purpose()+", and has not noted a yes to it from every member, as when a member came in, or after an upgrade of an older agent. "+
			"It asks for it again",
			"lease", mine.ID, "by", mine.By)
	case mine == nil && (was.Held || was.Again):
		m.log.Info("this machine's lease "+was.Mine.Purpose()+" is over", "lease", was.Mine.ID)
	}
}
