package lease

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/runner"
)

// post keeps what a member sends. Member.Run sends from its own goroutine, as the agent's wire is used.
type post struct {
	mu   sync.Mutex
	sent []Message
	down string
}

func (p *post) Send(m Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
}

func (p *post) Down() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.down
}

// kinds are the messages since the last time, such as "ask app02".
func (p *post) kinds() (all []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.sent {
		to, _, _ := strings.Cut(m.To, ".")
		all = append(all, string(m.Kind)+" "+to)
	}
	p.sent = nil
	return all
}

var pair = Group{Members: []string{"app01.example.com", "app02.example.com"}, Block: "block"}

func join(t *testing.T, path, me, boot string, g Group, p *post) (*Member, error) {
	t.Helper()
	return Join(path, me, boot, g, p, slog.New(slog.DiscardHandler), func(l Lease, _ string) error { p.Send(Message{Kind: "forgot", Lease: l}); return nil })
}

func TestMember(t *testing.T) {
	dir := t.TempDir()
	one, two := new(post), new(post)
	a, err := join(t, filepath.Join(dir, "a.json"), pair.Members[0], "1", pair, one)
	if err != nil {
		t.Fatal(err)
	}
	b, err := join(t, filepath.Join(dir, "b.json"), pair.Members[1], "1", pair, two)
	if err != nil {
		t.Fatal(err)
	}
	// carry takes what one has sent to the other.
	carry := func(from *post, to *Member) {
		sent := from.sent
		from.sent = nil
		for _, m := range sent {
			to.Receive(m)
		}
	}
	patch := runner.RunID{Job: "patch", Number: 7}
	was := a.View()
	// Whatever is in a name, it is only text for whoever reads it.
	if err := a.Want(patch, "k\x1b[1mabs\n"+strings.Repeat("ø", 200)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-was.Changed:
	default:
		t.Error("nobody hears that something has changed")
	}
	if v := a.View(); v.Held || v.Waits != "app02.example.com did not answer" || !strings.HasPrefix(v.Mine.By, "k?[1mabs?ø") || len(v.Mine.By) > maxBy || !v.Mine.sound() {
		t.Errorf("%+v", v)
	}
	if err := a.Want(runner.RunID{Job: "other"}, "root"); err != nil || a.View().Mine.Run != patch {
		t.Errorf("it wants another one at the same time: %v", err)
	}
	carry(one, b)
	carry(two, a)
	if v := a.View(); !v.Held || v.Waits != "" {
		t.Errorf("%+v", v)
	}

	// The same process or another one knows the same. A file that cannot be written leaves all as it was.
	if a, err = join(t, filepath.Join(dir, "a.json"), pair.Members[0], "1", pair, one); err != nil || !a.View().Held {
		t.Errorf("%+v, %v", a.View(), err)
	}
	if err := os.Mkdir(filepath.Join(dir, "a.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	all := func(Lease) bool { return true }
	if err := a.Over(all); err == nil || !a.View().Held || len(one.sent) > 0 {
		t.Errorf("%v, %+v, it sent %v", err, a.View(), one.sent)
	}
	if err := os.Remove(filepath.Join(dir, "a.json.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := a.Over(func(l Lease) bool { return l.ByHand() }); err != nil || !a.View().Held {
		t.Errorf("another lease is over: %v", err)
	}
	if err := a.Over(all); err != nil || a.View().Mine != nil {
		t.Errorf("%v, %+v", err, a.View())
	}
	if got := one.kinds(); !slices.Equal(got, []string{"over app02"}) {
		t.Errorf("it sent %v", got)
	}
	if v := b.View(); len(v.Notes) != 1 {
		t.Errorf("%+v", v)
	}
	b.Connected() // that message was lost
	carry(two, a)
	carry(one, b)
	if v := b.View(); len(v.Notes) != 0 {
		t.Errorf("%+v", v)
	}
}

// What is sent again, and when.
func TestMemberRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := new(post)
		m, err := join(t, filepath.Join(t.TempDir(), "lease.json"), pair.Members[0], "1", pair, p)
		if err != nil {
			t.Fatal(err)
		}
		go m.Run(t.Context())
		if err := m.Want(runner.RunID{Job: "patch", Number: 7}, "root"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		p.kinds()
		time.Sleep(10*time.Second + time.Millisecond)
		synctest.Wait()
		if got := p.kinds(); !slices.Equal(got, []string{"ask app02", "ask app02"}) {
			t.Errorf("it sent %v", got)
		}
		if err := m.Over(func(Lease) bool { return true }); err != nil {
			t.Fatal(err)
		}
		m.Receive(Message{Kind: Ask, Block: "block", From: pair.Members[1], To: pair.Members[0], Lease: Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}}})
		p.kinds()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := p.kinds(); !slices.Equal(got, []string{"open app02", "open app02"}) {
			t.Errorf("it sent %v", got)
		}
	})
}

