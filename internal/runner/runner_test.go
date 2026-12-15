package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// fakeSystemd stands in for systemd. Each call of start takes the next of its answers; the last one stays.
type fakeSystemd struct {
	starts  []func(u unit) error
	started []unit
	stopped []string
	gone    func(name string) (bool, error)
}

func (f *fakeSystemd) start(_ context.Context, u unit) error {
	answer := f.starts[min(len(f.started), len(f.starts)-1)]
	f.started = append(f.started, u)
	return answer(u)
}

func (f *fakeSystemd) stop(_ context.Context, name string) error {
	f.stopped = append(f.stopped, name)
	return nil
}

func (f *fakeSystemd) ended(_ context.Context, name string) (bool, error) { return f.gone(name) }

// runs is systemd starting the command, which writes text and ends with exit code 0 at once.
func runs(t *testing.T, text string) func(unit) error {
	return func(u unit) error {
		if err := os.WriteFile(u.output, []byte(text), 0o600); err != nil {
			t.Error(err)
		}
		if err := RecordExit(u.atEnd[2], env("success", "exited", "0"), time.Now()); err != nil {
			t.Error(err)
		}
		return nil
	}
}

func says(err error) func(unit) error { return func(unit) error { return err } }

func isGone(string) (bool, error)  { return true, nil }
func isThere(string) (bool, error) { return false, nil }

// newRunner makes a runner in a directory of its own, whose files belong to whoever runs the test, and a command.
func newRunner(t *testing.T, f *fakeSystemd) (*Runner, Command) {
	t.Helper()
	dir := t.TempDir()
	prog := filepath.Join(dir, "dnf-patch")
	if err := os.WriteFile(prog, []byte("a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{spool: filepath.Join(dir, "runs"), helper: "/usr/bin/upkeep-agent", systemd: f, poll: time.Millisecond,
		unitPoll: time.Millisecond, patience: 50 * time.Millisecond,
		files: agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir}}
	return r, Command{Run: 1187, N: 4, Job: "patch", Step: "post-check", Argv: []string{prog, "$HOME"}, Timeout: time.Hour}
}

func TestRun(t *testing.T) {
	f := &fakeSystemd{starts: []func(unit) error{runs(t, "one\ntwo\n")}, gone: isGone}
	r, c := newRunner(t, f)
	var lines []Line
	e, err := r.Run(t.Context(), c, func(l Line) { lines = append(lines, l) })
	if err != nil || !e.Exited || e.Code != 0 || !slices.Equal(texts(lines), []string{"one", "two"}) {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}
	dir := filepath.Join(r.spool, "1187")
	want := unit{name: "upkeep-1187-04.service", description: "Upkeep run 1187: patch, step post-check", argv: c.Argv,
		env: []string{"PATH=" + agentconfig.UnitPath, "UPKEEP_RUN=1187", "UPKEEP_JOB=patch", "UPKEEP_STEP=post-check", "UPKEEP_PEER=",
			"UPKEEP_FACTS=" + dir + "/04.facts"},
		output: dir + "/04.out", atEnd: []string{"/usr/bin/upkeep-agent", "record-exit", dir + "/04.exit"}, timeout: time.Hour}
	if len(f.started) != 1 || !reflect.DeepEqual(f.started[0], want) {
		t.Errorf("started %+v\nwant %+v", f.started, want)
	}
	if n, err := r.Last(1187); n != 4 || err != nil {
		t.Errorf("Last = %d, %v", n, err)
	}
	// The number is used, whatever became of the command.
	if _, err := r.Run(t.Context(), c, func(Line) {}); !errors.Is(err, os.ErrExist) || len(f.started) != 1 {
		t.Errorf("the same number again: %v, started %d times", err, len(f.started))
	}
}

func TestRunRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Runner, *Command)
		want   string
	}{
		{"no run", func(_ *Runner, c *Command) { c.Run = 0 }, "numbered from 1"},
		{"no number", func(_ *Runner, c *Command) { c.N = 0 }, "numbered from 1"},
		{"no command", func(_ *Runner, c *Command) { c.Argv = nil }, "absolute path"},
		{"a relative program", func(_ *Runner, c *Command) { c.Argv = []string{"dnf"} }, "absolute path"},
		{"no time left", func(_ *Runner, c *Command) { c.Timeout = 0 }, "no time is left"},
		{"less than systemd can count", func(_ *Runner, c *Command) { c.Timeout = time.Nanosecond }, "no time is left"},
		{"no step", func(_ *Runner, c *Command) { c.Step = "" }, "plain names"},
		{"a second line in a name", func(_ *Runner, c *Command) { c.Peer = "a\nPATH=/tmp" }, "plain names"},
		{"a NUL", func(_ *Runner, c *Command) { c.Argv = append(c.Argv, "a\x00b") }, "isn't text"},
		{"not UTF-8", func(_ *Runner, c *Command) { c.Argv = append(c.Argv, "\xff") }, "isn't text"},
		{"a program others can write", func(_ *Runner, c *Command) { _ = os.Chmod(c.Argv[0], 0o777) }, "writable by"},
		{"no program", func(_ *Runner, c *Command) { _ = os.Remove(c.Argv[0]) }, "doesn't exist"},
		{"a $ in the spool", func(r *Runner, _ *Command) { r.spool += "$x" }, "can't have a $"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSystemd{starts: []func(unit) error{says(nil)}, gone: isGone}
			r, c := newRunner(t, f)
			tc.change(r, &c)
			e, err := r.Run(t.Context(), c, func(Line) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) || e.Exited || e.Code != -1 {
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
	for _, tc := range []struct {
		name   string
		starts []func(unit) error
		gone   func(string) (bool, error)
		asked  int    // how many times it was asked to start it; 0 for any number
		want   string // the error, or empty if the command ran
	}{
		{"comes back", []func(unit) error{away, away, runs(t, "x")}, isGone, 3, ""},
		{"stays away", []func(unit) error{away}, isGone, 0, "can't reach systemd"},
		{"says no", []func(unit) error{says(errors.New("no"))}, isGone, 1, "no"},
		{"the name is taken", []func(unit) error{says(errExists)}, isThere, 1, "already"},
		{"the question was lost", []func(unit) error{lost, runs(t, "x")}, isGone, 2, ""},
		// Started, though the answer never came: never a second time.
		{"it has run", []func(unit) error{func(u unit) error { _ = runs(t, "x")(u); return errNoAnswer }}, isGone, 1, ""},
		{"it runs", []func(unit) error{func(u unit) error {
			time.AfterFunc(20*time.Millisecond, func() { _ = runs(t, "x")(u) })
			return errNoAnswer
		}}, isThere, 1, ""},
		{"it got through after all", []func(unit) error{lost, func(u unit) error { _ = runs(t, "x")(u); return errExists }}, isGone, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSystemd{starts: tc.starts, gone: tc.gone}
			r, c := newRunner(t, f)
			e, err := r.Run(t.Context(), c, func(Line) {})
			if tc.want == "" && (err != nil || !e.Exited || e.Code != 0) {
				t.Errorf("%+v, %v", e, err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || e.Code != -1) {
				t.Errorf("%+v, %v; want %q", e, err, tc.want)
			}
			if tc.asked != 0 && len(f.started) != tc.asked {
				t.Errorf("asked %d times, want %d", len(f.started), tc.asked)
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

	// It runs, and systemd doesn't always answer: that isn't the end of it.
	f.gone = func(string) (bool, error) {
		if asks++; asks == 5 {
			return false, runs(t, "late\n")(f.started[0])
		}
		return false, errNotSent
	}
	var lines []Line
	e, err := r.Attach(t.Context(), c.Run, c.N, 0, func(l Line) { lines = append(lines, l) })
	if err != nil || !e.Exited || len(lines) != 1 {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}

	// No unit and no exit file: cut off, with the output there is.
	c.N++
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.file(c.Run, c.N, "out"), []byte("half a li"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.gone = isGone
	lines = nil
	e, err = r.Attach(t.Context(), c.Run, c.N, 0, func(l Line) { lines = append(lines, l) })
	if err != nil || e != cutOff || !slices.Equal(texts(lines), []string{"half a li"}) {
		t.Errorf("%+v, %v, %+v", e, err, lines)
	}

	// The exit file is written just before the unit goes away, and after the agent last looked.
	c.N++
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	f.gone = func(string) (bool, error) { return true, runs(t, "")(f.started[2]) }
	if e, err = r.Attach(t.Context(), c.Run, c.N, 0, func(Line) {}); err != nil || !e.Exited {
		t.Errorf("%+v, %v", e, err)
	}

	// The agent stops: the command isn't stopped, and nothing is said about how it ended.
	c.N++
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	f.gone = func(string) (bool, error) { return false, errNoAnswer }
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	e, err = r.Attach(ctx, c.Run, c.N, 0, func(Line) {})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "systemd didn't say") || e.Exited || e.Code != -1 {
		t.Errorf("%+v, %v", e, err)
	}
	if len(f.stopped) != 0 {
		t.Errorf("stopped %v", f.stopped)
	}

	if _, err := r.Attach(t.Context(), c.Run, 99, 0, func(Line) {}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command there never was: %v", err)
	}
}

func TestStop(t *testing.T) {
	f := &fakeSystemd{}
	r, _ := newRunner(t, f)
	if err := r.Stop(t.Context(), 1187, 104); err != nil || !slices.Equal(f.stopped, []string{"upkeep-1187-104.service"}) {
		t.Errorf("%v, %v", err, f.stopped)
	}
}

func TestLast(t *testing.T) {
	r, _ := newRunner(t, &fakeSystemd{})
	if n, err := r.Last(7); n != 0 || err != nil {
		t.Errorf("no such run: %d, %v", n, err)
	}
	if err := os.MkdirAll(r.dir(7), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"01.out", "02.out", "99.out", "100.out", "101.exit", "x.out", "200.out.tmp"} {
		if err := os.WriteFile(filepath.Join(r.dir(7), name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.Last(7); n != 100 || err != nil {
		t.Errorf("Last = %d, %v", n, err)
	}
}

// systemd would put its variables in place of $NAME. What it makes of $$ is checked against the real one.
func TestExecKeepsDollars(t *testing.T) {
	argv := []string{"/bin/x", "$HOME", "a$$b", "%n"}
	want := []execLine{{Path: "/bin/x", Argv: []string{"/bin/x", "$$HOME", "a$$$$b", "%n"}}}
	if got := exec(argv); !reflect.DeepEqual(got, want) || argv[1] != "$HOME" {
		t.Errorf("%+v, and argv is now %v", got, argv)
	}
}
