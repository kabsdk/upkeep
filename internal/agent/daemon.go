// Package agent is upkeep-agent as a service: it runs the jobs of its config, and root on the machine asks for them on a
// local socket (decision 26).
package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"syscall"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/version"
)

// Daemon runs the agent until ctx ends. A command that runs then carries on, and the next Daemon finds it again.
func Daemon(ctx context.Context, log *slog.Logger) error {
	if os.Geteuid() != 0 {
		return errors.New("the agent runs as root only")
	}
	syscall.Umask(0o077)
	r := agentconfig.LoadFile(agentconfig.DefaultPath, agentconfig.Machine)
	if !r.OK() {
		for _, p := range r.Problems {
			log.Error(agentconfig.DefaultPath + ": " + p.String())
		}
		return fmt.Errorf("%s can't be used. Once it is repaired, the agent starts by itself", agentconfig.DefaultPath)
	}
	for _, w := range r.Warnings {
		log.Warn(agentconfig.DefaultPath + ": " + w.String())
	}
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	program, err := os.Stat("/proc/self/exe") // the program that runs, also when there is another at its path by now
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	h := new(hub)
	e, err := jobs.Open(ctx, r.Config, runner.New(agentconfig.RunsDir, helper), log, h)
	if err != nil {
		stop()
		return err
	}
	defer e.Close()
	defer stop()
	l, err := listen(r.Config.LocalSocket)
	if err != nil {
		return fmt.Errorf("local_socket: %w", err)
	}
	defer l.Close()
	log.Info("the agent is ready", "agent", r.Config.AgentName, "version", version.Version)
	if err := ready(os.Getenv); err != nil {
		return err
	}
	s := &server{engine: e, hub: h, log: log, changed: changes(agentconfig.DefaultPath, r.Sum, program, helper)}
	err = s.serve(ctx, l)
	log.Info("the agent stops")
	return err
}

// changes looks whether the config and the program are still what the agent started with.
func changes(config string, sum [sha256.Size]byte, program os.FileInfo, path string) func() []string {
	return func() []string {
		var all []string
		if b, err := os.ReadFile(config); err != nil || sha256.Sum256(b) != sum {
			all = append(all, config)
		}
		if fi, err := os.Stat(path); err != nil || !os.SameFile(fi, program) {
			all = append(all, path)
		}
		return all
	}
}

// ready tells systemd that the service has started.
func ready(getenv func(string) string) error {
	path := getenv("NOTIFY_SOCKET")
	if path == "" { // systemd didn't start it
		return nil
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte("READY=1"))
	return err
}
