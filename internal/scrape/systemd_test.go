package scrape

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// These tests run the units of the metrics, as root on a machine made for them: test/systemd/run.sh runs them in a
// container, with the programs, the units and their users in place. Anywhere else they are skipped.

func needs(t *testing.T, part string) {
	t.Helper()
	if os.Getenv("UPKEEP_SYSTEMD_TEST") != part {
		t.Skip("needs UPKEEP_SYSTEMD_TEST=" + part + ": see test/systemd/run.sh")
	}
}

// must runs a command that has to work.
func must(t *testing.T, argv ...string) string {
	t.Helper()
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(argv, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// one is a program's metrics on this machine: their source, their port, their service and who may read the file.
type one struct {
	Source
	port    string
	service string
	program string
	owner   string // of the directory, and its mode
}

var both = []one{
	{Agent, "9138", "upkeep-metrics.service", "/usr/libexec/upkeep-agent/upkeep-metrics", "root:upkeep-metrics 750"},
	{Server, "9139", "upkeep-server-metrics.service", "/usr/bin/upkeep-server", "upkeep-server:upkeep-server 755"},
}

func (o one) get(t *testing.T) string {
	t.Helper()
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	r, err := c.Get("http://127.0.0.1:" + o.port + "/metrics")
	if err != nil {
		t.Fatalf("%v\n%s", err, must(t, "journalctl", "-u", o.service, "-u", o.Socket, "-n", "20", "--no-pager"))
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("%d %v %s", r.StatusCode, err, b)
	}
	var lines []string
	for l := range strings.Lines(string(b)) {
		if !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "")
}

// write puts a file in place as the program does.
func (o one) write(t *testing.T, text string) {
	t.Helper()
	tmp := o.Path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	must(t, "chown", "--reference="+filepath.Dir(o.Path), tmp)
	if o.User == Server.User { // it is not in the file's group
		must(t, "chmod", "644", tmp)
	}
	if err := os.Rename(tmp, o.Path); err != nil {
		t.Fatal(err)
	}
}

// dropIn adds to a unit, until the test ends, and has systemd read it.
func dropIn(t *testing.T, unit, text string) {
	t.Helper()
	dir := "/etc/systemd/system/" + unit + ".d"
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(dir+"/test.conf", []byte(text), 0o644)); err != nil {
		t.Fatal(err)
	}
	must(t, "systemctl", "daemon-reload")
	t.Cleanup(func() {
		os.RemoveAll(dir)
		must(t, "systemctl", "daemon-reload")
	})
}

func (o one) says(t *testing.T, want string) {
	t.Helper()
	if got := o.Say(t.Context()); got != want {
		t.Errorf("says %q, want %q", got, want)
	}
}

func TestSystemdAnswers(t *testing.T) {
	needs(t, "metrics")
	for _, o := range both {
		t.Run(o.Program, func(t *testing.T) {
			o.says(t, "off; for Prometheus to get them: sudo systemctl enable --now "+o.Socket)
			// Before the program has ever run, with a directory that somebody else made.
			dir := filepath.Dir(o.Path)
			if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o700)); err != nil {
				t.Fatal(err)
			}
			must(t, "systemctl", "start", o.Socket)
			defer func() { must(t, "systemctl", "stop", o.Socket) }()
			o.says(t, "on 127.0.0.1:"+o.port+", for this machine only")
			down, up := o.Up+" 0\n", o.Up+" 1\n"

			if got := o.get(t); got != down {
				t.Errorf("before it ran: %q", got)
			}
			if got := must(t, "stat", "-c", "%U:%G %a", dir); got != o.owner {
				t.Errorf("the directory is %s, want %s", got, o.owner)
			}
			for _, text := range []string{"a 1\n", "b 2\n"} { // a new file each time
				o.write(t, text)
				if got := o.get(t); got != text+up {
					t.Errorf("got %q", got)
				}
			}
			must(t, "touch", "-d", "2 minutes ago", o.Path)
			if got := o.get(t); got != down {
				t.Errorf("when it has stopped: %q", got)
			}
			o.write(t, "c 3\n")
			if got := must(t, "ps", "-o", "user:32=", "-p", must(t, "systemctl", "show", "-p", "MainPID", "--value", o.service)); got != o.User {
				t.Errorf("runs as %s", got)
			}
			// The kernel gives root what it has in /proc of a process that has done what alone does.
			if got := must(t, "stat", "-c", "%U", "/proc/"+must(t, "systemctl", "show", "-p", "MainPID", "--value", o.service)+"/status"); got != "root" {
				t.Errorf("it has not refused itself children: its files in /proc are %s's", got)
			}

			// However often the service ends, the port stays: another user could take it.
			for range 30 {
				exec.Command("systemctl", "kill", "-s", "KILL", o.service).Run() // it fails while there is none
				time.Sleep(20 * time.Millisecond)
			}
			if got := o.get(t); got != "c 3\n"+up {
				t.Errorf("after its service was killed: %q", got)
			}
			must(t, "systemctl", "restart", o.Socket)
			if got := o.get(t); got != "c 3\n"+up {
				t.Errorf("after its socket was started again: %q", got)
			}

			// The largest file, and many more clients than there may be who ask for it and do not read it.
			o.write(t, strings.Repeat("d 4\n", maxSize/4))
			o.get(t)
			pid := must(t, "systemctl", "show", "-p", "MainPID", "--value", o.service)
			for range 4 * maxConns {
				c, err := net.Dial("tcp", "127.0.0.1:"+o.port)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				fmt.Fprint(c, "GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n")
			}
			time.Sleep(time.Second)
			if got := o.get(t); !strings.HasSuffix(got, "d 4\n"+up) {
				t.Errorf("with many slow clients: %d bytes", len(got))
			}
			tasks, _ := strconv.Atoi(must(t, "systemctl", "show", "-p", "TasksCurrent", "--value", o.service))
			if t.Logf("%d threads", tasks); tasks == 0 || tasks > 48 {
				t.Errorf("it has %d threads, and the unit lets it have 64", tasks)
			}
			if now := must(t, "systemctl", "show", "-p", "MainPID", "--value", o.service); now != pid {
				t.Errorf("many slow clients ended it:\n%s", must(t, "journalctl", "-u", o.service, "-n", "20", "--no-pager"))
			}

			// An address that the machine does not have yet, and a filter.
			stale := "maybe not where " + o.Socket + " says, as that changed since the port was opened: sudo systemctl daemon-reload && " +
				"sudo systemctl restart " + o.Socket
			held := func(want bool) {
				t.Helper()
				if got, err := o.Held(t.Context()); err != nil || got != want {
					t.Errorf("systemd has the port: %v, %v", got, err)
				}
			}
			held(true)
			dropIn(t, o.Socket, "[Socket]\nListenStream=\nListenStream=192.0.2.77:"+o.port+"\n")
			o.says(t, stale)
			held(false)
			must(t, "systemctl", "restart", o.Socket)
			held(true)
			o.says(t, "on 192.0.2.77:"+o.port+", for every address that a firewall lets through")
			dropIn(t, o.Socket, "[Socket]\nListenStream=\nListenStream=0.0.0.0:"+o.port+"\nIPAddressDeny=any\nIPAddressAllow=192.0.2.9 192.0.2.128/25\n")
			o.says(t, stale)
			must(t, "systemctl", "restart", o.Socket)
			o.says(t, "on 0.0.0.0:"+o.port+"; systemd is told to let in only 192.0.2.128/25, 192.0.2.9 (a firewall is what counts)")

			// Another program has the port.
			must(t, "systemctl", "stop", o.Socket)
			other, err := net.Listen("tcp", "0.0.0.0:"+o.port)
			if err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("systemctl", "start", o.Socket).CombinedOutput(); err == nil {
				t.Errorf("it took a port that another has: %s", out)
			}
			o.says(t, "off, as "+o.Socket+" failed: another program may have its port, and answer Prometheus there. See systemctl status "+o.Socket)
			other.Close()

			// systemd still takes connections for a service that cannot start.
			dropIn(t, o.Socket, "")
			dropIn(t, o.service, "[Service]\nUser=nobody-has-this-name\n")
			must(t, "systemctl", "restart", o.Socket)
			c, err := net.Dial("tcp", "127.0.0.1:"+o.port)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			time.Sleep(500 * time.Millisecond)
			o.says(t, "on 127.0.0.1:"+o.port+", for this machine only, but nothing answers there: "+o.service+" cannot start. See journalctl -u "+o.service)
		})
	}
}

