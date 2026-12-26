package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// fakeSystemd stands in for systemd. Each call of start takes the next of its answers; the last one stays.
type fakeSystemd struct {
	starts  []func(u unit) error
	started []unit
	stopped []string
	stops   []func(unit) error // its answers to stop, as for start; empty for yes
	gone    func(name string) (bool, error)
	reboots []error // its answers to reboot; the last one stays
}

func (f *fakeSystemd) start(_ context.Context, u unit) error {
	answer := f.starts[min(len(f.started), len(f.starts)-1)]
	f.started = append(f.started, u)
	return answer(u)
}

func (f *fakeSystemd) stop(_ context.Context, name string) error {
	f.stopped = append(f.stopped, name)
	if len(f.stops) == 0 {
		return nil
	}
	return f.stops[min(len(f.stopped), len(f.stops))-1](unit{})
}

func (f *fakeSystemd) ended(_ context.Context, name string) (bool, error) { return f.gone(name) }

func (f *fakeSystemd) reboot(context.Context) error {
	err := f.reboots[0]
	if len(f.reboots) > 1 {
		f.reboots = f.reboots[1:]
	}
	return err
}

func (f *fakeSystemd) goingDown(context.Context) (bool, error) { return false, nil }

// runs is systemd starting the command, which writes text and ends with exit code 0 at once.
func runs(t *testing.T, text string) func(unit) error {
	return func(u unit) error {
		if err := claim(u.base); err != nil {
			t.Error(err)
		}
		ends(t, u, text)
		return nil
	}
}

func ends(t *testing.T, u unit, text string) {
	if err := os.WriteFile(u.base+".out", []byte(text), 0o600); err != nil {
		t.Error(err)
	}
	if err := ended(u.base, env("success", "exited", "0"), time.Now()); err != nil {
		t.Error(err)
	}
}

func says(err error) func(unit) error { return func(unit) error { return err } }

func isGone(string) (bool, error)  { return true, nil }
func isThere(string) (bool, error) { return false, nil }

