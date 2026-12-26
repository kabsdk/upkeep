package scrape

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// Listening is where a socket of systemd's takes connections, and from whom.
type Listening struct {
	On   []string // its addresses, or none while it is off
	From []string // the only addresses that systemd is told to let in, or nil if that is all
	// Changed: somebody has changed the unit since the port was opened, or the port is not open where it says. systemd 257 also
	// leaves IPAddressAllow= as it was then.
	Changed bool
	Shut    bool     // it is enabled or was started, and could not open its port: another program may have it
	Failing bool     // its service cannot start, so nobody answers
	sockets []string // what the machine listens with at each of On that is TCP, as in /proc/PID/fd
}

// String is for a line that starts with what it is of, such as "metrics".
func (l Listening) String() string {
	on := "on " + strings.Join(l.On, " and ")
	switch {
	case len(l.On) == 0:
		return "off"
	case !slices.ContainsFunc(l.On, beyond):
		return on + ", for this machine only"
	case l.From == nil:
		return on + ", for every address that a firewall lets through"
	case len(l.From) == 0:
		return on + "; systemd is told to let nobody in"
	}
	// Told: where the kernel cannot do it, systemd goes on without a word.
	return on + "; systemd is told to let in only " + strings.Join(l.From, ", ") + " (a firewall is what counts)"
}

// beyond says whether other machines may reach an address that a socket listens on.
func beyond(address string) bool {
	if strings.HasPrefix(address, "/") || strings.HasPrefix(address, "@") { // a local socket
		return false
	}
	ip, err := netip.ParseAddrPort(address)
	return err != nil || !ip.Addr().IsLoopback()
}

const (
	systemdBus   = "unix:path=/run/dbus/system_bus_socket"
	systemd      = "org.freedesktop.systemd1"
	askedSystemd = 5 * time.Second
)

// prefix is (iayu): the family, the address and its length, as systemd has IPAddressAllow= and IPAddressDeny=.
type prefix struct {
	Family int32
	IP     []byte
	Bits   uint32
}

// service is the unit that the socket starts.
func (s Source) service() string { return strings.TrimSuffix(s.Socket, ".socket") + ".service" }

// asking is a question to systemd about its units. After the first error it asks no more.
type asking struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   *dbus.Conn
	err    error
}

func askSystemd(ctx context.Context) (*asking, error) {
	ctx, cancel := context.WithTimeout(ctx, askedSystemd)
	conn, err := dbus.Connect(systemdBus, dbus.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("cannot ask systemd: %w", err)
	}
	return &asking{ctx: ctx, cancel: cancel, conn: conn}, nil
}

func (a *asking) close() {
	a.conn.Close()
	a.cancel()
}

func (a *asking) get(unit, of, name string, to any) {
	if a.err != nil {
		return
	}
	var at dbus.ObjectPath
	if a.err = a.conn.Object(systemd, "/org/freedesktop/systemd1").CallWithContext(a.ctx, systemd+".Manager.LoadUnit", 0, unit).Store(&at); a.err != nil {
		return
	}
	var v dbus.Variant
	if a.err = a.conn.Object(systemd, at).CallWithContext(a.ctx, "org.freedesktop.DBus.Properties.Get", 0, systemd+"."+of, name).Store(&v); a.err == nil {
		a.err = v.Store(to)
	}
}

// Has says whether systemd starts a service, whose user is not root, with this capability, such as unix.CAP_NET_BIND_SERVICE.
func Has(ctx context.Context, service string, capability int) (bool, error) {
	a, err := askSystemd(ctx)
	if err != nil {
		return false, err
	}
	defer a.close()
	var loaded string
	var ambient, most uint64
	a.get(service, "Unit", "LoadState", &loaded)
	a.get(service, "Service", "AmbientCapabilities", &ambient)
	a.get(service, "Service", "CapabilityBoundingSet", &most)
	if a.err == nil && loaded != "loaded" {
		return false, fmt.Errorf("%s is %s", service, loaded)
	}
	return ambient&most&(1<<capability) != 0, a.err
}

// Active says whether a unit runs.
func Active(ctx context.Context, unit string) (bool, error) {
	a, err := askSystemd(ctx)
	if err != nil {
		return false, err
	}
	defer a.close()
	var state string
	a.get(unit, "Unit", "ActiveState", &state)
	return slices.Contains([]string{"active", "activating", "reloading"}, state), a.err
}

// Where asks systemd about the units of a Source.
func (s Source) Where(ctx context.Context) (Listening, error) {
	a, err := askSystemd(ctx)
	if err != nil {
		return Listening{}, err
	}
	defer a.close()
	var state string
	a.get(s.Socket, "Unit", "ActiveState", &state)
	if a.err != nil || state != "active" {
		return Listening{Shut: state == "failed"}, a.err
	}
	var on []struct{ Kind, Address string }
	var allow, deny []prefix
	var since uint64
	var file, device, does, result string
	var dropIns []string
	var again uint32
	a.get(s.Socket, "Socket", "Listen", &on)
	a.get(s.Socket, "Socket", "BindToDevice", &device)
	a.get(s.Socket, "Socket", "IPAddressAllow", &allow)
	a.get(s.Socket, "Socket", "IPAddressDeny", &deny)
	a.get(s.Socket, "Unit", "ActiveEnterTimestamp", &since)
	a.get(s.Socket, "Unit", "FragmentPath", &file)
	a.get(s.Socket, "Unit", "DropInPaths", &dropIns)
	a.get(s.service(), "Unit", "ActiveState", &does)
	a.get(s.service(), "Service", "Result", &result)
	a.get(s.service(), "Service", "NRestarts", &again)
	if a.err != nil {
		return Listening{}, a.err
	}
	// The kernel tells of this program's network. Whoever may not look at systemd's may not ask for Held either.
	ours, oerr := os.Readlink("/proc/self/ns/net")
	if its, err := os.Readlink("/proc/1/ns/net"); oerr == nil && err == nil && ours != its {
		return Listening{}, errors.New("this program runs in another network namespace than systemd")
	}
	l := Listening{From: from(allow, deny), Failing: does == "activating" && (result != "success" || again > 0),
		Changed: changedSince(time.UnixMicro(int64(since)), append(dropIns, file))}
	for _, a := range on {
		l.On = append(l.On, a.Address)
		at, zone, ok := tcp(a.Address)
		if !ok {
			continue
		}
		inode, err := listener(unix.IPPROTO_TCP, at, cmp.Or(zone, device))
		if err != nil {
			return Listening{}, fmt.Errorf("cannot ask the kernel who listens at %s: %w", a.Address, err)
		}
		l.Changed = l.Changed || inode == 0
		l.sockets = append(l.sockets, fmt.Sprintf("socket:[%d]", inode))
	}
	return l, nil
}

