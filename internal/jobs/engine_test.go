package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// fakeCommands plays the command runner and systemd. A command takes a second, also when nobody follows it.
type fakeCommands struct {
	spool string
	exits map[string][]int  // what a step's commands give, one after the other, and 0 after that
	facts map[string]string // what a step's commands write to their file with facts

	mu       sync.Mutex
	all      []*fakeCommand
	twice    bool
	unread   int // how many times Last can't tell
	stopLate int // how many times Stop doesn't work
}

type fakeCommand struct {
	runner.Command
	ends time.Time
	exit runner.Exit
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
	f.twice = f.twice || f.find(c.Run, c.N) != nil
	code := 0
	if e := f.exits[c.Step]; len(e) > 0 {
		code, f.exits[c.Step] = e[0], e[1:]
	}
	if facts := f.facts[c.Step]; facts != "" {
		if err := os.WriteFile(filepath.Join(f.Dir(c.Run), fmt.Sprintf("%02d.facts", c.N)), []byte(facts), 0o600); err != nil {
			panic(err)
		}
	}
	f.all = append(f.all, &fakeCommand{c, time.Now().Add(time.Second), exit(code)})
	f.mu.Unlock()
	return f.Attach(ctx, c.Run, c.N, 0, out)
}

func (f *fakeCommands) Attach(ctx context.Context, run runner.RunID, n int, _ int64, out func(runner.Line)) (runner.Exit, error) {
	out(runner.Line{Text: fmt.Sprint("output of ", run, " ", n)})
	for {
		f.mu.Lock()
		c := *f.find(run, n)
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
		return errors.New("systemd didn't answer")
	}
	if time.Now().Before(c.ends) {
		c.ends, c.exit = time.Now(), runner.Exit{Code: -1, Note: "stopped"}
	}
	return nil
}

// steps are the steps of the commands that ran, in order, with the exit codes that aren't 0.
func (f *fakeCommands) steps() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.all {
		switch {
		case !c.exit.Exited:
			s = append(s, c.Step+" "+c.exit.Note)
		case c.exit.Code != 0:
			s = append(s, fmt.Sprintf("%s=%d", c.Step, c.exit.Code))
		default:
			s = append(s, c.Step)
		}
	}
	return strings.Join(s, " ")
}

// machine is an agent's machine: its disk and what runs on it stay when the agent restarts.
type machine struct {
	t    *testing.T
	cfg  *agentconfig.Config
	cmds *fakeCommands
	boot string

	*Engine
	kill context.CancelFunc
	out  []string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(t)
	cfg.Paths.State, cfg.Runs.Spool = filepath.Join(dir, "state"), filepath.Join(dir, "state/runs")
	return &machine{t: t, cfg: cfg, boot: "one", cmds: &fakeCommands{spool: cfg.Runs.Spool, exits: map[string][]int{}}}
}

// up starts the agent. down stops it, and waits until it has.
func (m *machine) up() {
	m.t.Helper()
	ctx, kill := context.WithCancel(context.Background())
	e, err := open(&Engine{life: ctx, cfg: m.cfg, commands: m.cmds, log: slog.New(slog.NewTextHandler(io.Discard, nil)), bootID: m.boot,
		output: func(_ runner.RunID, _ int, l runner.Line) { m.out = append(m.out, l.Text) }})
	if err != nil {
		kill()
		m.t.Fatal(err)
	}
	m.Engine, m.kill = e, kill
}

func (m *machine) down() {
	m.kill()
	m.Wait()
}

func (m *machine) start(job string) runner.RunID {
	m.t.Helper()
	id, err := m.Start(job, "root")
	if err != nil {
		m.t.Fatal(err)
	}
	return id
}

