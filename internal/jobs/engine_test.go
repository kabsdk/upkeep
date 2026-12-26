package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// fakeCommands plays the command runner and systemd. A command takes its time, also when nobody follows it.
type fakeCommands struct {
	spool string

	// A test changes what follows before the agent starts, or with set while it runs.
	mu        sync.Mutex
	takes     time.Duration
	exits     map[string][]int  // what a step's commands give, one after the other, and 0 after that
	notes     map[string]string // what there is to say about a step's commands besides
	facts     map[string]string // what a step's commands write to their file with facts
	all       []*fakeCommand
	twice     bool
	unread    int    // how many times Last cannot tell
	notMade   int    // how many times a command's files cannot be made
	gone      string // a step whose program is not there
	full      string // a step whose commands' files cannot be made
	stopLate  int    // how many times Stop does not work
	over      int64  // how much there is to cut of a run's output
	trims     []string
	limits    []int64 // of the commands that were followed
	reboots   int     // how many times it was asked to reboot the machine
	staysUp   error   // why the machine does not reboot
	goingDown bool    // it is on its way down
	blind     int     // how many times nobody can tell whether it is
	unsure    error   // why nobody knows whether it does
	mayStart  int     // how many times following a command says that it may still start
	starts    func(*fakeCommand)
}

type fakeCommand struct {
	runner.Command
	name string
	ends time.Time
	exit runner.Exit
}

// called is the name of a command in a test: its step's, or for the checks of a group "peer app02" or "shared".
func called(c runner.Command) string {
	switch {
	case c.Argv[0] == "/shared", slices.Contains(c.Argv, "http://app.infra.example.com/"): // the guide's
		return "shared"
	case c.Peer != "":
		peer, _, _ := strings.Cut(c.Peer, ".")
		return "peer " + peer
	}
	return c.Step
}

// set changes how it plays while a run goes on.
func (f *fakeCommands) set(how func(f *fakeCommands)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	how(f)
}

func (f *fakeCommands) Dir(run runner.RunID) string { return filepath.Join(f.spool, run.String()) }

func (f *fakeCommands) find(run runner.RunID, n int) *fakeCommand {
	i := slices.IndexFunc(f.all, func(c *fakeCommand) bool { return c.Run == run && c.N == n })
	if i < 0 {
		return nil
	}
	return f.all[i]
}

func (f *fakeCommands) Last(run runner.RunID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unread > 0 {
		f.unread--
		return 0, errors.New("too many open files")
	}
	last := 0
	for _, c := range f.all {
		if c.Run == run {
			last = max(last, c.N)
		}
	}
	return last, nil
}

func (f *fakeCommands) Run(ctx context.Context, c runner.Command, out func(runner.Line)) (runner.Exit, error) {
	f.mu.Lock()
	name := called(c)
	if f.notMade > 0 || f.full == name {
		f.notMade--
		f.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		return runner.Exit{Code: -1}, fmt.Errorf("%w: no space left on device", runner.ErrNotMade)
	}
	if f.gone == name {
		f.mu.Unlock()
		return runner.Exit{Code: -1, NeverStarted: true}, fmt.Errorf("%s does not exist", c.Argv[0])
	}
	f.twice = f.twice || f.find(c.Run, c.N) != nil
	code := 0
	if e := f.exits[name]; len(e) > 0 {
		code, f.exits[name] = e[0], e[1:]
	}
	if facts := f.facts[name]; facts != "" {
		if err := os.WriteFile(filepath.Join(f.Dir(c.Run), fmt.Sprintf("%02d.facts", c.N)), []byte(facts), 0o600); err != nil {
			panic(err)
		}
	}
	e := exit(code)
	e.At, e.Note = time.Now().Add(f.takes), e.Note+f.notes[name]
	f.all = append(f.all, &fakeCommand{c, name, e.At, e})
	if f.starts != nil {
		f.starts(f.all[len(f.all)-1])
	}
	f.mu.Unlock()
	return f.Attach(ctx, c, 0, out)
}

func (f *fakeCommands) Attach(ctx context.Context, which runner.Command, _ int64, out func(runner.Line)) (runner.Exit, error) {
	f.mu.Lock()
	if f.mayStart > 0 {
		f.mayStart--
		f.mu.Unlock()
		return runner.Exit{Code: -1}, fmt.Errorf("%w: read-only file system", runner.ErrMayStart)
	}
	f.mu.Unlock()
	out(runner.Line{Text: fmt.Sprint("output of ", which.Run, " ", which.N)})
	for {
		f.mu.Lock()
		c := *f.find(which.Run, which.N)
		f.limits = append(f.limits, which.Limit)
		f.mu.Unlock()
		if !time.Now().Before(c.ends) {
			return c.exit, nil
		}
		select {
		case <-ctx.Done():
			return runner.Exit{Code: -1}, fmt.Errorf("%w; and more", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (f *fakeCommands) Stop(_ context.Context, run runner.RunID, n int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(run, n)
	if c == nil {
		return fs.ErrNotExist
	}
	if f.stopLate > 0 {
		f.stopLate--
		return errors.New("systemd did not answer")
	}
	if time.Now().Before(c.ends) {
		c.ends, c.exit = time.Now(), runner.Exit{Code: -1, Note: "stopped", At: time.Now()}
	}
	return nil
}

func (f *fakeCommands) Trim(run runner.RunID, limit int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trims = append(f.trims, fmt.Sprint("trim ", run, " to ", limit))
	if f.over < 0 {
		return 0, errors.New("no space left on device")
	}
	return f.over, nil
}

func (f *fakeCommands) Trimmed(run runner.RunID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trims = append(f.trims, fmt.Sprint(run, " in place"))
	return nil
}

func (f *fakeCommands) Reboot(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reboots++; f.staysUp != nil {
		return false, f.staysUp
	}
	if f.starts != nil {
		f.starts(nil)
	}
	return true, f.unsure
}

// rebooted is how many times it was asked to reboot the machine, also while a run goes on.
func (f *fakeCommands) rebooted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reboots
}

func (f *fakeCommands) GoingDown(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blind > 0 {
		f.blind--
		return false, errors.New("systemd-logind did not answer")
	}
	return f.goingDown, nil
}

// steps are the steps of the commands that ran, in order, with the exit codes that are not 0.
func (f *fakeCommands) steps() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.all {
		switch {
		case !c.exit.Exited:
			s = append(s, c.name+" "+c.exit.Note)
		case c.exit.Code != 0:
			s = append(s, fmt.Sprintf("%s=%d", c.name, c.exit.Code))
		default:
			s = append(s, c.name)
		}
	}
	return strings.Join(s, " ")
}

// machine is an agent's machine: its disk and what runs on it stay when the agent restarts.
type machine struct {
	t     *testing.T
	dir   string // the agent's, which has its runs in runs
	cfg   *agentconfig.Config
	cmds  *fakeCommands
	boot  string
	upFor time.Duration // how long the machine has been up
	zone  string        // the file with its time zone, which is UTC without one
	logs  io.Writer     // what the agent logs
	wire  lease.Wire    // to the other members of its group

	*Engine
	kill context.CancelFunc
	seen
}

// seen is what a watcher of the runs saw.
type seen struct {
	mu     sync.Mutex
	out    []string
	events []Event
}

func (s *seen) Event(v Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, v)
}

func (s *seen) Output(_ runner.RunID, _ int, l runner.Line) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out = append(s.out, l.Text)
}

// told is what it heard, one line for each event.
func (s *seen) told() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, v := range s.events {
		fmt.Fprintf(&b, "%s: %s\n", v.Run, v.Text)
	}
	return b.String()
}

// leases is what it heard of the group's lease, such as "k3s-1 taken, k3s-1 over".
func (s *seen) leases() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []string
	for _, v := range s.events {
		if v.Lease != "" {
			all = append(all, v.Run.String()+" "+v.Lease)
		}
	}
	return strings.Join(all, ", ")
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "upkeep")
	return &machine{t: t, dir: dir, cfg: testConfig(t), boot: "one", upFor: time.Hour, logs: io.Discard, wire: noServer{}, // the reboot limit is 2h
		cmds: &fakeCommands{spool: filepath.Join(dir, "runs"), takes: time.Second, exits: map[string][]int{}}}
}

// noServer is the wire of a machine that has no connection.
type noServer struct{}

func (noServer) Send(lease.Message) {}
func (noServer) Down() string       { return noConnection }

const noConnection = "this machine has no connection to the Upkeep server"

