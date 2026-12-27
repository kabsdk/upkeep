package scrape

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestListening(t *testing.T) {
	any4, any6 := prefix{2, make([]byte, 4), 0}, prefix{10, make([]byte, 16), 0}
	one := prefix{2, []byte{192, 0, 2, 9}, 32}
	net4 := prefix{2, []byte{192, 0, 2, 0}, 24}
	for _, c := range []struct {
		on          []string
		allow, deny []prefix
		says        string
	}{
		{nil, nil, nil, "off"},
		{[]string{"127.0.0.1:9138"}, nil, nil, "on 127.0.0.1:9138, for this machine only"},
		{[]string{"[::1]:9138", "/run/metrics.sock"}, nil, nil, "on [::1]:9138 and /run/metrics.sock, for this machine only"},
		{[]string{"vsock::9138"}, nil, nil, "on vsock::9138, for every address that a firewall lets through"},
		{[]string{"192.0.2.5:9138"}, nil, nil, "on 192.0.2.5:9138, for every address that a firewall lets through"},
		{[]string{"[::]:9138"}, []prefix{one}, nil, "on [::]:9138, for every address that a firewall lets through"},
		{[]string{"127.0.0.1:9138", "192.0.2.5:9138"}, nil, []prefix{any4},
			"on 127.0.0.1:9138 and 192.0.2.5:9138, for every address that a firewall lets through"},
		{[]string{"192.0.2.5:9138"}, []prefix{one, net4}, []prefix{any4, any6},
			"on 192.0.2.5:9138; systemd is told to let in only 192.0.2.0/24, 192.0.2.9 (a firewall is what counts)"},
		{[]string{"192.0.2.5:9138"}, []prefix{any4}, []prefix{any4, any6}, "on 192.0.2.5:9138, for every address that a firewall lets through"},
		{[]string{"192.0.2.5:9138"}, nil, []prefix{any4, any6}, "on 192.0.2.5:9138; systemd is told to let nobody in"},
	} {
		if l := (Listening{On: c.on, From: from(c.allow, c.deny)}); l.String() != c.says {
			t.Errorf("%v: %q", c, l)
		}
	}
	on := []string{"127.0.0.1:9139"}
	for _, c := range []struct {
		l    Listening
		says string
	}{
		{Listening{}, "off; for Prometheus to get them: sudo systemctl enable --now upkeep-server-metrics.socket"},
		{Listening{Shut: true}, "off, as upkeep-server-metrics.socket failed: another program may have its port, and answer Prometheus there. " +
			"See systemctl status upkeep-server-metrics.socket"},
		{Listening{On: on}, "on 127.0.0.1:9139, for this machine only"},
		{Listening{On: on, Changed: true, Failing: true}, "maybe not where upkeep-server-metrics.socket says, as that changed since the port was " +
			"opened: sudo systemctl daemon-reload && sudo systemctl restart upkeep-server-metrics.socket"},
		{Listening{On: on, Failing: true}, "on 127.0.0.1:9139, for this machine only, but nothing answers there: " +
			"upkeep-server-metrics.service cannot start. See journalctl -u upkeep-server-metrics.service"},
	} {
		if got := Server.words(c.l, nil); got != c.says {
			t.Errorf("%+v: %q", c.l, got)
		}
	}
}