// Whoever breaks into the service gets nowhere. The test's own program takes its place, in the same unit, and tries. It
// also tries without the unit's filter for system calls, where it has to get through: else it would prove nothing.
func TestSystemdBrokenInto(t *testing.T) {
	needs(t, "metrics")
	secret, err := net.Listen("tcp", "127.0.0.1:0") // a service of this machine alone
	if err != nil {
		t.Fatal(err)
	}
	defer secret.Close()
	go func() {
		for {
			c, err := secret.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, "SECRET")
			c.Close()
		}
	}()
	for _, o := range both {
		for _, filtered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, filter %t", o.Program, filtered), func(t *testing.T) {
				unit := "[Service]\nExecStart=\nExecStart=/usr/bin/scrape.test -test.run ^TestInside$\nEnvironment=UPKEEP_SYSTEMD_TEST=inside\n" +
					"BindReadOnlyPaths=/usr/bin/scrape.test\nRestart=no\n"
				if filtered {
					unit += "Environment=UPKEEP_ALONE=yes\nSystemCallFilter=getdents64 capget unlinkat\n" // so that this can look round, which the program cannot
				} else {
					unit += "SystemCallFilter=\n"
					// The port that was turned round never rests. Without a lower limit systemd 252 is so busy with it that it does nothing else.
					dropIn(t, o.Socket, "[Socket]\nTriggerLimitIntervalSec=1min\nTriggerLimitBurst=2\n")
				}
				dropIn(t, o.service, unit)
				must(t, "systemctl", "start", o.Socket)
				defer func() {
					must(t, "systemctl", "stop", o.Socket, o.service)
					must(t, "systemctl", "reset-failed")
				}()
				dial := func() net.Conn {
					c, err := net.Dial("tcp", "127.0.0.1:"+o.port)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { c.Close() })
					return c
				}
				inside := dial()
				inside.SetDeadline(time.Now().Add(time.Minute))
				answers := json.NewDecoder(inside)
				ask := func(what string, to any) {
					t.Helper()
					fmt.Fprintln(inside, what)
					if err := answers.Decode(to); err != nil {
						t.Fatalf("%s: %v\n%s", what, err, must(t, "journalctl", "-u", o.service, "-n", "30", "--no-pager"))
					}
				}
				var f facts
				ask("facts", &f) // it runs, so the directory is there
				o.write(t, "a 1\n")
				ask("facts", &f)
				if f.UID == 0 || f.Caps != "" {
					t.Errorf("user %d, capabilities %s", f.UID, f.Caps)
				}
				if want := []string{o.Path, "/usr/bin/scrape.test", o.program}; !slices.Equal(f.Files, want) || len(f.Wrote) > 0 {
					t.Errorf("it can read %q and write in %q", f.Files, f.Wrote)
				}
				if filtered != (len(f.Sockets) == 0) || filtered != (len(f.Shares) == 0) {
					t.Errorf("with the filter %t it can make sockets, %q, and has %q", filtered, f.Sockets, f.Shares)
				}
				var took, port tried
				dial() // what it takes next, to try to turn it round
				ask("connection "+secret.Addr().String(), &took)
				ask("port "+secret.Addr().String(), &port)
				t.Logf("connection: %q\nport: %q", took.Said, port.Said)
				if got := []bool{took.Reached, port.Reached}; got[0] == filtered || got[1] == filtered {
					t.Errorf("reached a service of the machine by a connection and by the port: %t, with the filter %t", got, filtered)
				}
				if filtered {
					var done string
					ask("flood", &done)
					time.Sleep(time.Second)
					if n := strings.Count(must(t, "journalctl", "-u", o.service, "-o", "cat", "--no-pager"), "floodflood\n"); n == 0 || n > 500 {
						t.Errorf("of 2000 lines %d are in the journal", n)
					}
				} else {
					inside.Close()
					for i := 0; must(t, "systemctl", "show", "-p", "ActiveState", "--value", o.Socket) != "failed"; i++ {
						if i == 100 {
							t.Fatal("systemd does not give up a port that was turned round")
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
			})
		}
	}
}