// up starts the agent. down stops it, and waits until it has.
func (m *machine) up() {
	m.t.Helper()
	ctx, kill := context.WithCancel(context.Background())
	e, err := open(&Engine{life: ctx, state: m.dir, cfg: m.cfg, commands: m.cmds, log: slog.New(slog.NewTextHandler(m.logs, nil)), bootID: m.boot,
		uptime: func() (time.Duration, error) { return m.upFor, nil }, zone: m.zone, watcher: &m.seen, wire: m.wire})
	if err != nil {
		kill()
		m.t.Fatal(err)
	}
	m.Engine, m.kill = e, kill
}

func (m *machine) down() {
	m.kill()
	m.Close()
}

// here is whoever waits for the answer, and goes nowhere.
func here() bool { return true }

func (m *machine) start(job string) runner.RunID {
	m.t.Helper()
	id, err := m.Start(job, "root", false, here)
	if err != nil {
		m.t.Fatal(err)
	}
	return id
}

func (m *machine) read(id runner.RunID) Run {
	m.t.Helper()
	var r Run
	if err := errors.Join(durable.ReadJSON(m.runFile(id), &r), r.usable(id)); err != nil {
		m.t.Fatal(err)
	}
	return r
}

// refuses checks that something was refused, and why.
func refuses(t *testing.T, err error, why string) {
	t.Helper()
	if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), why) {
		t.Errorf("err = %v, want it refused: %s", err, why)
	}
}

// atEnd is a watcher that asks something as it hears a run's end.
type atEnd struct {
	*seen
	ask func(Event)
}

func (a atEnd) Event(v Event) {
	a.seen.Event(v)
	if v.Result != "" {
		a.ask(v)
	}
}

// How a run ended can be asked afterwards, but nobody hears it from there while the run goes on, or before the watcher has.
func TestEndOf(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		m.cmds.exits["patch"] = []int{1}
		var told []Event
		m.watcher = atEnd{&m.seen, func(v Event) {
			told = append(told, v)
			if again, over := m.EndOf(v.Run); over || again.Result != "" {
				t.Errorf("%s's end is asked while it is told: %+v, %v", v.Run, again, over)
			}
		}}
		id := m.start("patch")
		if _, over := m.EndOf(id); over {
			t.Error("it goes on, and is over")
		}
		m.Wait()
		v, over := m.EndOf(id)
		if !over || len(told) != 1 || v.Result != Blocked || v.Text != told[0].Text || v.Bad != told[0].Bad || !v.At.Equal(m.read(id).Ended) {
			t.Errorf("%+v, %v, was told as %+v", v, over, told)
		}
		for _, id := range []runner.RunID{m.unblock(), {Job: "patch", Number: 9}} {
			m.Wait()
			if v, over := m.EndOf(id); !over || v.Result != "" {
				t.Errorf("%s: %+v, %v; nobody can know its end", id, v, over)
			}
		}
	})
}

func TestEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		m.cmds.exits["patch"] = []int{10}
		m.cmds.facts = map[string]string{"pre-check": "updates.pending=12\n", "post-check": "updates.pending=0\nsummary=12 packages installed\n"}
		id := m.start("patch")
		if now, ok := m.Current(); !ok || now != id || id.String() != "patch-1" {
			t.Errorf("Current = %v, %v", now, ok)
		}
		_, err := m.Start("backup", "root", false, here)
		refuses(t, err, "it is running patch #1, and runs one job at a time")
		m.Wait()
		r := m.read(id)
		if r.Result != RebootPending || r.By != "root" || m.cmds.steps() != "pre-check pre-check patch=10 post-check" || r.Ended.Sub(r.Started) < 4*time.Second {
			t.Errorf("%+v\n%s", r, m.cmds.steps())
		}
		if got := factsText(r.Facts); got != "pre-check updates.pending=12, post-check summary=12 packages installed, post-check updates.pending=0" || r.Facts.Dropped != "" {
			t.Errorf("facts: %+v", r.Facts)
		}
		begins := func(v Event) bool { return v.Begins }
		if !m.events[0].Begins || slices.ContainsFunc(m.events[1:], begins) {
			t.Errorf("which event is the run's first: %+v", m.events)
		}
		if len(m.out) != 4 || m.out[3] != "output of patch-1 4" {
			t.Errorf("output: %q", m.out)
		}
		c := m.cmds.all[1]
		if c.N != 2 || c.Step != "pre-check" || !slices.Equal(c.Argv, []string{"/pre-check", "b"}) || c.Timeout != 2*time.Minute-c.ends.Sub(m.cmds.all[0].ends) {
			t.Errorf("the second command: %+v", c)
		}
		if _, ok := m.Current(); ok {
			t.Error("it has ended, and is still the current one")
		}
		// Each job counts its own runs, also after a restart, and after somebody deleted agent.json.
		if id := m.start("backup"); id.String() != "backup-1" {
			t.Errorf("the first backup is %s", id)
		}
		m.Wait()
		m.down()
		m.up()
		if id := m.start("patch"); id.String() != "patch-2" {
			t.Errorf("the second patch is %s", id)
		}
		m.Wait()
		m.down()
		if err := os.Remove(m.agentFile()); err != nil {
			t.Fatal(err)
		}
		m.up()
		if id := m.start("patch"); id.String() != "patch-3" {
			t.Errorf("the third patch is %s", id)
		}
		m.Wait()
		if m.cmds.twice {
			t.Error("a command ran twice")
		}
		m.kill()
		_, err = m.Start("patch", "root", false, here)
		refuses(t, err, "the agent is stopping")
	})
}

// Whenever the agent stops and starts again, the same commands run, each once, with the same result.
func TestRestartAnywhere(t *testing.T) {
	for _, tc := range []struct {
		job   string
		exits map[string][]int
		want  Result
	}{
		{"patch", map[string][]int{"patch": {10}, "post-check": {1, 1}}, RebootPending},
		{"k3s", map[string][]int{"drain": {1, 12}, "uncordon": {1}}, Deferred},
		{"pg", map[string][]int{"check": {12}, "failback": {1, 1}}, Blocked},
		{"quiet", map[string][]int{"pre-check": {1}, "unsilence": {1}}, Failed},
		{"pg", map[string][]int{"patch": {never}, "failback": {1}}, Failed},
	} {
		t.Run(tc.job, func(t *testing.T) {
			run := func(t *testing.T, at, away time.Duration) (steps string, r Run) {
				synctest.Test(t, func(t *testing.T) {
					m := newMachine(t)
					for s, e := range tc.exits {
						m.cmds.exits[s] = slices.Clone(e)
					}
					m.up()
					id := m.start(tc.job)
					if at > 0 {
						time.Sleep(at)
						m.down()
						time.Sleep(away)
						m.up()
					}
					m.Wait()
					m.down()
					if m.cmds.twice {
						t.Error("a command ran twice")
					}
					steps, r = m.cmds.steps(), m.read(id)
				})
				return steps, r
			}
			tries := regexp.MustCompile(` in [0-9ms]+: `) // a step tries for longer if the agent was away meanwhile
			want, whole := run(t, 0, 0)
			if whole.Result != tc.want {
				t.Fatalf("%s: %s", whole.Result, whole.reason())
			}
			length := whole.Ended.Sub(whole.Started)
			for at := 500 * time.Millisecond; at < length; at += 500 * time.Millisecond {
				for _, away := range []time.Duration{time.Millisecond, 10 * time.Second} {
					if steps, r := run(t, at, away); steps != want || r.Result != whole.Result || tries.ReplaceAllString(r.reason(), ": ") != tries.ReplaceAllString(whole.reason(), ": ") || r.Held != whole.Held {
						t.Errorf("stopped after %s for %s: %s, %s: %s\nwant %s, %s: %s", at, away, steps, r.Result, r.reason(), want, whole.Result, whole.reason())
					}
				}
			}
		})
	}
}

func TestBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		m.cmds.exits["patch"] = []int{1}
		m.start("patch")
		m.Wait()
		for range 2 { // also after a restart
			_, err := m.Start("patch", "root", false, here)
			refuses(t, err, "patch needs the lease. The reason is patch #1, step patch: command 03, /patch: exit code 1. Look at the machine, then run upkeep-agent unblock on it")
			m.start("backup") // needs no lease
			m.Wait()
			m.down()
			if b := m.agent.blocked(); b.Step != "patch" {
				t.Errorf("it says that step %q failed", b.Step)
			}
			if err := os.Remove(m.agentFile()); err != nil { // the run's own file says it as well
				t.Fatal(err)
			}
			m.up()
		}
		m.down()
	})
}