// The machine had a lease that it has forgotten: that is noted before anything else.
func TestMemberForgot(t *testing.T) {
	path, p := filepath.Join(t.TempDir(), "lease.json"), new(post)
	var err error
	var m *Member
	full := errors.New("the disk is full")
	told := 0
	m, err = Join(path, pair.Members[0], "1", pair, p, slog.New(slog.DiscardHandler), func(l Lease, _ string) error {
		if _, err := os.Stat(path); err == nil || l.Run.Job != "patch" {
			t.Errorf("%+v, and lease.json: %v", l, err)
		}
		told++
		return full
	})
	if err != nil {
		t.Fatal(err)
	}
	open := Message{Kind: Open, Block: "block", From: pair.Members[1], To: pair.Members[0], Lease: Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}}}
	m.Receive(open)
	if told != 1 || m.View().Mine != nil || len(p.sent) > 0 {
		t.Errorf("it was told %d times, %+v, %v", told, m.View(), p.sent)
	}
	full = nil
	m.Receive(open)
	if v := m.View(); told != 2 || !v.Again || v.Mine.Run.Job != "patch" || !slices.Equal(p.kinds(), []string{"ask app02"}) {
		t.Errorf("it was told %d times, %+v", told, v)
	}
}

// A machine in no group has what it wants at once.
func TestMemberAlone(t *testing.T) {
	path, p := filepath.Join(t.TempDir(), "lease.json"), &post{down: "it has no connection"}
	alone := Group{Members: pair.Members[:1]}
	m, err := join(t, path, pair.Members[0], "1", alone, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Keep(runner.RunID{Job: "patch", Number: 7}, "root", time.Now()); err != nil || !m.Alone() || !m.View().Held || m.Down() != "" {
		t.Errorf("%+v, %v", m.View(), err)
	}
	// Once it is in a group, nobody there has said yes to that.
	if m, err = join(t, path, pair.Members[0], "1", pair, p); err != nil || m.View().Held || !m.View().Again || m.Down() == "" {
		t.Errorf("%+v, %v", m.View(), err)
	}
	if got := p.kinds(); !slices.Equal(got, []string{"ask app02"}) {
		t.Errorf("it sent %v", got)
	}
}

// A file that is not as the agent wrote it stops the agent: it may have said that the machine has the lease.
func TestMemberUnreadable(t *testing.T) {
	good := State{Format: Format, BootID: "1", Mine: &Lease{ID: "x", Run: runner.RunID{Job: "patch", Number: 1}, By: "root"}, Held: true}
	if !good.sound() {
		t.Fatalf("%+v", good)
	}
	for name, how := range map[string]func(*State){
		"held, and nothing is": func(s *State) { s.Mine = nil },
		"both":                 func(s *State) { s.Again = true },
		"no ID":                func(s *State) { s.Mine.ID = "" },
		"a name with a colour": func(s *State) { s.Mine.By = "\x1b[1mroot" },
		"a note without a job": func(s *State) { s.Notes = map[string]Lease{"app02.example.com": {ID: "x"}} },
	} {
		s := good.clone()
		how(&s)
		if s.sound() {
			t.Errorf("%s: %+v", name, s)
		}
	}
	for _, c := range []struct{ file, why string }{
		{"", "it is empty or cut off"},
		{`{"format": 1, "boot_id": "1", "held": true}`, "makes no sense"},
		{`{"format": 2, "boot_id": "1"}`, "has format 2, and this version of the agent knows 1"},
		{`{"format": 1, "boot_id": "1", "new": true}`, `unknown field "new"`},
	} {
		path := filepath.Join(t.TempDir(), "lease.json")
		if err := os.WriteFile(path, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := join(t, path, pair.Members[0], "1", pair, new(post))
		if err == nil || !strings.Contains(err.Error(), c.why) || !strings.Contains(err.Error(), "look at the machine first") {
			t.Errorf("%q: %v", c.file, err)
		}
	}
}

// Nothing that a State has is lost in its copy, or the file would say less than what the machine does.
func TestClone(t *testing.T) {
	s := State{Format: Format, BootID: "1", Mine: &Lease{ID: "x"}, Held: true, Yes: []string{"app02"}, Alone: true, Again: true, Forgot: true, Instead: []string{"a"}, Past: []string{"b"},
		Notes: map[string]Lease{"app02": {ID: "y"}}, Keys: map[string]keys.Hash{"app02": {1}}}
	v := reflect.ValueOf(s)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("this test does not know %s", v.Type().Field(i).Name)
		}
	}
	c := s.clone()
	if !reflect.DeepEqual(c, s) {
		t.Errorf("%+v", c)
	}
	c.Mine.ID, c.Instead[0], c.Past[0], c.Notes["app02"], c.Yes[0], c.Keys["app02"] = "z", "z", "z", Lease{}, "z", keys.Hash{2}
	if s.Mine.ID != "x" || s.Instead[0] != "a" || s.Past[0] != "b" || s.Notes["app02"].ID != "y" || s.Yes[0] != "app02" || s.Keys["app02"] != (keys.Hash{1}) {
		t.Errorf("a change to the copy changes %+v", s)
	}
}

