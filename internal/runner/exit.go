package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Exit is how a command ended.
type Exit struct {
	// Exited is true when the command ended by itself. Only then is Code its exit code; otherwise Code is -1, the
	// command has failed, and Note says why.
	Exited bool
	Code   int
	Note   string    // what there is to say besides the code, such as "timed out"; often empty
	At     time.Time // when it ended; zero if nobody saw it
}

// cutOff is the end of a command that has neither a unit nor an exit file.
var cutOff = Exit{Code: -1, Note: "cut off: the machine restarted under it, or its exit file couldn't be written"}

// record is what an exit file holds: what systemd said about the command, as it said it.
type record struct {
	Result string    `json:"result"` // $SERVICE_RESULT, such as success, exit-code, signal or timeout
	Code   string    `json:"code"`   // $EXIT_CODE: exited, killed or dumped; empty when no process was started
	Status string    `json:"status"` // $EXIT_STATUS: the exit code, or the signal's name without SIG
	At     time.Time `json:"at"`
}

const maxRecord = 4096

// RecordExit writes how a command ended to the exit file at path. systemd runs it, as upkeep-agent record-exit, when
// the last process of the command is gone (ExecStopPost=), and says how it ended in the environment.
func RecordExit(path string, getenv func(string) string, now time.Time) error {
	if !filepath.IsAbs(path) || filepath.Ext(path) != ".exit" {
		return fmt.Errorf("%q isn't the absolute path of an .exit file", path)
	}
	rec := record{Result: getenv("SERVICE_RESULT"), Code: getenv("EXIT_CODE"), Status: getenv("EXIT_STATUS"), At: now.UTC()}
	if rec.Result == "" {
		return errors.New("SERVICE_RESULT isn't set: only systemd runs this, when a command has ended")
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", path, errors.Join(err, fs.ErrExist))
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'))
}

// writeFile writes a file that is either there with all of its data or not there, whenever the machine goes down.
func writeFile(path string, data []byte) (err error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// readExit reads an exit file. Without one, ended is false. One that can't be understood is an error: the command has
// ended, and nobody knows how.
func readExit(path string) (e Exit, ended bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Exit{Code: -1}, false, nil
	}
	if err != nil {
		return Exit{Code: -1}, false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRecord))
	if err != nil {
		return Exit{Code: -1}, false, err
	}
	var rec record
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return Exit{Code: -1}, false, fmt.Errorf("%s: %w", path, err)
	}
	if e, err = rec.exit(); err != nil {
		return Exit{Code: -1}, false, fmt.Errorf("%s: %w", path, err)
	}
	return e, true, nil
}

// exit says what systemd's words mean. The exit code counts only if nothing else went wrong: a script that catches
// SIGTERM at its timeout and exits 0 has still timed out.
func (rec record) exit() (Exit, error) {
	e := Exit{Code: -1, At: rec.At}
	switch {
	case rec.Result == "":
		return e, errors.New("it has no result")
	case rec.Result == "timeout" && rec.Code == "exited":
		// systemd has one word for both: the command's own timeout, and a process that outlived SIGTERM afterwards.
		e.Note = "timed out, or left a process behind that didn't stop for SIGTERM; it exited " + rec.Status
	case rec.Result == "timeout":
		e.Note = "timed out"
	case rec.Result == "oom-kill":
		e.Note = "the kernel killed one of its processes: out of memory"
	case rec.Code == "":
		e.Note = "systemd couldn't start it: " + rec.Result
	case rec.Code == "killed" || rec.Code == "dumped":
		e.Note = "killed by SIG" + rec.Status
	case rec.Code == "exited" && (rec.Result == "success" || rec.Result == "exit-code"):
		code, err := strconv.Atoi(rec.Status)
		if err != nil || code < 0 || code > 255 {
			return e, fmt.Errorf("%q isn't an exit code", rec.Status)
		}
		e.Exited, e.Code = true, code
		if code == 203 {
			e.Note = "systemd uses 203 when it can't run the program: see journalctl for this unit"
		}
	default:
		e.Note = fmt.Sprintf("systemd says %s (%s %s)", rec.Result, rec.Code, rec.Status)
	}
	return e, nil
}