// A patch that cannot be started has changed nothing, and nobody has to look at the machine.
func TestNeverStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		m.cmds.gone = "patch"
		id := m.start("pg")
		m.Wait()
		if r := m.read(id); r.Result != Failed || r.reason() != "step patch: command 05, /patch: could not be started: /patch does not exist; the step has changed nothing" || r.Held ||
			m.cmds.steps() != "pre-check failover failover check failback post-check" {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
		}
		m.cmds.gone = ""
		id = m.start("pg")
		m.Wait()
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("the next one: %s: %s", r.Result, r.reason())
		}
	})
}

func TestStartRefuses(t *testing.T) {
	m := newMachine(t)
	m.cfg.Group = &agentconfig.Group{Name: "app", Members: []string{"app01.example.com", "app02.example.com"}}
	m.up()
	defer m.down()
	_, err := m.Start("pacth", "root", false, here)
	refuses(t, err, `the config has no job "pacth"; its jobs are backup, k3s, move, patch, pg, quiet, reboot, unchecked`)
	_, err = m.Start("backup", "", false, here)
	refuses(t, err, "nobody is named who asks for it")
	// Two members at once is the one thing that must never happen.
	for job := range m.cfg.Jobs {
		if job == "backup" {
			continue
		}
		_, err = m.Start(job, "root", false, here)
		refuses(t, err, job+" needs the lease, and "+noConnection)
	}
	if len(m.cmds.all) != 0 {
		t.Errorf("ran %s", m.cmds.steps())
	}
}

func TestAbort(t *testing.T) {
	patch := runner.RunID{Job: "patch", Number: 1}
	second := 1500 * time.Millisecond // in the second command
	for _, tc := range []struct {
		name    string
		job     string
		at      time.Duration
		restart bool // the agent restarts right after the abort
		late    bool // systemd does not answer at first
		steps   string
		refused string
	}{
		{"a check", "patch", second, false, false, "pre-check pre-check stopped", ""},
		{"a check, and systemd does not answer at first", "patch", second, false, true, "pre-check pre-check stopped", ""},
		{"a check, and the agent restarts", "patch", second, true, true, "pre-check pre-check stopped", ""},
		{"a step with an undo", "k3s", second, false, false, "pre-check drain uncordon post-check", ""},
		{"a step with an undo, and the agent restarts", "k3s", second, true, false, "pre-check drain uncordon post-check", ""},
		{"too late", "patch", second + time.Second, false, false, "pre-check pre-check patch post-check", "patch #1 is past its point of no return, step patch: the machine may be half changed, so the run goes on to its end"},
		{"later still", "patch", second + 2*time.Second, false, false, "pre-check pre-check patch post-check", "past its point of no return"},
		{"another run", "backup", second, false, false, "dump copy", "patch #1 is not running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				refuses(t, m.Abort(t.Context(), patch, "root"), "patch #1 is not running")
				id := m.start(tc.job)
				time.Sleep(tc.at - 750*time.Millisecond)
				if tc.late {
					m.cmds.set(func(f *fakeCommands) { f.stopLate, f.takes = 3, time.Minute }) // from the second command on
				}
				time.Sleep(750 * time.Millisecond)
				target := id
				if tc.job == "backup" {
					target = patch
				}
				err := m.Abort(t.Context(), target, "root")
				if tc.refused != "" {
					refuses(t, err, tc.refused)
				} else if err != nil {
					t.Error(err)
				} else if r := m.read(id); r.AbortedBy != "root" {
					t.Error("it is not written down")
				} else if !tc.late && tc.job == "k3s" {
					refuses(t, m.Abort(t.Context(), id, "root"), "is being aborted already, by root")
				}
				if tc.restart {
					m.down()
					m.up()
				}
				m.Wait()
				m.down()
				want := Aborted
				if tc.refused != "" {
					want = Succeeded
				}
				r := m.read(id)
				if r.Result != want || m.cmds.steps() != tc.steps {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
				if tc.refused == "" && strings.Contains(m.told(), "an abort is refused") { // the second time, as it is on its way
					t.Errorf("it told\n%s", m.told())
				}
				if d := r.Ended.Sub(r.Started); tc.late && !tc.restart && d < 15*time.Second {
					t.Errorf("it asked systemd four times in %s", d)
				}
				refuses(t, m.Abort(t.Context(), id, "root"), "is not running")
			})
		})
	}
}

// While things are put back nobody can abort, and after the end there is nothing to abort.
func TestAbortRefused(t *testing.T) {
	c := testConfig(t)
	id := runner.RunID{Job: "k3s", Number: 2}
	r := testRun(c, "k3s")
	r.ID = id
	r.next(start)
	r.ended(exit(0), start)
	r.next(start)
	r.ended(exit(12), start)
	r.next(start)
	if _, err := r.abort("root", start); err == nil || err.Error() != "k3s #2 is ending already, as deferred, and is putting back what it did" {
		t.Errorf("err = %v", err)
	}
	r.ended(exit(0), start)
	r.next(start)
	r.ended(exit(0), start)
	if _, err := r.abort("root", start); err == nil || err.Error() != "k3s #2 has ended: deferred" {
		t.Errorf("err = %v", err)
	}
}

func TestMachineRebooted(t *testing.T) {
	for _, tc := range []struct {
		at   time.Duration
		want Result
		runs string
	}{
		{500 * time.Millisecond, Failed, "silence unsilence"},
		{3500 * time.Millisecond, Blocked, "silence hold pre-check patch"},
		{6500 * time.Millisecond, Failed, "silence hold pre-check patch post-check report unsilence unsilence release"},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			id := m.start("quiet")
			time.Sleep(tc.at)
			m.down()
			m.boot = "two"
			m.up()
			m.Wait()
			m.down()
			if r := m.read(id); r.Result != tc.want || !strings.Contains(r.reason(), "the machine rebooted") || r.BootID != "two" || m.cmds.steps() != tc.runs {
				t.Errorf("after %s: %s: %s: %s", tc.at, r.Result, r.reason(), m.cmds.steps())
			}
			m.up()
			_, err := m.Start("patch", "root", false, here)
			if blocked := tc.want == Blocked; blocked != (err != nil) {
				t.Errorf("after %s, the next patch: %v", tc.at, err)
			}
			m.Wait()
			m.down()
		})
	}
}

// What cannot be read cannot be carried on with, and is not taken for "all is well".
func TestUnreadable(t *testing.T) {
	for name, tc := range map[string]struct{ text, why string }{
		"empty":     {"", "run.json: it is empty or cut off"},
		"cut off":   {`{"format": 1, "run": {"job":`, "run.json: it is empty or cut off"},
		"two":       {`{"format": 1} {"format": 1}`, "run.json: there is more after its end"},
		"newer":     {`{"format": 2}`, "its run.json has format 2, and this version of the agent knows 1"},
		"another's": {`{"format": 1, "run": {"job": "patch", "number": 7}}`, "its run.json is patch-7's"},
		"nonsense":  {`{"format": 1, "run": {"job": "patch", "number": 1}, "step": 9}`, "its run.json makes no sense"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				id := m.start("patch")
				time.Sleep(500 * time.Millisecond)
				m.down()
				if err := os.WriteFile(m.runFile(id), []byte(tc.text), 0o600); err != nil {
					t.Fatal(err)
				}
				// The agent cannot carry on with the run. Its command still runs, and until it has ended nothing else does.
				for range 2 { // also after another restart
					m.up()
					_, err := m.Start("backup", "root", false, here)
					refuses(t, err, "it is running patch #1, and runs one job at a time")
					refuses(t, m.Abort(t.Context(), id, "root"), "the agent cannot carry on with patch #1, and only waits for its last command to end")
					m.down()
				}
				m.up()
				m.Wait()
				_, err := m.Start("patch", "root", false, here)
				refuses(t, err, tc.why)
				m.start("backup")
				m.Wait()
				m.down()
				if b := m.agent.blocked(); b == nil || b.Run != id {
					t.Errorf("blocked: %+v", b)
				}
				// Whoever watches hears how it ended, and that it has.
				ends := slices.DeleteFunc(m.events, func(v Event) bool { return v.Run != id || v.Result == "" })
				if len(ends) != 1 || ends[0].Result != Blocked || !strings.Contains(ends[0].Text, tc.why) {
					t.Errorf("it ended %d times: %+v", len(ends), ends)
				}
			})
		})
	}
	for name, text := range map[string]string{"cut off": `{"numbers": {`, "newer": `{"format": 2}`, "empty": ""} {
		m := newMachine(t)
		m.up()
		m.down()
		if err := os.WriteFile(m.agentFile(), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := open(&Engine{state: m.dir, cfg: m.cfg, commands: m.cmds}); err == nil || !strings.Contains(err.Error(), m.agentFile()) {
			t.Errorf("agent.json is %s: %v", name, err)
		}
	}
}

