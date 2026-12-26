package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

func env(result, code, status string) func(string) string {
	return func(name string) string {
		return map[string]string{"SERVICE_RESULT": result, "EXIT_CODE": code, "EXIT_STATUS": status}[name]
	}
}

// stops is what systemd says when it stops a command: for, such as timeout at its timeout, or success.
func stops(why string) func(string) string {
	return func(name string) string { return map[string]string{"MAINPID": "4711", "SERVICE_RESULT": why}[name] }
}

// ownFiles trusts what belongs to whoever runs the test, from dir down.
func ownFiles(dir string) agentconfig.Files {
	return agentconfig.Files{FS: agentconfig.OS, Owner: uint32(os.Getuid()), Top: dir}
}

// started makes the files of a command that has started.
func started(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "04")
	if err := errors.Join(os.WriteFile(base+".todo", []byte(`["/bin/x","$HOME"]`), 0o600), os.WriteFile(base+".out", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := claim(base); err != nil {
		t.Fatal(err)
	}
	if argv, err := readArgv(base); err != nil || len(argv) != 2 || argv[1] != "$HOME" {
		t.Fatalf("argv: %v, %v", argv, err)
	}
	return base
}

// What systemd says in the environment, through the file, to what the agent makes of it.
func TestEnded(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 10, 0, 5, time.UTC)
	for _, tc := range []struct {
		name, result, code, status string
		stopping                   func(string) string // what ExecStop= sees; nil if systemd does not run it, or it failed
		want                       Exit
	}{
		{"ok", "success", "exited", "0", env("success", "exited", "0"), Exit{Exited: true, Code: 0}},
		{"reboot needed", "success", "exited", "10", env("success", "exited", "10"), Exit{Exited: true, Code: 10}},
		{"failed", "exit-code", "exited", "3", nil, Exit{Exited: true, Code: 3}},
		{"left a process", "timeout", "exited", "0", env("success", "exited", "0"), Exit{Exited: true, Code: 0,
			Note: "it left a process behind that did not stop for SIGTERM, and was killed 30 seconds later"}},
		{"left a process, and needs a reboot", "timeout", "exited", "10", env("success", "exited", "10"), Exit{Exited: true, Code: 10,
			Note: "it left a process behind that did not stop for SIGTERM, and was killed 30 seconds later"}},
		{"crash", "core-dump", "dumped", "SEGV", nil, Exit{Code: -1, Note: "killed by SIGSEGV"}},
		{"SIGTERM from its own script", "success", "killed", "TERM", env("success", "killed", "TERM"), Exit{Code: -1, Note: "killed by SIGTERM"}},
		{"never started", "resources", "", "", nil, Exit{Code: -1, Note: "systemd could not start it: resources"}},
		// Whatever it exited with, it was not done.
		{"stopped", "success", "killed", "TERM", stops("success"), Exit{Code: -1, Note: noteStopped}},
		{"stopped, then exit 0", "success", "exited", "0", stops("success"), Exit{Code: -1, Note: noteStopped}},
		{"stopped, then exit 10", "success", "exited", "10", stops("success"), Exit{Code: -1, Note: noteStopped}},
		{"stopped, and did not listen", "timeout", "killed", "KILL", stops("success"), Exit{Code: -1, Note: noteStopped}},
		{"timeout", "timeout", "killed", "TERM", stops("timeout"), Exit{Code: -1, Note: "timed out"}},
		{"timeout, then exit 0", "timeout", "exited", "0", stops("timeout"), Exit{Code: -1, Note: "timed out"}},
		{"timeout, then exit 10", "timeout", "exited", "10", nil, Exit{Code: -1, Note: "timed out"}},
		{"timeout, then exit 0, and nobody noted it", "timeout", "exited", "0", nil, Exit{Code: -1, Note: "timed out"}},
		{"out of memory", "oom-kill", "exited", "0", stops("oom-kill"), Exit{Code: -1, Note: "out of memory: the kernel killed one of its processes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := started(t)
			if tc.stopping != nil {
				if err := stopping(base, tc.stopping); err != nil {
					t.Fatal(err)
				}
			}
			if err := ended(base, env(tc.result, tc.code, tc.status), now); err != nil {
				t.Fatal(err)
			}
			tc.want.At = now
			if e, done, err := readExit(base); e != tc.want || !done || err != nil {
				t.Errorf("got %+v, %v, %v; want %+v", e, done, err, tc.want)
			}
			if files, _ := os.ReadDir(filepath.Dir(base)); len(files) != 3 {
				t.Errorf("more than the argv, the output and the exit file: %v", files)
			}
		})
	}
}

