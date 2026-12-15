// Package runner runs the commands of a job's steps, each in its own transient systemd unit (decision 17).
//
// systemd is the command's parent, not the agent, so a command outlives an agent that crashes, is updated or gets a new
// config. Everything that matters is in files in the run's folder, where the agent finds it again:
//
//	<spool>/1187/04.out     what the fourth command of run 1187 wrote, stdout and stderr in order
//	<spool>/1187/04.exit    how it ended, written by upkeep-agent record-exit when systemd has stopped its last process
//	<spool>/1187/04.facts   the facts it reported, if any
//
// What an exit code means for the job, and what runs next, isn't decided here.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// Command is one command of a run. Its argv is from the agent's config, and nothing in it is ever from the server or a
// person. There is no way to add an environment variable.
type Command struct {
	Run     uint64        // the run's number
	N       int           // which command of the run this is, from 1; a retry gets a number of its own
	Job     string        // the job's name
	Step    string        // the step's name
	Peer    string        // the member that a peer check looks at; empty for any other command
	Argv    []string      // the program's absolute path, then its arguments
	Timeout time.Duration // what is left of the step's timeout; never zero
}

// Runner starts commands and follows them. Only one command of a run runs at a time.
type Runner struct {
	spool   string
	helper  string
	files   agentconfig.Files
	systemd systemd

	poll     time.Duration // how often the files are looked at
	unitPoll time.Duration // how often systemd is asked whether the unit is still there
	patience time.Duration // how long a start waits for a systemd that isn't there
}

// New makes a runner that keeps its files in spool, the config's runs.spool. helper is the upkeep-agent program, which
// systemd runs as "upkeep-agent record-exit FILE" when a command has ended.
func New(spool, helper string) *Runner {
	return &Runner{spool: spool, helper: helper, files: agentconfig.Machine, systemd: &bus{},
		poll: 200 * time.Millisecond, unitPoll: 2 * time.Second, patience: time.Minute}
}

// Run starts a command and follows it until it has ended, giving every line it writes to out. An error means that the
// command wasn't started, or that how it ended can't be told. When ctx ends, Run stops following and returns its error;
// the command carries on, and Attach finds it again.
func (r *Runner) Run(ctx context.Context, c Command, out func(Line)) (Exit, error) {
	if err := r.start(ctx, c); err != nil {
		return Exit{Code: -1}, err
	}
	return r.follow(ctx, c.Run, c.N, 0, false, out)
}

// Attach follows a command that was started earlier, from the byte of its output where the reader stopped: the Next of
// its last line, or 0. Lines that were already there are marked as caught up. If the command has ended, Attach gives
// what is left of its output and how it ended.
func (r *Runner) Attach(ctx context.Context, run uint64, n int, from int64, out func(Line)) (Exit, error) {
	return r.follow(ctx, run, n, from, true, out)
}

// Stop ends a command: every process it started gets SIGTERM, and SIGKILL 30 seconds later. It doesn't wait; whoever
// follows the command sees how it ended. A command that has already ended is fine.
func (r *Runner) Stop(ctx context.Context, run uint64, n int) error {
	if err := r.systemd.stop(ctx, unitName(run, n)); err != nil {
		return fmt.Errorf("can't stop %s: %w", unitName(run, n), err)
	}
	return nil
}

var outName = regexp.MustCompile(`^([0-9]{2,})\.out$`)

// Last is the number of the last command that was started in a run, or 0. It is the only one that may still be running.
func (r *Runner) Last(run uint64) (int, error) {
	entries, err := os.ReadDir(r.dir(run))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	last := 0
	for _, e := range entries {
		if m := outName.FindStringSubmatch(e.Name()); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return 0, fmt.Errorf("%s: %w", filepath.Join(r.dir(run), e.Name()), err)
			}
			last = max(last, n)
		}
	}
	return last, nil
}

func unitName(run uint64, n int) string { return fmt.Sprintf("upkeep-%d-%02d.service", run, n) }

func (r *Runner) dir(run uint64) string { return filepath.Join(r.spool, strconv.FormatUint(run, 10)) }

// file is one of a command's files, such as 04.out.
func (r *Runner) file(run uint64, n int, ext string) string {
	return filepath.Join(r.dir(run), fmt.Sprintf("%02d.%s", n, ext))
}