// A run that the agent cannot make sense of is refused as a whole, before anything relies on it.
func TestUsable(t *testing.T) {
	id := runner.RunID{Job: "k3s", Number: 15}
	for name, change := range map[string]func(r *Run){
		"no steps":                          func(r *Run) { r.Plan.Steps, r.Steps = nil, nil },
		"another number of records":         func(r *Run) { r.Steps = r.Steps[1:] },
		"a step before the first":           func(r *Run) { r.Step = -1 },
		"a step after the last":             func(r *Run) { r.Step = len(r.Steps) },
		"a command the step has not":        func(r *Run) { r.Next = 1 },
		"no such phase":                     func(r *Run) { r.Phase = "resting" },
		"putting back, and nobody says why": func(r *Run) { r.Step, r.Phase = 4, Back },
		"a time below zero":                 func(r *Run) { r.Used = -1 },
		"away for less than no time":        func(r *Run) { r.Away = -1 },
		"no room for less than no time":     func(r *Run) { r.Waited = -1 },
		"it never started":                  func(r *Run) { r.Started = time.Time{} },
		"tried again after the last pass":   func(r *Run) { r.Step, r.Try, r.Passed = 5, 4, r.Plan.Steps[5].Passes },
		"a command in no try":               func(r *Run) { r.Running = true },
		"a reboot asked for too often":      func(r *Run) { r.Step, r.Try, r.Running, r.RebootBy = 3, maxReboots+1, true, "patch" },
		"a reboot that nobody asked for":    func(r *Run) { r.Step, r.Try, r.Running = 3, 1, true },
		"in the middle of a reboot step":    func(r *Run) { r.Step, r.Try = 3, 1 },
		"putting back with another step":    func(r *Run) { r.Step, r.Phase, r.Early = 2, Back, Failed },
		"another step as the closing check": func(r *Run) { r.Step, r.Phase, r.Early = 4, Closing, Failed },
		"a step without commands":           func(r *Run) { r.Plan.Steps[2].Run = nil },
		"a command without a program":       func(r *Run) { r.Plan.Steps[2].Run[1] = nil },
		"a step without a timeout":          func(r *Run) { r.Plan.Steps[2].Timeout = 0 },
		"a reboot step with a command":      func(r *Run) { r.Plan.Steps[3].Run = [][]string{{"/x"}} },
		"a reboot step that is tried again": func(r *Run) { r.Plan.Steps[3].Every = 1 },
		"put back by a step before it":      func(r *Run) { r.Plan.Steps[4].Undo = 2 },
		"put back by itself":                func(r *Run) { r.Plan.Steps[4].Undo = 4 },
		"put back by no step":               func(r *Run) { r.Plan.Steps[4].Undo = 6 },
		"put back by a reboot":              func(r *Run) { r.Plan.Steps[1].Undo = 3 },
		"the lease is for no step":          func(r *Run) { r.Plan.LeaseTo = 7 },
		"the lease ends before it starts":   func(r *Run) { r.Plan.LeaseFrom = 9 },
		"no such point of no return":        func(r *Run) { r.Plan.NoReturn = 6 },
		"no such closing check":             func(r *Run) { r.Plan.Closing = 6 },
		"the closing check is not the last": func(r *Run) { r.Plan.Closing = 4 },
	} {
		r := testRun(testConfig(t), "k3s")
		if err := r.usable(id); err != nil {
			t.Fatal(err)
		}
		if change(r); r.usable(id) == nil {
			t.Errorf("%s: it is fine", name)
		}
	}
	for job := range testConfig(t).Jobs {
		if !testRun(testConfig(t), job).Plan.sound() {
			t.Errorf("the plan of %s is not", job)
		}
	}
}

// The files in testdata are what version 1 of the format looks like, which the first release fixes. From then on an agent must
// still read them after an update, and refuse what a newer one has added.
func TestFormat(t *testing.T) {
	id := runner.RunID{Job: "k3s", Number: 3}
	fresh := func(t *testing.T) *machine {
		m := newMachine(t)
		for from, to := range map[string]string{"agent.json": m.dir, "run.json": m.cmds.Dir(id)} {
			b, err := os.ReadFile(filepath.Join("testdata", from))
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.MkdirAll(to, 0o700), os.WriteFile(filepath.Join(to, from), b, 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	synctest.Test(t, func(t *testing.T) {
		m := fresh(t)
		m.up()
		m.Wait()
		m.down()
		// It was aborted, and its step uncordon waited for its second try.
		r := m.read(id)
		if r.Result != Aborted || r.By != "timer" || r.AbortedBy != "root" || factsText(r.Facts) != "pre-check updates.pending=12, drain pods=3" || r.Command != 5 ||
			!strings.HasPrefix(r.Steps[1].Warning, "command 02, /drain: ") ||
			m.cmds.steps() != "uncordon post-check" || !strings.HasPrefix(r.reason(), "aborted by root; a reboot is still needed: step pre-check asked for it") {
			t.Errorf("%+v: %s", r, m.cmds.steps())
		}
		if p := m.agent.Reboot; !r.IgnoreLimit || r.Pending == nil || p == nil || *p != *r.Pending || p.Run.String() != "patch-7" || p.Step != "patch" || p.Since.IsZero() {
			t.Errorf("ignoring the limit: %v; pending: %+v, and then %+v", r.IgnoreLimit, r.Pending, p)
		}
		if m.agent.Numbers["backup"] != 41 || m.agent.Current != nil {
			t.Errorf("%+v", m.agent)
		}
	})
	var blocked agentState
	if err := durable.ReadJSON("testdata/agent-blocked.json", &blocked); err != nil || len(blocked.Blocked) != 1 || blocked.blocked().Run.String() != "patch-8" ||
		blocked.blocked().Why == "" || blocked.blocked().Since.IsZero() || *blocked.blocked().Closing != "post-check" ||
		blocked.Reboot.Run.String() != "patch-7" || blocked.Reboot.BootID != "one" {
		t.Errorf("%+v, %v", blocked, err)
	}
	for name, change := range map[string]func(m *machine) string{
		"agent.json": func(m *machine) string { return filepath.Join(m.dir, "agent.json") },
		"run.json":   func(m *machine) string { return filepath.Join(m.cmds.Dir(id), "run.json") },
	} {
		synctest.Test(t, func(t *testing.T) {
			m := fresh(t)
			b, err := os.ReadFile(change(m))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(change(m), []byte(strings.Replace(string(b), "{", `{"lease_of": "app",`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			e, err := open(&Engine{life: t.Context(), state: m.dir, cfg: m.cfg, commands: m.cmds, log: slog.New(slog.DiscardHandler), watcher: &m.seen})
			if err == nil {
				e.Wait()
				_, err = e.Start("patch", "root", false, here)
			}
			if err == nil || !strings.Contains(err.Error(), `unknown field "lease_of"`) {
				t.Errorf("%s has something new: %v", name, err)
			}
		})
	}
}

// Without agent.json the agent finds out from its runs what it said.
func TestAgentFileGone(t *testing.T) {
	forget := func(m *machine) {
		m.t.Helper()
		if err := os.Remove(filepath.Join(m.dir, "agent.json")); err != nil {
			m.t.Fatal(err)
		}
	}
	t.Run("it was blocked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			m.cmds.exits["patch"] = []int{1}
			id := m.start("patch")
			m.Wait()
			m.start("backup")
			m.Wait()
			since := m.agent.blocked().Since
			m.down()
			forget(m)
			m.up()
			defer m.down()
			_, err := m.Start("k3s", "root", false, here)
			refuses(t, err, "The reason is patch #1, step patch: command 03, /patch: exit code 1.")
			if b := m.agent.blocked(); b.Run != id || !b.Since.Equal(since) {
				t.Errorf("%+v, want it since %s", b, since)
			}
		})
	})
	t.Run("a run was going on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			m.start("backup")
			m.Wait()
			id := m.start("patch")
			time.Sleep(2500 * time.Millisecond)
			m.down()
			forget(m)
			m.up()
			defer m.down()
			if now, ok := m.Current(); !ok || now != id {
				t.Errorf("Current = %v, %v", now, ok)
			}
			m.Engine.mu.Lock()
			if c := m.agent.Current.Closing; c == nil || *c != "post-check" {
				t.Error("it has forgotten the run's closing check")
			}
			m.Engine.mu.Unlock()
			m.Wait()
			if r := m.read(id); r.Result != Succeeded || m.cmds.twice || m.agent.blocked() != nil {
				t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
			}
		})
	})
	t.Run("a run cannot be read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			id := m.start("patch")
			m.Wait()
			m.down()
			forget(m)
			if err := os.WriteFile(m.runFile(id), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			m.up()
			defer m.down()
			m.Wait() // for its last command, which has ended
			_, err := m.Start("patch", "root", false, here)
			refuses(t, err, "agent.json is gone, and this run cannot be read")
		})
	})
	t.Run("a run has ended early", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.up()
			m.cmds.exits["copy"] = []int{1}
			id := m.start("backup")
			m.Wait()
			m.down()
			if r := m.read(id); r.Result != Failed {
				t.Fatalf("%s: %s", r.Result, r.reason())
			}
			forget(m)
			m.up()
			defer m.down()
			if m.agent.blocked() != nil {
				t.Errorf("%+v", m.agent.blocked())
			}
		})
	})
	t.Run("a run was never started", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			r := newRun(runner.RunID{Job: "patch", Number: 4}, m.cfg.Jobs["patch"], "root", m.boot, time.Now()).neverBegan(time.Now())
			if err := errors.Join(os.MkdirAll(m.cmds.Dir(r.ID), 0o700), os.MkdirAll(filepath.Join(m.cmds.spool, "lost+found-2"), 0o700)); err != nil {
				t.Fatal(err)
			}
			if err := durable.WriteJSON(filepath.Join(m.cmds.Dir(r.ID), "run.json"), r); err != nil {
				t.Fatal(err)
			}
			m.up()
			defer m.down()
			if id := m.start("patch"); id.Number != 5 {
				t.Errorf("the next one is %s", id)
			}
			m.Wait()
			if !strings.HasPrefix(m.cmds.steps(), "pre-check pre-check patch") {
				t.Errorf("ran %s", m.cmds.steps())
			}
		})
	})
}

