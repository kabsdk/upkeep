package agentconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

// FS is how Check looks at files: the machine's own (OS), or a test's.
type FS interface {
	Lstat(name string) (fs.FileInfo, error)
	Readlink(name string) (string, error)
	// ReadHead opens the regular file name, without following a link, and returns up to n bytes from its start, and what
	// that open file is.
	ReadHead(name string, n int) ([]byte, fs.FileInfo, error)
}

// OS is the machine's file system.
var OS FS = osFS{}

type osFS struct{}

func (osFS) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }
func (osFS) Readlink(name string) (string, error)   { return os.Readlink(name) }

func (osFS) ReadHead(name string, n int) ([]byte, fs.FileInfo, error) {
	return readHead(name, n, syscall.O_NOFOLLOW)
}

// readHead is ReadHead, with flags to open the file with. It never waits: a named pipe or a device isn't read.
func readHead(name string, n, flags int) ([]byte, fs.FileInfo, error) {
	fh, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|flags, 0)
	if err != nil {
		return nil, nil, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, errors.New("isn't a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(fh, int64(n)))
	return b, fi, err
}

// Files says what a file named in the config must look like before the agent trusts it.
type Files struct {
	FS    FS
	Owner uint32 // the user every trusted file and directory belongs to: root, 0
	// KeyOwner is the user a key belongs to, if not Owner: the Upkeep server's own user, which isn't root. Its directories
	// are Owner's all the same.
	KeyOwner *uint32
	// Top is the highest directory that is checked; the ones above it are walked but not checked. "/", or anything
	// that isn't an absolute path, checks every directory, as the agent does. Tests set it to their own directory.
	Top string

	// Now is the machine's clock if it is nil. Tests set it.
	Now func() time.Time

	unchecked bool // resolve only looks where a path leads, and checks no directory
	// resolve checks directories as for node_exporter's: any user's, but writable by their owner only, and a link is
	// followed only in a directory that is root's and writable by root only, as only root can have made it there.
	anyOwner bool
}

func (f Files) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// Machine is how the agent checks files: every one root's, all the way up to /.
var Machine = Files{FS: OS, Owner: 0, Top: "/"}

// UnitPath is the PATH every command's unit gets. A script's "#!/usr/bin/env name" is looked up on it.
const UnitPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin"

// UnitHome is the HOME every command's unit gets: root's, as in a root shell.
const UnitHome = "/root"

const (
	maxLinks       = 40  // symbolic links on one path, as Linux allows
	maxInterpreter = 4   // a script's interpreter may itself be a script, as Linux allows, this many deep
	headSize       = 256 // the most of a "#!" line that is read
)

// kind is what a file is for, which decides what it must be.
type kind int

const (
	executable kind = iota // a command: a regular file, executable, writable only by its owner
	readable               // a certificate or a CRL: a regular file, writable only by its owner
	private                // a key: a regular file only its owner can read or write
	argument               // a file that is only an argument of a command: a regular file, writable only by its owner
)

// errNotExist is wrapped when the file, or a directory on the way to it, doesn't exist.
var errNotExist = errors.New("doesn't exist")

// ErrNotExist is in the error of ReadFile and ReadKey when the file, or a directory on the way to it, isn't there.
var ErrNotExist = errNotExist

var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._-]+$`)

// PlainPath says whether path is absolute and means the same to everybody who reads it. systemd's unit files give other
// characters, such as $, %, ; or a newline, a meaning of their own.
func PlainPath(path string) bool { return plainPath.MatchString(path) }

// CheckProgram checks a command's program as Check does, for when it is about to run: its file, the interpreter of its
// "#!" line, and every directory on the way to either.
func (f Files) CheckProgram(path string) error { return f.trusted(path, executable) }

// CheckDir checks a directory whose files the agent trusts, and every directory above it: all must be there, be root's
// and be writable by root only.
func (f Files) CheckDir(path string) error {
	real, fi, err := f.resolve(path, false)
	if err == nil && !fi.IsDir() {
		err = fmt.Errorf("%s isn't a directory", show(real))
	}
	if err == nil {
		err = f.checkDirInfo(real, fi)
	}
	return about(path, err)
}

// trusted checks the file at path, which must be absolute, as one of kind k. Every directory on the way must belong
// to f.Owner and be writable by it alone, so nobody else can swap a file or a link in it. Symbolic links are
// followed as the kernel follows them, and the directories on the way to each target are checked the same way. An
// executable that starts with "#!" has its interpreter checked too.
func (f Files) trusted(path string, k kind) error {
	return about(path, f.trustedDepth(path, k, 0))
}

// ReadFile checks a certificate, a CRL or a config as the agent does with its own, and reads it: a regular file of
// Owner's that only Owner may write, in directories that only Owner may write, at most 1 MiB and one byte.
func (f Files) ReadFile(path string) ([]byte, error) { return f.read(path, readable) }

// ReadKey checks a key, which only its owner may read, and reads it.
func (f Files) ReadKey(path string) ([]byte, error) { return f.read(path, private) }

// read checks a file as trusted does, and reads it.
func (f Files) read(path string, k kind) ([]byte, error) {
	if err := f.trusted(path, k); err != nil {
		return nil, err
	}
	real, _, err := f.resolve(path, false)
	if err != nil {
		return nil, about(path, err)
	}
	b, fi, err := f.FS.ReadHead(real, identity.MaxFile+1) // what reads it refuses one that long
	if err == nil {
		err = f.checkFile(path, real, fi, k) // the file that was read may be another than the one that had the name before
	}
	if err != nil {
		return nil, about(path, err)
	}
	return b, nil
}

// program says whether path is a file that somebody could run, whoever may write it or the directories on the way.
func (f Files) program(path string) bool {
	f.unchecked = true
	_, fi, err := f.resolve(path, false)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// writableByOthers says why others than Owner decide what is in a file that a command's argument names, or nil if they
// don't or it names none. The argument may be the file's path, start with it, as in "/usr/bin/ssh -p 2222", or give it to
// an option, as in --file=/srv/list, -f/srv/list, --vars=@/srv/list and --set=a=file:/srv/list.
func (f Files) writableByOthers(arg string) (path string, err error) {
	may := []string{arg}
	for s, more := arg, true; more; {
		if _, s, more = strings.Cut(s, "="); more {
			may = append(may, s)
		}
	}
	if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
		may = append(may, arg[2:])
	}
	for _, s := range may {
		s = strings.TrimPrefix(strings.TrimPrefix(s, "@"), "file:")
		first, _, _ := strings.Cut(s, " ")
		for _, p := range []string{s, first} {
			if !filepath.IsAbs(p) || !f.isFile(p) {
				continue
			}
			p = filepath.Clean(p)
			if err := f.trusted(p, argument); err != nil {
				return p, err
			}
		}
	}
	return "", nil
}

// isFile says whether path is a regular file, whoever may write it or the directories on the way.
func (f Files) isFile(path string) bool {
	f.unchecked = true
	_, fi, err := f.resolve(path, false)
	return err == nil && fi.Mode().IsRegular()
}

// about says which file a problem is on the way to, unless the problem already starts with its name.
func about(path string, err error) error {
	if err == nil || strings.HasPrefix(err.Error(), show(path)) {
		return err
	}
	return fmt.Errorf("%s: %w", show(path), err)
}

func (f Files) trustedDepth(path string, k kind, depth int) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s isn't an absolute path", show(path))
	}
	real, fi, err := f.resolve(path, false)
	if err != nil {
		return err
	}
	if err := f.checkFile(path, real, fi, k); err != nil {
		return err
	}
	if k != executable {
		return nil
	}
	return f.checkInterpreter(path, real, depth)
}

// resolve walks path from / as the kernel does: one part at a time, following each symbolic link where it is met,
// with ".." taken from the directory reached so far. Every directory it looks a name up in is checked. It returns the
// path with no links in it, and the last part's information.
//
// With missingOK, a part that doesn't exist ends the walk without an error, and fi is nil: whatever the agent makes
// there is made in a directory that was checked.
func (f Files) resolve(path string, missingOK bool) (string, fs.FileInfo, error) {
	if err := f.checkDir("/"); err != nil {
		return "", nil, err
	}
	cur, rest, links := "/", path, 0
	for {
		rest = strings.TrimLeft(rest, "/")
		if rest == "" {
			// The path ended in "/", "." or "..": the last part is the directory reached.
			fi, err := f.FS.Lstat(cur)
			if err != nil {
				return "", nil, fmt.Errorf("%s: %v", show(cur), err)
			}
			return cur, fi, nil
		}
		part := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			part, rest = rest[:i], rest[i:]
		} else {
			rest = ""
		}
		last := strings.TrimLeft(rest, "/") == ""
		slash := last && rest != "" // "name/": the kernel wants a directory
		switch part {
		case ".":
			continue
		case "..":
			cur = filepath.Dir(cur) // a directory on the way to cur, already checked
			continue
		}
		next := filepath.Join(cur, part)
		fi, err := f.FS.Lstat(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if missingOK {
					return next, nil, nil
				}
				return "", nil, fmt.Errorf("%s %w", show(next), errNotExist)
			}
			return "", nil, fmt.Errorf("%s: %v", show(next), err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			if f.anyOwner {
				rootOnly := f
				rootOnly.anyOwner = false
				if err := rootOnly.checkDir(cur); err != nil {
					return "", nil, fmt.Errorf("%s is a symbolic link in a directory that isn't root's alone: %w", show(next), err)
				}
			}
			if links++; links > maxLinks {
				return "", nil, fmt.Errorf("%s: more than %d symbolic links on the way", show(path), maxLinks)
			}
			target, err := f.FS.Readlink(next)
			if err != nil {
				return "", nil, fmt.Errorf("%s: %v", show(next), err)
			}
			// The link lives in cur, which is checked, so only root can change it. Its target is walked as
			// written, in front of what is left of the path.
			if strings.HasPrefix(target, "/") {
				cur = "/"
			}
			rest = target + "/" + rest
			if last && !slash {
				rest = target
			}
			continue
		}
		if last && !(slash && !fi.IsDir()) {
			return next, fi, nil
		}
		if !fi.IsDir() {
			return "", nil, fmt.Errorf("%s isn't a directory", show(next))
		}
		if err := f.checkDirInfo(next, fi); err != nil {
			return "", nil, err
		}
		cur = next
	}
}

// writableDir checks a directory the agent makes and writes in as root, such as its state directory. Every
// directory of the path that exists must be root's and writable by root only; the rest the agent makes itself.
func (f Files) writableDir(path string) error {
	real, fi, err := f.resolve(path, true)
	if err != nil || fi == nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s isn't a directory", show(real))
	}
	return f.checkDirInfo(real, fi)
}

// writableFile checks a file the agent writes as root, such as its socket or its metrics: its directory as writableDir
// does, and the file itself, if it is there, must be of the type the agent makes, never a link, even to nothing.
func (f Files) writableFile(path string, want fs.FileMode) error {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%s doesn't end in a file name", show(path))
	}
	if err := f.writableDir(dir); err != nil {
		return err
	}
	real, fi, err := f.resolve(dir, true)
	if err != nil || fi == nil {
		return err // the directory isn't there yet, so neither is the file
	}
	fi, err = f.FS.Lstat(filepath.Join(real, name))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("%s: %v", show(path), err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link; the agent writes this file itself", show(path))
	case fi.Mode().Type() != want:
		return fmt.Errorf("%s is %s, not %s", show(path), typeName(fi.Mode().Type()), typeName(want))
	}
	return nil
}

// MetricsDir checks the directory of the agent's metrics, and the ones on the way to it, before each time that the agent
// writes there, and says where it really is. They may be another user's, as node_exporter's often are: Debian's package
// gives /var/lib/prometheus to its own user. But each must be writable by its owner only, so that nobody else can put
// another directory in its place, and a symbolic link on the way is followed only where only root can have made it. Then
// the owners of these directories, and root, are the only ones who can change what the metrics say. The agent opens the
// path that this returns without following any link, so that none can be put on the way after this.
func (f Files) MetricsDir(dir string) (string, error) {
	f.anyOwner = true
	real, fi, err := f.resolve(dir, false)
	switch {
	case err != nil:
		return "", err
	case !fi.IsDir():
		return "", fmt.Errorf("%s isn't a directory", show(real))
	}
	return real, f.checkDirInfo(real, fi)
}

// typeName says what type of file a mode is.
func typeName(t fs.FileMode) string {
	switch {
	case t == 0:
		return "a regular file"
	case t&fs.ModeDir != 0:
		return "a directory"
	case t&fs.ModeSocket != 0:
		return "a socket"
	case t&fs.ModeNamedPipe != 0:
		return "a named pipe"
	case t&fs.ModeCharDevice != 0:
		return "a character device"
	case t&fs.ModeDevice != 0:
		return "a block device"
	}
	return "a special file"
}

func (f Files) checkDir(dir string) error {
	fi, err := f.FS.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s: %v", show(dir), err)
	}
	return f.checkDirInfo(dir, fi)
}

func (f Files) checkDirInfo(dir string, fi fs.FileInfo) error {
	if !f.checked(dir) {
		return nil
	}
	if !f.anyOwner {
		if err := f.owned("directory "+show(dir), fi); err != nil {
			return err
		}
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("directory %s is writable by %s (mode %s); it must be writable by its owner only",
			show(dir), others(fi.Mode().Perm()&0o022), octal(fi.Mode()))
	}
	return nil
}

// checked says whether dir is at or below f.Top.
func (f Files) checked(dir string) bool {
	if f.unchecked {
		return false
	}
	if !filepath.IsAbs(f.Top) {
		return true // a Files without a Top checks everything
	}
	top := filepath.Clean(f.Top)
	return top == "/" || dir == top || strings.HasPrefix(dir, top+"/")
}

func (f Files) checkFile(asGiven, real string, fi fs.FileInfo, k kind) error {
	name := show(asGiven)
	if real != asGiven {
		name += " (" + show(real) + ")"
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file", name)
	}
	owner := f
	if k == private && f.KeyOwner != nil {
		owner.Owner = *f.KeyOwner
	}
	if err := owner.owned(name, fi); err != nil {
		return err
	}
	perm := fi.Mode().Perm()
	switch k {
	case private:
		if perm&0o077 != 0 {
			return fmt.Errorf("%s can be read or written by %s (mode %s); a key must be readable by its owner only (0600)",
				name, others(perm&0o077), octal(fi.Mode()))
		}
	default:
		if perm&0o022 != 0 {
			return fmt.Errorf("%s is writable by %s (mode %s); it must be writable by its owner only",
				name, others(perm&0o022), octal(fi.Mode()))
		}
	}
	if k != argument && fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return fmt.Errorf("%s has the setuid or setgid bit (mode %s); the agent runs commands as root already",
			name, octal(fi.Mode()))
	}
	if k == executable && perm&0o100 == 0 {
		return fmt.Errorf("%s isn't executable by its owner (mode %s)", name, octal(fi.Mode()))
	}
	return nil
}

// checkInterpreter checks the program a script's "#!" line names, as the kernel would run it, and a file that the line
// gives it, which it runs before the script. For "#!/usr/bin/env name", it also checks the program env would find on the
// units' PATH, and every directory env looks in before it.
func (f Files) checkInterpreter(asGiven, real string, depth int) error {
	head, _, err := f.FS.ReadHead(real, headSize)
	if err != nil {
		return fmt.Errorf("%s: can't read it: %v", show(asGiven), err)
	}
	if !bytes.HasPrefix(head, []byte("#!")) {
		return nil
	}
	if depth >= maxInterpreter {
		return fmt.Errorf("%s: more than %d interpreters deep", show(asGiven), maxInterpreter)
	}
	interp, arg, err := shebang(head)
	if err != nil {
		return fmt.Errorf("%s: %w", show(asGiven), err)
	}
	if !filepath.IsAbs(interp) {
		return fmt.Errorf("%s: its #! line names %s, which isn't an absolute path", show(asGiven), show(interp))
	}
	if err := f.trustedDepth(interp, executable, depth+1); err != nil {
		return fmt.Errorf("%s: its interpreter %w", show(asGiven), about(interp, err))
	}
	interpReal, _, err := f.resolve(interp, false)
	if err != nil {
		return err
	}
	if filepath.Base(interp) != "env" && filepath.Base(interpReal) != "env" {
		if !filepath.IsAbs(arg) { // most often an option, such as -eu
			if path, err := f.writableByOthers(arg); err != nil {
				return fmt.Errorf("%s: the file its #! line gives to %s, %w", show(asGiven), show(interp), about(path, err))
			}
			return nil
		}
		k := readable
		if f.program(arg) { // it may have a "#!" line of its own
			k = executable
		}
		if err := f.trustedDepth(arg, k, depth+1); err != nil {
			return fmt.Errorf("%s: the file its #! line gives to %s, %w", show(asGiven), show(interp), about(arg, err))
		}
		return nil
	}
	prog, err := f.envProgram(arg)
	if err != nil {
		return fmt.Errorf("%s: its #! line runs %s through env: %w", show(asGiven), show(arg), err)
	}
	if err := f.trustedDepth(prog, executable, depth+1); err != nil {
		return fmt.Errorf("%s: the program its #! line runs through env, %w", show(asGiven), about(prog, err))
	}
	return nil
}

// shebang reads a "#!" line as Linux does: the interpreter up to the first space or tab, then everything after it,
// less the spaces and tabs around it, as one argument. A line the kernel can't read whole, or with a control
// character, such as the carriage return of a file written on Windows, is refused.
func shebang(head []byte) (interp, arg string, err error) {
	line, _, found := bytes.Cut(head[2:], []byte("\n"))
	if !found && len(head) >= headSize {
		return "", "", fmt.Errorf("its #! line is longer than %d bytes", headSize-3) // and its newline must fit
	}
	for _, b := range line {
		if (b < ' ' && b != '\t') || b == 0x7f {
			return "", "", errors.New("its #! line has a control character, such as the carriage return of a file " +
				"written on Windows; the kernel would make it part of the name")
		}
	}
	text := strings.Trim(string(line), " \t")
	if text == "" {
		return "", "", errors.New("its #! line is empty")
	}
	interp, arg, _ = strings.Cut(text, " ")
	if i := strings.IndexAny(text, " \t"); i >= 0 {
		interp, arg = text[:i], strings.TrimLeft(text[i:], " \t")
	}
	return interp, arg, nil
}

// envProgram is the program env runs for the argument a "#!" line gives it, found on the units' PATH as env finds
// it. Every directory env looks in, up to the one it finds the program in, must be root's and writable by root only:
// a program put in one of them earlier would be run instead.
func (f Files) envProgram(arg string) (string, error) {
	switch {
	case arg == "":
		return "", errors.New("it names no program")
	case strings.HasPrefix(arg, "-"):
		return "", fmt.Errorf("it gives env an option (%s), so the program env runs can't be checked; name the "+
			"interpreter's absolute path instead", strings.Fields(arg)[0])
	case strings.ContainsAny(arg, " \t"):
		return "", errors.New("the kernel passes that to env as one name, spaces and all; name the interpreter's " +
			"absolute path, and give its options there")
	case filepath.IsAbs(arg):
		return arg, nil
	case strings.Contains(arg, "/"):
		return "", errors.New("that is a relative path; name the interpreter's absolute path instead")
	}
	for _, dir := range filepath.SplitList(UnitPath) {
		if err := f.writableDir(dir); err != nil {
			return "", fmt.Errorf("env would look in %s, and %w", show(dir), err)
		}
		real, fi, err := f.resolve(dir, true)
		if err != nil {
			return "", err
		}
		if fi == nil {
			continue
		}
		if _, err := f.FS.Lstat(filepath.Join(real, arg)); err == nil {
			return filepath.Join(dir, arg), nil
		}
	}
	return "", fmt.Errorf("there is no %s on the units' PATH, %s", arg, UnitPath)
}

func (f Files) owned(name string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: can't tell who owns it", name)
	}
	if st.Uid != f.Owner {
		return fmt.Errorf("%s belongs to user %d; it must belong to %s", name, st.Uid, ownerName(f.Owner))
	}
	return nil
}

func ownerName(uid uint32) string {
	if uid == 0 {
		return "root"
	}
	if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
		return fmt.Sprintf("user %s (%d)", u.Username, uid)
	}
	return fmt.Sprintf("user %d", uid)
}

// octal writes a mode as chmod takes it: 0755, 4755 with setuid, 1777 with the sticky bit.
func octal(m fs.FileMode) string {
	v := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		v |= 0o1000
	}
	return fmt.Sprintf("%04o", v)
}

// others names who the bits are for: its group, others, or both.
func others(bits fs.FileMode) string {
	g, o := bits&0o070 != 0, bits&0o007 != 0
	switch {
	case g && o:
		return "its group and others"
	case g:
		return "its group"
	default:
		return "others"
	}
}

// show writes a path as it is, or quoted when it has spaces or characters that can't be seen.
func show(p string) string {
	for _, r := range p {
		if r <= ' ' || r == 0x7f || !strconv.IsPrint(r) {
			return strconv.Quote(p)
		}
	}
	return p
}
