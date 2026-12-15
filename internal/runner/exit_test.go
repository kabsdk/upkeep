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

// What systemd says in the environment, through the file, to what the agent makes of it.
func TestRecordExit(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 10, 0, 5, time.UTC)
	for _, tc := range []struct {
		name, result, code, status string
		want                       Exit
	}{
		{"ok", "success", "exited", "0", Exit{Exited: true, Code: 0}},
		{"reboot needed", "exit-code", "exited", "10", Exit{Exited: true, Code: 10}},
		{"can't run it", "exit-code", "exited", "203", Exit{Exited: true, Code: 203,
			Note: "systemd uses 203 when it can't run the program: see journalctl for this unit"}},
		// Not failures to systemd, but the command didn't end by itself.
		{"SIGTERM", "success", "killed", "TERM", Exit{Code: -1, Note: "killed by SIGTERM"}},
		{"crash", "core-dump", "dumped", "SEGV", Exit{Code: -1, Note: "killed by SIGSEGV"}},
		{"timeout", "timeout", "killed", "TERM", Exit{Code: -1, Note: "timed out"}},
		{"timeout, then exit 0", "timeout", "exited", "0", Exit{Code: -1,
			Note: "timed out, or left a process behind that didn't stop for SIGTERM; it exited 0"}},
		{"out of memory", "oom-kill", "exited", "0", Exit{Code: -1, Note: "the kernel killed one of its processes: out of memory"}},
		{"never started", "resources", "", "", Exit{Code: -1, Note: "systemd couldn't start it: resources"}},
		{"something new", "surprise", "exited", "0", Exit{Code: -1, Note: "systemd says surprise (exited 0)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "04.exit")
			if err := RecordExit(path, env(tc.result, tc.code, tc.status), now); err != nil {
				t.Fatal(err)
			}
			tc.want.At = now
			if e, ended, err := readExit(path); e != tc.want || !ended || err != nil {
				t.Errorf("got %+v, %v, %v; want %+v", e, ended, err, tc.want)
			}
			if files, _ := os.ReadDir(dir); len(files) != 1 {
				t.Errorf("it left more than its file: %v", files)
			}
		})
	}
}

func TestRecordExitRefuses(t *testing.T) {
	dir := t.TempDir()
	ok := env("success", "exited", "0")
	if err := RecordExit("04.exit", ok, time.Now()); err == nil {
		t.Error("a relative path")
	}
	if err := RecordExit(filepath.Join(dir, "passwd"), ok, time.Now()); err == nil {
		t.Error("a file that isn't an exit file")
	}
	path := filepath.Join(dir, "04.exit")
	if err := RecordExit(path, env("", "", ""), time.Now()); err == nil || !strings.Contains(err.Error(), "only systemd runs this") {
		t.Errorf("by hand: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused call wrote the file")
	}
	if err := RecordExit(path, env("exit-code", "exited", "1"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := RecordExit(path, ok, time.Now()); !errors.Is(err, fs.ErrExist) {
		t.Errorf("over another: %v", err)
	}
	if e, _, _ := readExit(path); e.Code != 1 {
		t.Errorf("the first one is gone: %+v", e)
	}
}

// An exit file that can't be understood never counts as an exit code.
func TestReadExitMalformed(t *testing.T) {
	for _, text := range []string{"", "0", "{}", "null", `{"result":"success"`, `{"result":"success","code":"exited","status":""}`,
		`{"result":"success","code":"exited","status":"256"}`, `{"result":"success","code":"exited","status":"-1"}`,
		`{"result":"success","code":"exited","status":"0","more":1}`} {
		path := filepath.Join(t.TempDir(), "04.exit")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if e, ended, err := readExit(path); err == nil || ended || e.Exited || e.Code != -1 || !strings.Contains(err.Error(), path) {
			t.Errorf("%q: %+v, %v, %v", text, e, ended, err)
		}
	}
}
