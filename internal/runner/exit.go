package runner

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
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

	// NeverStarted is true when it is certain that the program never ran and never will, so it has changed nothing. Note
	// says why. A command whose name or number was taken is not one: the other may be the same command, of a run that the
	// agent has forgotten.
	NeverStarted bool
}

// Exit codes with a meaning of their own. 0 is ok, and any other is a failure.
const (
	ExitReboot  = 10 // ok, and a reboot is needed
	ExitNothing = 11 // nothing to do
	ExitNotNow  = 12 // try again later
)

// good says whether a command that ended by itself with this code did what it should. systemd is told the same: only
// then does it run ExecStop=, and say that what the command left running had to be killed.
func good(code int) bool { return code == 0 || slices.Contains(goodCodes, int32(code)) }

var goodCodes = []int32{ExitReboot, ExitNothing, ExitNotNow}

// NoteTimedOut is the note of a command that was stopped when its time was up.
const NoteTimedOut = "timed out"

const (
	noteStopped = "stopped before it was done: by an abort, with systemctl, or because the machine was shutting down"
	noteCutOff  = "cut off: the machine went down under it, or the disk was full and its end could not be written down; " +
		"if it was the disk, journalctl -t upkeep-agent _UID=0 says so"
	noteNeverStarted = "never started: the agent or the machine went down first, or systemd could not run upkeep-agent, " +
		"and then its journal says why"
)

// never is the end of a command whose unit is gone, and whose argv still waits. It takes the argv away, so that the
// command cannot start any more, not even if systemd was asked twice, and notes the end for whoever asks later. It says
// false if the command has started after all, or, with an error, if it could still.
func never(base, why string) (Exit, bool, error) {
	if ok, err := withdraw(base); !ok {
		return Exit{Code: -1}, false, err
	}
	rec := record{Result: resultNever, Error: why, At: time.Now().UTC()}
	e, _ := rec.exit()
	_ = writeRecord(base, rec) // without it, who asks later hears that it was stopped
	return e, true, nil
}

// withoutExit is the end of a command that has started, and has neither a unit nor an exit file.
func withoutExit(base string) Exit {
	e := Exit{Code: -1, Note: noteCutOff}
	if _, err := os.Lstat(base + "." + stoppedExt); err == nil {
		e.Note = noteStopped
	}
	return e
}

// exit says what systemd's words mean. The exit code counts only if the command ended by itself: a script that catches
// SIGTERM at its timeout and exits 0 has still timed out.
func (rec record) exit() (Exit, error) {
	e := Exit{Code: -1, At: rec.At}
	switch {
	case rec.Result == "":
		return e, errors.New("it has no result")
	case rec.Result == resultNever:
		e.Note, e.NeverStarted = rec.Error, true
	case rec.Error != "":
		e.Note, e.NeverStarted = "could not be started: "+rec.Error, rec.Result != resultTaken
	case rec.Result == "oom-kill":
		e.Note = "out of memory: the kernel killed one of its processes"
	case rec.Stopped:
		e.Note = noteStopped
	case rec.Result == "timeout" && !rec.Done:
		e.Note = NoteTimedOut
	case rec.Code == "":
		e.Note = "systemd could not start it: " + rec.Result
	case rec.Code == "killed" || rec.Code == "dumped":
		e.Note = "killed by SIG" + rec.Status
	case rec.Code == "exited":
		code, err := strconv.Atoi(rec.Status)
		if err != nil || code < 0 || code > 255 {
			return e, fmt.Errorf("%q is not an exit code", rec.Status)
		}
		switch {
		case rec.Result == "success" && good(code), rec.Result == "exit-code" && code != 0:
		case rec.Result == "timeout" && good(code):
			e.Note = "it left a process behind that did not stop for SIGTERM, and was killed 30 seconds later"
		default:
			return e, fmt.Errorf("systemd says %s, with exit code %d", rec.Result, code)
		}
		e.Exited, e.Code = true, code
	default:
		return e, fmt.Errorf("systemd says %s (%s %s)", rec.Result, rec.Code, rec.Status)
	}
	return e, nil
}