func (m *machine) read(id runner.RunID) Run {
	m.t.Helper()
	var r Run
	if err := readJSON(m.runFile(id), &r); err != nil {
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
		_, err := m.Start("backup", "root")
		refuses(t, err, "it is running patch #1, and runs one job at a time")
		m.Wait()
		r := m.read(id)
		if r.Result != RebootPending || r.By != "root" || m.cmds.steps() != "pre-check pre-check patch=10 post-check" || r.Ended.Sub(r.Started) < 4*time.Second {
			t.Errorf("%+v\n%s", r, m.cmds.steps())
		}
		if r.Facts.Before["updates.pending"].Value != "12" || r.Facts.After["updates.pending"].Value != "0" ||
			r.Facts.After["summary"].Value != "12 packages installed" || r.Facts.Dropped != "" {
			t.Errorf("facts: %+v", r.Facts)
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
		_, err = m.Start("patch", "root")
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
			want, whole := run(t, 0, 0)
			if whole.Result != tc.want {
				t.Fatalf("%s: %s", whole.Result, whole.Why)
			}
			length := whole.Ended.Sub(whole.Started)
			for at := 500 * time.Millisecond; at < length; at += 500 * time.Millisecond {
				for _, away := range []time.Duration{time.Millisecond, 10 * time.Second} {
					if steps, r := run(t, at, away); steps != want || r.Result != whole.Result || r.Why != whole.Why || r.Held != whole.Held {
						t.Errorf("stopped after %s for %s: %s, %s: %s\nwant %s, %s: %s", at, away, steps, r.Result, r.Why, want, whole.Result, whole.Why)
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
			_, err := m.Start("patch", "root")
			refuses(t, err, "patch needs the lease. The reason is patch #1, step patch: command 03, /patch: exit code 1. Look at the machine, then run upkeep unblock on it")
			m.start("backup") // needs no lease
			m.Wait()
			m.down()
			m.up()
		}
		m.down()
	})
}

func TestStartRefuses(t *testing.T) {
	m := newMachine(t)
	m.cfg.Group = &agentconfig.Group{Name: "app", Members: []string{"app01.example.com", "app02.example.com"}}
	m.up()
	defer m.down()
	_, err := m.Start("pacth", "root")
	refuses(t, err, `the config has no job "pacth"; its jobs are backup, k3s, move, patch, pg, quiet, reboot, unchecked`)
	// Two members at once is the one thing that must never happen.
	for job := range m.cfg.Jobs {
		if job == "backup" {
			continue
		}
		_, err = m.Start(job, "root")
		refuses(t, err, job+" needs the lease of group app, and this version of the agent can't take one yet")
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
		late    bool // systemd doesn't answer at first
		steps   string
		refused string
	}{
		{"a check", "patch", second, false, false, "pre-check pre-check stopped", ""},
		{"a check, and systemd doesn't answer at first", "patch", second, false, true, "pre-check pre-check stopped", ""},
		{"a check, and the agent restarts", "patch", second, true, true, "pre-check pre-check stopped", ""},
		{"a step with an undo", "k3s", second, false, false, "pre-check drain uncordon post-check", ""},
		{"a step with an undo, and the agent restarts", "k3s", second, true, false, "pre-check drain uncordon post-check", ""},
		{"too late", "patch", second + time.Second, false, false, "pre-check pre-check patch post-check", "patch #1 is past its point of no return, step patch: the machine may be half changed, so the run goes on to its end"},
		{"later still", "patch", second + 2*time.Second, false, false, "pre-check pre-check patch post-check", "past its point of no return"},
		{"another run", "backup", second, false, false, "dump copy", "patch #1 isn't running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				refuses(t, m.Abort(t.Context(), patch, "root"), "patch #1 isn't running")
				id := m.start(tc.job)
				if tc.late {
					m.cmds.stopLate = 3
				}
				time.Sleep(tc.at)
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
					t.Error("it isn't written down")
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
				if r := m.read(id); r.Result != want || m.cmds.steps() != tc.steps {
					t.Errorf("%s: %s: %s", r.Result, r.Why, m.cmds.steps())
				}
				refuses(t, m.Abort(t.Context(), id, "root"), "isn't running")
			})
		})
	}
}

// While things are put back nobody can abort, and after the end there is nothing to abort.
func TestAbortRefused(t *testing.T) {
	c := testConfig(t)
	id := runner.RunID{Job: "k3s", Number: 2}
	r := newRun(id, c.Jobs["k3s"], "root", "a boot", start)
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
			if r := m.read(id); r.Result != tc.want || !strings.Contains(r.Why, "the machine rebooted") || r.BootID != "two" || m.cmds.steps() != tc.runs {
				t.Errorf("after %s: %s: %s: %s", tc.at, r.Result, r.Why, m.cmds.steps())
			}
			m.up()
			_, err := m.Start("patch", "root")
			if blocked := tc.want == Blocked; blocked != (err != nil) {
				t.Errorf("after %s, the next patch: %v", tc.at, err)
			}
			m.Wait()
			m.down()
		})
	}
}

