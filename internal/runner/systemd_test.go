package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests start real units, as root, on a machine made for them: test/systemd/run.sh runs them in a container.
// Anywhere else they are skipped. UPKEEP_SYSTEMD_TEST says which part to run: 1, before-restart or after-restart.
const (
	testHelper = "/usr/bin/upkeep-agent"
	testSpool  = "/var/lib/upkeep/runs"
	testBin    = "/usr/libexec/upkeep-test"
)

func onSystemd(t *testing.T, part string) *Runner {
	t.Helper()
	if os.Getenv("UPKEEP_SYSTEMD_TEST") != part {
		t.Skipf("needs UPKEEP_SYSTEMD_TEST=%s: see test/systemd/run.sh", part)
	}
	return New(testSpool, testHelper)
}

// script writes a program for a test, as a deployment would: root's, and writable by root only.
func script(t *testing.T, body string) string {
	t.Helper()
	if err := os.MkdirAll(testBin, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(testBin, strings.ReplaceAll(t.Name(), "/", "-"))
	if err := os.WriteFile(path, []byte("#!/bin/bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

var lastRun uint64

// command is a command of a run of its own.
func command(argv ...string) Command {
	lastRun++
	return Command{Run: RunID{"patch", lastRun}, N: 1, Step: "post-check", Argv: argv, Timeout: time.Minute}
}

type result struct {
	lines []Line
	exit  Exit
	err   error
}

func (r result) text() string {
	var b strings.Builder
	for _, l := range r.lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func runIt(t *testing.T, r *Runner, c Command) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var res result
	res.exit, res.err = r.Run(ctx, c, func(l Line) { res.lines = append(res.lines, l) })
	if res.err != nil {
		t.Fatalf("%s: %v", c.Run, res.err)
	}
	return res
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	b, err := osexec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

func running(t *testing.T, r *Runner, c Command) bool {
	t.Helper()
	ended, err := r.systemd.ended(t.Context(), unitName(c.Run, c.N))
	if err != nil {
		t.Fatal(err)
	}
	return !ended
}

func TestSystemdWhatACommandGets(t *testing.T) {
	r := onSystemd(t, "1")
	c := command(script(t, `
echo out; echo err >&2; echo out again
printf '<%s>\n' "$@"
echo "cwd $PWD"; readlink /proc/self/fd/0
echo facts=1 >"$UPKEEP_FACTS"
env | grep -E '^(PATH|HOME|USER|LOGNAME|SHELL|UPKEEP_|JOURNAL_)' | sort
yes | head -1; echo "pipe ${PIPESTATUS[0]}"
cut -d/ -f2,3 /proc/self/cgroup
echo "pid $PPID"; ulimit -Sn; grep -E '^Sig(Blk|Ign)' /proc/self/status
echo -n "no newline"
exit 10
`), "$HOME", "${PATH}", "%n %%", ";", `a "b" 'c' \d`, "", "two\nlines", "-x", "æ")
	c.Peer = "ldap02.example.com"
	got := runIt(t, r, c)
	dir := r.Dir(c.Run)
	want := `out
err
out again
<$HOME>
<${PATH}>
<%n %%>
<;>
<a "b" 'c' \d>
<>
<two
lines>
<-x>
<æ>
cwd /
/dev/null
HOME=/root
LOGNAME=root
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin
UPKEEP_FACTS=` + dir + `/01.facts
UPKEEP_JOB=patch
UPKEEP_PEER=ldap02.example.com
UPKEEP_RUN=` + c.Run.String() + `
UPKEEP_STEP=post-check
USER=root
y
pipe 141
upkeep.slice/` + unitName(c.Run, 1) + `
pid 1
1024
SigBlk:	0000000000000000
SigIgn:	0000000000000000
no newline
`
	if got.text() != want {
		t.Errorf("output:\n%s\nwant:\n%s", got.text(), want)
	}
	if !got.exit.Exited || got.exit.Code != 10 || got.exit.Note != "" || time.Since(got.exit.At) > time.Minute {
		t.Errorf("exit: %+v", got.exit)
	}
	if b, err := os.ReadFile(r.base(c.Run, 1) + ".facts"); string(b) != "facts=1\n" {
		t.Errorf("facts: %q, %v", b, err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o700 | os.ModeDir, dir + "/01.out": 0o600, dir + "/01.exit": 0o600,
		dir + "/01.done": 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode() != mode {
			t.Errorf("%s: %v, %v; want %v", path, fi, err, mode)
		}
	}
}

func TestSystemdExit(t *testing.T) {
	r := onSystemd(t, "1")
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		want         Exit
	}{
		{"ok", "exit 0", 0, Exit{Exited: true, Code: 0}},
		{"not now", "exit 12", 0, Exit{Exited: true, Code: 12}},
		{"failed", "exit 1", 0, Exit{Exited: true, Code: 1}},
		{"killed", "kill -KILL $$", 0, Exit{Code: -1, Note: "killed by SIGKILL"}},
		{"ends itself with SIGTERM", "kill $$; sleep 9", 0, Exit{Code: -1, Note: "killed by SIGTERM"}},
		{"timeout", "sleep 60", time.Second, Exit{Code: -1, Note: "timed out"}},
		{"timeout, and says it is fine", "trap 'exit 0' TERM; sleep 60 & wait", time.Second, Exit{Code: -1, Note: "timed out"}},
		{"leaves what does not stop", "(trap '' TERM; exec setsid sleep 60) >/dev/null 2>&1 & sleep 0.3; exit 0", 0,
			Exit{Exited: true, Code: 0, Note: "it left a process behind that did not stop for SIGTERM, and was killed 30 seconds later"}},
		{"leaves what does not stop, and needs a reboot", "(trap '' TERM; exec setsid sleep 60) >/dev/null 2>&1 & sleep 0.3; exit 10", 0,
			Exit{Exited: true, Code: 10, Note: "it left a process behind that did not stop for SIGTERM, and was killed 30 seconds later"}},
		{"timeout, and says a reboot is needed", "trap 'exit 10' TERM; sleep 60 & wait", time.Second, Exit{Code: -1, Note: "timed out"}},
		{"does not stop for SIGTERM", "trap '' TERM; sleep 60 & sleep 60; wait", time.Second, Exit{Code: -1, Note: "timed out"}},
	} {
		c := command(script(t, "")) // numbered before the tests run at once
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c.Argv = []string{script(t, tc.script)}
			if tc.timeout != 0 {
				c.Timeout = tc.timeout
			}
			got := runIt(t, New(testSpool, testHelper), c).exit
			got.At = time.Time{}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("not a program", func(t *testing.T) {
		path := script(t, "")
		if err := os.WriteFile(path, []byte("\x00\x01garbage"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := runIt(t, r, command(path)).exit; got.Exited || !got.NeverStarted || got.Note != "could not be started: "+path+": exec format error" {
			t.Errorf("got %+v", got)
		}
	})
}

// A machine that stays up says so, with a logind and without: an error would keep the lease after every restart of the agent.
func TestSystemdGoingDown(t *testing.T) {
	if down, err := onSystemd(t, "1").GoingDown(t.Context()); down || err != nil {
		t.Errorf("%v, %v", down, err)
	}
}

// What a script leaves running is stopped when the script ends, and leaves no failed unit behind.
func TestSystemdNothingIsLeft(t *testing.T) {
	r := onSystemd(t, "1")
	pid := filepath.Join(t.TempDir(), "pid")
	c := command(script(t, `setsid sleep 300 >/dev/null 2>&1 & echo $! >`+pid+`; exit 3`))
	if got := runIt(t, r, c).exit; got.Code != 3 {
		t.Errorf("exit: %+v", got)
	}
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/proc/" + strings.TrimSpace(string(b))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the process it left is still there: %v", err)
	}
	units := func() string {
		return sh(t, "systemctl", "list-units", "--all", "--plain", "--no-legend", unitName(c.Run, 1))
	}
	for range 50 { // the exit is known a moment before systemd is done with the unit
		if units() == "" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the unit is still there: %s", units())
}

func TestSystemdUnit(t *testing.T) {
	r := onSystemd(t, "1")
	c := command(script(t, "sleep 60"))
	c.Timeout = 90 * time.Second
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	show := sh(t, "systemctl", "show", unitName(c.Run, 1), "-p", "Description,Slice,RuntimeMaxUSec,TimeoutStopUSec,Type,ActiveState")
	for _, want := range []string{fmt.Sprintf("Description=Upkeep patch #%d, step post-check", c.Run.Number), "Slice=upkeep.slice",
		"RuntimeMaxUSec=1min 30s", "TimeoutStopUSec=30s"} {
		if !slices.Contains(strings.Split(show, "\n"), want) {
			t.Errorf("no %s in:\n%s", want, show)
		}
	}
	// The number is used, and so is the unit's name.
	if err := r.start(t.Context(), c); !errors.Is(err, os.ErrExist) {
		t.Errorf("the same command again: %v", err)
	}
	if err := r.systemd.start(t.Context(), unit{name: unitName(c.Run, 1), helper: testHelper, base: "/x", timeout: time.Second}); !errors.Is(err, errExists) {
		t.Errorf("the same unit again: %v", err)
	}

	if err := r.Stop(t.Context(), c.Run, 1); err != nil {
		t.Fatal(err)
	}
	if e, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 0, func(Line) {}); err != nil || e.Exited {
		t.Errorf("after Stop: %+v, %v", e, err)
	}
	if err := r.Stop(t.Context(), c.Run, 1); err != nil {
		t.Errorf("Stop, when it has ended: %v", err)
	}
}

// Stopped, a script may say that all is well. It is not: it was not done.
func TestSystemdStop(t *testing.T) {
	r := onSystemd(t, "1")
	for _, who := range []string{"Stop", "stop", "restart"} {
		c := command(script(t, "trap 'exit 0' TERM; echo ready; echo x >>/run/stopped-"+who+"; sleep 60 & wait"))
		if err := r.start(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		eventually(t, "it is ready", func() bool {
			b, _ := os.ReadFile(r.base(c.Run, 1) + ".out")
			return len(b) > 0
		})
		if who == "Stop" {
			if err := r.Stop(t.Context(), c.Run, 1); err != nil {
				t.Fatal(err)
			}
		} else {
			sh(t, "systemctl", who, unitName(c.Run, 1)) // needrestart, on Ubuntu, restarts services after an update
		}
		e, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 0, func(Line) {})
		if err != nil || e.Exited || e.Code != -1 || !strings.HasPrefix(e.Note, "stopped before it was done") {
			t.Errorf("%s: %+v, %v", who, e, err)
		}
		eventually(t, "the unit is gone", func() bool { return !running(t, r, c) })
		if b, err := os.ReadFile("/run/stopped-" + who); string(b) != "x\n" {
			t.Errorf("%s: it ran more than once: %q, %v", who, b, err)
		}
	}
}

// A script that does not listen is killed, and was stopped all the same: it did not time out.
func TestSystemdStopStubborn(t *testing.T) {
	r := onSystemd(t, "1")
	c := command(script(t, "trap '' TERM; echo ready; while :; do sleep 1; done"))
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it is ready", func() bool {
		b, _ := os.ReadFile(r.base(c.Run, 1) + ".out")
		return len(b) > 0
	})
	sh(t, "systemctl", "stop", unitName(c.Run, 1)) // and not Stop, which notes it itself
	if e, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 0, func(Line) {}); err != nil || e.Exited || e.Note != noteStopped {
		t.Errorf("%+v, %v", e, err)
	}
}

// A script that has used up its unit's processes: upkeep-agent unit cannot run when it is stopped.
func TestSystemdNoProcessesLeft(t *testing.T) {
	r := onSystemd(t, "1")
	dropIn := "/run/systemd/system/upkeep-.service.d"
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn+"/test.conf", []byte("[Service]\nTasksMax=12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, "systemctl", "daemon-reload")
	defer func() {
		_ = os.Remove(dropIn + "/test.conf")
		sh(t, "systemctl", "daemon-reload")
	}()
	for _, tc := range []struct {
		name, exit string
		timeout    time.Duration
		note       string
	}{
		{"timeout", "0", 2 * time.Second, "timed out"},
		{"stopped", "10", time.Minute, noteStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := command(script(t, "trap 'exit "+tc.exit+"' TERM; for i in 1 2 3 4 5 6 7 8 9 10; do sleep 60 & done; echo ready; wait"))
			c.Timeout = tc.timeout
			if err := r.start(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			eventually(t, "it is ready", func() bool {
				b, _ := os.ReadFile(r.base(c.Run, 1) + ".out")
				return string(b) == "ready\n"
			})
			if tc.name == "stopped" {
				if err := r.Stop(t.Context(), c.Run, 1); err != nil {
					t.Fatal(err)
				}
			}
			if e, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 0, func(Line) {}); err != nil || e.Exited || e.Note != tc.note {
				t.Errorf("%+v, %v", e, err)
			}
			if out := sh(t, "journalctl", "-u", unitName(c.Run, 1), "-o", "cat", "--no-pager"); !strings.Contains(out, "failed to create new OS thread") {
				t.Errorf("upkeep-agent unit could run after all:\n%s", out)
			}
		})
	}
}

// What is on the disk when the power goes while a command runs. The container's own restart does not show that: the
// kernel keeps what is not on the disk yet. So the spool is a file system in a file, and the file is copied.
func TestSystemdPowerCut(t *testing.T) {
	onSystemd(t, "1")
	dir := "/var/lib/upkeep-power" // and not below /tmp, where others can write
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mount := func(image string) string {
		at := strings.TrimSuffix(image, ".img")
		if err := os.MkdirAll(at, 0o700); err != nil {
			t.Fatal(err)
		}
		sh(t, "mount", "-o", "loop", image, at)
		t.Cleanup(func() { sh(t, "umount", at) })
		return at
	}
	live, cut := filepath.Join(dir, "live.img"), filepath.Join(dir, "cut.img")
	sh(t, "truncate", "-s", "32M", live)
	sh(t, "mkfs.ext4", "-q", live)
	r := New(mount(live)+"/runs", testHelper)
	c := command(script(t, "echo ready; sleep 60"))
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it runs", func() bool {
		b, _ := os.ReadFile(r.base(c.Run, 1) + ".out")
		return len(b) > 0
	})
	sh(t, "cp", live, cut)
	after := New(mount(cut)+"/runs", testHelper)
	after.systemd = &fakeSystemd{gone: isGone}
	// What it wrote is not on the disk yet, or it is: no matter. But it did start.
	if e, err := after.Attach(t.Context(), Command{Run: c.Run, N: 1}, 6, func(Line) {}); err != nil || e.Exited || !strings.HasPrefix(e.Note, noteCutOff) {
		t.Errorf("%+v, %v", e, err)
	}
	if err := r.Stop(t.Context(), c.Run, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 0, func(Line) {}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the unit is gone", func() bool { return !running(t, r, c) })
}

// The program is checked when it is about to run, not only when the agent read its config.
func TestSystemdProgramOthersCanWrite(t *testing.T) {
	r := onSystemd(t, "1")
	c := command(script(t, "echo it ran >/run/it-ran"))
	if err := os.Chmod(c.Argv[0], 0o757); err != nil {
		t.Fatal(err)
	}
	_, err := r.Run(t.Context(), c, func(Line) {})
	if err == nil || !strings.Contains(err.Error(), "writable by others") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat("/run/it-ran"); err == nil {
		t.Error("it ran")
	}
}

// TestMain also plays the agent: a process of its own, in a service of its own, that starts a command, follows it and
// writes down how far it read.
func TestMain(m *testing.M) {
	if argv := os.Getenv("UPKEEP_FAKE_AGENT"); argv != "" {
		run, _ := strconv.ParseUint(os.Getenv("UPKEEP_FAKE_AGENT_RUN"), 10, 64)
		c := Command{Run: RunID{"patch", run}, N: 1, Step: "patch", Argv: []string{argv}, Timeout: time.Minute}
		_, err := New(testSpool, testHelper).Run(context.Background(), c, func(l Line) {
			_ = os.WriteFile("/run/fake-agent", []byte(strconv.FormatInt(l.Next, 10)), 0o600)
		})
		fmt.Fprintln(os.Stderr, "the fake agent saw the end:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func fakeAgent(t *testing.T, argv string) Command {
	t.Helper()
	c := command(argv)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove("/run/fake-agent")
	sh(t, "systemd-run", "--unit=fake-agent", "--collect", "--setenv=UPKEEP_FAKE_AGENT="+argv,
		fmt.Sprintf("--setenv=UPKEEP_FAKE_AGENT_RUN=%d", c.Run.Number), self)
	return c
}

func TestSystemdAgentRestarts(t *testing.T) {
	r := onSystemd(t, "1")
	for _, tc := range []struct {
		name  string
		while string // what the command does until the agent is back: it is still running, or has ended
		back  func(c Command) bool
	}{
		{"still running", "while [ ! -e /run/back ]; do sleep 0.1; done", func(c Command) bool { return running(t, r, c) }},
		{"ended meanwhile", ":", func(c Command) bool { return !running(t, r, c) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove("/run/back")
			_ = os.Remove("/run/gone")
			c := fakeAgent(t, script(t, "echo one; echo two; while [ ! -e /run/gone ]; do sleep 0.1; done; echo three; "+tc.while+"; echo four; exit 10"))
			eventually(t, "the agent has read two lines", func() bool {
				b, _ := os.ReadFile("/run/fake-agent")
				return string(b) == "8"
			})
			sh(t, "systemctl", "kill", "--kill-whom=main", "-s", "KILL", "fake-agent")
			eventually(t, "the agent is gone", func() bool {
				return osexec.Command("systemctl", "is-active", "-q", "fake-agent").Run() != nil
			})
			if !running(t, r, c) {
				t.Fatal("the command died with its agent")
			}
			if err := os.WriteFile("/run/gone", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the third line", func() bool {
				b, _ := os.ReadFile(r.base(c.Run, 1) + ".out")
				return strings.Contains(string(b), "three\n") && tc.back(c)
			})
			if n, err := r.Last(c.Run); n != 1 || err != nil {
				t.Errorf("Last = %d, %v", n, err)
			}
			var lines []Line
			e, err := r.Attach(t.Context(), Command{Run: c.Run, N: 1}, 8, func(l Line) {
				lines = append(lines, l)
				if l.Text == "three" {
					_ = os.WriteFile("/run/back", nil, 0o600)
				}
			})
			if err != nil || !e.Exited || e.Code != 10 {
				t.Errorf("exit: %+v, %v", e, err)
			}
			if len(lines) != 2 || lines[0].Text != "three" || !lines[0].CaughtUp || lines[1].Text != "four" ||
				lines[1].CaughtUp != (tc.name == "ended meanwhile") {
				t.Errorf("lines: %+v", lines)
			}
		})
	}
}

// An update of systemd or of the bus in the middle of a command, as a patch does, changes nothing for the command.
func TestSystemdRestartsUnderACommand(t *testing.T) {
	r := onSystemd(t, "1")
	for _, tc := range []struct{ name, do string }{
		{"daemon-reload", "systemctl daemon-reload"},
		{"daemon-reexec", "systemctl daemon-reexec"},
		{"the bus restarts", `pid() { systemctl show -p MainPID --value dbus.service; }; old=$(pid)
systemctl restart "$(systemctl show -p Id --value dbus.service)" || systemctl kill -s KILL dbus.service
systemctl is-active -q systemd-logind && systemctl restart systemd-logind # Debian's answers nobody without this
sleep 1; [ "$(pid)" != "$old" ] || { echo "the bus is still $old"; exit 1; }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runIt(t, r, command(script(t, "sleep 1; "+tc.do+"; sleep 5; echo done; exit 10"), "$HOME", ";", "%n"))
			if !got.exit.Exited || got.exit.Code != 10 || !strings.HasSuffix(got.text(), "done\n") {
				t.Errorf("%+v\n%s", got.exit, got.text())
			}
			// And the next command starts.
			if got := runIt(t, r, command(script(t, "echo next"))); got.text() != "next\n" || got.exit.Code != 0 {
				t.Errorf("the next command: %+v\n%s", got.exit, got.text())
			}
		})
	}
}

// Short commands started while systemd reads its files again, or executes itself again, over and over: none is lost, runs
// twice or gets other arguments than its own.
func TestSystemdChangesWhileStarting(t *testing.T) {
	r := onSystemd(t, "1")
	for _, verb := range []string{"daemon-reload", "daemon-reexec"} {
		t.Run(verb, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					_ = osexec.Command("systemctl", verb).Run()
					if verb == "daemon-reexec" {
						time.Sleep(300 * time.Millisecond)
					}
				}
			}()
			counter := filepath.Join(t.TempDir(), "n")
			path := script(t, "echo x >>"+counter+`; printf '%s\n' "$@"`)
			args := []string{"$HOME", "^sda[0-9]$", ";", "a;b", "%n", "$$", "${PATH}", `\x41`}
			const n = 100
			for range n {
				got := runIt(t, r, command(append([]string{path}, args...)...))
				if !got.exit.Exited || got.exit.Code != 0 || got.text() != strings.Join(args, "\n")+"\n" {
					t.Errorf("%+v %q", got.exit, got.text())
				}
			}
			cancel()
			<-done
			if b, _ := os.ReadFile(counter); len(b) != 2*n {
				t.Errorf("%d commands ran, want %d", len(b)/2, n)
			}
		})
	}
}

// A full disk: the command's end cannot be written down, so it has failed.
func TestSystemdDiskFull(t *testing.T) {
	onSystemd(t, "1")
	spool := "/mnt/upkeep-full"
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	sh(t, "mount", "-t", "tmpfs", "-o", "size=256k,mode=0700", "tmpfs", spool)
	defer sh(t, "umount", spool)
	r := New(spool, testHelper)
	c := command(script(t, "head -c 1000000 /dev/zero; exit 0"))
	got := runIt(t, r, c).exit
	if got.Exited || got.Code != -1 || got.Note != noteCutOff {
		t.Errorf("got %+v", got)
	}
	eventually(t, "the reason in the journal", func() bool {
		return strings.Contains(sh(t, "journalctl", "-t", "upkeep-agent", "-o", "cat", "--no-pager"), "01: unit ended: write "+spool)
	})

	// The next command is not started, and leaves nothing. Once there is room it is, with the same number.
	c.N, c.Argv = 2, []string{script(t, "exit 0")}
	if _, err := r.Run(t.Context(), c, func(Line) {}); !errors.Is(err, ErrNotMade) || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("err = %v", err)
	}
	if n, err := r.Last(c.Run); n != 1 || err != nil {
		t.Errorf("Last = %d, %v", n, err)
	}
	if err := os.Truncate(r.base(c.Run, 1)+".out", 0); err != nil {
		t.Fatal(err)
	}
	if e, err := r.Run(t.Context(), c, func(Line) {}); err != nil || !e.Exited || e.Code != 0 {
		t.Errorf("with room again: %+v, %v", e, err)
	}
}

var restartRun = RunID{"patch", 4000000000}

func TestBeforeRestart(t *testing.T) {
	r := onSystemd(t, "before-restart")
	last, err := r.Last(restartRun)
	if err != nil {
		t.Fatal(err)
	}
	c := Command{Run: restartRun, N: last + 1, Step: "patch",
		Argv: []string{script(t, "trap 'exit 0' TERM; echo started; sleep 300 & wait")}, Timeout: time.Hour}
	if err := r.start(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it writes", func() bool {
		b, _ := os.ReadFile(r.base(c.Run, c.N) + ".out")
		return string(b) == "started\n"
	})
	osexec.Command("sync").Run()
}

func TestAfterRestart(t *testing.T) { afterRestart(t, "after-restart", noteCutOff) }

// In order, systemd stops the command first, and it may say that all is well.
func TestAfterShutdown(t *testing.T) { afterRestart(t, "after-shutdown", "stopped before it was done") }

func afterRestart(t *testing.T, part, note string) {
	r := onSystemd(t, part)
	n, err := r.Last(restartRun)
	if n == 0 || err != nil {
		t.Fatalf("Last = %d, %v", n, err)
	}
	var text string
	e, err := r.Attach(t.Context(), Command{Run: restartRun, N: n}, 0, func(l Line) { text += l.Text })
	if err != nil || e.Exited || e.Code != -1 || !strings.HasPrefix(e.Note, note) || text != "started" {
		t.Errorf("%+v, %v, %q", e, err, text)
	}
}