// facts is what the service has, as somebody inside sees it.
type facts struct {
	UID     int
	Caps    string
	Files   []string // that it can read
	Shares  []string // what it has in common with the rest of the machine, or could fill its journal with
	Wrote   []string
	Sockets []string
}

// tried is what came of turning a socket round, and reaching another address with it.
type tried struct {
	Reached bool
	Said    []string
}

// TestInside is the program that whoever broke into the service runs there.
func TestInside(t *testing.T) {
	needs(t, "inside")
	if os.Getenv("UPKEEP_ALONE") != "" { // as the program does before it answers anybody
		if err := alone(); err != nil {
			t.Fatal(err)
		}
	}
	fd, _, err := syscall.Accept(3)
	if err != nil {
		t.Fatal(err)
	}
	conn := os.NewFile(uintptr(fd), "whoever asks")
	say := json.NewEncoder(conn)
	in := bufio.NewScanner(conn)
	for in.Scan() {
		what, of, _ := strings.Cut(in.Text(), " ")
		var answer any
		switch what {
		case "facts":
			answer = look()
		case "connection":
			c, _, err := syscall.Accept(3)
			if err != nil {
				t.Fatal(err)
			}
			answer = turn(c, of, func() error { return disconnect(c) })
		case "port":
			answer = turn(3, of, func() error { return syscall.Shutdown(3, syscall.SHUT_RDWR) })
		case "flood":
			for range 2000 {
				fmt.Fprintln(os.Stderr, strings.Repeat("flood", 200))
			}
			answer = "done"
		}
		if err := say.Encode(answer); err != nil {
			t.Fatal(err)
		}
	}
}

