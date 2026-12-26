package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/server"
)

// lastKeys is what root runs as the server's user to hear of the agents' keys, as the database has them. It is for nobody else.
const lastKeys = "last-keys"

// lastKeysWithin is a variable for its test.
var lastKeysWithin = 30 * time.Second

const notInIt = "/etc/upkeep/server.key and " + machines.Path + " are not in it, and without them no agent can connect: keep copies of them too."

// backup writes a copy of the server's database to file, or to stdout for -.
func backup(file string, stdout, stderr io.Writer) int {
	what := ""
	as, err := dataOwner()
	switch {
	case err != nil:
	case file == "-":
		if what, err = as.do("backup", "-", nil, stdout, stderr); err == nil && what != "" {
			fmt.Fprintln(stderr, "It has", what+". "+notInIt)
		}
	default:
		instead := "(umask 077; sudo upkeep-server backup - > " + file + ")"
		if file, err = as.named(file, instead); err == nil {
			what, err = replace(file, func(f *os.File) (string, error) { return as.do("backup", "-", nil, f, stderr) })
		}
		if err == nil {
			if what != "" {
				fmt.Fprintln(stdout, "It has", what+". "+notInIt)
			}
			fmt.Fprintln(stdout, "The copy is", file+".")
		}
	}
	return done("there is no backup", err, stderr)
}

// restore puts the copy in file in place of the server's database, or the one on stdin for -.
func restore(file string, stdin io.Reader, stdout, stderr io.Writer) int {
	in := stdin
	as, err := dataOwner()
	if errors.Is(err, fs.ErrNotExist) && os.Geteuid() == 0 { // a new machine, whose server has never run
		if err = makeDataDir(); err == nil {
			as, err = dataOwner()
		}
	}
	if abs, e := filepath.Abs(file); err == nil && file != "-" && as.drop && e == nil && strings.HasPrefix(abs, filepath.Clean(dataDir)+"/") {
		file, in = abs, nil // the owner's own, as the one that a restore kept: that user opens it
	} else if err == nil && file != "-" {
		var f *os.File
		if f, err = as.open(file); err == nil {
			defer f.Close()
			file, in = "-", f
		}
	}
	if err == nil {
		_, err = as.do("restore", file, in, stdout, stderr)
	}
	return done("nothing was restored", err, stderr)
}

func done(not string, err error, stderr io.Writer) int {
	var child *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &child) && child.ExitCode() > 0: // it said why
		return 1
	}
	fmt.Fprintf(stderr, "upkeep-server: %s: %v\n", not, err)
	return 1
}

// dataUser is the user who owns the data directory. What root would open there, that user could have made a link to another file, and
// SQLite would read as root what that user wrote. So root does all of it as that user.
type dataUser struct {
	uid, gid uint32
	drop     bool // this is root, and the owner is not
}

func dataOwner() (dataUser, error) {
	fi, err := os.Stat(dataDir)
	if err != nil {
		return dataUser{}, err
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	euid := os.Geteuid()
	if st == nil || euid != 0 && st.Uid != uint32(euid) {
		return dataUser{}, fmt.Errorf("%s belongs to another user: run this as root", dataDir)
	}
	return dataUser{st.Uid, st.Gid, euid == 0 && st.Uid != 0}, nil
}

// makeDataDir makes the data directory as systemd would when it starts the server.
func makeDataDir() error {
	u, err := user.Lookup(server.User)
	if err != nil {
		return fmt.Errorf("%s is not there, and neither is the user %s: install the package upkeep-server first", dataDir, server.User)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		return err
	}
	return os.Lchown(dataDir, uid, gid)
}

// named is the file that somebody named, as root may open or write it: in a directory that only root can write, as all above it.
// In another one somebody could put a link in its place, and root would read out, or write over, what they cannot.
func (as dataUser) named(file, instead string) (string, error) {
	if !as.drop {
		return file, nil
	}
	dir, err := filepath.Abs(filepath.Dir(file))
	if err != nil {
		return "", err
	}
	if err := agentconfig.Machine.CheckDir(dir); errors.Is(err, agentconfig.ErrNotExist) {
		return "", err
	} else if err != nil {
		return "", fmt.Errorf("%w. As root this needs a directory that only root can write, such as /root. Otherwise: %s", err, instead)
	}
	return filepath.Join(dir, filepath.Base(file)), nil
}

func (as dataUser) open(file string) (*os.File, error) {
	if !as.drop {
		return os.Open(file)
	}
	file, err := as.named(file, "sudo upkeep-server restore - < "+file)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // a pipe would wait for somebody to write
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is a link: name the file itself", file)
	} else if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errors.Join(fmt.Errorf("%s is not a file. For what comes from another command, give -", file), err)
	}
	return f, nil
}

