// Package runner runs the commands of a job's steps, each in its own transient systemd unit (decision 17).
//
// systemd is the command's parent, not the agent, so a command outlives an agent that crashes, is updated or gets a new
// config. Everything that matters is in files in the run's folder, where the agent finds it again:
//
//	runs/patch-15/04.cmd     the argv of the fourth command of patch #15: .todo until it has started, .stopped if it
//	                            was stopped before it was done, and .done if it ended by itself with exit code 0
//	runs/patch-15/04.out     what it wrote, stdout and stderr in order
//	runs/patch-15/04.exit    how it ended, written when systemd has stopped its last process
//	runs/patch-15/04.facts   the facts it reported, if any
//
// What an exit code means for the job, and what runs next, is not decided here.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
)

// RunID says which run of a job this is, from 1. Its name, such as patch-15, is in the names of its folder and its units.
type RunID struct {
	Job    string `json:"job"`
	Number uint64 `json:"number"`
}

// MaxNumber is the highest number that a run can have. A client that reads JSON numbers as floating point, such as a
// browser, still reads it exactly, and it is far below the 63 bits in which a run's folder is read back. At a run a
// second, a job gets there after 285 million years: only a number from somewhere else can.
const MaxNumber = 1 << 53

func (id RunID) String() string { return fmt.Sprintf("%s-%d", id.Job, id.Number) }

// ParseRunID reads a run's name, such as patch-15, as String writes it. What it takes is also the name of a folder.
func ParseRunID(s string) (RunID, bool) {
	i := strings.LastIndexByte(s, '-')
	if i <= 0 || !jobName.MatchString(s[:i]) {
		return RunID{}, false
	}
	n, err := strconv.ParseUint(s[i+1:], 10, 64)
	if err != nil || n == 0 || n > MaxNumber || strconv.FormatUint(n, 10) != s[i+1:] {
		return RunID{}, false
	}
	return RunID{Job: s[:i], Number: n}, true
}

// Title is the run as people say it, and as the UI shows it: patch #15.
func (id RunID) Title() string { return fmt.Sprintf("%s #%d", id.Job, id.Number) }

// Command is one command of a run. Its argv is from the agent's config, and nothing in it is ever from the server or a
// person. There is no way to add an environment variable.
type Command struct {
	Run     RunID
	N       int           // which command of the run this is, from 1; a retry gets a number of its own
	Step    string        // the step's name
	Peer    string        // the member that a peer check looks at; empty for any other command
	Argv    []string      // the program's absolute path, then its arguments
	Timeout time.Duration // what is left of the step's timeout; never zero
	Limit   int64         // how many bytes of all its commands' output the run keeps; 0 for all of them
}

// Runner starts commands and follows them. Only one command of a run runs at a time.
type Runner struct {
	spool   string
	helper  string
	files   agentconfig.Files
	systemd systemd

	making sync.Mutex // held while a command's files are made, so that Stop finds either none of them or all

	poll     time.Duration // how often the files are looked at
	unitPoll time.Duration // how often systemd is asked whether the unit is still there
	patience time.Duration // how long Run and Stop wait for a systemd that does not answer
}

// New makes a runner that keeps its files in spool: agentconfig.RunsDir, but for a test. helper is the upkeep-agent
// program, which each unit runs as "upkeep-agent unit": see UnitCommand.
func New(spool, helper string) *Runner {
	return &Runner{spool: spool, helper: helper, files: agentconfig.Machine, systemd: &bus{},
		poll: 200 * time.Millisecond, unitPoll: 2 * time.Second, patience: time.Minute}
}

// ErrNotMade says that a command was not started because its files could not be made, as on a full disk. Nothing of it is
// left, so it can be started again with the same number.
var ErrNotMade = errors.New("its files cannot be made")

// ErrMayStart says that a command has not started, that its unit is gone, and that the disk does not let anybody note that it
// never will. So it still could, and whoever follows it asks again.
var ErrMayStart = errors.New("it was never started, and that cannot be written down")