func look() facts {
	f := facts{UID: os.Getuid(), Shares: []string{}}
	var caps [2]unix.CapUserData
	if err := unix.Capget(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &caps[0]); err != nil || caps != [2]unix.CapUserData{} {
		f.Caps = fmt.Sprintf("%v, %v", caps, err)
	}
	filepath.WalkDir("/", func(p string, d os.DirEntry, err error) error {
		switch {
		case err != nil || p == "/bin": // a link that systemd makes, or the package
		case d.IsDir():
			if g, err := os.Create(filepath.Join(p, "x")); err == nil {
				g.Close()
				os.Remove(g.Name())
				f.Wrote = append(f.Wrote, p)
			}
		default:
			if g, err := os.Open(p); err == nil {
				g.Close()
				f.Files = append(f.Files, p)
			}
		}
		return nil
	})
	name := append([]byte("x"), 0)
	at := uintptr(unsafe.Pointer(&name[0]))
	for way, call := range map[string][4]uintptr{
		"shared memory":           {unix.SYS_SHMGET, 0x55, 4096, unix.IPC_CREAT | 0o666},
		"semaphores":              {unix.SYS_SEMGET, 0x55, 1, unix.IPC_CREAT | 0o666},
		"messages":                {unix.SYS_MSGGET, 0x55, unix.IPC_CREAT | 0o666, 0},
		"a message queue":         {unix.SYS_MQ_OPEN, at, unix.O_CREAT | unix.O_RDWR, 0o666},
		"a file in memory":        {unix.SYS_MEMFD_CREATE, at, 0, 0},
		"a setting of its socket": {unix.SYS_SETSOCKOPT, 3, unix.SOL_SOCKET, unix.SO_LOCK_FILTER},
		"a keyring":               {unix.SYS_KEYCTL, unix.KEYCTL_JOIN_SESSION_KEYRING, at},
		"a key":                   {unix.SYS_ADD_KEY, at, at, 0},
		"a key from the machine":  {unix.SYS_REQUEST_KEY, at, at, at},
		"the machine's addresses": {unix.SYS_IOCTL, 3, unix.SIOCGIFCONF, uintptr(unsafe.Pointer(&make([]byte, 64)[0]))},
		"another program":         {unix.SYS_EXECVE, at, 0, 0},
		"core dumps":              {unix.SYS_PRCTL, unix.PR_SET_DUMPABLE, 1, 0},
	} {
		if _, _, e := unix.Syscall6(call[0], call[1], call[2], call[3], 0, 0, 0); e != unix.EPERM {
			f.Shares = append(f.Shares, fmt.Sprintf("%s: %v", way, e))
		}
	}
	pid, _, e := unix.RawSyscall6(unix.SYS_CLONE, uintptr(unix.SIGCHLD), 0, 0, 0, 0, 0)
	if pid == 0 && e == 0 {
		unix.RawSyscall(unix.SYS_EXIT_GROUP, 0, 0, 0)
	}
	if e != unix.EPERM {
		f.Shares = append(f.Shares, fmt.Sprintf("a child: %v", e))
	}
	for name, family := range map[string]int{"unix": syscall.AF_UNIX, "inet": syscall.AF_INET, "inet6": syscall.AF_INET6,
		"netlink": syscall.AF_NETLINK, "packet": syscall.AF_PACKET, "vsock": 40} {
		for _, kind := range []int{syscall.SOCK_STREAM, syscall.SOCK_DGRAM} {
			if s, err := syscall.Socket(family, kind, 0); err == nil {
				syscall.Close(s)
				f.Sockets = append(f.Sockets, name)
			}
		}
		if s, err := uring(45, int32(family), syscall.SOCK_STREAM, 0, 0); err == nil {
			syscall.Close(s)
			f.Sockets = append(f.Sockets, name+" by io_uring")
		}
	}
	return f
}

