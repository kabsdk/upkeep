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
	"slices"
	"strings"
	"syscall"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/version"
)

// Daemon runs the agent until ctx ends. A command that runs then carries on, and the next Daemon finds it again.
func Daemon(ctx context.Context, log *slog.Logger) error {
	if os.Geteuid() != 0 {
		return errors.New("the agent runs as root only")
	}
	syscall.Umask(0o077)
	r := agentconfig.CheckFile(agentconfig.DefaultPath, agentconfig.Machine)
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
	files := []file{{agentconfig.DefaultPath, r.Sum}}
	if b, err := os.ReadFile(serviceFile); err == nil {
		f := file{serviceFile, sha256.Sum256(b)}
		old, err := runner.OldService(ctx)
		if err != nil {
			log.Warn("can't tell whether systemd has read the agent's service file since it changed", "error", err)
		}
		if old || err != nil {
			f.sum = [sha256.Size]byte{} // the agent may run with one that isn't there any more
		}
		files = append(files, f)
	}
	ctx, stop := context.WithCancel(ctx)
	h := new(hub)
	e, err := jobs.Open(ctx, r.Config, runner.New(agentconfig.RunsDir, helper), log, h, noServer{r.Config})
	if err != nil {
		stop()
		return err
	}
	defer e.Close()
	defer stop()
	l, err := listen(agentconfig.Socket)
	if err != nil {
		return fmt.Errorf("the local socket: %w", err)
	}
	defer l.Close()
	log.Info("the agent is ready", "agent", r.Config.AgentName, "version", version.Version)
	if err := ready(os.Getenv); err != nil {
		return err
	}
	s := &server{engine: e, hub: h, log: log, changed: changes(files, program, helper)}
	err = s.serve(ctx, l)
	log.Info("the agent stops")
	return err
}

// noServer stands in for the connection to the Upkeep server, which this version of the agent hasn't got. Nothing that
// needs the lease of a group starts with it.
type noServer struct{ *agentconfig.Config }

func (noServer) Send(lease.Message) {}

func (n noServer) Down() string {
	return fmt.Sprintf("this version of the agent can't take the lease of group %s yet", n.Group.Name)
}

// serviceFile is the agent's unit, where the one who installs it writes it.
const serviceFile = "/etc/systemd/system/upkeep-agent.service"

// file is one that the agent started with, as it was then.
type file struct {
	path string
	sum  [sha256.Size]byte
}

// changes looks which files and whether the program are no longer what the agent started with, and says what to do.
func changes(files []file, program os.FileInfo, path string) func() string {
	return func() string {
		var all []string
		for _, f := range files {
			if b, err := os.ReadFile(f.path); err != nil || sha256.Sum256(b) != f.sum {
				all = append(all, f.path)
			}
		}
		if fi, err := os.Stat(path); err != nil || !os.SameFile(fi, program) {
			all = append(all, path)
		}
		if len(all) == 0 {
			return ""
		}
		reload := ""
		if slices.Contains(all, serviceFile) {
			reload = "sudo systemctl daemon-reload && "
		}
		return strings.Join(all, " and ") + " changed, and the agent doesn't use that yet. To use it: " + reload +
			"sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent"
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
