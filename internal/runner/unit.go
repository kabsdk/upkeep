package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// A command's unit runs the agent's own program three times, each with the start of the command's file names, such as
// /var/lib/upkeep/runs/1187/04. The argv isn't in the unit: systemd writes a unit to a file, and after a daemon-reload
// reads some characters in it, $ among them, in another way than it wrote them.
//
//	upkeep-agent unit run BASE        ExecStart=      becomes the command
//	upkeep-agent unit stopping BASE   ExecStop=       notes that the command was stopped, or that it was done
//	upkeep-agent unit ended BASE      ExecStopPost=   writes how it ended
//
// The program may be replaced by a newer version while a command runs. So these arguments, the files' names and the
// fields of the exit file stay as they are: the old agent started the unit and reads the files, and the new program
// writes them.
//
// Which of these has happened is in the name of the file with the argv. Renaming it needs no space on a full disk, and
// only one process can do it, so no command runs twice.
const (
	todoExt    = "todo"    // not started
	cmdExt     = "cmd"     // started
	stoppedExt = "stopped" // stopped before it was done, or before it started
	doneExt    = "done"    // ended by itself, with exit code 0: after any other, systemd doesn't run ExecStop=
)

// waiting says whether a command hasn't started yet.
func waiting(base string) bool {
	_, err := os.Lstat(base + "." + todoExt)
	return err == nil
}