// While the agent is blocked, another run cannot be carried on with. The reason of the first stays, and the other job has to
// be unblocked too.
func TestBlockedKeepsItsReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		m.cmds.exits["patch"] = []int{1}
		id := m.start("patch")
		m.Wait()
		backup := m.start("backup")
		m.down()
		if err := os.WriteFile(m.runFile(backup), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		m.Wait()
		m.down()
		if b := m.agent.blocked(); b == nil || b.Run != id || b.Why != "step patch: command 03, /patch: exit code 1" {
			t.Errorf("%+v", b)
		}
		if len(m.agent.Blocked) != 2 || m.agent.Blocked[1].Run != backup {
			t.Errorf("%+v", m.agent.Blocked)
		}
	})
}

// The disk may hang while a job is being started. If whoever asked has given up by then, it does not start, also not when the
// agent is being restarted meanwhile.
func TestGoneBeforeItStarts(t *testing.T) {
	const had, never = "kabs as root had stopped waiting before it could begin", "it never began, because the agent stopped or its disk was full"
	for name, why := range map[string]string{"the agent goes on": had, "the agent is stopping": never} {
		stops := why == never
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.exits["patch"] = []int{1}
				m.up()
				m.start("patch")
				m.Wait()
				ran, was := m.cmds.steps(), m.agent.blocked().Run
				left := func() bool {
					if stops {
						m.kill()
					}
					return false
				}
				for _, ask := range []func() (runner.RunID, error){
					func() (runner.RunID, error) { return m.Start("backup", "kabs as root", false, left) },
					func() (runner.RunID, error) { return m.Unblock("kabs as root", left) },
				} {
					id, err := ask()
					if err != nil {
						t.Fatal(err)
					}
					if stops {
						m.Close()
						m.up()
					}
					m.Wait()
					if r := m.read(id); r.Result != Aborted || r.reason() != why {
						t.Errorf("%s: %s: %s", id, r.Result, r.reason())
					}
					if _, ok := m.Current(); ok || m.cmds.steps() != ran || m.agent.blocked() == nil || m.agent.blocked().Run != was {
						t.Errorf("%s: ran %s; %+v", id, m.cmds.steps(), m.agent)
					}
				}
				m.down()
			})
		})
	}
}

// The journal may hang too, and whoever asked hears nothing until it has the first line.
func TestGoneWhileItIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.logs = slow{}
		m.up()
		synctest.Wait() // the clock stands still while tidy waits for the lock that Start holds
		asked := time.Now()
		id, err := m.Start("patch", "root", false, func() bool { return time.Since(asked) < 2*time.Second })
		if err != nil {
			t.Fatal(err)
		}
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Aborted || m.cmds.steps() != "" {
			t.Errorf("%s: %s: ran %s", r.Result, r.reason(), m.cmds.steps())
		}
	})
}

type slow struct{}

func (slow) Write(b []byte) (int, error) {
	time.Sleep(5 * time.Second)
	return len(b), nil
}

// full makes a run's file impossible to write, as on a full disk, until the function it gives is called.
func (m *machine) full(path string) (room func()) {
	m.t.Helper()
	inTheWay := path + ".tmp"
	if err := os.Mkdir(inTheWay, 0o700); err != nil {
		m.t.Fatal(err)
	}
	return func() {
		m.t.Helper()
		if err := os.Remove(inTheWay); err != nil {
			m.t.Fatal(err)
		}
	}
}

// Nothing runs that could not be written down first. The time that a run waits for room on the disk is not the step's.
func TestDiskFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		full func(m *machine, id runner.RunID) (room func())
		away bool // the agent is away while the run waits, and not only after that
	}{
		{"the run's own file", func(m *machine, id runner.RunID) func() { return m.full(m.runFile(id)) }, false},
		{"the run's own file, and the agent is away", func(m *machine, id runner.RunID) func() { return m.full(m.runFile(id)) }, true},
		{"the command's files", func(m *machine, id runner.RunID) func() {
			m.cmds.set(func(f *fakeCommands) { f.notMade = 1e6 })
			return func() { m.cmds.set(func(f *fakeCommands) { f.notMade = 0 }) }
		}, false},
		{"the command's files, and the agent is away", func(m *machine, id runner.RunID) func() {
			m.cmds.set(func(f *fakeCommands) { f.notMade = 1e6 })
			return func() { m.cmds.set(func(f *fakeCommands) { f.notMade = 0 }) }
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				check := m.cfg.Jobs["patch"].Steps[0] // its commands get 2 minutes together
				check.Run = append(check.Run, agentconfig.Command{"/pre-check", "c"})
				m.cmds.takes = 10 * time.Second
				m.up()
				id := m.start("patch")
				for _, full := range []struct {
					after time.Duration
					at    string
					wait  time.Duration
				}{
					// Under the first command, the third, and the patch. Before that, the run may not stand still for long.
					{9 * time.Second, "pre-check", 2 * time.Minute},
					{9 * time.Second, "pre-check pre-check pre-check", 2 * time.Minute},
					{time.Second, "pre-check pre-check pre-check patch", 5 * time.Hour},
				} {
					time.Sleep(full.after)
					room := tc.full(m, id)
					time.Sleep(full.wait)
					if tc.away {
						m.down()
						time.Sleep(full.wait)
						m.up()
						time.Sleep(full.wait)
					}
					if got := m.cmds.steps(); got != full.at {
						t.Fatalf("ran %s, want %s", got, full.at)
					}
					room()
					time.Sleep(7 * time.Second) // the next command started up to 5 seconds later
					m.down()
					m.up()
				}
				m.Wait()
				m.down()
				r := m.read(id)
				if r.Result != Succeeded || m.cmds.twice || m.cmds.steps() != "pre-check pre-check pre-check patch post-check" {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
				if got, want := m.cmds.all[2].Timeout, 2*time.Minute-20*time.Second; got != want {
					t.Errorf("the third command of pre-check has %s left, want %s", got, want)
				}
				if rec := r.Steps[3]; rec.Started.Sub(r.Steps[1].Ended) < 4*time.Hour || rec.Ended.Sub(rec.Started) != 10*time.Second {
					t.Errorf("step post-check: %+v", rec)
				}
			})
		})
	}

	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		// The disk is full for a moment while a step waits for its next try: that comes when it would have.
		m.cmds.exits["post-check"] = []int{1}
		id := m.start("patch")
		time.Sleep(3500 * time.Millisecond)
		room := m.full(m.runFile(id))
		time.Sleep(12 * time.Second)
		room()
		m.Wait()
		if d := m.cmds.all[4].ends.Sub(m.cmds.all[3].ends); d != 31*time.Second {
			t.Errorf("the next try ended after %s", d)
		}

		// A run that cannot be written down at all is not started, also not when the agent restarts and finds it.
		room = m.full(m.agentFile())
		if _, err := m.Start("patch", "root", false, here); err == nil || errors.As(err, new(Refused)) {
			t.Errorf("err = %v", err)
		}
		if _, ok := m.Current(); ok || m.agent.Numbers["patch"] != 1 {
			t.Errorf("it counts as started: %+v", m.agent)
		}
		room()
		id.Number = 2
		if r := m.read(id); r.Result != Aborted || !strings.HasPrefix(r.reason(), "it never began") {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
		ran := m.cmds.steps()
		m.agent.Current = &current{RunID: id}
		if err := durable.WriteJSON(m.agentFile(), m.agent); err != nil {
			t.Fatal(err)
		}
		m.down()
		m.up()
		m.Wait()
		if _, ok := m.Current(); ok || m.cmds.steps() != ran || m.agent.blocked() != nil {
			t.Errorf("%+v: %s", m.agent, m.cmds.steps())
		}
		if id := m.start("patch"); id.Number != 3 {
			t.Errorf("the next one is %s", id)
		}
		m.Wait()
		m.down()
	})
}