// do does it as the owner, with - for a file that is open here. For root it runs this program again as that user. That one gets
// nothing of root's that another process of that user could take from it: no file and no terminal, only pipes.
func (as dataUser) do(what, file string, in io.Reader, out, stderr io.Writer) (said string, err error) {
	to := &writer{w: out}
	out = to
	defer func() {
		if to.err != nil { // whoever wrote into it only knows that nobody read any more
			said, err = "", to.err
		}
	}()
	if as.drop {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		wait := time.Minute   // for what is still in the pipes, and not for whoever holds one open
		if what == lastKeys { // another process of that user could hold up check-config, key and add for ever
			var end context.CancelFunc
			ctx, end = context.WithTimeout(ctx, lastKeysWithin)
			defer end()
			wait = time.Second
		}
		c := exec.CommandContext(ctx, "/proc/self/exe", what, file)
		c.Args[0], c.Dir, c.Env = "upkeep-server", "/", []string{}
		if tz, ok := os.LookupEnv("TZ"); ok {
			c.Env = append(c.Env, "TZ="+tz)
		}
		if in != nil {
			c.Stdin = struct{ io.Reader }{in} // exec gives it an *os.File as it is
		}
		says := &lines{w: stderr} // what that user says may have come from a database that somebody changed
		defer says.end()
		c.Stdout, c.Stderr = out, says
		if what != "backup" { // that is the copy itself
			does := &lines{w: out}
			defer does.end()
			c.Stdout = does
		}
		c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: as.uid, Gid: as.gid}, Setsid: true}
		c.WaitDelay = wait
		err := c.Run()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("the database's user does not answer within %v", lastKeysWithin)
		}
		return "", err
	}
	switch what {
	case "backup":
		return server.Backup(dataDir, out)
	case lastKeys:
		is, err := server.LastKnown(dataDir)
		if err != nil {
			return "", err
		}
		return "", json.NewEncoder(out).Encode(is)
	}
	did, err := server.Restore(dataDir, in)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(out, "Restored: %s.\n", did.Has)
	for _, s := range did.Said {
		fmt.Fprintln(out, s)
	}
	if did.Kept != "" {
		files, n := sizeOf(did.Kept)
		fmt.Fprintf(out, "What was there before is %s, %s. To put that back: sudo upkeep-server restore %[1]s\n", did.Kept, megabytes(n))
		fmt.Fprintln(out, "Nothing else deletes it. Once you do not need it any more: sudo rm "+strings.Join(files, " "))
	}
	if len(did.Earlier) > 0 {
		_, n := sizeOf(did.Earlier...)
		fmt.Fprintf(out, "Earlier restores kept these, %s in all: %s\n", megabytes(n), strings.Join(did.Earlier, ", "))
	}
	fmt.Fprintln(out, "Then start the Upkeep server: sudo systemctl enable --now upkeep-server")
	if did.Schedules > 0 {
		fmt.Fprintln(out, "Look at each schedule, and resume it in the web interface or with: upkeepctl schedule resume NAME --reason TEXT")
	}
	return "", nil
}

// sizeOf are databases with their logs, as far as they are there, and how many bytes they have.
func sizeOf(databases ...string) (files []string, n int64) {
	for _, d := range databases {
		for _, f := range []string{d, d + "-wal", d + "-shm"} {
			if fi, err := os.Lstat(f); err == nil {
				files, n = append(files, f), n+fi.Size()
			}
		}
	}
	return files, n
}

func megabytes(n int64) string { return fmt.Sprintf("%d MB", (n+999_999)/1_000_000) }

// lines passes on what another process says, a line at a time, with a ? for each character that root's terminal would take for more
// than text.
type lines struct {
	w    io.Writer
	part []byte
}

func (l *lines) Write(p []byte) (int, error) {
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 && len(l.part) < 64<<10 {
			return len(p), nil
		} else if i < 0 {
			i = len(l.part) - 1
		}
		if err := l.say(l.part[:i+1]); err != nil {
			return 0, err
		}
		l.part = l.part[i+1:]
	}
}

func (l *lines) say(b []byte) error {
	_, err := l.w.Write(bytes.Map(func(r rune) rune {
		if unicode.IsPrint(r) || r == '\n' {
			return r
		}
		return '?'
	}, b))
	return err
}

// end passes on a last line without its end.
func (l *lines) end() {
	if len(l.part) > 0 {
		l.say(append(l.part, '\n'))
		l.part = nil
	}
}

// writer keeps the error of the first write that failed.
type writer struct {
	w   io.Writer
	err error
}

func (w *writer) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err != nil && w.err == nil {
		w.err = err
	}
	return n, err
}

// replace writes file as a whole or not at all: what is there stays until the new one is on the disk. Only its owner can
// read it.
func replace(file string, write func(*os.File) (string, error)) (what string, err error) {
	defer func() {
		if e := (*os.PathError)(nil); errors.As(err, &e) && strings.HasPrefix(filepath.Base(e.Path), "."+filepath.Base(file)+".") {
			err = fmt.Errorf("cannot write %s: %w", file, e.Err) // and not the name that it has meanwhile
		}
	}()
	if fi, err := os.Lstat(file); err == nil && !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is there and is not a file, so a copy cannot take its place", file)
	}
	dir := filepath.Dir(file)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries { // what a backup that was killed left, by the name that CreateTemp gave it
		n, ours := strings.CutPrefix(e.Name(), "."+filepath.Base(file)+".")
		if _, err := strconv.ParseUint(n, 10, 64); !ours || err != nil {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > 24*time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(file)+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	what, err = write(tmp)
	if err != nil {
		return "", err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		return "", err
	}
	d, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	return what, errors.Join(d.Sync(), d.Close())
}