// start checks a command, makes its output file and asks systemd to start it.
func (r *Runner) start(ctx context.Context, c Command) error {
	if err := c.check(); err != nil {
		return err
	}
	// The config was checked when the agent started. The file may have changed since.
	if err := r.files.CheckProgram(c.Argv[0]); err != nil {
		return err
	}
	out := r.file(c.Run, c.N, "out")
	if err := os.MkdirAll(r.dir(c.Run), 0o700); err != nil {
		return err
	}
	// O_EXCL: a number is used once, so an old exit file is never taken for this command's.
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// On disk before the command starts: after a crash, the agent must see that this number was used.
	if err := errors.Join(syncDir(r.dir(c.Run)), syncDir(r.spool)); err != nil {
		return err
	}
	u := unit{
		name:        unitName(c.Run, c.N),
		description: fmt.Sprintf("Upkeep run %d: %s, step %s", c.Run, c.Job, c.Step),
		argv:        c.Argv,
		env: []string{
			"PATH=" + agentconfig.UnitPath,
			"UPKEEP_RUN=" + strconv.FormatUint(c.Run, 10),
			"UPKEEP_JOB=" + c.Job,
			"UPKEEP_STEP=" + c.Step,
			"UPKEEP_PEER=" + c.Peer,
			"UPKEEP_FACTS=" + r.file(c.Run, c.N, "facts"),
		},
		output:  out,
		atEnd:   []string{r.helper, "record-exit", r.file(c.Run, c.N, "exit")},
		timeout: c.Timeout,
	}
	for _, a := range u.atEnd {
		if strings.Contains(a, "$") {
			return fmt.Errorf("%s can't have a $ in it: after a daemon-reload, systemd would look for another file", a)
		}
	}
	if err := r.startUnit(ctx, u); err != nil {
		return fmt.Errorf("can't start %s: %w", u.name, err)
	}
	return nil
}

// startUnit asks systemd to start a unit. When systemd executes itself again or the bus restarts, as both do when they
// are updated, a question can get lost. It is asked again only when systemd says that there is no such unit and the
// command has left no trace. An error means that the unit wasn't started; nil, that following it will tell.
func (r *Runner) startUnit(ctx context.Context, u unit) error {
	lost := false
	for giveUp := time.Now().Add(r.patience); ; {
		err := r.systemd.start(ctx, u)
		switch {
		case errors.Is(err, errExists) && lost: // it did get through
			return nil
		case errors.Is(err, errNoAnswer):
			lost = true
			if ended, askErr := r.systemd.ended(ctx, u.name); askErr != nil || !ended || r.ran(u) {
				return nil
			}
		case !errors.Is(err, errNotSent):
			return err
		}
		if time.Now().After(giveUp) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(r.poll):
		}
	}
}

// ran says whether a command has left a trace: its exit file, or any output.
func (r *Runner) ran(u unit) bool {
	_, err := os.Lstat(u.atEnd[len(u.atEnd)-1])
	fi, outErr := os.Stat(u.output)
	return !errors.Is(err, fs.ErrNotExist) || outErr != nil || fi.Size() > 0
}

// check refuses what systemd would take for something else, or not take at all. The config's own check is stricter.
func (c Command) check() error {
	switch {
	case c.Run == 0 || c.N < 1:
		return fmt.Errorf("run %d, command %d: both are numbered from 1", c.Run, c.N)
	case len(c.Argv) == 0 || !filepath.IsAbs(c.Argv[0]):
		return errors.New("a command starts with the program's absolute path")
	case c.Timeout < time.Millisecond:
		return errors.New("no time is left for this command") // and to systemd, 0 means no limit
	case !plain(c.Job) || c.Job == "" || !plain(c.Step) || c.Step == "" || !plain(c.Peer):
		return errors.New("the job, the step and the peer are plain names")
	}
	for _, a := range c.Argv {
		if !utf8.ValidString(a) || strings.ContainsRune(a, 0) {
			return fmt.Errorf("%q isn't text", a)
		}
	}
	return nil
}

func plain(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// follow gives a command's output to out, from byte from on, until the command has ended, and says how it ended.
func (r *Runner) follow(ctx context.Context, run uint64, n int, from int64, late bool, out func(Line)) (Exit, error) {
	unknown := Exit{Code: -1}
	t, err := openTail(r.file(run, n, "out"), from, late)
	if err != nil {
		return unknown, err
	}
	defer t.close()
	tick := time.NewTicker(r.poll)
	defer tick.Stop()
	var asked time.Time
	var unanswered error
	for {
		// The exit file before the output: it is written after the last process is gone, so once it is there, so is
		// all of the output.
		e, ended, err := readExit(r.file(run, n, "exit"))
		if err != nil {
			return unknown, err
		}
		if !ended && time.Since(asked) >= r.unitPoll {
			var gone bool
			gone, unanswered = r.systemd.ended(ctx, unitName(run, n))
			asked = time.Now()
			if gone {
				// The unit goes away after its exit file was written, so if there is none now, there never will be.
				if e, ended, err = readExit(r.file(run, n, "exit")); err != nil {
					return unknown, err
				}
				if !ended {
					e, ended = cutOff, true
				}
			}
		}
		if err := t.read(ctx, ended, out); err != nil {
			return unknown, err
		}
		if ended {
			return e, nil
		}
		select {
		case <-ctx.Done():
			// systemd not answering isn't the end of a command, so it is only worth a word here.
			if unanswered != nil {
				return unknown, fmt.Errorf("%w; systemd didn't say whether %s still runs: %v", ctx.Err(), unitName(run, n), unanswered)
			}
			return unknown, ctx.Err()
		case <-tick.C:
		}
	}
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