// The agent noted that it is about to start a command, and was then away for a while.
func TestAwayBeforeTheStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		check := m.cfg.Jobs["patch"].Steps[0] // its commands get 2 minutes together
		check.Run = append(check.Run, agentconfig.Command{"/pre-check", "c"})
		m.up()
		id := m.start("patch")
		time.Sleep(500 * time.Millisecond)
		m.cmds.set(func(f *fakeCommands) { f.notMade = 1 })
		time.Sleep(time.Second)
		m.down()
		if r := m.read(id); !r.Running || r.Command != 2 || m.cmds.steps() != "pre-check" {
			t.Fatalf("%+v: %s", r, m.cmds.steps())
		}
		time.Sleep(14 * time.Minute)
		m.up()
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || m.cmds.all[2].Timeout != 2*time.Minute-2*time.Second {
			t.Errorf("%s: %s: the third command had %s left", r.Result, r.reason(), m.cmds.all[2].Timeout)
		}
	})
}

// The disk is full at two, and there is room at ten: then the machine is not patched any more.
func TestDiskFullForHours(t *testing.T) {
	for name, full := range map[string]func(m *machine, id runner.RunID) (room func()){
		"the run's own file": func(m *machine, id runner.RunID) func() { return m.full(m.runFile(id)) },
		"the command's files": func(m *machine, _ runner.RunID) func() {
			m.cmds.set(func(f *fakeCommands) { f.full = "patch" })
			return func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				defer m.down()
				id := m.start("k3s")
				time.Sleep(1500 * time.Millisecond) // under drain
				room := full(m, id)
				time.Sleep(8 * time.Hour)
				room()
				m.Wait()
				if r := m.read(id); r.Result != Deferred || !strings.HasPrefix(r.reason(), "held up for 15m") || !strings.Contains(r.reason(), " because its files could not be written (is the disk full? See journalctl -t upkeep-agent _UID=0); its checks are old by now, so step patch is not started until the job runs again") || m.cmds.steps() != "pre-check drain uncordon post-check" || m.agent.blocked() != nil {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
			})
		})
	}
}

// The agent is away twice, for eight minutes each time.
func TestAwayTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("k3s")
		for range 2 { // under pre-check, and under drain
			time.Sleep(500 * time.Millisecond)
			m.down()
			time.Sleep(8 * time.Minute)
			m.up()
		}
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Deferred || m.cmds.steps() != "pre-check drain uncordon post-check" ||
			r.reason() != "held up for 15m59s in all because the agent was away; its checks are old by now, so step patch is not started until the job runs again" {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
		}
	})
}

// A drain that works at its fourth try, with a minute between two tries and five minutes for all. The longer the agent is
// away after the first, the fewer are left. That never blocks the agent: for the drain it makes no difference who lost
// the time.
func TestAwayDuringARetry(t *testing.T) {
	for _, c := range []struct {
		away time.Duration
		ends Result
		ran  string
	}{
		{0, Succeeded, "pre-check drain=1 drain=1 drain=1 drain patch patch uncordon post-check"},
		{2 * time.Minute, Succeeded, "pre-check drain=1 drain=1 drain=1 drain patch patch uncordon post-check"},
		{3 * time.Minute, Deferred, "pre-check drain=1 drain=1 drain=1 uncordon post-check"},
		{4*time.Minute + 30*time.Second, Deferred, "pre-check drain=1 drain=1 uncordon post-check"},
		{5 * time.Minute, Deferred, "pre-check drain=1 drain=1 uncordon post-check"},
		{6 * time.Minute, Deferred, "pre-check drain=1 uncordon post-check"},
		{20 * time.Minute, Deferred, "pre-check drain=1 uncordon post-check"},
	} {
		t.Run(c.away.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.exits["drain"] = []int{1, 1, 1}
				m.up()
				id := m.start("k3s")
				time.Sleep(10 * time.Second)
				m.down()
				time.Sleep(c.away)
				m.up()
				m.Wait()
				m.down()
				if r := m.read(id); r.Result != c.ends || m.cmds.steps() != c.ran {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
			})
		})
	}
}

// A run that waits for room on the disk can be aborted, and says so if that cannot be written down.
func TestAbortOnAFullDisk(t *testing.T) {
	for _, tc := range []struct {
		name  string
		job   string
		at    time.Duration // when the disk is full
		wait  time.Duration // and how long after that the run is aborted
		steps string
	}{
		{"under a command", "k3s", 500 * time.Millisecond, 0, "pre-check stopped"},
		{"while it waits", "k3s", 500 * time.Millisecond, 10 * time.Minute, "pre-check post-check"}, // it has the lease already
		{"before the patch", "patch", 1500 * time.Millisecond, 10 * time.Minute, "pre-check pre-check post-check"},
		{"while it waits in a step that finishes its try", "pg", 1500 * time.Millisecond, 10 * time.Minute, "pre-check failover failover failback post-check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				defer m.down()
				id := m.start(tc.job)
				time.Sleep(tc.at)
				room := m.full(m.runFile(id))
				time.Sleep(tc.wait)
				before := time.Now()
				err := m.Abort(t.Context(), id, "root")
				if err == nil || errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "#1 is being aborted, but that could not be written down: ") {
					t.Errorf("err = %v", err)
				}
				if d := time.Since(before); d != 0 {
					t.Errorf("it took %s to answer", d)
				}
				time.Sleep(time.Hour)
				refuses(t, m.Abort(t.Context(), id, "root"), "") // it has ended, or is being aborted already
				room()
				m.Wait()
				if r := m.read(id); r.Result != Aborted || r.AbortedBy != "root" || m.cmds.steps() != tc.steps {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
			})
		})
	}
}

// The run can be written down, but the files of its next command cannot be made.
func TestFilesNotMade(t *testing.T) {
	for _, tc := range []struct {
		name  string
		job   string
		at    time.Duration // when the disk is full; a command later, the run waits
		abort bool
		want  Result
		steps string
	}{
		{"for a while", "patch", 2500 * time.Millisecond, false, Succeeded, "pre-check pre-check patch post-check"},
		{"and a person aborts it", "patch", 500 * time.Millisecond, true, Aborted, "pre-check"},
		{"and a person aborts it before the patch", "patch", 1500 * time.Millisecond, true, Aborted, "pre-check pre-check post-check"},
		{"and it finishes its try first", "pg", 1500 * time.Millisecond, true, Aborted, "pre-check failover failover failback post-check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				defer m.down()
				id := m.start(tc.job)
				time.Sleep(tc.at)
				ran := m.cmds.steps()
				m.cmds.set(func(f *fakeCommands) { f.notMade = 1000 }) // more than an hour
				wait := time.Hour
				if tc.abort { // before the patch, so it does not wait for long
					wait = 10 * time.Minute
				}
				time.Sleep(wait)
				if got := m.cmds.steps(); got != ran {
					t.Errorf("ran %s, and then %s", ran, got)
				}
				m.cmds.set(func(f *fakeCommands) {
					if tries, most := 1000-f.notMade, int(wait/retryDisk); tries < most*5/6 || tries > most {
						t.Errorf("it tried %d times in %s", tries, wait)
					}
				})
				if tc.abort {
					if err := m.Abort(t.Context(), id, "root"); err != nil {
						t.Error(err)
					}
				}
				m.Wait()
				if r := m.read(id); r.Result != tc.want || m.cmds.steps() != tc.steps || m.cmds.twice {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
			})
		})
	}
}