// tcp is an address as systemd writes it, such as [fe80::1]:9138%eth0. Others, such as a local socket's, are not ok.
func tcp(address string) (at netip.AddrPort, zone string, ok bool) {
	address, zone, _ = strings.Cut(address, "%")
	at, err := netip.ParseAddrPort(address)
	return at, zone, err == nil
}

// Held says whether systemd itself has each port that the socket's unit says, or has none to have. When it reads a unit with
// another address, it closes the old one, and only a service that runs still has it. Only root may look.
func (s Source) Held(ctx context.Context) (bool, error) {
	l, err := s.Where(ctx)
	if err != nil || len(l.On) == 0 {
		return true, err
	}
	const fds = "/proc/1/fd"
	files, err := os.ReadDir(fds)
	if err != nil {
		return true, err
	}
	var has []string
	for _, f := range files {
		to, err := os.Readlink(filepath.Join(fds, f.Name()))
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // it may have closed it meanwhile
			return true, err
		}
		has = append(has, to)
	}
	return !slices.ContainsFunc(l.sockets, func(s string) bool { return !slices.Contains(has, s) }), nil
}

// Port is the command metrics-port, which a package asks after an upgrade: 0 for Held, 1 if not, and 2 if it cannot tell.
func (s Source) Port(ctx context.Context, program string, stderr io.Writer) int {
	held, err := s.Held(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "%s: cannot tell whether %s still has its port, so it was left as it is: %v. If Prometheus gets no metrics: "+
			"sudo systemctl restart %s\n", program, s.Socket, err, s.Socket)
		return 2
	case !held:
		return 1
	}
	return 0
}

// changedSince says whether one of the files was written or taken away after t. It goes by the time that nobody can set. The
// package's own do not count: an upgrade writes them anew, also with the same text.
func changedSince(t time.Time, files []string) bool {
	return slices.ContainsFunc(files, func(p string) bool {
		if strings.HasPrefix(p, "/usr/lib/") || strings.HasPrefix(p, "/lib/") {
			return false
		}
		var st unix.Stat_t
		err := unix.Stat(p, &st)
		return errors.Is(err, fs.ErrNotExist) || err == nil && time.Unix(st.Ctim.Unix()).After(t)
	})
}

// Say is Where in words, and what to do about it.
func (s Source) Say(ctx context.Context) string { return s.words(s.Where(ctx)) }

func (s Source) words(l Listening, err error) string {
	switch {
	case err != nil:
		return "unknown: " + err.Error()
	case l.Shut:
		return "off, as " + s.Socket + " failed: another program may have its port, and answer Prometheus there. See systemctl status " + s.Socket
	case len(l.On) == 0:
		return "off; for Prometheus to get them: sudo systemctl enable --now " + s.Socket
	case l.Changed:
		return "maybe not where " + s.Socket + " says, as that changed since the port was opened: sudo systemctl daemon-reload && " +
			"sudo systemctl restart " + s.Socket
	case l.Failing:
		return l.String() + ", but nothing answers there: " + s.service() + " cannot start. See journalctl -u " + s.service()
	}
	return l.String()
}

// Report is check-config's line about it, with a warning when nobody can answer.
func (s Source) Report(ctx context.Context, stdout, stderr io.Writer) {
	fmt.Fprintf(stdout, "  metrics %s\n", s.Say(ctx))
	_, err := user.Lookup(s.User)
	if _, gerr := user.LookupGroup(s.User); err != nil || gerr != nil {
		fmt.Fprintf(stderr, "warning: there is no user or no group %s, which %s runs as: make them, a system user and group with no shell and no home\n",
			s.User, s.service())
	}
}

// from is who gets in: with everybody denied, in both families, the ones that are allowed, and else nil for everybody. An
// address that is allowed gets in although it is denied.
func from(allow, deny []prefix) []string {
	all := map[int]bool{}
	for _, p := range deny {
		if p.Bits == 0 {
			all[len(p.IP)] = true
		}
	}
	if !all[net.IPv4len] || !all[net.IPv6len] {
		return nil
	}
	in := []string{}
	for _, p := range allow {
		ip, ok := netip.AddrFromSlice(p.IP)
		switch {
		case !ok:
		case p.Bits == 0:
			return nil
		case int(p.Bits) == ip.BitLen():
			in = append(in, ip.String())
		default:
			in = append(in, netip.PrefixFrom(ip, int(p.Bits)).String())
		}
	}
	slices.Sort(in) // systemd has them in any order
	return in
}