// Run starts a command and follows it until it has ended, giving every line it writes to out. When ctx ends, Run stops
// following and returns ctx's error; the command carries on, and Attach finds it again. Any other error means that the
// command was not started, and then Exit.NeverStarted says so, or that it has ended and nobody can tell how: it never still
// runs.
func (r *Runner) Run(ctx context.Context, c Command, out func(Line)) (Exit, error) {
	// An agent that is about to stop does not leave a command half started, which nobody could tell from a failure.
	if err := r.start(context.WithoutCancel(ctx), c); err != nil {
		taken := errors.Is(err, fs.ErrExist) || errors.Is(err, errExists)
		return Exit{Code: -1, NeverStarted: !taken}, err
	}
	return r.follow(ctx, c, 0, false, out)
}

// Attach follows a command that was started earlier, from the byte of its output where the reader stopped: the Next of
// its last line, or 0. Lines that were already there are marked as caught up. If the command has ended, Attach gives
// what is left of its output and how it ended. Its errors are Run's. Of c it needs the run, the number and the limit.
func (r *Runner) Attach(ctx context.Context, c Command, from int64, out func(Line)) (Exit, error) {
	for {
		err := r.known(c.Run, c.N)
		if err == nil {
			return r.follow(ctx, c, max(from, 0), true, out)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return Exit{Code: -1}, err
		}
		// The folder cannot be read now, as when the agent has too many files open. The command may still run.
		select {
		case <-ctx.Done():
			return Exit{Code: -1}, fmt.Errorf("%w; %v", ctx.Err(), err)
		case <-time.After(r.poll):
		}
	}
}

// Stop ends a command: every process it started gets SIGTERM, and SIGKILL 30 seconds later. One that systemd was not
// asked to start yet never starts. Stop does not wait; whoever follows the command sees how it ended. A command that has
// already ended is fine. An error means that it may still run.
func (r *Runner) Stop(ctx context.Context, run RunID, n int) error {
	base := r.base(run, n)
	r.making.Lock()
	err := r.known(run, n)
	var withdrawn bool
	var kept error
	if err == nil {
		withdrawn, kept = withdraw(base)
	}
	r.making.Unlock()
	if err != nil || withdrawn {
		return err
	}
	// The unit notes this too, but it may not be able to. From here on the command has failed, whatever it exits with.
	_, _ = move(base, cmdExt, stoppedExt)
	err = r.insist(ctx, func() error { return r.systemd.stop(ctx, unitName(run, n)) })
	if err != nil {
		return fmt.Errorf("%s may still run, because it could not be stopped: %w", unitName(run, n), err)
	}
	if kept != nil {
		return fmt.Errorf("%s may still start: %w", unitName(run, n), kept)
	}
	return nil
}

// Reboot asks systemd to reboot the machine, and does not wait for that. asked says that the machine goes down, or may: with
// an error, no answer came at least once, and whatever was said after that is not about that question. Without asked it stays
// up, and the error says why.
func (r *Runner) Reboot(ctx context.Context) (asked bool, err error) {
	err = r.insist(ctx, func() error {
		err := r.systemd.reboot(ctx)
		asked = asked || err == nil || errors.Is(err, errNoAnswer)
		return err
	})
	return asked, err
}

// GoingDown says whether the machine is on its way down already. With an error nobody knows, and it may be.
func (r *Runner) GoingDown(ctx context.Context) (bool, error) { return r.systemd.goingDown(ctx) }

// insist asks systemd for something until it answers or patience is over. systemd does not answer for a moment when it
// executes itself again, and cannot be reached when the bus restarts. Both happen when they are updated.
func (r *Runner) insist(ctx context.Context, ask func() error) error {
	for giveUp := time.Now().Add(r.patience); ; {
		err := ask()
		if !errors.Is(err, errNotSent) && !errors.Is(err, errNoAnswer) || time.Now().After(giveUp) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(r.poll):
		}
	}
}

// known gives an error if a run has no such command.
func (r *Runner) known(run RunID, n int) error {
	last, err := r.Last(run)
	if err == nil && (n < 1 || n > last) {
		err = fmt.Errorf("%s has no command %d: %w", run, n, fs.ErrNotExist)
	}
	return err
}

// fileName is the name of a command's file. A script may leave others there, such as 20261217.log.
var fileName = regexp.MustCompile(`^([0-9]{2,})\.(?:` + strings.Join([]string{todoExt, cmdExt, stoppedExt, doneExt, cutExt, "out", "exit", "facts"}, "|") +
	`)(?:\.tmp)?$`)

