package local

import (
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestShown(t *testing.T) {
	for login, want := range map[string]bool{"": true, "ann": true, "uid 1000": true, "ann@example.com": true, strings.Repeat("x", 128): true,
		strings.Repeat("x", 129): false, "ann\nroot": false, "ann\u202e": false} {
		if Shown(login) != want {
			t.Errorf("%q: %v", login, !want)
		}
	}
}

func TestListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sock")
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path, 0o600, -1); err == nil || !strings.Contains(err.Error(), "is not a socket") {
		t.Errorf("err = %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "mine" {
		t.Errorf("%q, %v", b, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false) // as after a crash
	old.Close()
	l, err := Listen(path, 0o600, -1)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	taken, err := l.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	for who, c := range map[string]*net.UnixConn{"who listens": conn, "who connected": taken} {
		if cred, err := Peer(c); err != nil || int(cred.Uid) != os.Getuid() || int(cred.Pid) != os.Getpid() {
			t.Errorf("%s: %+v, %v", who, cred, err)
		}
	}
	l.Close()
	if _, err := os.Lstat(path); err == nil {
		t.Error("the socket is still there after it was closed")
	}
}

func TestLogin(t *testing.T) {
	for login, want := range map[string]string{"": "", "0": "", "4294967295": "", "nonsense": "", "4000000000": "uid 4000000000"} {
		if got := named(login); got != want {
			t.Errorf("%q: %q, want %q", login, got, want)
		}
	}
	if me, err := user.Current(); err == nil && me.Uid != "0" {
		if got := named(me.Uid); got != me.Username {
			t.Errorf("%s: %q, want %q", me.Uid, got, me.Username)
		}
	}
	mine, err := Login("self")
	if same, err2 := Login(strconv.Itoa(os.Getpid())); err != nil || err2 != nil || mine != same {
		t.Errorf("%q and %q, %v, %v", mine, same, err, err2)
	}
	if got, err := Login("0"); got != "" || err != nil { // no such process
		t.Errorf("%q, %v", got, err)
	}
}
