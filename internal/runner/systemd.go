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
	// start starts a unit. errNotSent means that systemd wasn't there to ask, and errNoAnswer that it was asked and may
	// or may not have started the unit.
	start(ctx context.Context, u unit) error
	// stop stops a unit, and is fine with one that is gone.
	stop(ctx context.Context, name string) error
	// ended says whether the unit is gone or has ended, with its exit file written.
	ended(ctx context.Context, name string) (bool, error)
}

// unit is a command as systemd gets it.
type unit struct {
	name        string
	description string
	argv        []string // the command
	env         []string // NAME=value
	output      string   // the file stdout and stderr are appended to
	atEnd       []string // the command that is run when the last process is gone
	timeout     time.Duration
}

const (
	slice       = "upkeep.slice"
	stopTimeout = 30 * time.Second // from SIGTERM to SIGKILL
	callTimeout = 25 * time.Second // for one answer from systemd

	// The system bus's own address, and not what the environment says it is.
	busAddress = "unix:path=/run/dbus/system_bus_socket"
	dest       = "org.freedesktop.systemd1"
	managerAPI = "org.freedesktop.systemd1.Manager."
	unitAPI    = "org.freedesktop.systemd1.Unit"
	noSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
	unitExists = "org.freedesktop.systemd1.UnitExists"
)

var (
	errNotSent  = errors.New("can't reach systemd over the D-Bus system bus")
	errNoAnswer = errors.New("systemd didn't answer")
	errExists   = errors.New("there is a unit of this name already")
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

type execLine struct {
	Path          string
	Argv          []string
	IgnoreFailure bool
}

// exec is a command line that reaches the program as it is. systemd puts environment variables in place of $NAME, and
// makes $$ into $, so every $ is doubled.
//
// ExecStartEx has a flag for this, no-env-expand, and can't be used: systemd 252 writes the unit's file with that name,
// doesn't know it when it reads the file again, and so forgets the command and the one at its end at the next
// daemon-reload. Every package update that brings a unit file does one.
func exec(argv []string) []execLine {
	args := make([]string, len(argv))
	for i, a := range argv {
		args[i] = strings.ReplaceAll(a, "$", "$$")
	}
	return []execLine{{Path: argv[0], Argv: args}}
}

func (u unit) properties() []property {
	p := func(name string, v any) property { return property{name, dbus.MakeVariant(v)} }
	return []property{
		p("Description", u.description),
		p("Slice", slice),
		p("Type", "exec"),
		p("ExecStart", exec(u.argv)),
		p("ExecStopPost", exec(u.atEnd)),
		p("Environment", u.env),
		p("StandardInput", "null"),
		p("StandardOutputFileToAppend", u.output),
		p("StandardErrorFileToAppend", u.output),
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
	var answer dbus.Error
	switch {
	case err == nil:
		return nil
	case isError(err, unitExists):
		return errExists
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
	return err
}

func (b *bus) ended(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return false, err
	}
	var path dbus.ObjectPath
	err = manager(conn).CallWithContext(ctx, managerAPI+"GetUnit", 0, name).Store(&path)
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
