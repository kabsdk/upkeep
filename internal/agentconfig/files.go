package agentconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// FS is how Check looks at files: the machine's own (OS), or a test's.
type FS interface {
	Lstat(name string) (fs.FileInfo, error)
	Readlink(name string) (string, error)
}

// OS is the machine's file system.
var OS FS = osFS{}

type osFS struct{}

func (osFS) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }
func (osFS) Readlink(name string) (string, error)   { return os.Readlink(name) }

// Files says what a file named in the config must look like before the agent trusts it.
type Files struct {
	FS    FS
	Owner uint32 // the user every trusted file and directory belongs to: root, 0
	// Top is the highest directory that is checked; the ones above it are walked but not checked. "/" checks every
	// directory, as the agent does. Tests set it to their own temporary directory.
	Top string
}

// Machine is how the agent checks files: every one root's, all the way up to /.
var Machine = Files{FS: OS, Owner: 0, Top: "/"}

// maxLinks is how many symbolic links one path may pass through, as Linux allows.
const maxLinks = 40

// kind is what a file is for, which decides what it must be.
type kind int

const (
	executable kind = iota // a command: a regular file, executable, writable only by its owner
	readable               // a certificate or a CRL: a regular file, writable only by its owner
	private                // a key: a regular file only its owner can read or write
)

// errNotExist is wrapped by trusted when the file, or a directory on the way, doesn't exist.
var errNotExist = errors.New("doesn't exist")

// trusted checks the file at path, which must be absolute, as one of kind k. Every directory on the way must belong
// to f.Owner and be writable by it alone, so nobody else can swap a file or a link in it. A symbolic link is followed,
// and the directories on the way to its target are checked the same way.
func (f Files) trusted(path string, k kind) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s isn't an absolute path", path)
	}
	err := f.trustedPath(filepath.Clean(path), k)
	if err != nil && !strings.HasPrefix(err.Error(), path+" ") && !strings.HasPrefix(err.Error(), path+":") {
		// Say which file the problem is on the way to.
		err = fmt.Errorf("%s: %w", path, err)
	}
	return err
}

func (f Files) trustedPath(path string, k kind) error {
	p := path
	for links := 0; ; links++ {
		if links > maxLinks {
			return fmt.Errorf("%s: more than %d symbolic links on the way", path, maxLinks)
		}
		real, fi, err := f.walkDirs(p)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			target, err := f.FS.Readlink(real)
			if err != nil {
				return fmt.Errorf("%s: %v", real, err)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(real), target)
			}
			p = filepath.Clean(target)
			continue
		}
		return f.checkFile(path, real, fi, k)
	}
}

// walkDirs follows path from / to its last element, checking each directory on the way and following links in the
// directory part. It returns the path with no links before its last element, and that element's own information.
func (f Files) walkDirs(path string) (string, fs.FileInfo, error) {
	cur := "/"
	if err := f.checkDir(cur); err != nil {
		return "", nil, err
	}
	rest := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for links := 0; ; {
		next := filepath.Join(cur, rest[0])
		fi, err := f.FS.Lstat(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", nil, fmt.Errorf("%s %w", next, errNotExist)
			}
			return "", nil, fmt.Errorf("%s: %v", next, err)
		}
		if len(rest) == 1 {
			return next, fi, nil
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			links++
			if links > maxLinks {
				return "", nil, fmt.Errorf("%s: more than %d symbolic links on the way", path, maxLinks)
			}
			target, err := f.FS.Readlink(next)
			if err != nil {
				return "", nil, fmt.Errorf("%s: %v", next, err)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(cur, target)
			}
			// Start again from / with the link replaced, so every directory of the target is checked too.
			joined := filepath.Clean(target + "/" + strings.Join(rest[1:], "/"))
			cur, rest = "/", strings.Split(strings.TrimPrefix(joined, "/"), "/")
			continue
		}
		if !fi.IsDir() {
			return "", nil, fmt.Errorf("%s isn't a directory", next)
		}
		if err := f.checkDirInfo(next, fi); err != nil {
			return "", nil, err
		}
		cur, rest = next, rest[1:]
	}
}

func (f Files) checkDir(dir string) error {
	fi, err := f.FS.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s: %v", dir, err)
	}
	return f.checkDirInfo(dir, fi)
}

func (f Files) checkDirInfo(dir string, fi fs.FileInfo) error {
	if !f.checked(dir) {
		return nil
	}
	if err := f.owned(dir, fi); err != nil {
		return fmt.Errorf("directory %w", err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("directory %s is writable by %s (mode %04o); it must be writable by its owner only",
			dir, others(fi.Mode().Perm()), fi.Mode().Perm())
	}
	return nil
}

// checked says whether dir is at or below f.Top.
func (f Files) checked(dir string) bool {
	top := filepath.Clean(f.Top)
	return top == "/" || dir == top || strings.HasPrefix(dir, top+"/")
}

func (f Files) checkFile(asGiven, real string, fi fs.FileInfo, k kind) error {
	name := asGiven
	if real != filepath.Clean(asGiven) {
		name = asGiven + " (" + real + ")"
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file", name)
	}
	if err := f.owned(name, fi); err != nil {
		return err
	}
	perm := fi.Mode().Perm()
	switch k {
	case private:
		if perm&0o077 != 0 {
			return fmt.Errorf("%s can be read or written by %s (mode %04o); a key must be readable by its owner only (0600)",
				name, groupOrOthers(perm&0o077), perm)
		}
	default:
		if perm&0o022 != 0 {
			return fmt.Errorf("%s is writable by %s (mode %04o); it must be writable by its owner only",
				name, others(perm), perm)
		}
	}
	if fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return fmt.Errorf("%s has the setuid or setgid bit (mode %04o); the agent runs commands as root already",
			name, fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModePerm))
	}
	if k == executable && perm&0o100 == 0 {
		return fmt.Errorf("%s isn't executable by its owner (mode %04o)", name, perm)
	}
	return nil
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
	return fmt.Sprintf("user %d", uid)
}

func others(perm fs.FileMode) string {
	return groupOrOthers(perm & 0o022)
}

func groupOrOthers(bits fs.FileMode) string {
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