func TestAbortWhileFilesAreNotMade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		id := m.start("k3s")
		time.Sleep(500 * time.Millisecond)
		m.cmds.set(func(f *fakeCommands) { f.notMade = 1 })
		time.Sleep(550 * time.Millisecond) // just when it finds that out, for drain
		before := time.Now()
		if err := m.Abort(t.Context(), id, "root"); err != nil {
			t.Error(err)
		}
		m.Wait()
		if r := m.read(id); r.Result != Aborted || m.cmds.steps() != "pre-check post-check" || time.Since(before) > 2*time.Second {
			t.Errorf("after %s: %s: %s: %s", time.Since(before), r.Result, r.reason(), m.cmds.steps())
		}

		// And for the steps that put things back: they wait, and the run does not end early a second time.
		id = m.start("k3s")
		time.Sleep(1500 * time.Millisecond)
		m.cmds.set(func(f *fakeCommands) { f.notMade = 10 })
		if err := m.Abort(t.Context(), id, "root"); err != nil {
			t.Error(err)
		}
		m.Wait()
		if r := m.read(id); r.Result != Aborted || r.reason() != "aborted by root" || r.Ended.Sub(r.Started) < 50*time.Second {
			t.Errorf("after %s: %s: %s: %s", r.Ended.Sub(r.Started), r.Result, r.reason(), m.cmds.steps())
		}
	})
}

// The config puts the machine in a group while a run goes on that takes it for a single.
func TestGroupUnderARun(t *testing.T) {
	const cant = " needs the lease, and " + noConnection
	for _, tc := range []struct {
		name  string
		job   string
		at    time.Duration
		set   func(f *fakeCommands) // from the start until the agent restarts
		want  Result
		why   string
		steps string
	}{
		{"before the first step with the lease", "quiet", 500 * time.Millisecond, nil, Deferred, "step patch" + cant, "silence hold pre-check unsilence release"},
		{"its script is missing", "k3s", time.Minute, func(f *fakeCommands) { f.gone = "drain" }, Deferred, "step drain" + cant, "pre-check"},
		{"the disk is full", "k3s", time.Minute, func(f *fakeCommands) { f.full = "drain" }, Deferred, "step drain" + cant, "pre-check"},
		// It has begun to change the machine, and goes on to its end.
		{"after it", "quiet", 3500 * time.Millisecond, nil, Succeeded, "", "silence hold pre-check patch post-check report unsilence release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				if tc.set != nil {
					m.cmds.set(tc.set)
				}
				m.up()
				id := m.start(tc.job)
				time.Sleep(tc.at)
				m.down()
				if r := m.read(id); r.Result != "" {
					t.Fatalf("%s: %s", r.Result, r.reason())
				}
				m.cmds.set(func(f *fakeCommands) { f.gone, f.full = "", "" })
				m.cfg.Group = &agentconfig.Group{Name: "app", Members: []string{"app01.example.com", "app02.example.com"}}
				m.up()
				m.Wait()
				m.down()
				if r := m.read(id); r.Result != tc.want || r.reason() != tc.why || m.cmds.steps() != tc.steps {
					t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
				}
			})
		})
	}
}

// As soon as one run has ended the next one can start, and it is the one that is aborted.
func TestRightAfterAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		for range 50 {
			m.start("backup")
			id, err := m.Start("patch", "root", false, here)
			for errors.As(err, new(Refused)) {
				time.Sleep(time.Millisecond)
				id, err = m.Start("patch", "root", false, here)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Abort(t.Context(), id, "root"); err != nil {
				t.Fatal(err)
			}
			m.Wait()
		}
	})
}

// Whether a command was started cannot be told at first. It is not started a second time.
// A job whose last run has the highest number has no next one: the number never wraps, and never leaves the range that
// the folders are read back in.
func TestNumbersUsedUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		for _, n := range []uint64{runner.MaxNumber - 1, runner.MaxNumber} {
			if err := os.MkdirAll(filepath.Join(m.cmds.spool, fmt.Sprintf("patch-%d", n)), 0o700); err != nil {
				t.Fatal(err)
			}
			m.up()
			id, err := m.Start("patch", "root", false, here)
			m.Wait()
			m.down()
			if n < runner.MaxNumber && (err != nil || id.Number != runner.MaxNumber) {
				t.Errorf("after #%d: %v, %v", n, id, err)
			}
			if n == runner.MaxNumber && (err == nil || !strings.Contains(err.Error(), "job patch cannot have another run: its last was #9007199254740992")) {
				t.Errorf("after the highest: %v, %v", id, err)
			}
		}
	})
}

func TestFolderUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("patch")
		time.Sleep(500 * time.Millisecond)
		m.down()
		m.cmds.unread = 3
		m.up()
		m.Wait()
		m.down()
		if r := m.read(id); r.Result != Succeeded || m.cmds.twice || m.cmds.steps() != "pre-check pre-check patch post-check" {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
		}
	})
}

// A run goes on with the steps it started with.
func TestConfigChangesUnderARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		id := m.start("patch")
		time.Sleep(2500 * time.Millisecond)
		m.down()
		m.cfg.Jobs["patch"] = m.cfg.Jobs["backup"]
		m.up()
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || m.cmds.steps() != "pre-check pre-check patch post-check" {
			t.Errorf("%s: %s: %s", r.Result, r.reason(), m.cmds.steps())
		}
		m.start("patch")
		m.Wait()
		m.down()
		if got := m.cmds.steps(); !strings.HasSuffix(got, "post-check dump copy") {
			t.Errorf("the next run: %s", got)
		}
	})
}

// A clock that is set back does not make a step wait, or run, for longer than its config says.
func TestClockSetBack(t *testing.T) {
	c := testConfig(t)
	r := testRun(c, "backup")
	r.next(start)
	r.ended(exit(1), start)
	year := start.AddDate(-1, 0, 0)
	if a := r.next(year); a.wait != 10*time.Minute {
		t.Errorf("waits %s", a.wait)
	}
	if a := r.next(year.Add(10 * time.Minute)); a.argv == nil || a.timeout != time.Hour {
		t.Errorf("%+v", a)
	}
	if a := r.next(year); a.timeout != time.Hour || r.Command != 2 {
		t.Errorf("the same command, with %s; command %d", a.timeout, r.Command)
	}
}