// Last is the highest number that a command of a run has used, or 0. That command is the only one that may still run.
// Any of a command's files counts, so a number is not used again when some of them were deleted.
func (r *Runner) Last(run RunID) (int, error) {
	entries, err := os.ReadDir(r.Dir(run))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	last := 0
	for _, e := range entries {
		if m := fileName.FindStringSubmatch(e.Name()); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return 0, fmt.Errorf("%s: %w", filepath.Join(r.Dir(run), e.Name()), err)
			}
			last = max(last, n)
		}
	}
	return last, nil
}

func unitName(run RunID, n int) string { return fmt.Sprintf("upkeep-%s-%02d.service", run, n) }

// Dir is the folder of a run.
func (r *Runner) Dir(run RunID) string { return filepath.Join(r.spool, run.String()) }

// base is the start of the names of a command's files, such as /var/lib/upkeep/runs/patch-15/04.
func (r *Runner) base(run RunID, n int) string {
	return filepath.Join(r.Dir(run), fmt.Sprintf("%02d", n))
}

// start checks a command, makes its files and asks systemd to start it.
func (r *Runner) start(ctx context.Context, c Command) error {
	if err := c.check(); err != nil {
		return err
	}
	base := r.base(c.Run, c.N)
	for _, p := range []string{r.helper, base} {
		if !agentconfig.PlainPath(p) {
			return fmt.Errorf("%s: systemd might take it for another path: only letters, digits and . _ - / can be in it", p)
		}
	}
	// The config was checked when the agent started. The files may have changed since.
	for _, p := range []string{c.Argv[0], r.helper} {
		if err := r.files.CheckProgram(p); err != nil {
			return err
		}
	}
	if err := r.makeFiles(c); err != nil {
		return err
	}
	u := unit{
		name:        unitName(c.Run, c.N),
		description: fmt.Sprintf("Upkeep %s, step %s", c.Run.Title(), c.Step),
		helper:      r.helper,
		base:        base,
		env: []string{
			"PATH=" + agentconfig.UnitPath,
			// Set here and not with User=root, which also sets SHELL, to another path on each distribution. Without
			// either, newer versions of systemd set USER and older ones do not.
			"HOME=" + agentconfig.UnitHome, "USER=root", "LOGNAME=root",
			"UPKEEP_RUN=" + c.Run.String(),
			"UPKEEP_JOB=" + c.Run.Job,
			"UPKEEP_STEP=" + c.Step,
			"UPKEEP_PEER=" + c.Peer,
			"UPKEEP_FACTS=" + base + ".facts",
		},
		timeout: c.Timeout,
	}
	if err := r.startUnit(ctx, u); err != nil {
		return fmt.Errorf("cannot start %s: %w", u.name, err)
	}
	return nil
}

// makeFiles makes the file with a new command's argv and its empty output.
func (r *Runner) makeFiles(c Command) error {
	r.making.Lock()
	defer r.making.Unlock()
	if err := os.MkdirAll(r.Dir(c.Run), 0o700); err != nil {
		return fmt.Errorf("%w: %w", ErrNotMade, err)
	}
	last, err := r.Last(c.Run)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotMade, err)
	}
	if c.N <= last {
		return fmt.Errorf("%s has had a command %d already: %w", c.Run, last, fs.ErrExist)
	}
	argv, err := json.Marshal(c.Argv)
	if err != nil {
		return err
	}
	// On disk before the command starts: after a crash, the agent must see that this number was used. The argv first:
	// as long as it is there, the command has not started.
	base := r.base(c.Run, c.N)
	err = durable.WriteFile(base+"."+todoExt, argv)
	if err == nil {
		err = durable.WriteFile(base+".out", nil)
	}
	if err == nil {
		err = durable.Sync(r.spool)
	}
	if err == nil {
		return nil
	}
	for _, ext := range []string{todoExt, todoExt + ".tmp", "out", "out.tmp"} {
		if gone := os.Remove(base + "." + ext); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
			return errors.Join(err, gone) // the number is used
		}
	}
	return fmt.Errorf("%w: %w", ErrNotMade, err)
}

