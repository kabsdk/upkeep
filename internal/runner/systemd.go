package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// systemd is what the runner asks of systemd: the machine's own (bus), or a test's.
type systemd interface {
	// start starts a unit.
	start(ctx context.Context, u unit) error
	// stop stops a unit, and is fine with one that is gone.
	stop(ctx context.Context, name string) error
	// ended says whether the unit is gone or has ended, with its exit file written.
	ended(ctx context.Context, name string) (bool, error)
	// reboot reboots the machine, in order. Asked again while it goes down, it says the same.
	reboot(ctx context.Context) error
}

// unit is a command as systemd gets it.
type unit struct {
	name        string
	description string
	helper      string   // the upkeep-agent program
	base        string   // the start of the command's file names
	env         []string // NAME=value
	timeout     time.Duration
}

const (
	slice       = "upkeep.slice"
	agentUnit   = "upkeep-agent.service"
	stopTimeout = 30 * time.Second // from SIGTERM to SIGKILL
	callTimeout = 25 * time.Second // for one answer from systemd

	// The system bus's own address, and not what the environment says it is.
	busAddress = "unix:path=/run/dbus/system_bus_socket"
	dest       = "org.freedesktop.systemd1"
	managerAPI = "org.freedesktop.systemd1.Manager."
	unitAPI    = "org.freedesktop.systemd1.Unit"
	noSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
	unitExists = "org.freedesktop.systemd1.UnitExists"

	loginDest = "org.freedesktop.login1"
	loginAPI  = "org.freedesktop.login1.Manager."
)

var (
	errNotSent  = errors.New("can't reach systemd over the D-Bus system bus") // it did nothing
	errNoAnswer = errors.New("systemd didn't answer")                         // it may have done what it was asked, or not
	errExists   = errors.New("there is a unit of this name already, maybe of a run that the agent has forgotten")
)

// property, aux and execLine are D-Bus structures of StartTransientUnit: (sv), (sa(sv)) and (sasb).
type property struct {
	Name  string
	Value dbus.Variant
}

type aux struct {
	Name       string
	Properties []property
}

// exitStatus is (aiai): exit codes and signals.
type exitStatus struct{ Codes, Signals []int32 }

type execLine struct {
	Path          string
	Argv          []string
	IgnoreFailure bool
}

// exec is a line of the unit that runs upkeep-agent unit. None of its parts has a character that systemd, or the file
// it writes the unit to, reads as anything but itself: start has checked that.
func (u unit) exec(what string) []execLine {
	return []execLine{{Path: u.helper, Argv: []string{u.helper, "unit", what, u.base}}}
}

func (u unit) properties() []property {
	p := func(name string, v any) property { return property{name, dbus.MakeVariant(v)} }
	return []property{
		p("Description", u.description),
		p("Slice", slice),
		// Units stop in the opposite order: when the machine shuts down, the agent goes first. Else it would see its command
		// end, and begin to put things back on a machine that is going down.
		p("Before", []string{agentUnit}),
		p("ExecStart", u.exec("run")),
		p("ExecStop", u.exec("stopping")),
		p("ExecStopPost", u.exec("ended")),
		p("SuccessExitStatus", exitStatus{Codes: goodCodes, Signals: []int32{}}),
		p("Environment", u.env),
		p("StandardInput", "null"),
		// Only for what upkeep-agent unit itself has to say: the command's output goes to its file.
		p("StandardOutput", "journal"),
		p("StandardError", "journal"),
		p("SyslogIdentifier", "upkeep-agent"),
		p("RuntimeMaxUSec", uint64(u.timeout.Microseconds())),
		p("TimeoutStopUSec", uint64(stopTimeout.Microseconds())),
		// Services ignore SIGPIPE unless told otherwise, and so would every program in a script's pipe.
		p("IgnoreSIGPIPE", false),
		// A command that failed isn't a failed unit for an admin to clean up: the exit file says how it ended.
		p("CollectMode", "inactive-or-failed"),
	}
}

// bus is the machine's systemd, reached over the D-Bus system bus. A connection that broke, as when the bus restarts, is
// made again for the next call.
type bus struct {
	mu   sync.Mutex
	conn *dbus.Conn
}

func (b *bus) connect(ctx context.Context) (*dbus.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil && b.conn.Connected() {
		return b.conn, nil
	}
	// The connection lives as long as its context, so ctx may only end it while it is being made.
	life, end := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, end)
	conn, err := dbus.Connect(busAddress, dbus.WithContext(life))
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		end()
		return nil, fmt.Errorf("%w: %v", errNotSent, err)
	}
	b.conn = conn
	return conn, nil
}

func (b *bus) start(ctx context.Context, u unit) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return err
	}
	// "fail": a unit of this name that already exists is an error, as is a machine that is shutting down.
	var job dbus.ObjectPath
	err = manager(conn).CallWithContext(ctx, managerAPI+"StartTransientUnit", 0, u.name, "fail", u.properties(), []aux{}).Store(&job)
	if isError(err, unitExists) {
		return errExists
	}
	return sorted(err)
}

