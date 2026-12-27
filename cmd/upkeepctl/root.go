package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kabsdk/upkeep/internal/local"
	"github.com/kabsdk/upkeep/internal/server"
)

// socket is where root asks the server on this machine, isRoot whether that is who asks, serversUser the user ID that has to answer
// there, isInstalled whether the server is on this machine, isTerminal whether somebody reads along, and starting how long a server
// that was just started has to make its socket. Tests replace them.
var (
	socket      = server.Socket
	isRoot      = func() bool { return os.Geteuid() == 0 }
	serversUser = func() (string, error) {
		u, err := user.Lookup(server.User)
		if err != nil {
			return "", err
		}
		return u.Uid, nil
	}
	isInstalled = func() bool { _, err := os.Stat("/usr/bin/upkeep-server"); return err == nil }
	isTerminal  = func(w io.Writer) bool {
		f, ok := w.(*os.File)
		if !ok {
			return false
		}
		_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
		return err == nil
	}
	starting = 2 * time.Second
)

func isSocket(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().Type() == fs.ModeSocket
}

const nameServer = "name it in UPKEEP_SERVER, or in ~/.config/upkeep/server, such as https://upkeep01.infra.example.com:9443, and behind it, " +
	"after a space, the hash that sudo upkeep-server key prints there, unless the web interface has a certificate that the system's CAs answer for"

// noServer is for whoever is not root and names no server. here says that there is one on this machine.
func noServer(here bool) error {
	if here {
		return errors.New("which server? N" + nameServer[1:] + ". Root needs neither for the one on this machine: sudo upkeepctl")
	}
	return errors.New("which server? N" + nameServer[1:])
}

// down is why the server on this machine cannot be asked now.
type down string

func (d down) Error() string { return string(d) }

// newRootClient is a client for the server on this machine, over its socket.
func newRootClient() (*client, error) {
	switch err := soon(func() error {
		_, err := os.Lstat(socket)
		if err != nil && !isInstalled() {
			return errors.New("there is no Upkeep server on this machine. For another one, " + nameServer)
		}
		return err
	}); {
	case isSocket(socket):
	case err == nil:
		return nil, down(socket + " is not the Upkeep server's socket, and is in its place: look what it is, remove it, and then: sudo systemctl restart upkeep-server")
	case notThere(err):
		return nil, down("the Upkeep server on this machine has no socket for root, " + socket + ". The end of its log says why: sudo journalctl -eu upkeep-server. " +
			"If it is up there, without a word of sudo upkeepctl, it is older than this upkeepctl: upgrade it, or restart it if that is done. To ask another server, " + nameServer)
	default:
		return nil, err
	}
	login, err := local.Login("self")
	if err != nil {
		return nil, fmt.Errorf("cannot tell who logged in, for the audit log: %w", err)
	}
	dial := &net.Dialer{Timeout: 10 * time.Second}
	return &client{base: "http://upkeep-server", root: true, login: bySudo(login), http: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 60 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (conn net.Conn, err error) {
			if err := soon(func() error { conn, err = dial.DialContext(ctx, "unix", socket); return err }); err != nil {
				return nil, err
			}
			// Its directory is the server's user's, who could have put a way to another program's socket there.
			if err := isServers(conn.(*net.UnixConn)); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// soon tries again while there is nobody at the socket, until a server that was just started has had its time.
func soon(try func() error) error {
	for end := time.Now().Add(starting); ; time.Sleep(20 * time.Millisecond) {
		if err := try(); !notThere(err) || time.Now().After(end) {
			return err
		}
	}
}

func notThere(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist)
}

// bySudo is the name of a login that only has a number: sudo knows somebody from a central directory, which this program cannot ask.
func bySudo(login string) string {
	if by := os.Getenv("SUDO_USER"); by != "" && login == local.Number+os.Getenv("SUDO_UID") && local.Shown(by) {
		return by
	}
	return login
}

func isServers(conn *net.UnixConn) error {
	want, err := serversUser()
	if err != nil {
		return fmt.Errorf("cannot tell whether the Upkeep server answers at %s: %w", socket, err)
	}
	cred, err := local.Peer(conn)
	if err != nil {
		return fmt.Errorf("cannot tell who answers at %s: %w", socket, err)
	}
	if got := strconv.FormatUint(uint64(cred.Uid), 10); got != want {
		return fmt.Errorf("at %s user ID %s answers, and not %s, the Upkeep server's: nothing was sent", socket, got, server.User)
	}
	return nil
}

// notHere says what to do when nobody answers at the socket.
func notHere(err error) error {
	if notThere(err) {
		return errors.New("the Upkeep server on this machine does not run, or is just starting. See sudo systemctl status upkeep-server")
	}
	if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) {
		return errors.New("the Upkeep server on this machine ended before it answered. It may have done what you asked: look before you ask again")
	}
	return said{err}
}