// What a member writes in the journal of the leases that it noted: when root forgets one, not that it is over, and when one
// that is not a member any more says that its lease is over, that, also on a single.
func TestMemberSays(t *testing.T) {
	dir := t.TempDir()
	one, two := new(post), new(post)
	var said strings.Builder
	log := slog.New(slog.NewTextHandler(&said, nil))
	a, err := join(t, filepath.Join(dir, "a.json"), pair.Members[0], "1", pair, one)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "b.json")
	b, err := Join(path, pair.Members[1], "1", pair, two, log, func(Lease, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Want(runner.RunID{Job: "patch", Number: 1}, "root"); err != nil {
		t.Fatal(err)
	}
	ask := one.sent[len(one.sent)-1]
	b.Receive(ask)
	if _, ok, err := b.Forget(pair.Members[0]); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if s := said.String(); !strings.Contains(s, "said yes: app01.example.com may have the lease") || strings.Contains(s, "is over") {
		t.Errorf("the journal says\n%s", s)
	}

	b.Receive(ask) // it asks again
	said.Reset()
	b, err = Join(path, pair.Members[1], "1", Group{Members: pair.Members[1:]}, two, log, func(Lease, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	b.Receive(Message{Kind: Over, Block: pair.Block, From: pair.Members[0], To: pair.Members[1], Lease: ask.Lease})
	if s := said.String(); !strings.Contains(s, "the lease of app01.example.com for patch #1 is over") || len(b.View().Notes) > 0 {
		t.Errorf("the journal says\n%s", s)
	}
}

// A member that has got a key that this machine does not know is named, until a message of it can be believed again.
func TestMemberShows(t *testing.T) {
	one, was, is := newKey(t, "app01.example.com"), newKey(t, "app02.example.com"), newKey(t, "app02.example.com")
	m, err := join(t, filepath.Join(t.TempDir(), "a.json"), one.Name, "1", groupOf(one, was), new(post))
	if err != nil {
		t.Fatal(err)
	}
	to := one.Hash()
	opens := func(k *keys.Key) error {
		s, err := Seal(Message{Kind: Ask, Block: "b", From: k.Name, To: one.Name, ToKey: to}, k)
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Open(s)
		return err
	}
	before := m.View()
	begin := time.Now()
	if err := opens(is); err == nil || !strings.Contains(err.Error(), "sudo upkeep-agent add --new") {
		t.Fatal(err)
	}
	select {
	case <-before.Changed:
	default:
		t.Fatal("nobody hears of it")
	}
	v := m.View()
	if s := v.Strange[was.Name]; len(v.Strange) != 1 || s.Key != is.Hash() || s.Mine || s.At.Before(begin) || s.At.After(time.Now()) {
		t.Errorf("%+v", v.Strange)
	}
	if err := opens(was); err != nil {
		t.Fatal(err)
	}
	if len(m.View().Strange) != 0 || len(v.Strange) != 1 || len(before.Strange) != 0 {
		t.Errorf("%+v, and before %+v", m.View().Strange, v.Strange)
	}
	// The member may be the one that has an old line.
	to = is.Hash()
	if err := opens(was); err == nil || !strings.Contains(err.Error(), "and there: sudo upkeep-agent add --new") {
		t.Fatal(err)
	}
	if s := m.View().Strange[was.Name]; s.Key != to || !s.Mine {
		t.Errorf("%+v", s)
	}
}
