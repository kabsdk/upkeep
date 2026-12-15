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
//	upkeep-agent unit stopping BASE   ExecStop=       notes that the command was stopped before it was done
//	upkeep-agent unit ended BASE      ExecStopPost=   writes how it ended
//
// The program may be replaced by a newer version while a command runs. So these arguments and the fields of the exit file
// stay as they are: the old agent started the unit and reads the file, and the new program writes it.
//
// Which of these has happened is in the name of the file with the argv. Renaming it needs no space on a full disk, and
// only one process can do it, so no command runs twice.
const (
	todoExt    = "todo"    // not started
	cmdExt     = "cmd"     // started
	stoppedExt = "stopped" // stopped before it was done, or before it started
)

// waiting says whether a command hasn't started yet.
func waiting(base string) bool {
	_, err := os.Lstat(base + "." + todoExt)
	return err == nil
}

// withdraw keeps a command that hasn't started from ever starting. It says false if there was none.
func withdraw(base string) bool {
	return os.Rename(base+"."+todoExt, base+"."+stoppedExt) == nil
}

// UnitCommand is what upkeep-agent unit does, and gives its exit code. systemd runs it, never a person. When it starts
// a command it doesn't come back: the process is the command's then.
func UnitCommand(args []string, getenv func(string) string, stderr io.Writer) int {
	if len(args) != 2 || !agentconfig.PlainPath(args[1]) {
		fmt.Fprintln(stderr, "upkeep-agent unit: systemd runs this, for a job's commands")
		return 2
	}
	base := args[1]
	var err error
	switch args[0] {
	case "run":
		err = become(base)
	case "stopping":
		err = stopping(base, getenv)
	case "ended":
		err = ended(base, getenv, time.Now())
	default:
		fmt.Fprintf(stderr, "upkeep-agent unit: %q isn't known\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: unit %s: %v\n", base, args[0], err) // to the journal
		return 1
	}
	return 0
}

// become runs the command in place of this process, with its environment and its output file. Only an error comes back,
// and it is written to the exit file here: ended couldn't tell it from the command's own exit code.
func become(base string) error {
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
		err = execTo(out, argv)
	}
	return errors.Join(err, writeRecord(base, record{Result: "exec", Error: err.Error(), At: time.Now().UTC()}))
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
	return argv, os.Rename(base+"."+todoExt, base+"."+cmdExt)
}

// stopping notes that the command is stopped: at its timeout, by Stop, with systemctl, or because the machine shuts
// down. A script may catch SIGTERM and exit 0, and that must not count as done. systemd also runs this when the command
// has ended by itself, and then there is no $MAINPID.
func stopping(base string, getenv func(string) string) error {
	if getenv("MAINPID") == "" {
		return nil
	}
	var err error
	for range 2 { // it may start between the two renames
		if err = os.Rename(base+"."+todoExt, base+"."+stoppedExt); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err = os.Rename(base+"."+cmdExt, base+"."+stoppedExt); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return err
}

// record is what an exit file holds: what systemd said about the command, as it said it, or why it wasn't started.
type record struct {
	Result  string    `json:"result"`            // $SERVICE_RESULT, such as success, exit-code, signal or timeout
	Code    string    `json:"code"`              // $EXIT_CODE: exited, killed or dumped; empty when no process was started
	Status  string    `json:"status"`            // $EXIT_STATUS: the exit code, or the signal's name without SIG
	Stopped bool      `json:"stopped,omitempty"` // it was stopped before it was done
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
	_, err := os.Lstat(base + "." + stoppedExt)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rec.Stopped = err == nil
	// The output first: when the exit file is on the disk, so is all that the command wrote.
	return errors.Join(syncFile(base+".out"), writeRecord(base, rec))
}

func writeRecord(base string, rec record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFile(base+".exit", append(b, '\n'))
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

// readExit reads a command's exit file. Without one, done is false. One that can't be read or understood is an error.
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
	if err := json.NewDecoder(io.LimitReader(f, maxRecord)).Decode(&rec); err != nil {
		return unknown, false, fmt.Errorf("%s: %w", path, err)
	}
	if e, err = rec.exit(); err != nil {
		return unknown, false, fmt.Errorf("%s: %w", path, err)
	}
	return e, true, nil
}