// The kernel's answer is about this very address, whoever else listens there or at the same port.
func TestListener(t *testing.T) {
	for _, a := range []string{"127.0.0.1:0", "127.1.2.3:0", "0.0.0.0:0", "[::1]:0", "[::]:0"} {
		network := "tcp6"
		if a[0] != '[' {
			network = "tcp4" // else Go takes 0.0.0.0 as [::]
		}
		l, err := net.Listen(network, a)
		if err != nil {
			t.Logf("%s: %v", a, err) // no IPv6 here
			continue
		}
		at := l.Addr().(*net.TCPAddr).AddrPort()
		f, err := l.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &st); err != nil {
			t.Fatal(err)
		}
		for _, device := range []string{"", "lo"} {
			if inode, err := listener(unix.IPPROTO_TCP, at, device); err != nil || uint64(inode) != st.Ino {
				t.Errorf("%s on %q: %d and not %d, %v", at, device, inode, st.Ino, err)
			}
		}
		for _, other := range []string{"127.9.9.9", "192.0.2.1", "::2"} {
			if inode, err := listener(unix.IPPROTO_TCP, netip.AddrPortFrom(netip.MustParseAddr(other), at.Port()), ""); err != nil || inode != 0 {
				t.Errorf("%s, while only %s is open: %d, %v", other, at, inode, err)
			}
		}
		f.Close()
		l.Close()
		if inode, err := listener(unix.IPPROTO_TCP, at, ""); err != nil || inode != 0 {
			t.Errorf("%s is still open: %d, %v", at, inode, err)
		}
	}
	if _, err := listener(unix.IPPROTO_TCP, netip.MustParseAddrPort("127.0.0.1:9138"), "no-such-device"); err == nil {
		t.Error("a device that is not there")
	}
	// The kernel's answer is then the same as when nobody listens.
	if _, err := listener(253, netip.MustParseAddrPort("127.0.0.1:9138"), ""); err == nil || !strings.Contains(err.Error(), "tcp_diag") {
		t.Errorf("a kernel that cannot look: %v", err)
	}

	// One that is bound to a device is found with that alone.
	bound := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			if err := unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, "lo"); err != nil {
				t.Error(err)
			}
		})
	}}
	l, err := bound.Listen(t.Context(), "tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	at := l.Addr().(*net.TCPAddr).AddrPort()
	if inode, err := listener(unix.IPPROTO_TCP, at, "lo"); err != nil || inode == 0 {
		t.Errorf("%s on lo: %d, %v", at, inode, err)
	}
	if inode, err := listener(unix.IPPROTO_TCP, at, ""); err != nil || inode != 0 {
		t.Errorf("%s, which is open on lo alone: %d, %v", at, inode, err)
	}
}

// The kernel can miss a socket while a user of the machine moves others that are in the same chain: from those that listen to those
// that connect, and back.
func TestListenerFindsIt(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	at := l.Addr().(*net.TCPAddr).AddrPort()
	var others []int
	for i := range 400 {
		port := int(at.Port()) ^ (i%3+1)<<14 // the same chain on a machine with up to 32 GB of memory. On a larger one this shows nothing
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		if err := errors.Join(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1),
			unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}), unix.Listen(fd, 1)); err == nil { // else the port is taken, or root's
			others = append(others, fd)
		}
	}
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	var movers sync.WaitGroup
	defer movers.Wait()
	defer stop()
	for m := range 4 {
		movers.Go(func() {
			for i := m; ctx.Err() == nil && len(others) > 0; i += 4 {
				fd := others[i%len(others)]
				unix.Shutdown(fd, unix.SHUT_RDWR)
				unix.Connect(fd, &unix.SockaddrInet4{Port: 1, Addr: [4]byte{127, byte(i), byte(i >> 8), 2}})
				unix.RawSyscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&unix.RawSockaddr{Family: unix.AF_UNSPEC})), unix.SizeofSockaddrInet4)
				unix.Listen(fd, 1)
			}
		})
	}
	asked := 0
	for ; ctx.Err() == nil; asked++ {
		if inode, err := listener(unix.IPPROTO_TCP, at, ""); err != nil || inode == 0 {
			t.Fatalf("not found, after %d times that it was: %v", asked, err)
		}
	}
	t.Logf("asked %d times, while %d sockets were moved", asked, len(others))
}

func TestTCP(t *testing.T) {
	for address, want := range map[string]string{
		"127.0.0.1:9138":      "127.0.0.1:9138  true",
		"[::]:9138":           "[::]:9138  true",
		"[fe80::1]:9138%eth0": "[fe80::1]:9138 eth0 true",
		"/run/metrics.sock":   "invalid AddrPort  false",
		"vsock::9138":         "invalid AddrPort  false",
	} {
		at, zone, ok := tcp(address)
		if got := fmt.Sprint(at, " ", zone, " ", ok); got != want {
			t.Errorf("%s: %q", address, got)
		}
	}
}

func TestChangedSince(t *testing.T) {
	p := filepath.Join(t.TempDir(), "override.conf")
	before := time.Now().Add(-time.Second)
	if err := os.WriteFile(p, []byte("[Socket]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	long := before.Add(-time.Hour)
	if err := os.Chtimes(p, long, long); err != nil { // as a copy that keeps the time does
		t.Fatal(err)
	}
	for _, c := range []struct {
		since time.Time
		files []string
		want  bool
	}{
		{before, []string{p}, true},
		{time.Now().Add(time.Second), []string{p}, false},
		{time.Now().Add(time.Second), []string{p, p + ".gone"}, true},
		{before, []string{"/usr/lib/systemd/system/upkeep-metrics.socket", "/lib/systemd/system/upkeep-metrics.socket"}, false},
		{before, nil, false},
	} {
		if got := changedSince(c.since, c.files); got != c.want {
			t.Errorf("%v: %t", c, got)
		}
	}
}