// move renames the file with the argv. It says false, without an error, if the file had another name by then.
func move(base, from, to string) (bool, error) {
	err := os.Rename(base+"."+from, base+"."+to)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// withdraw keeps a command that hasn't started from ever starting. It says false if there was none.
func withdraw(base string) bool {
	ok, _ := move(base, todoExt, stoppedExt)
	return ok
}

// errWritten is an error that the exit file tells already.
var errWritten = errors.New("the exit file says why")

// UnitCommand is what upkeep-agent unit does, and gives its exit code. systemd runs it, never a person. When it starts
// a command it doesn't come back: the process is the command's then.
func UnitCommand(args []string, files agentconfig.Files, getenv func(string) string, stderr io.Writer) int {
	if len(args) != 2 || !agentconfig.PlainPath(args[1]) {
		fmt.Fprintln(stderr, "upkeep-agent unit: systemd runs this, for a job's commands")
		return 2
	}
	base := args[1]
	// It runs what the files there say, and writes there, as root. So nobody else may have made them.
	err := files.CheckDir(filepath.Dir(base))
	if err == nil {
		switch args[0] {
		case "run":
			err = become(base, files)
		case "stopping":
			err = stopping(base, getenv)
		case "ended":
			err = ended(base, getenv, time.Now())
		default:
			fmt.Fprintf(stderr, "upkeep-agent unit: %q isn't known\n", args[0])
			return 2
		}
	}
	if err == nil {
		return 0
	}
	if !errors.Is(err, errWritten) {
		fmt.Fprintf(stderr, "%s: unit %s: %v\n", base, args[0], err) // to the journal
	}
	return 1
}

// become runs the command in place of this process, with its environment and its output file. Only an error comes back,
// and it is written to the exit file here: ended couldn't tell it from the command's own exit code.
func become(base string, files agentconfig.Files) error {
	// Opened here and not by systemd. On a machine with SELinux systemd may write only in some directories, and start
	// programs only from some. This process, a service without limits of its own, may do both anywhere.
	out, err := os.OpenFile(base+".out", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	argv, err := claim(base)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("it was started or stopped before, and no command is started twice")
	}
	if err == nil {
		err = files.CheckProgram(argv[0]) // checked before systemd was asked, which may be a minute ago
	}
	if err == nil {
		err = execTo(out, argv)
	}
	if w := writeRecord(base, record{Result: "exec", Error: err.Error(), At: time.Now().UTC()}); w != nil {
		return errors.Join(err, w)
	}
	return errWritten
}

func execTo(out *os.File, argv []string) error {
	for _, fd := range []int{1, 2} {
		if err := syscall.Dup3(int(out.Fd()), fd, 0); err != nil {
			return err
		}
	}
	// It says that stderr is the journal, which it isn't any more.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "JOURNAL_STREAM=") })
	return fmt.Errorf("%s: %w", argv[0], syscall.Exec(argv[0], argv, env))
}

// claim reads the argv, and notes that the command has started. A second time, there is nothing to claim.
func claim(base string) ([]string, error) {
	f, err := os.Open(base + "." + todoExt)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var argv []string
	if err := json.NewDecoder(f).Decode(&argv); err != nil || len(argv) == 0 {
		return nil, fmt.Errorf("its argv can't be read: %v", err)
	}
	if err := os.Rename(base+"."+todoExt, base+"."+cmdExt); err != nil {
		return nil, err
	}
	// On disk before the command does anything: if it takes the machine down, nobody must read that it never started.
	return argv, syncFile(filepath.Dir(base))
}

// stopping runs when systemd is about to stop what is left of a unit. Without $MAINPID the command has ended by itself,
// with exit code 0, and only what it left running is stopped. With it the command is stopped: at its timeout, by Stop,
// with systemctl, or because the machine shuts down. A script may catch SIGTERM and exit 0, and that must not count as
// done.
//
// This may fail, as when a script has used up the unit's processes. So nothing that Upkeep does needs it to see that a
// command has failed: systemd says itself that the time was up, and Stop notes its own stop. A systemctl stop or a
// shutdown has no other trace.
func stopping(base string, getenv func(string) string) error {
	if getenv("MAINPID") == "" {
		_, err := move(base, cmdExt, doneExt)
		return err
	}
	if ok, err := move(base, todoExt, stoppedExt); ok || err != nil {
		return err
	}
	if getenv("SERVICE_RESULT") == "timeout" {
		return nil
	}
	_, err := move(base, cmdExt, stoppedExt)
	return err
}

// record is what an exit file holds: what systemd said about the command, as it said it, or why it wasn't started.
type record struct {
	Result  string    `json:"result"`            // $SERVICE_RESULT, such as success, exit-code, signal or timeout
	Code    string    `json:"code"`              // $EXIT_CODE: exited, killed or dumped; empty when no process was started
	Status  string    `json:"status"`            // $EXIT_STATUS: the exit code, or the signal's name without SIG
	Stopped bool      `json:"stopped,omitempty"` // it was stopped before it was done, and not at its timeout
	Done    bool      `json:"done,omitempty"`    // it ended by itself, with exit code 0
	Error   string    `json:"error,omitempty"`   // why the program couldn't be run
	At      time.Time `json:"at"`
}

// ended writes how the command ended, when its last process is gone. systemd says how in the environment.
func ended(base string, getenv func(string) string, now time.Time) error {
	rec := record{Result: getenv("SERVICE_RESULT"), Code: getenv("EXIT_CODE"), Status: getenv("EXIT_STATUS"), At: now.UTC()}
	if rec.Result == "" {
		return errors.New("SERVICE_RESULT isn't set: only systemd runs this, when a command has ended")
	}
	if _, err := os.Lstat(base + ".exit"); err == nil {
		return nil // it couldn't be run, and the file says why
	}
	for ext, is := range map[string]*bool{stoppedExt: &rec.Stopped, doneExt: &rec.Done} {
		_, err := os.Lstat(base + "." + ext)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		*is = err == nil
	}
	return writeRecord(base, rec)
}

// writeRecord puts the exit file in place, and then waits until it and the output are on the disk. In that order: on a
// slow disk the waiting can take longer than the 30 seconds that systemd gives it. If the machine goes down in between,
// the exit file may be empty, which is the same as none.
func writeRecord(base string, rec record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, path := base+".exit.tmp", base+".exit"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return errors.Join(syncFile(path), syncFile(filepath.Dir(path)), syncFile(base+".out"))
}

// writeFile writes a file that is either there with all of its data or not there, whenever the machine goes down.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncFile(filepath.Dir(path))
}

// syncFile waits until a file, or the names in a directory, are on the disk.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

const maxRecord = 64 << 10

// readExit reads a command's exit file. Without one, or with an empty one, done is false. One that can't be read or
// understood is an error.
func readExit(base string) (e Exit, done bool, err error) {
	path := base + ".exit"
	unknown := Exit{Code: -1}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return unknown, false, nil
	}
	if err != nil {
		return unknown, false, err
	}
	defer f.Close()
	var rec record
	// A field this version doesn't know is from a newer one, and says no more than that.
	err = json.NewDecoder(io.LimitReader(f, maxRecord)).Decode(&rec)
	if errors.Is(err, io.EOF) {
		return unknown, false, nil
	}
	if err != nil {
		return unknown, false, fmt.Errorf("%s: %w", path, err)
	}
	if e, err = rec.exit(); err != nil {
		return unknown, false, fmt.Errorf("%s: %w", path, err)
	}
	return e, true, nil
}
