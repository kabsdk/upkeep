// Command upkeep-server is the Upkeep server. As far as it is built, it takes the agents in its list, and passes lease
// messages from one to another (decision 39).
//
//	upkeep-server daemon               run the server, as the upkeep-server service does
//	upkeep-server check-config [FILE]  check the config, /etc/upkeep/server.yaml if no FILE is given, or stdin for -
//	upkeep-server version              print the version
//
// check-config exits 0 when the config can be used, 1 when it can't, and 2 when it was called wrongly or couldn't
// read the file.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-server daemon                run the server; the service upkeep-server does this
  upkeep-server check-config [FILE]   check the server's config (default ` + server.DefaultPath + `; - for stdin)
  upkeep-server version               print the version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "check-config":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if len(args) > 2 || (len(args) == 2 && strings.HasPrefix(args[1], "-") && args[1] != "-") {
			fmt.Fprint(stderr, usage)
			return 2
		}
		path := server.DefaultPath
		if len(args) == 2 {
			path = args[1]
		}
		return checkConfig(path, stdin, stdout, stderr)
	case "daemon":
		if len(args) > 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		signal.Ignore(syscall.SIGPIPE) // a write to stderr while the journal is stopped
		log := journal.Logger(stderr, os.Getenv)
		if err := daemon(ctx, server.DefaultPath, log); err != nil {
			log.Error("the Upkeep server can't run", "error", err)
			return 1
		}
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "upkeep-server", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "upkeep-server: unknown command %q\n%s", args[0], usage)
		return 2
	}
}

// daemon serves until ctx ends. Without a config, its certificates or its port, it can't.
func daemon(ctx context.Context, path string, log *slog.Logger) error {
	cfg, err := server.ReadConfig(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	s, err := server.New(cfg, log, time.Now)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Info("the Upkeep server is up", "name", cfg.Name, "listen", l.Addr().String(), "agents", len(cfg.Agents), "version", version.Version)
	return s.Serve(ctx, l)
}

func checkConfig(path string, stdin io.Reader, stdout, stderr io.Writer) int {
	var c *server.Config
	var err error
	if path == "-" {
		path = "stdin"
		data, rerr := io.ReadAll(io.LimitReader(stdin, server.MaxSize+1))
		if rerr != nil {
			fmt.Fprintf(stderr, "stdin: %v\n", rerr)
			return 2
		}
		c, err = server.ParseConfig(data)
	} else {
		if _, serr := os.Stat(path); serr != nil {
			fmt.Fprintf(stderr, "%v\n", serr)
			return 2
		}
		c, err = server.ReadConfig(path)
	}
	if err != nil {
		lines := strings.Split(err.Error(), "\n")
		fmt.Fprintf(stderr, "%s: the server can't use it\n", path)
		for _, l := range lines {
			fmt.Fprintf(stderr, "  %s\n", l)
		}
		return 1
	}
	fmt.Fprintf(stdout, "%s: ok\n", path)
	fmt.Fprintf(stdout, "  server  %s, on %s\n", c.Name, c.Listen)
	fmt.Fprintf(stdout, "  agents  %d\n", len(c.Agents))
	return 0
}
