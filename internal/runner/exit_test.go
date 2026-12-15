package runner

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(result, code, status string) func(string) string {
	return func(name string) string {
		return map[string]string{"SERVICE_RESULT": result, "EXIT_CODE": code, "EXIT_STATUS": status}[name]
	}
}

func mainPID(string) string { return "4711" }

// started makes the files of a command that has started.
func started(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "04")
	if err := errors.Join(os.WriteFile(base+".todo", []byte(`["/bin/x","$HOME"]`), 0o600), os.WriteFile(base+".out", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	argv, err := claim(base)
	if err != nil || len(argv) != 2 || argv[1] != "$HOME" {
		t.Fatalf("claim: %v, %v", argv, err)
	}
	return base
}

// What systemd says in the environment, through the file, to what the agent makes of it.
func TestEnded(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 10, 0, 5, time.UTC)
	for _, tc := range []struct {
		name, result, code, status string
		stopped                    bool
		want                       Exit
	}{
		{"ok", "success", "exited", "0", false, Exit{Exited: true, Code: 0}},
		{"reboot needed", "exit-code", "exited", "10", false, Exit{Exited: true, Code: 10}},
		{"left a process", "timeout", "exited", "10", false, Exit{Exited: true, Code: 10,
			Note: "it left a process behind that didn't stop for SIGTERM, and was killed 30 seconds later"}},
		{"crash", "core-dump", "dumped", "SEGV", false, Exit{Code: -1, Note: "killed by SIGSEGV"}},
		{"SIGTERM from its own script", "success", "killed", "TERM", false, Exit{Code: -1, Note: "killed by SIGTERM"}},
		{"never started", "resources", "", "", false, Exit{Code: -1, Note: "systemd couldn't start it: resources"}},
		// Whatever it exited with, it wasn't done.
		{"stopped", "success", "killed", "TERM", true, Exit{Code: -1, Note: noteStopped}},
		{"stopped, then exit 0", "success", "exited", "0", true, Exit{Code: -1, Note: noteStopped}},
		{"stopped, then exit 10", "exit-code", "exited", "10", true, Exit{Code: -1, Note: noteStopped}},
		{"timeout", "timeout", "killed", "TERM", true, Exit{Code: -1, Note: "timed out"}},
		{"timeout, then exit 0", "timeout", "exited", "0", true, Exit{Code: -1, Note: "timed out"}},
		{"out of memory", "oom-kill", "exited", "0", true, Exit{Code: -1, Note: "out of memory: the kernel killed one of its processes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := started(t)
			if tc.stopped {
				if err := stopping(base, mainPID); err != nil {
					t.Fatal(err)
				}
			} else if err := stopping(base, env(tc.result, tc.code, tc.status)); err != nil { // systemd runs it then too
				t.Fatal(err)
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
	if _, err := claim(base); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a second time: %v", err)
	}
	// Stopped before it has started: then it never does.
	base = filepath.Join(t.TempDir(), "05")
	if err := os.WriteFile(base+".todo", []byte(`["/bin/x"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stopping(base, mainPID); err != nil {
		t.Fatal(err)
	}
	if _, err := claim(base); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after it was stopped: %v", err)
	}
	if err := stopping(base, mainPID); err == nil {
		t.Error("a stop that can't be written down passed")
	}
}

func TestUnitCommand(t *testing.T) {
	base := filepath.Join(t.TempDir(), "04")
	for _, args := range [][]string{nil, {"run"}, {"run", "04"}, {"run", base + " "}, {"run", base, "x"}, {"shell", base}} {
		var errs strings.Builder
		if code := UnitCommand(args, os.Getenv, &errs); code != 2 || errs.Len() == 0 {
			t.Errorf("%q: exit %d, %q", args, code, errs.String())
		}
	}
	if err := ended(base, env("", "", ""), time.Now()); err == nil || !strings.Contains(err.Error(), "only systemd runs this") {
		t.Errorf("by hand: %v", err)
	}
	// A program that can't be run: the exit file says why, and ended doesn't write over it.
	if err := os.WriteFile(base+".todo", []byte(`["/does/not/exist"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := become(base); err == nil || !waiting(base) {
		t.Errorf("without an output file: %v", err)
	}
	if err := os.WriteFile(base+".out", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// execTo would turn this process's own output into the command's: only what comes before it is tried here.
	if err := os.WriteFile(base+".todo", []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := become(base); err == nil {
		t.Error("no error")
	}
	if err := ended(base, env("exit-code", "exited", "1"), time.Now()); err != nil {
		t.Error(err)
	}
	if e, done, err := readExit(base); err != nil || !done || e.Exited || e.Code != -1 ||
		!strings.HasPrefix(e.Note, "couldn't be started: its argv can't be read") {
		t.Errorf("%+v, %v, %v", e, done, err)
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

// An exit file that can't be understood never counts as an exit code.
func TestReadExitMalformed(t *testing.T) {
	for _, text := range []string{"", "0", "{}", "null", `{"result":"success"`, `{"result":"success","code":"exited","status":""}`,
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