// startUnit asks systemd to start a unit, again if the question may have got lost. That cannot start the command twice,
// because the unit takes the file with the argv. An error means that the command was not started and never will be; nil,
// that following it will tell.
func (r *Runner) startUnit(ctx context.Context, u unit) error {
	lost := false
	err := r.insist(ctx, func() error {
		if !waiting(u.base) { // it did get through, or Stop was faster
			return nil
		}
		err := r.systemd.start(ctx, u)
		if lost && errors.Is(err, errExists) {
			return nil
		}
		lost = lost || errors.Is(err, errNoAnswer)
		return err
	})
	if err == nil {
		return nil
	}
	if withdrawn, _ := withdraw(u.base); !withdrawn {
		return nil
	}
	// For whoever asks later.
	rec := record{Result: resultStart, Error: err.Error(), At: time.Now().UTC()}
	if errors.Is(err, errExists) {
		rec.Result = resultTaken
	}
	return errors.Join(err, writeRecord(u.base, rec))
}

// plainName is a step or a peer. The config's own check is stricter. A job's name is also in the names of folders and
// units. It may have hyphens and digits itself, but the number is always what comes after the last hyphen, so no two
// runs have the same name.
var (
	plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	jobName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// check refuses what is not a command.
func (c Command) check() error {
	switch {
	case c.Run.Number == 0 || c.N < 1:
		return fmt.Errorf("%s, command %d: both are numbered from 1", c.Run, c.N)
	case len(c.Argv) == 0 || !filepath.IsAbs(c.Argv[0]):
		return errors.New("a command starts with the program's absolute path")
	case c.Timeout < time.Millisecond:
		return errors.New("no time is left for this command") // and to systemd, 0 means no limit
	case !jobName.MatchString(c.Run.Job) || !plainName.MatchString(c.Step) || c.Peer != "" && !plainName.MatchString(c.Peer):
		return fmt.Errorf("job %q, step %q, peer %q: these are names", c.Run.Job, c.Step, c.Peer)
	}
	for _, a := range c.Argv {
		if !utf8.ValidString(a) || strings.ContainsRune(a, 0) {
			return fmt.Errorf("%q is not text", a)
		}
	}
	return nil
}

// follow gives a command's output to out, from byte from on, until the command has ended, and says how it ended. As long
// as the command may be running, only ctx ends it: a file that cannot be read now is tried again. ErrMayStart is the one error besides.
func (r *Runner) follow(ctx context.Context, c Command, from int64, late bool, out func(Line)) (Exit, error) {
	unknown := Exit{Code: -1}
	base, name := r.base(c.Run, c.N), unitName(c.Run, c.N)
	t := &tail{path: base + ".out", next: from, late: late}
	defer t.close()
	tick := time.NewTicker(r.poll)
	defer tick.Stop()
	var asked time.Time
	var unanswered error
	for {
		// The exit file before the output: it is written after the last process is gone, so once it is there, so is
		// all of the output.
		e, done, err := readExit(base)
		gone := false
		if !done && time.Since(asked) >= r.unitPoll {
			gone, unanswered = r.systemd.ended(ctx, name)
			asked = time.Now()
			if gone {
				// The unit goes away after its exit file was written, so if there is none now, there never will be.
				e, done, err = readExit(base)
			}
		}
		if (done || gone) && err == nil && !e.NeverStarted && waiting(base) {
			why := e.Note
			if !done || e.Exited { // then the exit code is upkeep-agent's own
				why = noteNeverStarted
			}
			var kept error
			if e, done, kept = never(base, why); kept != nil {
				return unknown, fmt.Errorf("%w: %w", ErrMayStart, kept)
			} else if !done { // it has started just now
				gone, asked = false, time.Time{}
			}
		} else if gone && !done && err == nil {
			e, done = withoutExit(base), true
		}
		if t.all == nil {
			t.all, _ = r.following(c.Run, c.N, c.Limit) // if it cannot tell now, the next time
		}
		outErr := t.read(ctx, done || gone, out)
		switch {
		case ctx.Err() != nil:
			// systemd not answering is not the end of a command, so it is only worth a word here.
			if unanswered != nil {
				return unknown, fmt.Errorf("%w; systemd did not say whether %s still runs: %v", ctx.Err(), name, unanswered)
			}
			return unknown, ctx.Err()
		case done:
			if outErr != nil && !e.NeverStarted { // then it may have no output file
				e.Note = strings.TrimPrefix(e.Note+"; some of its output is lost: "+outErr.Error(), "; ")
			}
			return e, nil
		case gone:
			return unknown, err
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}