// newRunner makes a runner in a directory of its own, whose files belong to whoever runs the test, and a command.
func newRunner(t *testing.T, f *fakeSystemd) (*Runner, Command) {
	t.Helper()
	dir := t.TempDir()
	prog, helper := filepath.Join(dir, "dnf-patch"), filepath.Join(dir, "upkeep-agent")
	for _, p := range []string{prog, helper} {
		if err := os.WriteFile(p, []byte("a program"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{spool: filepath.Join(dir, "runs"), helper: helper, systemd: f, poll: time.Millisecond,
		unitPoll: time.Millisecond, patience: time.Minute,
		files: ownFiles(dir)}
	return r, Command{Run: RunID{"patch", 15}, N: 4, Step: "post-check", Argv: []string{prog, "$HOME"}, Timeout: time.Hour}
}

func TestRun(t *testing.T) {
	f := &fakeSystemd{starts: []func(unit) error{runs(t, "one\ntwo\n")}, gone: isGone}
	r, c := newRunner(t, f)
	var lines []Line
	e, err := r.Run(t.Context(), c, func(l Line) { lines = append(lines, l) })
	if err != nil || !e.Exited || e.Code != 0 || !slices.Equal(texts(lines), []string{"one", "two"}) {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}
	dir := filepath.Join(r.spool, "patch-15")
	want := unit{name: "upkeep-patch-15-04.service", description: "Upkeep patch #15, step post-check", helper: r.helper, base: dir + "/04",
		env: []string{"PATH=" + agentconfig.UnitPath, "HOME=/root", "USER=root", "LOGNAME=root", "UPKEEP_RUN=patch-15", "UPKEEP_JOB=patch", "UPKEEP_STEP=post-check", "UPKEEP_PEER=",
			"UPKEEP_FACTS=" + dir + "/04.facts"}, timeout: time.Hour}
	if len(f.started) != 1 || !reflect.DeepEqual(f.started[0], want) {
		t.Errorf("started %+v\nwant %+v", f.started, want)
	}
	if n, err := r.Last(c.Run); n != 4 || err != nil {
		t.Errorf("Last = %d, %v", n, err)
	}
	if b, err := os.ReadFile(dir + "/04.cmd"); err != nil || !strings.Contains(string(b), `"$HOME"`) {
		t.Errorf("the argv: %s, %v", b, err)
	}
	// The number is used, whatever became of the command, and whichever of its files somebody deleted. An old exit file
	// is never taken for a new command's.
	for _, gone := range []string{"/none", "/04.out", "/04.cmd"} {
		_ = os.Remove(dir + gone)
		if e, err := r.Run(t.Context(), c, func(Line) {}); !errors.Is(err, os.ErrExist) || len(f.started) != 1 || e.NeverStarted {
			t.Errorf("the same number again, without %s: %v, started %d times", gone, err, len(f.started))
		}
	}
	c.N = 3
	if _, err := r.Run(t.Context(), c, func(Line) {}); !errors.Is(err, os.ErrExist) {
		t.Errorf("an earlier number: %v", err)
	}
}

func TestRunRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Runner, *Command)
		want   string
	}{
		{"no run", func(_ *Runner, c *Command) { c.Run.Number = 0 }, "numbered from 1"},
		{"no number", func(_ *Runner, c *Command) { c.N = 0 }, "numbered from 1"},
		{"no command", func(_ *Runner, c *Command) { c.Argv = nil }, "absolute path"},
		{"a relative program", func(_ *Runner, c *Command) { c.Argv = []string{"dnf"} }, "absolute path"},
		{"no time left", func(_ *Runner, c *Command) { c.Timeout = 0 }, "no time is left"},
		{"less than systemd can count", func(_ *Runner, c *Command) { c.Timeout = time.Nanosecond }, "no time is left"},
		{"no step", func(_ *Runner, c *Command) { c.Step = "" }, "these are names"},
		{"a second line in a name", func(_ *Runner, c *Command) { c.Peer = "a\nPATH=/tmp" }, "these are names"},
		{"a variable in a name", func(_ *Runner, c *Command) { c.Run.Job = "patch$PATH" }, "these are names"},
		{"a job that is another folder", func(_ *Runner, c *Command) { c.Run.Job = "../patch" }, "these are names"},
		{"no job", func(_ *Runner, c *Command) { c.Run.Job = "" }, "these are names"},
		{"a NUL", func(_ *Runner, c *Command) { c.Argv = append(c.Argv, "a\x00b") }, "is not text"},
		{"not UTF-8", func(_ *Runner, c *Command) { c.Argv = append(c.Argv, "\xff") }, "is not text"},
		{"a program others can write", func(_ *Runner, c *Command) { _ = os.Chmod(c.Argv[0], 0o777) }, "writable by"},
		{"no program", func(_ *Runner, c *Command) { _ = os.Remove(c.Argv[0]) }, "does not exist"},
		{"a $ in the spool", func(r *Runner, _ *Command) { r.spool += "$x" }, "only letters, digits"},
		{"a second line in the spool", func(r *Runner, _ *Command) { r.spool += "\nUser=x" }, "only letters, digits"},
		{"a helper others can write", func(r *Runner, _ *Command) { _ = os.Chmod(r.helper, 0o777) }, "writable by"},
		{"no helper", func(r *Runner, _ *Command) { _ = os.Remove(r.helper) }, "does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSystemd{starts: []func(unit) error{says(nil)}, gone: isGone}
			r, c := newRunner(t, f)
			tc.change(r, &c)
			e, err := r.Run(t.Context(), c, func(Line) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) || e.Exited || e.Code != -1 || !e.NeverStarted {
				t.Errorf("%+v, %v; want %q", e, err, tc.want)
			}
			if len(f.started) != 0 {
				t.Error("it was started")
			}
		})
	}
}

