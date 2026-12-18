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
	"net"
	"os"
	"os/signal"
	"syscall"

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
		log := journal.Logger(stderr, os.Getenv)
		var d net.Dialer
		agent, err := d.DialContext(ctx, "unix", link.Socket)
		if err != nil {
			log.Error("can't reach the agent", "error", err)
			return 1
		}
		err = connect.Run(ctx, agent, log)
		if ctx.Err() != nil {
			return 0
		}
		log.Error("the connection to the agent ended", "why", err)
		return 1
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