// sorted tells systemd's own errors from those that say that it couldn't be asked, or that no answer came.
func sorted(err error) error {
	var answer dbus.Error
	switch {
	case err == nil:
		return nil
	case isError(err, busError+"ServiceUnknown") || isError(err, busError+"NameHasNoOwner"):
		return fmt.Errorf("%w: %v", errNotSent, err)
	case !errors.As(err, &answer) || slices.Contains(noReply, answer.Name):
		return fmt.Errorf("%w: %v", errNoAnswer, err)
	default:
		return err
	}
}

func (b *bus) stop(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return err
	}
	err = manager(conn).CallWithContext(ctx, managerAPI+"StopUnit", 0, name, "replace").Err
	if isError(err, noSuchUnit) {
		return nil
	}
	return sorted(err)
}

func (b *bus) ended(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return false, err
	}
	path, err := unitPath(ctx, conn, name)
	if isError(err, noSuchUnit) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// The job first. A unit is inactive before its start job has run, too, but if there was no job left, and it is
	// inactive after that, it has ended.
	var job struct {
		ID   uint32
		Path dbus.ObjectPath
	}
	if err := get(ctx, conn, path, "Job", &job); err != nil {
		return false, err
	}
	var state string
	if err := get(ctx, conn, path, "ActiveState", &state); err != nil {
		return false, err
	}
	return job.ID == 0 && (state == "inactive" || state == "failed"), nil
}

// reboot asks logind, as systemctl reboot does: it gives programs that want to know of a shutdown, such as a kubelet, a
// moment first. Without logind it asks systemd itself.
func (b *bus) reboot(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return err
	}
	login := conn.Object(loginDest, "/org/freedesktop/login1")
	var locks []inhibitor
	err = login.CallWithContext(ctx, loginAPI+"ListInhibitors", 0).Store(&locks)
	if errors.Is(sorted(err), errNoAnswer) {
		return fmt.Errorf("%w: %v", errNotSent, err) // not the question that counts
	}
	if err == nil {
		if why := blocks(locks); why != "" {
			return errors.New(why)
		}
		err = login.CallWithContext(ctx, loginAPI+"Reboot", 0, false).Err
		if err == nil || isError(err, loginDest+".OperationInProgress") {
			return nil
		}
		refused := isError(err, busError+"AccessDenied") || isError(err, loginDest+".BlockedByInhibitorLock")
		if refused || errors.Is(sorted(err), errNoAnswer) {
			return sorted(err)
		}
	}
	return sorted(manager(conn).CallWithContext(ctx, managerAPI+"StartUnit", 0, "reboot.target", "replace-irreversibly").Err)
}

// inhibitor is a lock of a program that doesn't want the machine to go down now: (ssssuu).
type inhibitor struct {
	What, Who, Why, Mode string
	UID, PID             uint32
}

// blocks says which of root's programs keeps the machine from shutting down, or nothing if none does. rpm and apt do while
// they install something. systemd lets root reboot all the same before version 257. The lock of another user doesn't count,
// or anybody on the machine could keep it from rebooting.
func blocks(locks []inhibitor) string {
	for _, l := range locks {
		if l.UID == 0 && l.Mode == "block" && slices.Contains(strings.Split(l.What, ":"), "shutdown") {
			return fmt.Sprintf("%s (process %d) keeps the machine from shutting down: %s. See systemd-inhibit --list", l.Who, l.PID, l.Why)
		}
	}
	return ""
}

// OldService says whether systemd has read an older file of the agent's service than the one on the disk. An agent that it
// starts runs with the older one then.
func OldService(ctx context.Context) (old bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := new(bus).connect(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	path, err := unitPath(ctx, conn, agentUnit)
	if isError(err, noSuchUnit) { // somebody started the agent by hand
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = get(ctx, conn, path, "NeedDaemonReload", &old)
	return old, err
}

func unitPath(ctx context.Context, conn *dbus.Conn, name string) (path dbus.ObjectPath, err error) {
	err = manager(conn).CallWithContext(ctx, managerAPI+"GetUnit", 0, name).Store(&path)
	return path, err
}

func manager(conn *dbus.Conn) dbus.BusObject { return conn.Object(dest, "/org/freedesktop/systemd1") }

func get(ctx context.Context, conn *dbus.Conn, path dbus.ObjectPath, name string, to any) error {
	var v dbus.Variant
	err := conn.Object(dest, path).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		unitAPI, name).Store(&v)
	if err != nil {
		return err
	}
	return v.Store(to)
}

// noReply is what the bus says when it passed a question on and no answer will come.
const busError = "org.freedesktop.DBus.Error."

var noReply = []string{busError + "NoReply", busError + "Timeout", busError + "TimedOut", busError + "Disconnected"}

func isError(err error, name string) bool {
	var e dbus.Error
	return errors.As(err, &e) && e.Name == name
}