// What happens when systemd or the bus goes away while it is asked to start a command.
func TestRunWhenSystemdIsAway(t *testing.T) {
	lost, away := says(errNoAnswer), says(errNotSent)
	unsure := func(string) (bool, error) { return false, errNoAnswer }
	var others sync.WaitGroup
	later := func(f func()) {
		others.Go(func() {
			time.Sleep(20 * time.Millisecond)
			f()
		})
	}
	for _, tc := range []struct {
		name   string
		starts []func(unit) error
		gone   func(string) (bool, error)
		asked  int    // how many times it was asked to start it; 0 for any number
		want   string // the error, or empty if the command ran
	}{
		{"comes back", []func(unit) error{away, away, runs(t, "x")}, isGone, 3, ""},
		{"stays away", []func(unit) error{away}, isGone, 0, "cannot reach systemd"},
		{"says no", []func(unit) error{says(errors.New("no"))}, isGone, 1, "no"},
		{"the name is taken", []func(unit) error{says(errExists)}, isThere, 1, "already"},
		{"the question was lost", []func(unit) error{lost, runs(t, "x")}, isGone, 2, ""},
		{"lost and then away", []func(unit) error{lost, away, away, runs(t, "x")}, unsure, 4, ""},
		{"never an answer", []func(unit) error{lost}, unsure, 0, "systemd did not answer"},
		// Started, though the answer never came: never a second time.
		{"it has run", []func(unit) error{func(u unit) error { _ = runs(t, "x")(u); return errNoAnswer }}, isGone, 1, ""},
		{"it runs", []func(unit) error{func(u unit) error {
			err := claim(u.base)
			later(func() { ends(t, u, "x") })
			return errors.Join(err, errNoAnswer)
		}}, isThere, 1, ""},
		{"it got through after all", []func(unit) error{lost, func(u unit) error {
			later(func() { _ = runs(t, "x")(u) })
			return errExists
		}}, isThere, 2, ""},
		// It ran, wrote nothing, and its end could not be written down either: that it started is still known.
		{"it ran without a trace", []func(unit) error{func(u unit) error { _ = claim(u.base); return errNoAnswer }}, isGone, 1, "cut off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer others.Wait() // the unit may still be busy with its files, which go away with the test
			f := &fakeSystemd{starts: tc.starts, gone: tc.gone}
			r, c := newRunner(t, f)
			if tc.asked == 0 { // systemd stays away
				r.patience = 50 * time.Millisecond
			}
			e, err := r.Run(t.Context(), c, func(Line) {})
			// If the name is taken, it may be by the same command, of a run that the agent has forgotten.
			taken := errors.Is(err, errExists)
			if e.NeverStarted != (err != nil && !taken) {
				t.Errorf("%+v, %v", e, err)
			}
			if tc.want == "" && (err != nil || !e.Exited || e.Code != 0) {
				t.Errorf("%+v, %v", e, err)
			}
			if tc.want == "cut off" {
				if err != nil || e.Exited || e.Note != noteCutOff {
					t.Errorf("%+v, %v", e, err)
				}
			} else if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || e.Code != -1) {
				t.Errorf("%+v, %v; want %q", e, err, tc.want)
			}
			if tc.asked != 0 && len(f.started) != tc.asked {
				t.Errorf("asked %d times, want %d", len(f.started), tc.asked)
			}
			if err == nil {
				return
			}
			// It was not started, so it never may be, even if the question reaches systemd late. And who asks later hears why.
			if err := claim(r.base(c.Run, c.N)); !errors.Is(err, errTwice) {
				t.Errorf("it can still start: %v", err)
			}
			f.gone = isGone
			if e, err := r.Attach(t.Context(), c, 0, func(Line) {}); err != nil || e.Exited ||
				e.NeverStarted == taken || !strings.HasPrefix(e.Note, "could not be started: ") || !strings.Contains(e.Note, tc.want) {
				t.Errorf("later: %+v, %v", e, err)
			}
		})
	}
}