// A command starts once, whatever systemd is asked how often.
func TestClaimOnce(t *testing.T) {
	base := started(t)
	if err := claim(base); !errors.Is(err, errTwice) {
		t.Errorf("a second time: %v", err)
	}
	// Stopped before it has started: then it never does.
	base = filepath.Join(t.TempDir(), "05")
	if err := os.WriteFile(base+".todo", []byte(`["/bin/x"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stopping(base, stops("success")); err != nil {
		t.Fatal(err)
	}
	if err := claim(base); !errors.Is(err, errTwice) {
		t.Errorf("after it was stopped: %v", err)
	}
	if err := stopping(base, stops("success")); err != nil {
		t.Errorf("Stop was faster to note it: %v", err)
	}
	// Its end is known already, as when a unit failed before it could claim it.
	base = filepath.Join(t.TempDir(), "06")
	if err := errors.Join(os.WriteFile(base+".todo", []byte(`["/bin/x"]`), 0o600), os.WriteFile(base+".exit", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := claim(base); !errors.Is(err, errTwice) || !waiting(base) {
		t.Errorf("after its end: %v", err)
	}
}

// A command that is said to have never started cannot start late, also when the disk has no room to write that down.
func TestNeverIsCertain(t *testing.T) {
	for _, full := range []bool{false, true} {
		base := filepath.Join(t.TempDir(), "04")
		if err := os.WriteFile(base+".todo", []byte(`["/bin/x"]`), 0o600); err != nil {
			t.Fatal(err)
		}
		if full {
			if err := os.Mkdir(base+".exit.tmp", 0o700); err != nil { // so the exit file cannot be written
				t.Fatal(err)
			}
		}
		if e, ok, _ := never(base, "because"); !ok || !e.NeverStarted || e.Note != "because" {
			t.Errorf("%+v, %v", e, ok)
		}
		if _, err := os.Lstat(base + ".exit"); full != errors.Is(err, os.ErrNotExist) {
			t.Errorf("the exit file, with a full disk %v: %v", full, err)
		}
		if err := claim(base); !errors.Is(err, errTwice) {
			t.Errorf("it can still start, with a full disk %v: %v", full, err)
		}
	}
	if e, ok, _ := never(started(t), "because"); ok || e.NeverStarted {
		t.Errorf("one that has started: %+v, %v", e, ok)
	}
}

func TestUnitCommand(t *testing.T) {
	dir := t.TempDir()
	base, files := filepath.Join(dir, "04"), ownFiles(dir)
	for _, args := range [][]string{nil, {"run"}, {"run", "04"}, {"run", base + " "}, {"run", base, "x"}, {"shell", base}} {
		var errs strings.Builder
		if code := UnitCommand(args, files, os.Getenv, &errs); code != 2 || errs.Len() == 0 {
			t.Errorf("%q: exit %d, %q", args, code, errs.String())
		}
	}
	// Files that somebody else could have put there.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"run", "stopping", "ended"} {
		var errs strings.Builder
		if code := UnitCommand([]string{what, base}, files, env("success", "exited", "0"), &errs); code != 1 ||
			!strings.Contains(errs.String(), "is writable by") {
			t.Errorf("%s in a folder others can write to: exit %d, %q", what, code, errs.String())
		}
	}
	if left, err := os.ReadDir(dir); len(left) != 0 || err != nil {
		t.Errorf("it wrote there: %v, %v", left, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// By hand while the command runs, or before it.
	for _, ext := range []string{cmdExt, todoExt} {
		file := base + "." + ext
		if err := os.WriteFile(file, []byte(`["/bin/x"]`), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, what := range []string{"stopping", "ended"} {
			for _, pid := range []string{"", "4711"} {
				var errs strings.Builder
				if code := UnitCommand([]string{what, base}, files, func(name string) string { return map[string]string{"MAINPID": pid}[name] }, &errs); code != 1 ||
					!strings.Contains(errs.String(), "only systemd runs this") {
					t.Errorf("%s by hand, MAINPID %q: exit %d, %q", what, pid, code, errs.String())
				}
			}
		}
		if left, err := os.ReadDir(dir); len(left) != 1 || left[0].Name() != filepath.Base(file) || err != nil {
			t.Errorf("by hand it left %v, %v", left, err)
		}
		os.Remove(file)
	}
	// A program that cannot be run: the exit file says why, and ended does not write over it.
	if err := os.WriteFile(base+".todo", []byte(`["/does/not/exist"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Without an output file, and then a second unit, because systemd was asked twice: it says nothing about the end.
	if err := become(base, files); err == nil || waiting(base) {
		t.Errorf("without an output file: %v", err)
	}
	if err := os.WriteFile(base+".out", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(base + ".exit")
	if err := become(base, files); !errors.Is(err, errTwice) {
		t.Errorf("a second unit: %v", err)
	}
	if after, _ := os.ReadFile(base + ".exit"); len(before) == 0 || string(after) != string(before) {
		t.Errorf("it said\n%s, and then\n%s", before, after)
	}
	if e, done, err := readExit(base); err != nil || !done || !e.NeverStarted || !strings.Contains(e.Note, "04.out: no such file") {
		t.Errorf("%+v, %v, %v", e, done, err)
	}
	// execTo would turn this process's own output into the command's: only what comes before it is tried here.
	prog := filepath.Join(dir, "prog")
	if err := os.WriteFile(prog, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(prog, 0o777); err != nil {
		t.Fatal(err)
	}
	for argv, want := range map[string]string{`[]`: "its argv cannot be read", `["` + prog + `"]`: prog + " is writable by"} {
		if err := errors.Join(os.Remove(base+".exit"), os.WriteFile(base+".todo", []byte(argv), 0o600)); err != nil {
			t.Fatal(err)
		}
		var errs strings.Builder
		if code := UnitCommand([]string{"run", base}, files, os.Getenv, &errs); code != 1 || errs.Len() != 0 {
			t.Errorf("exit %d, %q", code, errs.String())
		}
		if err := ended(base, env("exit-code", "exited", "1"), time.Now()); err != nil {
			t.Error(err)
		}
		if e, done, err := readExit(base); err != nil || !done || e.Exited || e.Code != -1 || !e.NeverStarted ||
			!strings.HasPrefix(e.Note, "could not be started: "+want) {
			t.Errorf("%+v, %v, %v", e, done, err)
		}
	}
}

// What the agent waits for is there first, whatever the disk does with the rest.
func TestExitFileFirst(t *testing.T) {
	base := started(t)
	if err := os.Remove(base + ".out"); err != nil {
		t.Fatal(err)
	}
	if err := ended(base, env("exit-code", "exited", "10"), time.Now()); err == nil {
		t.Error("no error without an output file")
	}
	if e, done, err := readExit(base); err != nil || !done || e.Code != 10 {
		t.Errorf("%+v, %v, %v", e, done, err)
	}
	// After a power cut it may be empty: then it says nothing.
	if err := os.Truncate(base+".exit", 0); err != nil {
		t.Fatal(err)
	}
	if e, done, err := readExit(base); err != nil || done || e.Exited {
		t.Errorf("empty: %+v, %v, %v", e, done, err)
	}
}

// Somebody emptied the agent's directory while a command ran, and by now its number is that of another run's command.
func TestEndedElsewhere(t *testing.T) {
	base := started(t)
	if err := os.Remove(base + "." + cmdExt); err != nil {
		t.Fatal(err)
	}
	if err := ended(base, env("success", "exited", "0"), time.Now()); err == nil || !strings.Contains(err.Error(), "its argv is gone") {
		t.Errorf("err = %v", err)
	}
	if _, done, err := readExit(base); done || err != nil {
		t.Errorf("it wrote down an end: %v", err)
	}
}

// The program may be newer than the agent that reads what it wrote.
func TestReadExitFromANewerVersion(t *testing.T) {
	base := filepath.Join(t.TempDir(), "04")
	if err := os.WriteFile(base+".exit", []byte(`{"result":"exit-code","code":"exited","status":"10","more":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, done, err := readExit(base); err != nil || !done || !e.Exited || e.Code != 10 {
		t.Errorf("%+v, %v, %v", e, done, err)
	}
}

// An exit file that cannot be understood never counts as an exit code.
func TestReadExitMalformed(t *testing.T) {
	for _, text := range []string{"0", "{}", "null", `{"result":"success"`, `{"result":"success","code":"exited","status":""}`,
		`{"result":"exit-code","code":"exited","status":"256"}`, `{"result":"exit-code","code":"exited","status":"-1"}`,
		`{"result":"success","code":"exited","status":"1"}`, `{"result":"exit-code","code":"exited","status":"0"}`,
		`{"result":"surprise","code":"exited","status":"0"}`, `{"result":"success","code":"gone","status":"0"}`,
		`{"more":1}`} {
		base := filepath.Join(t.TempDir(), "04")
		if err := os.WriteFile(base+".exit", []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if e, done, err := readExit(base); err == nil || done || e.Exited || e.Code != -1 || !strings.Contains(err.Error(), base) {
			t.Errorf("%q: %+v, %v, %v", text, e, done, err)
		}
	}
}
