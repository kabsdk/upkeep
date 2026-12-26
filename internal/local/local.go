// Package local is what the agent's sockets and the server's have in common: who is at the other end, by the kernel's word.
package local

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"

	"github.com/kabsdk/upkeep/internal/text"
)

// Listen makes a socket that the group gid may use too, or its owner alone if gid is -1, in place of one that was left there. The
// umask has to be 077, so that nobody else can connect in between.
func Listen(path string, mode fs.FileMode, gid int) (*net.UnixListener, error) {
	switch fi, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s is there already, and is not a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := errors.Join(os.Chown(path, -1, gid), os.Chmod(path, mode)); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Peer is the process at the other end: the one that connected, or, of a connection that this process made, the one that listens.
func Peer(conn *net.UnixConn) (*syscall.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *syscall.Ucred
	var asked error
	if err := raw.Control(func(fd uintptr) {
		cred, asked = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || asked != nil {
		return nil, errors.Join(err, asked)
	}
	return cred, nil
}

// Login is the user who logged in and has this process, also after sudo: the kernel keeps their user ID with it. It is "" without a
// login, as for a service, and on a kernel that does not keep it. process is a process ID, or "self".
func Login(process string) (string, error) {
	id, err := os.ReadFile("/proc/" + process + "/loginuid")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return named(strings.TrimSpace(string(id))), err
}

// named is the name for a loginuid. Without a login, that is the highest number.
func named(login string) string {
	id, err := strconv.ParseUint(login, 10, 32)
	if err != nil || id == 0 || id == 1<<32-1 {
		return ""
	}
	if u, err := user.LookupId(login); err == nil && Shown(u.Username) {
		return u.Username
	}
	return Number + login // such as somebody who is not in /etc/passwd, which is all that a static program can read
}

// Number is what a user ID without a name begins with.
const Number = "uid "

// Shown says whether the record can have a login's name as it is.
func Shown(login string) bool { return login == text.Line(login) && len(login) <= 128 }

// AsRoot is what the record calls root, by who logged in.
func AsRoot(login string) string {
	if login == "" {
		return "root"
	}
	return login + " as root"
}