// The first unit fails before it becomes the command, as on a machine that is out of file handles, and systemd's answer
// gets lost. Then the command must not run in a second unit while the first one's exit file says that it never started.
func TestRunWhenTheFirstUnitFails(t *testing.T) {
	ran := false
	second := func(u unit) error {
		if claim(u.base) == nil {
			ran = true
		}
		return nil
	}
	for name, first := range map[string]func(r *Runner, u unit) error{
		"without its output file": func(r *Runner, u unit) error {
			return errors.Join(os.Rename(u.base+".out", u.base+".gone"), become(u.base, r.files), os.Rename(u.base+".gone", u.base+".out"))
		},
		"before it can claim it": func(_ *Runner, u unit) error {
			return ended(u.base, env("exit-code", "exited", "1"), time.Now())
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSystemd{gone: isGone}
			r, c := newRunner(t, f)
			f.starts = []func(unit) error{func(u unit) error { _ = first(r, u); return errNoAnswer }, second}
			e, err := r.Run(t.Context(), c, func(Line) {})
			if err != nil || e.Exited || !e.NeverStarted || ran {
				t.Errorf("%+v, %v; it ran: %v", e, err, ran)
			}
			if claim(r.base(c.Run, c.N)) == nil {
				t.Error("it can still start")
			}
		})
	}
}

func TestAttach(t *testing.T) {
	asks := 0
	f := &fakeSystemd{starts: []func(unit) error{says(nil)}}
	r, c := newRunner(t, f)
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}

	// It runs, and systemd does not always answer: that is not the end of it.
	f.gone = func(string) (bool, error) {
		if asks++; asks == 5 {
			return false, runs(t, "late\n")(f.started[0])
		}
		return false, errNotSent
	}
	var lines []Line
	e, err := r.Attach(t.Context(), c, 0, func(l Line) { lines = append(lines, l) })
	if err != nil || !e.Exited || len(lines) != 1 {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}

	// No unit and no exit file: cut off, with the output there is.
	next := func() string {
		c.N++
		if err := r.start(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		return r.base(c.Run, c.N)
	}
	attach := func() (Exit, error) {
		lines = nil
		return r.Attach(t.Context(), c, 0, func(l Line) { lines = append(lines, l) })
	}
	base := next()
	f.gone = isGone
	for range 2 {
		if e, err := attach(); err != nil || e.Note != noteNeverStarted || !e.NeverStarted {
			t.Errorf("it has not started: %+v, %v", e, err)
		}
	}
	if err := claim(base); !errors.Is(err, errTwice) {
		t.Errorf("it can still start: %v", err)
	}
	// Its unit has ended, and what ran was only upkeep-agent: the exit code is not the command's.
	for _, tc := range []struct{ result, code, status, note string }{
		{"exit-code", "exited", "1", noteNeverStarted},
		{"resources", "", "", "systemd could not start it: resources"},
		{"signal", "killed", "KILL", "killed by SIGKILL"},
	} {
		base := next()
		if err := ended(base, env(tc.result, tc.code, tc.status), time.Now()); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if e, err := attach(); err != nil || e.Exited || e.Code != -1 || e.Note != tc.note || !e.NeverStarted || e.At.IsZero() {
				t.Errorf("%s: %+v, %v", tc.result, e, err)
			}
		}
		if err := claim(base); !errors.Is(err, errTwice) {
			t.Errorf("%s: it can still start: %v", tc.result, err)
		}
	}
	// Its unit is not there yet, and is when the agent looks again.
	next()
	f.gone = func(string) (bool, error) {
		f.gone = isThere
		return true, runs(t, "late")(f.started[len(f.started)-1])
	}
	if e, err := attach(); err != nil || !e.Exited || e.NeverStarted {
		t.Errorf("it has started after all: %+v, %v", e, err)
	}
	f.gone = isGone
	base = next()
	if err := claim(base); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".out", []byte("half a li"), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, err := attach(); err != nil || e.Note != noteCutOff || e.NeverStarted || !slices.Equal(texts(lines), []string{"half a li"}) {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}
	// The agent had read more than was on the disk when the power went.
	if e, err := r.Attach(t.Context(), c, 17000, func(l Line) { t.Errorf("a line: %+v", l) }); err != nil || e.Exited ||
		!strings.HasPrefix(e.Note, noteCutOff) || !strings.Contains(e.Note, "the last 16991 bytes that were read") {
		t.Errorf("from beyond the end: %+v, %v", e, err)
	}

	// The exit file is written just before the unit goes away, and after the agent last looked.
	next()
	f.gone = func(string) (bool, error) { return true, runs(t, "")(f.started[len(f.started)-1]) }
	if e, err := attach(); err != nil || !e.Exited {
		t.Errorf("%+v, %v", e, err)
	}

	// Files that cannot be read are no reason to say anything while the command runs.
	base = next()
	if err := os.Rename(base+".out", base+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".exit", []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	asks = 0
	f.gone = func(string) (bool, error) {
		if asks++; asks == 5 {
			return false, errors.Join(os.Remove(base+".exit"), os.Rename(base+".away", base+".out"), runs(t, "x\n")(f.started[len(f.started)-1]))
		}
		return false, nil
	}
	if e, err := attach(); err != nil || !e.Exited || e.Note != "" || len(lines) != 1 {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}
	// When it is over, they are.
	base = next()
	f.gone = isGone
	if err := os.WriteFile(base+".exit", []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, err := attach(); err == nil || e.Exited || e.Code != -1 {
		t.Errorf("an exit file nobody understands: %+v, %v", e, err)
	}
	base = next()
	if err := errors.Join(runs(t, "")(f.started[len(f.started)-1]), os.Remove(base+".out")); err != nil {
		t.Fatal(err)
	}
	if e, err := attach(); err != nil || !e.Exited || !strings.HasPrefix(e.Note, "some of its output is lost") {
		t.Errorf("no output file: %+v, %v", e, err)
	}

	// The agent stops: the command is not stopped, and nothing is said about how it ended.
	c.N++
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	f.gone = func(string) (bool, error) { return false, errNoAnswer }
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	e, err = r.Attach(ctx, c, 0, func(Line) {})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "systemd did not say") || e.Exited || e.Code != -1 {
		t.Errorf("%+v, %v", e, err)
	}
	if len(f.stopped) != 0 {
		t.Errorf("stopped %v", f.stopped)
	}

	f.gone = isGone
	if _, err := r.Attach(t.Context(), Command{Run: c.Run, N: 99}, 0, func(Line) {}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command there never was: %v", err)
	}
}

