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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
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
		return checkConfig(path, checking(), stdin, stdout, stderr)
	case "daemon":
		if len(args) > 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		signal.Ignore(syscall.SIGPIPE) // a write to stderr while the journal is stopped
		log := journal.Logger(stderr, os.Getenv, "upkeep-server")
		euid := uint32(os.Geteuid())
		files := agentconfig.Files{FS: agentconfig.OS, Owner: owner, Top: top, KeyOwner: &euid}
		if err := daemon(ctx, server.DefaultPath, files, log); err != nil {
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
func daemon(ctx context.Context, path string, files agentconfig.Files, log *slog.Logger) error {
	cfg, err := server.ReadConfig(path, files)
	if err != nil && !strings.HasPrefix(err.Error(), path) {
		err = fmt.Errorf("%s: %w", path, err)
	}
	if err != nil {
		return err
	}
	s, err := server.New(cfg, files, log)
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

// owner is who the server's files belong to, and top the highest directory that is checked. Tests change them.
var (
	owner uint32 = 0
	top          = "/"
)

// checking is how check-config looks at files: as the server does, with its key owned by the user the server runs as,
// which is server.User when there is one.
func checking() agentconfig.Files {
	keys := uint32(os.Geteuid())
	if u, err := user.Lookup(server.User); err == nil {
		if id, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			keys = uint32(id)
		}
	}
	return agentconfig.Files{FS: agentconfig.OS, Owner: owner, Top: top, KeyOwner: &keys}
}

// checkConfig prints what the config says when the server can use it, and every problem when it can't. Warnings go to
// stderr either way.
func checkConfig(path string, files agentconfig.Files, stdin io.Reader, stdout, stderr io.Writer) int {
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
		c, err = server.ReadConfig(path, files)
	}
	if re := (*server.ReadError)(nil); errors.As(err, &re) {
		switch {
		case errors.Is(err, agentconfig.ErrNotExist):
			fmt.Fprintf(stderr, "%s doesn't exist; the server can't start without its config\n", path)
		case errors.Is(err, fs.ErrPermission):
			fmt.Fprintf(stderr, "%s can't be read as user %d; run this as root\n", path, os.Geteuid())
		default:
			fmt.Fprintf(stderr, "%v\n", err)
		}
		return 2
	}
	var problems, warnings []string
	var until time.Time
	if err != nil {
		problems = strings.Split(err.Error(), "\n")
	} else {
		problems, warnings, until = server.Check(c, files)
	}
	if n := len(problems); n > 0 {
		word := "problems"
		if n == 1 {
			word = "problem"
		}
		fmt.Fprintf(stderr, "%s: %d %s; the server can't use it\n", path, n, word)
		for _, p := range problems {
			fmt.Fprintf(stderr, "  %s\n", p)
		}
		printWarnings(stderr, warnings)
		return 1
	}
	fmt.Fprintf(stdout, "%s: ok\n", path)
	fmt.Fprintf(stdout, "  server  %s, on %s\n", c.Name, c.Listen)
	fmt.Fprintf(stdout, "  agents  %d\n", len(c.Agents))
	if !until.IsZero() {
		fmt.Fprintf(stdout, "  cert    good until %s\n", until.Local().Format(time.DateTime))
	}
	printWarnings(stderr, warnings)
	return 0
}

func printWarnings(w io.Writer, warnings []string) {
	for _, p := range warnings {
		fmt.Fprintf(w, "warning: %s\n", p)
	}
}