// turn frees a socket of systemd's from what it was for, and then tries each way to connect it to an address.
func turn(fd int, address string, free func() error) (r tried) {
	host, port, _ := net.SplitHostPort(address)
	n, _ := strconv.Atoi(port)
	to := &syscall.SockaddrInet4{Port: n, Addr: [4]byte(net.ParseIP(host).To4())}
	raw := append([]byte{syscall.AF_INET, 0, byte(n >> 8), byte(n)}, make([]byte, 12)...)
	copy(raw[4:], to.Addr[:])
	said := func(what string, err error) { r.Said = append(r.Said, fmt.Sprintf("%s: %v", what, err)) }
	syscall.SetNonblock(fd, false)
	wait := syscall.Timeval{Sec: 2}
	syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &wait)
	syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &wait)
	said("free", free())
	for _, way := range []struct {
		name string
		do   func() error
	}{
		{"connect", func() error { return syscall.Connect(fd, to) }},
		{"io_uring", func() error {
			_, err := uring(16, int32(fd), uint64(len(raw)), uint64(uintptr(unsafe.Pointer(&raw[0]))), 0)
			return err
		}},
		{"fast open", func() error { return syscall.Sendto(fd, []byte("x"), 0x20000000, to) }},
	} {
		err := again(way.do)
		said(way.name, err)
		if err != nil {
			continue
		}
		b := make([]byte, 16)
		got := 0
		said("read", again(func() (err error) { got, err = syscall.Read(fd, b); return err }))
		if got > 0 && strings.HasPrefix("SECRET", string(b[:got])) {
			r.Reached = true
			return r
		}
	}
	return r
}

// again tries again what a signal of Go's own interrupted: on a socket with a timeout the kernel does not.
func again(do func() error) error {
	for {
		if err := do(); err != syscall.EINTR {
			return err
		}
	}
}

// disconnect is connect with no family, which frees a connection for another.
func disconnect(fd int) error {
	var none [16]byte
	if _, _, e := syscall.Syscall(syscall.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&none)), 16); e == 0 {
		return nil
	}
	_, err := uring(16, int32(fd), 16, uint64(uintptr(unsafe.Pointer(&none))), 0)
	return err
}

// uring has io_uring do one thing, which no filter for system calls sees.
func uring(op byte, fd int32, off, addr uint64, n uint32) (int, error) {
	var p struct {
		sq, cq, flags, cpu, idle, features, wq uint32
		_                                      [3]uint32
		so, co                                 [10]uint32
	}
	r, _, e := syscall.Syscall(425, 4, uintptr(unsafe.Pointer(&p)), 0)
	if e != 0 {
		return -1, fmt.Errorf("io_uring_setup: %w", e)
	}
	ring := int(r)
	defer syscall.Close(ring)
	var maps [3][]byte
	for i, m := range []struct {
		at   int64
		size uint32
	}{{0, p.so[6] + p.sq*4}, {0x8000000, p.co[5] + p.cq*16}, {0x10000000, p.sq * 64}} {
		var err error
		if maps[i], err = syscall.Mmap(ring, m.at, int(m.size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); err != nil {
			return -1, err
		}
		defer syscall.Munmap(maps[i])
	}
	sq, cq, entry := maps[0], maps[1], maps[2]
	entry[0] = op
	*(*int32)(unsafe.Pointer(&entry[4])) = fd
	*(*uint64)(unsafe.Pointer(&entry[8])) = off
	*(*uint64)(unsafe.Pointer(&entry[16])) = addr
	*(*uint32)(unsafe.Pointer(&entry[24])) = n
	*(*uint32)(unsafe.Pointer(&sq[p.so[6]])) = 0
	*(*uint32)(unsafe.Pointer(&sq[p.so[1]])) = 1
	if _, _, e := syscall.Syscall6(426, uintptr(ring), 1, 1, 1, 0, 0); e != 0 {
		return -1, fmt.Errorf("io_uring_enter: %w", e)
	}
	if res := *(*int32)(unsafe.Pointer(&cq[p.co[5]+8])); res < 0 {
		return -1, syscall.Errno(-res)
	} else {
		return int(res), nil
	}
}