// A command whose folder cannot be read for a moment may still run, so only the caller can end the waiting.
func TestAttachUnreadableFolder(t *testing.T) {
	f := &fakeSystemd{starts: []func(unit) error{runs(t, "one\n")}, gone: isGone}
	r, c := newRunner(t, f)
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	dir := r.Dir(c.Run)
	if err := errors.Join(os.Rename(dir, dir+".away"), os.Symlink(dir, dir)); err != nil { // a loop
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.Attach(ctx, c, 0, func(Line) {}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), dir) {
		t.Errorf("while it cannot be read: %v", err)
	}
	time.AfterFunc(20*time.Millisecond, func() {
		// In one step: there is never no folder, which would mean that there is no such command.
		if err := errors.Join(os.Symlink(dir+".away", dir+".new"), os.Rename(dir+".new", dir)); err != nil {
			t.Error(err)
		}
	})
	var lines []Line
	e, err := r.Attach(t.Context(), c, 0, func(l Line) { lines = append(lines, l) })
	if err != nil || !e.Exited || e.Code != 0 || !slices.Equal(texts(lines), []string{"one"}) {
		t.Errorf("after that: %+v, %v, %+v", e, err, lines)
	}
}

func TestStop(t *testing.T) {
	f := &fakeSystemd{starts: []func(unit) error{func(u unit) error { return claim(u.base) }}, gone: isThere}
	r, c := newRunner(t, f)
	if err := r.Stop(t.Context(), c.Run, c.N); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command there is not: %v", err)
	}
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	// systemd is updated meanwhile: Stop asks again.
	f.stops = []func(unit) error{says(errNotSent), says(errNoAnswer), says(nil)}
	if err := r.Stop(t.Context(), c.Run, c.N); err != nil || len(f.stopped) != 3 || f.stopped[0] != "upkeep-patch-15-04.service" {
		t.Errorf("%v, %v", err, f.stopped)
	}
	f.stops, r.patience = []func(unit) error{says(errNotSent)}, 50*time.Millisecond
	if err := r.Stop(t.Context(), c.Run, c.N); err == nil || !strings.Contains(err.Error(), "upkeep-patch-15-04.service may still run") {
		t.Errorf("systemd stays away: %v", err)
	}
	// It exits with a code that would pass, and the unit could not note that it was stopped: it was not done all the same.
	if err := ended(r.base(c.Run, c.N), env("exit-code", "exited", "10"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if e, err := r.Attach(t.Context(), c, 0, func(Line) {}); err != nil || e.Exited || e.Note != noteStopped {
		t.Errorf("%+v, %v", e, err)
	}
}

// An abort as soon as there is a command to stop: when Stop says yes, the command does not run.
func TestStopDuringTheStart(t *testing.T) {
	for range 200 {
		f := &fakeSystemd{starts: []func(unit) error{func(u unit) error {
			if err := claim(u.base); err != nil {
				return nil // what the unit does then: nothing
			}
			t.Error("it started after Stop said yes")
			return nil
		}}, gone: isGone}
		r, c := newRunner(t, f)
		start := f.starts[0]
		stopped := make(chan struct{})
		f.starts[0] = func(u unit) error { <-stopped; return start(u) }
		go func() {
			defer close(stopped)
			for errors.Is(r.Stop(context.Background(), c.Run, c.N), os.ErrNotExist) {
			}
		}()
		if e, err := r.Run(t.Context(), c, func(Line) {}); err != nil || e.Exited || e.Note != noteStopped {
			t.Fatalf("%+v, %v", e, err)
		}
	}
}

// A command whose files cannot be made was not started. Later it can be, with the same number. The test with a full disk is
// TestSystemdDiskFull.
func TestRunFilesNotMade(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	f := &fakeSystemd{starts: []func(unit) error{runs(t, "x")}, gone: isGone}
	r, c := newRunner(t, f)
	for _, dir := range []string{filepath.Dir(r.spool), r.Dir(c.Run)} { // the run's folder cannot be made, and then nothing in it
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.Chmod(dir, 0o500)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(t.Context(), c, func(Line) {}); !errors.Is(err, ErrNotMade) || !errors.Is(err, os.ErrPermission) || len(f.started) != 0 {
			t.Errorf("%s: err = %v, started %d times", dir, err, len(f.started))
		}
		if n, err := r.Last(c.Run); n != 0 || err != nil {
			t.Errorf("%s: Last = %d, %v", dir, n, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if e, err := r.Run(t.Context(), c, func(Line) {}); err != nil || !e.Exited {
		t.Errorf("%+v, %v", e, err)
	}
}

// The agent dies while it makes a command's files.
func TestAttachWithoutAnOutputFile(t *testing.T) {
	r, c := newRunner(t, &fakeSystemd{gone: isGone})
	if err := r.makeFiles(c); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.base(c.Run, c.N) + ".out"); err != nil {
		t.Fatal(err)
	}
	if e, err := r.Attach(t.Context(), c, 0, func(Line) {}); err != nil || e.Note != noteNeverStarted || !e.NeverStarted {
		t.Errorf("%+v, %v", e, err)
	}
}

// An abort while systemd is away: the command never starts, also not when systemd is back.
func TestStopBeforeTheStart(t *testing.T) {
	f := &fakeSystemd{gone: isGone}
	r, c := newRunner(t, f)
	f.starts = []func(unit) error{func(unit) error {
		if err := r.Stop(t.Context(), c.Run, c.N); err != nil {
			t.Errorf("Stop: %v", err)
		}
		return errNotSent
	}, runs(t, "it ran")}
	e, err := r.Run(t.Context(), c, func(l Line) { t.Errorf("a line: %+v", l) })
	if err != nil || e.Exited || e.Note != noteStopped || len(f.started) != 1 {
		t.Errorf("%+v, %v, asked %d times", e, err, len(f.started))
	}
}

func TestLast(t *testing.T) {
	r, _ := newRunner(t, &fakeSystemd{})
	run := RunID{"patch", 7}
	if n, err := r.Last(run); n != 0 || err != nil {
		t.Errorf("no such run: %d, %v", n, err)
	}
	if err := os.MkdirAll(r.Dir(run), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"01.out", "02.todo", "99.out", "100.exit.tmp", "x.out", "run.json", "20261217.log", "20261218.out.gz"} {
		if err := os.WriteFile(filepath.Join(r.Dir(run), name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.Last(run); n != 100 || err != nil {
		t.Errorf("Last = %d, %v", n, err)
	}
	// Any one of a command's files is enough.
	for i, ext := range []string{"todo", "cmd", "stopped", "done", "out", "cut", "exit", "facts"} {
		if err := os.WriteFile(r.base(run, 101+i)+"."+ext, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if n, err := r.Last(run); n != 101+i || err != nil {
			t.Errorf("with a file .%s, Last = %d, %v", ext, n, err)
		}
	}
}

// asked says whether the machine goes down, or may.
func TestReboot(t *testing.T) {
	away, refused := fmt.Errorf("%w: gone", errNotSent), errors.New("RPM keeps it up")
	for name, c := range map[string]struct {
		answers []error
		asked   bool
		err     error
	}{
		"it reboots":                              {[]error{nil}, true, nil},
		"it does not":                             {[]error{refused}, false, refused},
		"systemd is back soon":                    {[]error{away, errNoAnswer, nil}, true, nil},
		"systemd stays away":                      {[]error{away}, false, errNotSent},
		"systemd never answers":                   {[]error{errNoAnswer}, true, errNoAnswer},
		"it was asked, and then is away":          {[]error{errNoAnswer, away}, true, errNotSent},
		"it did not answer, and then says no":     {[]error{errNoAnswer, refused}, true, refused},
		"it is asked in vain, and then cannot be": {[]error{away, refused}, false, refused},
	} {
		r, _ := newRunner(t, &fakeSystemd{reboots: c.answers})
		r.patience = 20 * time.Millisecond
		if asked, err := r.Reboot(t.Context()); asked != c.asked || !errors.Is(err, c.err) {
			t.Errorf("%s: %v, %v", name, asked, err)
		}
	}
}

// fakePower is a machine whose logind knows these locks. From systemd 257 on, strict, any of them makes it refuse.
type fakePower struct {
	locks           []inhibitor
	strict, noLogin bool
	broken          bool  // there is a logind, and it has failed
	unread          error // why the list of them cannot be read
	says, noTarget  error
	asked           string
	prepares, stops bool  // logind, and systemd, has begun a shutdown
	silent          error // why logind does not say so; for one that is not there the bus never answers, and the time is up
}

func (p *fakePower) inhibited() (string, error) {
	if p.noLogin {
		p.silent = errNoAnswer
		return "", p.silent
	}
	if p.broken {
		return "", dbus.Error{Name: busError + "ServiceUnknown"}
	}
	what := "idle"
	for _, l := range p.locks {
		if l.Mode == "block" {
			what += ":" + l.What
		}
	}
	return what, nil
}

func (p *fakePower) inhibitors() ([]inhibitor, error) { return p.locks, p.unread }

func (p *fakePower) hasLogin() (bool, error) { return !p.noLogin, nil }

func (p *fakePower) reboot() error {
	p.asked += "logind "
	if what, _ := p.inhibited(); p.strict && shutdown(what) {
		return dbus.Error{Name: loginDest + ".BlockedByInhibitorLock", Body: []any{"Access denied due to active block inhibitor"}}
	}
	return p.says
}

func (p *fakePower) preparing() (bool, error) {
	if p.noLogin {
		p.silent = errNoAnswer
	}
	if p.broken {
		return false, dbus.Error{Name: busError + "ServiceUnknown"}
	}
	return p.prepares, p.silent
}

func (p *fakePower) stopping() (bool, error) { return p.stops, p.silent }

func (p *fakePower) target() error { p.asked += "systemd "; return p.noTarget }

// Only when logind and systemd both say so does the machine stay up.
func TestGoingDown(t *testing.T) {
	for name, c := range map[string]struct {
		p     fakePower
		down  bool
		known bool
	}{
		"it stays up":                    {fakePower{}, false, true},
		"logind waits for a lock":        {fakePower{prepares: true}, true, true},
		"systemd shuts it down":          {fakePower{stops: true}, true, true},
		"logind does not answer":         {fakePower{silent: errNoAnswer}, false, false},
		"logind has failed":              {fakePower{broken: true}, false, false},
		"no logind, and it stays up":     {fakePower{noLogin: true}, false, true},
		"no logind, and it is shut down": {fakePower{noLogin: true, stops: true}, true, true},
	} {
		if down, err := goingDown(&c.p); down != c.down || (err == nil) != c.known || err != nil && !strings.HasSuffix(err.Error(), ". To restart it: sudo systemctl restart systemd-logind. If it cannot run on this machine: sudo systemctl mask --now systemd-logind") {
			t.Errorf("%s: %v, %v", name, down, err)
		}
	}
}

func TestInhibitors(t *testing.T) {
	rpm := inhibitor{What: "sleep:shutdown:idle", Who: "RPM", Why: "Transaction running", Mode: "block", PID: 4711}
	with := func(change func(*inhibitor)) inhibitor {
		l := rpm
		change(&l)
		return l
	}
	delay, kabs := with(func(l *inhibitor) { l.Mode = "delay" }), with(func(l *inhibitor) { l.UID = 1000 })
	no := func(name, text string) error { return dbus.Error{Name: name, Body: []any{text}} }
	const held = "RPM (process 4711) keeps the machine from shutting down: Transaction running. See systemd-inhibit --list"
	for name, c := range map[string]struct {
		p          fakePower
		asked, err string
	}{
		"nothing holds it up":                    {fakePower{}, "logind ", ""},
		"a lock that only wants a moment":        {fakePower{locks: []inhibitor{delay}, strict: true}, "logind ", ""},
		"a lock for others only":                 {fakePower{locks: []inhibitor{with(func(l *inhibitor) { l.Mode = "block-weak" })}, strict: true}, "logind ", ""},
		"a lock that keeps it awake":             {fakePower{locks: []inhibitor{with(func(l *inhibitor) { l.What = "sleep:handle-lid-switch" })}, strict: true}, "logind ", ""},
		"a package manager's":                    {fakePower{locks: []inhibitor{delay, kabs, rpm}}, "", held},
		"another user's":                         {fakePower{locks: []inhibitor{kabs}}, "logind ", ""},
		"another user's, and a kubelet's":        {fakePower{locks: []inhibitor{delay, kabs}}, "logind ", ""},
		"another user's, and a systemd from 257": {fakePower{locks: []inhibitor{kabs}, strict: true}, "logind systemd ", ""},
		"more delay locks than can be read":      {fakePower{locks: []inhibitor{delay}, unread: errors.New("too large")}, "logind ", ""},
		"a lock that cannot be read": {fakePower{locks: []inhibitor{kabs}, unread: errors.New("too large")}, "",
			"a program keeps the machine from shutting down, and the agent cannot find out which: too large"},
		"no logind":           {fakePower{noLogin: true}, "systemd ", ""},
		"logind has failed":   {fakePower{locks: []inhibitor{rpm}, broken: true}, "", errNotSent.Error() + ": systemd-logind: " + busError + "ServiceUnknown"},
		"it goes down by now": {fakePower{says: no(loginDest+".OperationInProgress", "")}, "logind ", ""},
		"logind says no":      {fakePower{says: no(busError+"AccessDenied", "Permission denied")}, "logind ", "systemd refused the reboot: Permission denied"},
		"logind is broken": {fakePower{says: no(busError+"Failed", "?"), noTarget: no(busError+"AccessDenied", "Unit reboot.target is masked.")}, "logind systemd ",
			"systemd refused the reboot: Unit reboot.target is masked."},
		"logind does not answer": {fakePower{says: no(noReply[0], "gone")}, "logind ", errNoAnswer.Error() + ": gone"},
	} {
		got := ""
		if err := reboot(&c.p); err != nil {
			got = err.Error()
		}
		if got != c.err || c.p.asked != c.asked {
			t.Errorf("%s: it asked %q: %q", name, c.p.asked, got)
		}
	}
}