func TestFacts(t *testing.T) {
	many := &strings.Builder{}
	for i := range maxFacts {
		fmt.Fprintf(many, "n%d=%d\n", i, i)
	}
	for _, tc := range []struct {
		name, text string
		want       map[string]string
		dropped    string
	}{
		{"as documented", "updates.pending=12\nsummary=15 packages installed; æ = ok\n", map[string]string{"updates.pending": "12", "summary": "15 packages installed; æ = ok"}, ""},
		{"no newline at the end, and empty lines", "\na=1\r\n \nb=", map[string]string{"a": "1", "b": ""}, ""},
		{"the last value counts", "a=1\na=2\n", map[string]string{"a": "2"}, ""},
		{"a key that is not one", "a=1\nB=2\n", map[string]string{"a": "1"}, "command 01, line 2: a key is a lower-case letter"},
		{"not a fact", "hello\na=1\n", map[string]string{"a": "1"}, "command 01, line 1: a fact is key=value"},
		{"too long", "a=" + strings.Repeat("x", 257) + "\nb=" + strings.Repeat("x", 256), map[string]string{"b": strings.Repeat("x", 256)}, "command 01, line 1: a is longer than 256 bytes"},
		{"an escape sequence", "a=\x1b[31mred\nb=1", map[string]string{"b": "1"}, "command 01, line 1: a is not plain text"},
		{"text that runs the other way", "a=x\u202ey", nil, "command 01, line 1: a is not plain text"},
		{"not UTF-8", "a=\xff", nil, "command 01, line 1: a is not plain text"},
		{"too large", strings.Repeat("a=1\n", 40000) + "b=1\n", map[string]string{"a": "1"}, "command 01: its facts are longer than 128 KiB, and the rest was not read"},
		{"one long line", strings.Repeat("a", 200000), nil, "command 01: its facts are longer than 128 KiB, and the rest was not read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "01.facts")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			r := testRun(testConfig(t), "patch")
			r.next(start)
			r.report(path, start)
			got := map[string]string{}
			for _, f := range r.Facts.All {
				got[f.Key] = f.Value
			}
			if tc.want == nil {
				tc.want = map[string]string{}
			}
			if !reflect.DeepEqual(got, tc.want) || !strings.HasPrefix(r.Facts.Dropped, tc.dropped) || (tc.dropped == "") != (r.Facts.Dropped == "") {
				t.Errorf("%v, dropped: %s", got, r.Facts.Dropped)
			}
		})
	}

	dir := t.TempDir()
	r := testRun(testConfig(t), "patch")
	r.next(start)
	r.report(filepath.Join(dir, "none"), start)
	if r.Facts.Dropped != "" {
		t.Errorf("no facts: %s", r.Facts.Dropped)
	}
	path := filepath.Join(dir, "many")
	if err := os.WriteFile(path, []byte(many.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	r.report(path, start)
	if len(r.Facts.All) != maxFacts || r.Facts.Dropped != "" {
		t.Errorf("%d facts; %s", len(r.Facts.All), r.Facts.Dropped)
	}
	if err := os.WriteFile(path, []byte("n1=again\nn5=x\nz=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.report(path, start)
	if len(r.Facts.All) != maxFacts || r.Facts.All[1].Value != "again" || r.Facts.Dropped != "command 01, line 3: z is one too many: a run has at most 128 facts" {
		t.Errorf("%d facts, %+v; %s", len(r.Facts.All), r.Facts.All[1], r.Facts.Dropped)
	}
	// The last value of a key stands for the run, so another step's takes the place of the oldest, and is told.
	was := r.snapshot()
	r.Facts.Dropped, r.Step = "", r.Step+1
	for i, step := range r.Plan.Steps[r.Step:][:2] {
		r.Step += i
		r.report(path, start.Add(time.Duration(i+1)*time.Minute))
		if n1 := r.Facts.All[1]; len(r.Facts.All) != maxFacts || n1.Step != step.Name || n1.Key != "n1" || r.Facts.at(step.Name, "n5") != 5 ||
			r.Facts.Dropped != "command 01, line 1: n1 takes the place of what step "+r.Plan.Steps[0].Name+" reported as it: a run has at most 128 facts" {
			t.Errorf("%d facts, %+v; %s", len(r.Facts.All), n1, r.Facts.Dropped)
		}
	}
	if news := r.Facts.since(was.Facts); len(news) != 2 {
		t.Errorf("news: %+v", news)
	}
	// Of several steps' values the oldest goes, and not the first in the list.
	last, first := r.Plan.Steps[r.Step].Name, r.Plan.Steps[0].Name
	r.Facts.All[2] = Fact{Step: first, Key: "n1", Value: "older", At: start}
	r.Step--
	if err := os.WriteFile(path, []byte("n1=newest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.report(path, start.Add(time.Hour))
	if r.Facts.at(last, "n1") != 1 || r.Facts.at(first, "n1") >= 0 || r.Facts.at(r.Plan.Steps[r.Step].Name, "n1") != 2 {
		t.Errorf("the oldest did not go: %+v", r.Facts.All[:3])
	}
	// Anything but a file is not read, and cannot hold up the agent.
	for _, make := range []func(string) error{
		func(p string) error { return os.Symlink(path, p) },
		func(p string) error { return os.Mkdir(p, 0o700) },
		mkfifo,
	} {
		odd := filepath.Join(t.TempDir(), "odd")
		if err := make(odd); err != nil {
			t.Fatal(err)
		}
		r.Facts = Facts{}
		r.report(odd, start)
		if len(r.Facts.All) != 0 || r.Facts.Dropped == "" {
			t.Errorf("%d facts; %s", len(r.Facts.All), r.Facts.Dropped)
		}
	}
}

// What a step reports is told once, before what became of the step, and each step's facts by themselves.
func TestFactsNews(t *testing.T) {
	r := testRun(testConfig(t), "patch")
	r.told = r.snapshot()
	r.next(start)
	say := func(text string, now time.Time) (all []string) {
		path := filepath.Join(t.TempDir(), "01.facts")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		r.report(path, now)
		for _, e := range r.news(now) {
			if e.Facts != nil {
				all = append(all, fmt.Sprintf("%s: %s, %d of them", e.Step, e.Text, len(e.Facts)))
			} else if strings.Contains(e.Text, "fact") {
				all = append(all, fmt.Sprintf("%v: %s", e.Bad, e.Text))
			}
		}
		return all
	}
	first := r.Plan.Steps[r.Step].Name
	if got, want := say("b=2\na=1\n", start), []string{first + ": step " + first + " reported a=1, b=2, 2 of them"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := say("a=1\nb=2\n", start); got != nil {
		t.Errorf("the same again: %q", got)
	}
	if got, want := say("a=1\nb=3\nB=1\nC=1\n", start), []string{first + ": step " + first + " reported b=3, 1 of them",
		"false: not every fact was kept: command 01, line 3: a key is a lower-case letter, then up to 63 lower-case letters, digits, _ and ."}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	r.Step = r.Plan.LeaseFrom
	if got, name := say("a=1\n", start), r.Plan.Steps[r.Step].Name; len(got) != 1 || got[0] != name+": step "+name+" reported a=1, 1 of them" {
		t.Errorf("another step: %q", got)
	}
	long := strings.Repeat("x", 250)
	if got := showFacts([]Fact{{Key: "a", Value: long}, {Key: "b", Value: long}, {Key: "c", Value: long}, {Key: "d", Value: long}, {Key: "e", Value: long}, {Key: "f", Value: long}}); len(got) > maxFactsText+20 ||
		!strings.HasSuffix(got, ", and 2 more") {
		t.Errorf("%d bytes: ...%s", len(got), got[len(got)-30:])
	}
}

// factsText are a run's facts by when they were reported.
func factsText(facts Facts) string {
	var all []string
	for _, f := range slices.SortedStableFunc(slices.Values(facts.All), func(a, b Fact) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Key, b.Key)) }) {
		all = append(all, f.Step+" "+f.Key+"="+f.Value)
	}
	return strings.Join(all, ", ")
}

// A run of 0.1.0 has its facts in two groups. All are kept, and written by step from then on, in a way that 0.1.0 reads.
func TestFactsOfAnOlderRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.json")
	read := func(text string) (*Run, error) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		r := &Run{}
		return r, durable.ReadJSON(path, r)
	}
	r, err := read(`{"facts": {"before": {"pods": {"value": "12", "step": "drain", "at": "2026-12-01T10:00:00Z"}, "pending": {"value": "9", "step": "pre-check", "at": "2026-12-01T09:00:00Z"}},
		"after": {"pending": {"value": "0", "step": "post-check", "at": "2026-12-01T11:00:00Z"}, "pods": {"value": "3", "step": "drain", "at": "2026-12-01T12:00:00Z"}}, "dropped": "one too many"}}`)
	const want = "pre-check pending=9, post-check pending=0, drain pods=3"
	if err != nil || factsText(r.Facts) != want || r.Facts.Dropped != "one too many" || len(r.Facts.All) != 3 {
		t.Fatalf("%s, %+v, %v", factsText(r.Facts), r.Facts, err)
	}
	if err := durable.WriteJSON(path, r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := read(string(b)); err != nil || factsText(again.Facts) != want || again.Facts.Dropped != "one too many" || strings.Contains(string(b), `"before"`) ||
		!strings.Contains(string(b), `"post-check/pending"`) {
		t.Errorf("written and read again: %s, %v\n%s", factsText(again.Facts), err, b)
	}
	if _, err = read(`{"facts": {"later": {}}}`); err == nil || !strings.Contains(err.Error(), `unknown field "later"`) {
		t.Errorf("something new: %v", err)
	}
}

func mkfifo(path string) error { return syscall.Mkfifo(path, 0o600) }