// What can't be read can't be carried on with, and isn't taken for "all is well".
func TestUnreadable(t *testing.T) {
	for name, tc := range map[string]struct{ text, why string }{
		"empty":     {"", "unexpected end of JSON input"},
		"newer":     {`{"format": 2}`, "its run.json has format 2, and this version of the agent knows 1"},
		"another's": {`{"format": 1, "run": {"job": "patch", "number": 7}}`, "its run.json is patch-7's"},
		"nonsense":  {`{"format": 1, "run": {"job": "patch", "number": 1}, "step": 9}`, "its run.json makes no sense"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.up()
				id := m.start("patch")
				m.down()
				if err := os.WriteFile(m.runFile(id), []byte(tc.text), 0o600); err != nil {
					t.Fatal(err)
				}
				m.up()
				_, err := m.Start("patch", "root")
				refuses(t, err, tc.why)
				m.start("backup")
				m.Wait()
				m.down()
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
		if _, err := open(&Engine{cfg: m.cfg, commands: m.cmds}); err == nil || !strings.Contains(err.Error(), m.agentFile()) {
			t.Errorf("agent.json is %s: %v", name, err)
		}
	}
}

// Nothing runs that couldn't be written down first.
func TestDiskFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		id := m.start("patch")
		time.Sleep(1500 * time.Millisecond)
		inTheWay := m.runFile(id) + ".tmp"
		if err := os.Mkdir(inTheWay, 0o700); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if got := m.cmds.steps(); got != "pre-check pre-check" {
			t.Errorf("ran %s", got)
		}
		if err := os.Remove(inTheWay); err != nil {
			t.Fatal(err)
		}
		m.Wait()
		if r := m.read(id); r.Result != Succeeded {
			t.Errorf("%s: %s", r.Result, r.Why)
		}
		// A run that can't be written down at all isn't started.
		if err := os.Mkdir(m.agentFile()+".tmp", 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Start("patch", "root"); err == nil || errors.As(err, new(Refused)) {
			t.Errorf("err = %v", err)
		}
		if _, ok := m.Current(); ok || m.agent.Numbers["patch"] != 1 {
			t.Errorf("it counts as started: %+v", m.agent)
		}
	})
}

// Whether a command was started can't be told at first. It isn't started a second time.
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
			t.Errorf("%s: %s: %s", r.Result, r.Why, m.cmds.steps())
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
			t.Errorf("%s: %s: %s", r.Result, r.Why, m.cmds.steps())
		}
		m.start("patch")
		m.Wait()
		m.down()
		if got := m.cmds.steps(); !strings.HasSuffix(got, "post-check dump copy") {
			t.Errorf("the next run: %s", got)
		}
	})
}

// A clock that is set back doesn't make a step wait, or run, for longer than its config says.
func TestClockSetBack(t *testing.T) {
	c := testConfig(t)
	r := newRun(runner.RunID{Job: "backup", Number: 1}, c.Jobs["backup"], "root", "a boot", start)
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
	for i := range 70 {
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
		{"a key that isn't one", "a=1\nB=2\n", map[string]string{"a": "1"}, "command 01, line 2: a key is a lower-case letter"},
		{"not a fact", "hello\na=1\n", map[string]string{"a": "1"}, "command 01, line 1: a fact is key=value"},
		{"too long", "a=" + strings.Repeat("x", 257) + "\nb=" + strings.Repeat("x", 256), map[string]string{"b": strings.Repeat("x", 256)}, "command 01, line 1: a is longer than 256 bytes"},
		{"an escape sequence", "a=\x1b[31mred\nb=1", map[string]string{"b": "1"}, "command 01, line 1: a isn't plain text"},
		{"text that runs the other way", "a=x\u202ey", nil, "command 01, line 1: a isn't plain text"},
		{"not UTF-8", "a=\xff", nil, "command 01, line 1: a isn't plain text"},
		{"too large", strings.Repeat("a=1\n", 40000) + "b=1\n", map[string]string{"a": "1"}, "command 01: its facts are longer than 128 KiB, and the rest wasn't read"},
		{"one long line", strings.Repeat("a", 200000), nil, "command 01: its facts are longer than 128 KiB, and the rest wasn't read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "01.facts")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			r := newRun(runner.RunID{Job: "patch", Number: 1}, testConfig(t).Jobs["patch"], "root", "a boot", start)
			r.next(start)
			r.report(path, start)
			got := map[string]string{}
			for k, f := range r.Facts.Before {
				got[k] = f.Value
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
	r := newRun(runner.RunID{Job: "patch", Number: 1}, testConfig(t).Jobs["patch"], "root", "a boot", start)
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
	if len(r.Facts.Before) != 64 || r.Facts.Dropped != "command 01, line 65: n64 is one too many: a run has at most 64" {
		t.Errorf("%d facts; %s", len(r.Facts.Before), r.Facts.Dropped)
	}
	// Anything but a file isn't read, and can't hold up the agent.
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
		if r.Facts.keys() != 0 || r.Facts.Dropped == "" {
			t.Errorf("%d facts; %s", r.Facts.keys(), r.Facts.Dropped)
		}
	}
}

func mkfifo(path string) error { return syscall.Mkfifo(path, 0o600) }
