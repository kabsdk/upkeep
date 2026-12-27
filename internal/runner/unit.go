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
	"github.com/kabsdk/upkeep/internal/durable"
)

// A command's unit runs the agent's own program three times, each with the start of the command's file names, such as
// /var/lib/upkeep/runs/patch-15/04. The argv is not in the unit: systemd writes a unit to a file, and after a daemon-reload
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
	doneExt    = "done"    // ended by itself, with a good exit code: after any other, systemd does not run ExecStop=
)

// waiting says whether a command has not started yet.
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

// withdraw keeps a command that has not started from ever starting. It says false if there was none. After an error it may
// still start.
func withdraw(base string) (bool, error) { return move(base, todoExt, stoppedExt) }

var (
	// errWritten is an error that the exit file tells already.
	errWritten = errors.New("the exit file says why")
	errTwice   = errors.New("it was started or stopped before, and no command is started twice")
	// errByHand is for a person who types what systemd runs: one could note an end that never was.
	errByHand = errors.New("SERVICE_RESULT is not set: only systemd runs this")
)

// UnitCommand is what upkeep-agent unit does, and gives its exit code. systemd runs it, never a person. When it starts
// a command it does not come back: the process is the command's then.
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
			fmt.Fprintf(stderr, "upkeep-agent unit: %q is not known\n", args[0])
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
// and it is written to the exit file here: ended could not tell it from the command's own exit code.
func become(base string, files agentconfig.Files) error {
	// First of all. The agent may ask systemd twice, if the first answer got lost: only the unit that has claimed the
	// command may say that it could not be started, because then no other can start it.
	if err := claim(base); err != nil {
		return err
	}
	// Opened here and not by systemd. On a machine with SELinux systemd may write only in some directories, and start
	// programs only from some. This process, a service without limits of its own, may do both anywhere.
	out, err := os.OpenFile(base+".out", os.O_WRONLY|os.O_APPEND, 0)
	var argv []string
	if err == nil {
		argv, err = readArgv(base)
	}
	if err == nil {
		err = files.CheckProgram(argv[0]) // checked before systemd was asked, which may be a minute ago
	}
	if err == nil {
		// On disk before the command does anything: if it takes the machine down, nobody must read that it never started.
		err = durable.Sync(filepath.Dir(base))
	}
	if err == nil {
		err = execTo(out, argv)
	}
	if w := writeRecord(base, record{Result: resultExec, Error: err.Error(), At: time.Now().UTC()}); w != nil {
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
	// It says that stderr is the journal, which it is not any more.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "JOURNAL_STREAM=") })
	return fmt.Errorf("%s: %w", argv[0], syscall.Exec(argv[0], argv, env))
}

// claim takes the command for this process: no other can start it then. One that has ended already cannot be claimed
// either, also when the start of its unit failed before it could claim it.
func claim(base string) error {
	if _, err := os.Lstat(base + ".exit"); err == nil {
		return errTwice
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ok, err := move(base, todoExt, cmdExt)
	if err == nil && !ok {
		return errTwice
	}
	return err
}

// readArgv reads the argv of a command that was claimed.
func readArgv(base string) ([]string, error) {
	b, err := os.ReadFile(base + "." + cmdExt)
	if err != nil {
		return nil, err
	}
	var argv []string
	if err := json.Unmarshal(b, &argv); err != nil || len(argv) == 0 {
		return nil, fmt.Errorf("its argv cannot be read: %v", err)
	}
	return argv, nil
}

// stopping runs when systemd is about to stop what is left of a unit. Without $MAINPID the command has ended by itself,
// with a good exit code, and only what it left running is stopped. With it the command is stopped: at its timeout, by Stop,
// with systemctl, or because the machine shuts down. A script may catch SIGTERM and exit 0, and that must not count as
// done.
//
// This may fail, as when a script has used up the unit's processes. So nothing that Upkeep does needs it to see that a
// command has failed: systemd says itself that the time was up, and Stop notes its own stop. A systemctl stop or a
// shutdown has no other trace.
func stopping(base string, getenv func(string) string) error {
	if getenv("SERVICE_RESULT") == "" {
		return errByHand
	}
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

// record is what an exit file holds: what systemd said about the command, as it said it, or why it was not started.
type record struct {
	Result  string    `json:"result"`            // $SERVICE_RESULT, such as success, exit-code, signal or timeout; or one of ours
	Code    string    `json:"code"`              // $EXIT_CODE: exited, killed or dumped; empty when no process was started
	Status  string    `json:"status"`            // $EXIT_STATUS: the exit code, or the signal's name without SIG
	Stopped bool      `json:"stopped,omitempty"` // it was stopped before it was done, and not at its timeout
	Done    bool      `json:"done,omitempty"`    // it ended by itself, with a good exit code
	Error   string    `json:"error,omitempty"`   // why the program could not be run
	At      time.Time `json:"at"`
}

// What a record's result says when systemd has nothing to say about the command, because it was not started. Error says
// why.
const (
	resultStart = "start" // systemd would not start it, or could not be reached
	resultExec  = "exec"  // the program cannot be run
	resultNever = "never" // its unit is gone, and nobody knows why
	resultTaken = "taken" // there is a unit of its name already, and who knows what that does
)

// ended writes how the command ended, when its last process is gone. systemd says how in the environment.
func ended(base string, getenv func(string) string, now time.Time) error {
	rec := record{Result: getenv("SERVICE_RESULT"), Code: getenv("EXIT_CODE"), Status: getenv("EXIT_STATUS"), At: now.UTC()}
	if rec.Result == "" {
		return errByHand
	}
	if _, err := os.Lstat(base + ".exit"); err == nil {
		return nil // it could not be run, and the file says why
	}
	var todo, cmd bool
	for ext, is := range map[string]*bool{todoExt: &todo, cmdExt: &cmd, stoppedExt: &rec.Stopped, doneExt: &rec.Done} {
		_, err := os.Lstat(base + "." + ext)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		*is = err == nil
	}
	if !todo && !cmd && !rec.Stopped && !rec.Done {
		// Somebody emptied the agent's directory while this command ran. This may be a later run's folder by now, and
		// that run must not take this end for its own command's.
		return errors.New("the file with its argv is gone, so its end is not written down")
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
	return errors.Join(durable.Sync(path), durable.Sync(filepath.Dir(path)), durable.Sync(base+".out"))
}

const maxRecord = 64 << 10

// readExit reads a command's exit file. Without one, or with an empty one, done is false. One that cannot be read or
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
	// A field this version does not know is from a newer one, and says no more than that.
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
