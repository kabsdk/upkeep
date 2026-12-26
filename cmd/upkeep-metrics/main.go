// Command upkeep-metrics answers Prometheus with the agent's metrics (decision 62). It runs as a user of its own, on the
// port that systemd opens for it, and has nothing but the file that the agent writes them to.
//
//	upkeep-metrics daemon    answer, as the upkeep-metrics service does
//	upkeep-metrics version   print the version
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/kabsdk/upkeep/internal/scrape"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-metrics daemon    answer Prometheus with the agent's metrics; the service upkeep-metrics does this, and
                           upkeep-metrics.socket opens its port
  upkeep-metrics version   print the version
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
		// To stderr: the unit lets it open no socket, and so not the journal's.
		log := slog.New(slog.NewTextHandler(stderr, nil))
		if err := scrape.Run(ctx, scrape.Agent, os.Getenv, log); err != nil {
			log.Error("upkeep-metrics cannot run", "error", err)
			return 1
		}
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "upkeep-metrics", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "upkeep-metrics: unknown command %q\n%s", args[0], usage)
		return 2
	}
}
