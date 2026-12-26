package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/godbus/dbus/v5"
)

func (b *bus) reboot(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return err
	}
	return reboot(busPower{ctx, conn})
}

func (b *bus) goingDown(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := b.connect(ctx)
	if err != nil {
		return false, err
	}
	return goingDown(busPower{ctx, conn})
}

// goingDown asks logind, which waits for "delay" locks first, such as a kubelet's. That can take minutes, and until then
// systemd knows nothing of it. After that, or without a logind, systemd knows. Only when both say no does the machine stay up.
func goingDown(p power) (bool, error) {
	has, err := p.hasLogin()
	if err != nil {
		return false, err
	}
	if has {
		if down, err := p.preparing(); err != nil {
			return false, fmt.Errorf("systemd-logind did not answer: %w. To restart it: sudo systemctl restart systemd-logind. If it cannot run on this machine: sudo systemctl mask --now systemd-logind", err)
		} else if down {
			return true, nil
		}
	}
	return p.stopping()
}

// power is what can reboot the machine: logind and systemd itself (busPower), or a test's.
type power interface {
	// inhibited says what the "block" locks of all users keep the machine from doing, such as "shutdown:sleep".
	inhibited() (string, error)
	inhibitors() ([]inhibitor, error)
	// hasLogin says whether the machine has a logind, also if that does not run now. It comes first: a dbus-broker that has
	// lost its journal never answers a question to a missing one.
	hasLogin() (bool, error)
	// preparing says whether logind is about to have the machine shut down, and stopping whether systemd does so.
	preparing() (bool, error)
	stopping() (bool, error)
	// reboot asks logind, and target systemd itself.
	reboot() error
	target() error
}

// inhibitor is a lock of a program that does not want the machine to go down now: (ssssuu).
type inhibitor struct {
	What, Who, Why, Mode string
	UID, PID             uint32
}

// reboot asks logind, as systemctl reboot does: it gives programs that want to know of a shutdown, such as a kubelet, a
// moment first. Without logind it asks systemd itself.
func reboot(p power) error {
	has, err := p.hasLogin()
	switch {
	case err != nil:
		return fmt.Errorf("%w: %v", errNotSent, err) // not the question that counts
	case !has:
		return refused(p.target())
	}
	_, why, err := held(p)
	switch {
	case why != "":
		return errors.New(why)
	case err != nil: // a logind that has failed, as in the middle of an update of systemd, cannot say that rpm holds a lock
		return fmt.Errorf("%w: systemd-logind: %v", errNotSent, err)
	}
	err = p.reboot()
	switch {
	case err == nil || isError(err, loginDest+".OperationInProgress"):
		return nil
	case errors.Is(sorted(err), errNoAnswer):
		return sorted(err)
	case isError(err, busError+"AccessDenied") || isError(err, loginDest+".BlockedByInhibitorLock"):
		others, why, _ := held(p)
		if why != "" {
			return errors.New(why)
		}
		if !others {
			return refused(err)
		}
	}
	return refused(p.target())
}

// held says whether somebody's lock keeps the machine from shutting down, and why, if it is a lock of root's. rpm and apt
// hold one while they install something. Before version 257 systemd lets root reboot all the same. From then on it refuses,
// also for the lock of another user, or anybody at the machine's console could keep it from rebooting.
//
// The list of all locks is only read if there is such a lock: anybody may take so many of the other mode, "delay", and with
// such long texts, that the list is too large to read.
func held(p power) (held bool, why string, err error) {
	what, err := p.inhibited()
	if err != nil || !shutdown(what) {
		return false, "", err
	}
	locks, err := p.inhibitors()
	if err != nil {
		return true, "a program keeps the machine from shutting down, and the agent cannot find out which: " + err.Error(), nil
	}
	for _, l := range locks {
		if l.UID == 0 && l.Mode == "block" && shutdown(l.What) {
			return true, fmt.Sprintf("%s (process %d) keeps the machine from shutting down: %s. See systemd-inhibit --list", l.Who, l.PID, l.Why), nil
		}
	}
	return true, "", nil
}

func shutdown(what string) bool { return slices.Contains(strings.Split(what, ":"), "shutdown") }

// refused is sorted, and names who refused: systemd's own words, such as "Permission denied", do not.
func refused(err error) error {
	err = sorted(err)
	if err == nil || errors.Is(err, errNotSent) || errors.Is(err, errNoAnswer) {
		return err
	}
	return fmt.Errorf("systemd refused the reboot: %w", err)
}

const (
	loginDest = "org.freedesktop.login1"
	loginAPI  = "org.freedesktop.login1.Manager"
)

type busPower struct {
	ctx  context.Context
	conn *dbus.Conn
}

func (b busPower) login() dbus.BusObject { return b.conn.Object(loginDest, "/org/freedesktop/login1") }

func (b busPower) inhibited() (what string, err error) {
	err = propertyOf(b.ctx, b.login(), loginAPI, "BlockInhibited", &what)
	return what, err
}

func (b busPower) inhibitors() (all []inhibitor, err error) {
	err = b.login().CallWithContext(b.ctx, loginAPI+".ListInhibitors", 0).Store(&all)
	return all, err
}

func (b busPower) hasLogin() (bool, error) {
	var path dbus.ObjectPath
	if err := manager(b.conn).CallWithContext(b.ctx, managerAPI+"LoadUnit", 0, "systemd-logind.service").Store(&path); err != nil {
		return false, err
	}
	var load, active string
	err := errors.Join(get(b.ctx, b.conn, path, "LoadState", &load), get(b.ctx, b.conn, path, "ActiveState", &active))
	return load != "masked" && load != "not-found" || active == "active", err
}

func (b busPower) preparing() (down bool, err error) {
	err = propertyOf(b.ctx, b.login(), loginAPI, "PreparingForShutdown", &down)
	return down, err
}

func (b busPower) stopping() (bool, error) {
	var state string
	err := propertyOf(b.ctx, manager(b.conn), strings.TrimSuffix(managerAPI, "."), "SystemState", &state)
	return state == "stopping", err
}

func (b busPower) reboot() error {
	return b.login().CallWithContext(b.ctx, loginAPI+".Reboot", 0, false).Err
}

func (b busPower) target() error {
	return manager(b.conn).CallWithContext(b.ctx, managerAPI+"StartUnit", 0, "reboot.target", "replace-irreversibly").Err
}
