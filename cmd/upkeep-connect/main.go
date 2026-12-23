// Command upkeep-connect connects the agent to the Upkeep server (decision 32). It runs as a user of its own, not as
// root, and reads no file of Upkeep's: it dials the agent's local socket, and the agent gives it its settings there.
//
//	upkeep-connect daemon    connect the agent, as the upkeep-connect service does
//	upkeep-connect version   print the version
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/connect"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-connect daemon    connect the agent to the Upkeep server; the service upkeep-connect does this
  upkeep-connect version   print the version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "daemon":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		signal.Ignore(syscall.SIGPIPE) // a write to stderr while the journal is stopped
		serve(ctx, link.Socket, again, journal.Logger(stderr, os.Getenv, "upkeep-connect"))
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "upkeep-connect", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "upkeep-connect: unknown command %q\n%s", args[0], usage)
		return 2
	}
}

// again is how long upkeep-connect waits before it tries the agent's socket again.
const again = 2 * time.Second

// serve connects the agent until ctx ends. When the agent isn't there, as while it starts, or ends the connection, as
// when it restarts, upkeep-connect tries again after a moment. It says once why it can't reach the agent, until that
// changes.
func serve(ctx context.Context, socket string, again time.Duration, log *slog.Logger) {
	said := ""
	for {
		var d net.Dialer
		agent, err := d.DialContext(ctx, "unix", socket)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			if said != "" {
				log.Info("reached the agent")
			}
			said = ""
			err = connect.Run(ctx, agent, log, time.Now)
			if ctx.Err() != nil {
				return
			}
			log.Warn("the connection to the agent ended: "+err.Error(), "why", err)
		case err.Error() != said:
			said = err.Error()
			log.Warn(fmt.Sprintf("can't reach the agent: %v; trying again every %s", err, again), "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(again):
		}
	}
}
