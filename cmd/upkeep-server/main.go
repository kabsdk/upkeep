// Command upkeep-server is the Upkeep server. As far as it is built, it takes the agents in its list, and passes lease
// messages from one to another (decision 39).
//
//	upkeep-server daemon               run the server, as the upkeep-server service does
//	upkeep-server check-config [FILE]  check the config, /etc/upkeep/server.yaml if no FILE is given, or stdin for -
//	upkeep-server key [--new | --pem]  print this server's line for the agents' lists, and make its key if there is none
//	upkeep-server check-key FILE HASH  say whether FILE would be this server's key, with that hash, and change nothing
//	upkeep-server add [LINE] [--new]   put agents' lines into the list of machines, and have the running server read it
//	upkeep-server backup FILE          write a copy of its database to FILE, also while it runs
//	upkeep-server restore FILE         put such a copy in place, while it is stopped
//	upkeep-server metrics              answer Prometheus with the server's metrics, as the upkeep-server-metrics service does
//	upkeep-server version              print the version
//
// check-config exits 0 when the config can be used, 1 when it cannot, and 2 when it was called wrongly or could not
// read the file.
//
// upkeep-server metrics-port and upkeep-server ports are for the package alone. See scrape.Source.Port, and ports.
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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/scrape"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-server daemon                run the Upkeep server; the service upkeep-server does this
  upkeep-server check-config [FILE]   check the server's config (default ` + server.DefaultPath + `; - for stdin)
  upkeep-server key                   print the server's line for the lists of the agents, and make its key if there is
                                      none
      --new                           make another key in its place: every agent needs the new line then
      --pem                           print what other programs, such as a proxy, trust the server by
  upkeep-server check-key FILE HASH   say whether FILE would be the server's key, with the hash HASH, and change nothing:
                                      for a key that was made elsewhere, before it is put in place
  upkeep-server add [LINE]            put an agent's line into ` + machines.Path + `; without LINE, any number of them
                                      from stdin
      --new                           also a line that takes the place of every other one of its name
  upkeep-server backup FILE           write a copy of the server's database to FILE, or to stdout for -; the server may
                                      run meanwhile
  upkeep-server restore FILE          put such a copy in place of the database, which it keeps beside it; the
                                      server has to be stopped. Every schedule is paused then, until somebody resumes it
  upkeep-server metrics               answer Prometheus with the server's metrics; the service upkeep-server-metrics does
                                      this, and upkeep-server-metrics.socket opens its port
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
		m := setup.Server(server.DefaultPath, uint32(os.Geteuid()))
		m.Files = agentconfig.Files{FS: agentconfig.OS, Owner: owner, Top: top, KeyOwner: &m.ServerUser}
		m.Knows = func() (setup.Known, error) { return server.LastKnown(dataDir) } // it is not up yet when it asks
		if err := daemon(ctx, m, log); err != nil {
			log.Error("the Upkeep server cannot run", "error", err)
			return 1
		}
		return 0
	case "metrics":
		if len(args) > 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		signal.Ignore(syscall.SIGPIPE)
		// To stderr: the unit lets it open no socket, and so not the journal's.
		log := slog.New(slog.NewTextHandler(stderr, nil))
		if err := scrape.Run(ctx, scrape.Server, os.Getenv, log); err != nil {
			log.Error("upkeep-server metrics cannot run", "error", err)
			return 1
		}
		return 0
	case "metrics-port":
		return scrape.Server.Port(context.Background(), "upkeep-server", stderr)
	case "ports":
		return ports(server.DefaultPath, checking())
	case "check-key":
		if slices.Contains(args, "-h") || slices.Contains(args, "--help") {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if len(args) != 3 || strings.HasPrefix(args[1], "-") {
			fmt.Fprint(stderr, usage)
			return 2
		}
		m := setup.Server(installed, uint32(os.Geteuid())) // it needs neither the key's user nor the server
		m.Files = checking()
		return m.CheckKey(args[1], args[2], stdout, stderr)
	case "key", "add":
		if slices.Contains(args, "-h") || slices.Contains(args, "--help") {
			fmt.Fprint(stdout, usage)
			return 0
		}
		m, err := thisMachine()
		if err != nil {
			fmt.Fprintf(stderr, "upkeep-server: %v\n", err)
			return 1
		}
		code, ok := m.Command(args, stdin, stdout, stderr)
		if !ok {
			fmt.Fprint(stderr, usage)
			return 2
		}
		return code
	case lastKeys:
		as, err := dataOwner()
		if err == nil {
			_, err = as.do(lastKeys, "-", nil, stdout, stderr)
		}
		return done("the agents' keys cannot be read", err, stderr)
	case "backup", "restore":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if len(args) != 2 || args[1] == "" || strings.HasPrefix(args[1], "-") && args[1] != "-" {
			fmt.Fprint(stderr, usage)
			return 2
		}
		if args[0] == "restore" {
			return restore(args[1], stdin, stdout, stderr)
		}
		return backup(args[1], stdout, stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, "upkeep-server", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "register":
		fmt.Fprintln(stderr, "upkeep-server: an agent registers. On the agent's machine: sudo upkeep-agent register --server NAME HASH. On the Upkeep server's, sudo upkeep-server key prints that command")
		return 2
	default:
		fmt.Fprintf(stderr, "upkeep-server: unknown command %q\n%s", args[0], usage)
		return 2
	}
}

// daemon serves until ctx ends. Without a config, its key or its port, it cannot.
func daemon(ctx context.Context, m setup.Machine, log *slog.Logger) error {
	path := m.Config
	cfg, err := server.ReadConfig(path, m.Files)
	if err != nil && !strings.HasPrefix(err.Error(), path) {
		err = fmt.Errorf("%s: %w", path, err)
	}
	if err != nil {
		return err
	}
	s, err := server.New(cfg, m, time.Now, log)
	if err != nil {
		return err
	}
	if err := checkDataDir(dataDir); err != nil {
		return err
	}
	mine, err := server.Lock(dataDir)
	if err != nil {
		return err
	}
	defer mine.Close()
	slog.SetDefault(log) // the store says so what takes it long
	st, err := server.OpenStore(filepath.Join(dataDir, server.DBFile))
	if err != nil {
		return err
	}
	defer st.Close()
	if st.Made {
		log.Warn("the Upkeep server made a new, empty database: it knows of no schedule and no run, and of nobody who is paused or quarantined. "+
			"If this Upkeep server had one before, stop it, and put a copy back: sudo upkeep-server restore FILE", "file", filepath.Join(dataDir, server.DBFile))
	}
	s.UseStore(st)
	s.UseMetricsFile(scrape.Server.Path)
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return cantOpen("listen", cfg.Listen, err)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if cfg.People == nil {
		sayUp(log, cfg, "listen", l.Addr().String(), "agents", s.Agents(), "version", version.Version)
		defer forRoot(ctx, stop, s, log)()
		return s.Serve(ctx, l)
	}
	pl, err := net.Listen("tcp", cfg.People.Listen)
	if err != nil { // the server does not start without a port that its config has
		l.Close()
		return cantOpen("people.listen", cfg.People.Listen, err)
	}
	signIn := "none"
	if cfg.People.SignIn != nil {
		signIn = cfg.People.SignIn.Issuer
	}
	sayUp(log, cfg, "listen", l.Addr().String(), "people", pl.Addr().String(),
		"agents", s.Agents(), "tokens", len(cfg.People.Tokens), "sign_in", signIn, "version", version.Version)
	defer forRoot(ctx, stop, s, log)()
	people := make(chan error, 1)
	go func() {
		people <- s.ServePeople(ctx, pl)
		stop() // the server does not go on without its people port
	}()
	err = s.Serve(ctx, l)
	stop()
	if perr := <-people; err == nil && perr != nil {
		err = fmt.Errorf("the people port: %w", perr)
	}
	return err
}

// forRoot opens root's socket, and gives what closes it: while the lock is still this server's, or it could take away the next one's.
// The agents and people do not wait for it: without it, the server goes on.
func forRoot(ctx context.Context, stop context.CancelFunc, s *server.Server, log *slog.Logger) func() {
	const without = "sudo upkeepctl cannot ask the Upkeep server on this machine without an address"
	l, err := server.ListenRoot(socket)
	if err != nil {
		log.Error(without, "error", err)
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.ServeRoot(ctx, l); err != nil {
			log.Error(without, "error", err)
		}
	}()
	return func() {
		stop()
		<-done
	}
}

// sayUp logs that the ports are open. The text names them, as an upgrade can move one that server.yaml does not have.
func sayUp(log *slog.Logger, c *server.Config, more ...any) {
	up := "the Upkeep server is up, for agents on " + c.Listen
	if c.People != nil {
		up += " and for people on " + c.People.Listen
		if elsewhere := c.People.PageElsewhere(); elsewhere != "" {
			log.Warn(elsewhere)
		}
	}
	log.Info(up, append([]any{"name", c.Name}, more...)...)
}

const howToOpen = "Use a port from 1024 up, or give upkeep-server.service the right to it, and run sudo systemctl daemon-reload: " +
	"https://kabsdk.github.io/upkeep/#port-443"

// cantOpen adds what a port below 1024 takes. Anything else that refuses a port, such as SELinux, is not about that.
func cantOpen(key, at string, err error) error {
	if errors.Is(err, syscall.EACCES) && low(at) {
		return fmt.Errorf("%s: %w. Such a port takes CAP_NET_BIND_SERVICE. %s", key, err, howToOpen)
	}
	return fmt.Errorf("%s: %w", key, err)
}

// ports says whether the config has a port below 1024: 0 if not, 1 if the service has no right to it, 3 if it has, and 2 if it cannot tell.
// The package gives the right by it, so it looks at nothing that the server's own user can write.
func ports(path string, files agentconfig.Files) int {
	c, err := server.ReadConfig(path, files)
	if err != nil {
		return 2
	}
	closed, unknown := closedPorts(c)
	switch {
	case len(lowPorts(c)) == 0:
		return 0
	case len(closed) > 0:
		return 1
	case len(unknown) > 0:
		return 2
	}
	return 3
}

// low says whether a port is one that the kernel keeps for those with CAP_NET_BIND_SERVICE.
func low(at string) bool {
	_, port, _ := net.SplitHostPort(at)
	n, err := strconv.Atoi(port)
	return err == nil && n < firstFree()
}

// firstFree is the first port that anybody may open, and mayBind whether the service may open those below it. Tests replace both.
var (
	firstFree = func() int {
		b, _ := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start")
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return n
		}
		return 1024
	}
	mayBind = func() (bool, error) {
		return scrape.Has(context.Background(), "upkeep-server.service", unix.CAP_NET_BIND_SERVICE)
	}
)

// lowPorts has the key and the address of each port in the config that takes a right, one after the other.
func lowPorts(c *server.Config) (ports []string) {
	if low(c.Listen) {
		ports = append(ports, "listen", c.Listen)
	}
	if c.People != nil && low(c.People.Listen) {
		ports = append(ports, "people.listen", c.People.Listen)
	}
	return ports
}

// closedPorts looks for a port in the config that the service has no right to.
func closedPorts(c *server.Config) (problems, warnings []string) {
	ports := lowPorts(c)
	if len(ports) == 0 {
		return nil, nil
	}
	may, err := mayBind()
	for p := range slices.Chunk(ports, 2) {
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: cannot tell whether upkeep-server.service has the right to open %s: %v", p[0], p[1], err))
		} else if !may {
			problems = append(problems, fmt.Sprintf("%s: upkeep-server.service has no right to open %s. %s", p[0], p[1], howToOpen))
		}
	}
	return problems, warnings
}

// checkDataDir says what is wrong with the directory of the server's database: it is there, and only the user that the
// server runs as can use it.
func checkDataDir(dir string) error {
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s does not exist: the Upkeep server keeps its database there. Its unit makes it, with "+
			"StateDirectory=upkeep-server", dir)
	}
	if err != nil {
		return err
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory: the Upkeep server keeps its database there", dir)
	case st == nil || st.Uid != uint32(os.Getuid()):
		return fmt.Errorf("%s does not belong to the user that the Upkeep server runs as, who alone may use its database", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s has mode %04o: only the Upkeep server's own user may use its database, 0700", dir, fi.Mode().Perm())
	}
	return nil
}

// owner is who the server's files belong to, top the highest directory that is checked, installed the config that the
// server uses, dataDir where it keeps its database, and socket where root asks. Tests change them.
var (
	owner     uint32 = 0
	top              = "/"
	dataDir          = server.DataDir
	installed        = server.DefaultPath
	socket           = server.Socket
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

// checkConfig prints what the config says when the server can use it, and every problem when it cannot. Warnings go to
// stderr either way.
func checkConfig(path string, files agentconfig.Files, stdin io.Reader, stdout, stderr io.Writer) int {
	var c *server.Config
	var err error
	var draft string
	if path == "-" {
		path = "stdin"
		data, rerr := io.ReadAll(io.LimitReader(stdin, server.MaxSize+1))
		if rerr != nil {
			fmt.Fprintf(stderr, "stdin: %v\n", rerr)
			return 2
		}
		c, err = server.ParseConfig(data)
	} else if abs, _ := filepath.Abs(path); abs == installed {
		c, err = server.ReadConfig(path, files)
	} else {
		// Another file, such as the one that a deployment tool checks before it puts it in place, in a directory of its own.
		c, draft, err = server.ReadDraft(path, files)
	}
	if re := (*server.ReadError)(nil); errors.As(err, &re) {
		switch {
		case errors.Is(err, agentconfig.ErrNotExist) || errors.Is(err, fs.ErrNotExist):
			fmt.Fprintf(stderr, "%s does not exist; the Upkeep server cannot start without its config\n", path)
		case errors.Is(err, fs.ErrPermission):
			fmt.Fprintf(stderr, "%s cannot be read as user %d; run this as root\n", path, os.Geteuid())
		default:
			fmt.Fprintf(stderr, "%v\n", err)
		}
		return 2
	}
	var problems, warnings []string
	if draft != "" {
		warnings = append(warnings, draft)
	}
	if err != nil {
		problems = strings.Split(err.Error(), "\n")
	} else {
		var more []string
		problems, more = server.Check(c, files, time.Now())
		warnings = append(warnings, more...)
		// Whoever wrote the files may have given them modes that root can read through and the server cannot.
		if abs, _ := filepath.Abs(path); abs == installed {
			if a, ok := serverAccount(); !ok {
				warnings = append(warnings, fmt.Sprintf("there is no user %s, which the service runs as: make it, a system user "+
					"and group with no shell and no home", server.User))
			} else {
				read := []string{path}
				if p := c.People; p != nil && p.TLS != nil {
					read = append(read, p.TLS.Cert, p.TLS.Key)
				}
				if p := c.People; p != nil && p.SignIn != nil {
					read = append(read, p.SignIn.ClientSecretFile)
					if two := p.SignIn.SecondFactor; two != nil && two.ClientID != "" {
						read = append(read, two.ClientSecretFile)
					}
				}
				problems = append(problems, a.cannotRead(read...)...)
			}
		}
		closed, unknown := closedPorts(c)
		warnings = append(warnings, unknown...)
		if _, err := os.Lstat(installed); err == nil { // with this one in place, the server would not start again
			problems = append(problems, closed...)
		} else { // no server ran here yet, and the right may still come
			warnings = append(warnings, closed...)
		}
	}
	agents, other := "", []string(nil)                  // what is wrong with the key and the list
	if abs, _ := filepath.Abs(path); abs == installed { // whatever is wrong with the config
		if m, err := thisMachine(); err == nil {
			if data, err := m.ReadList(); err == nil {
				agents = fmt.Sprintf("  agents  %d, in %s\n", len(machines.Read(data).Agents), m.List)
			}
			var warn []string
			warn, other = m.Check()
			warnings = append(warnings, warn...)
			for _, f := range []string{m.List, m.ServerKey} {
				if a, ok := serverAccount(); ok && !slices.ContainsFunc(other, func(p string) bool { return strings.HasPrefix(p, f+" ") }) {
					other = append(other, a.cannotRead(f)...)
				}
			}
		}
	}
	if n := len(problems); n > 0 {
		fmt.Fprintf(stderr, "%s: %s; the Upkeep server cannot use it\n", path, count(n, "problem"))
		for _, p := range problems {
			fmt.Fprintf(stderr, "  %s\n", p)
		}
		printOther(stderr, other)
		printWarnings(stderr, warnings)
		return 1
	}
	fmt.Fprintf(stdout, "%s: ok\n", path)
	fmt.Fprintf(stdout, "  server  %s, on %s\n%s", c.Name, c.Listen, agents)
	if p := c.People; p != nil {
		fmt.Fprintf(stdout, "  people  on %s, %s\n", p.Listen, count(len(p.Tokens), "token"))
		if p.SignIn != nil {
			can := "whoever signs in can only look, as there is no people.sign_in.second_factor"
			if p.SignIn.SecondFactor != nil {
				can = "changes after a second factor"
			}
			fmt.Fprintf(stdout, "  sign-in with %s, at %s; %s\n", p.SignIn.Issuer, p.SignIn.URL, can)
		} else {
			fmt.Fprintf(stdout, "  sign-in none: no people.sign_in, and so no web interface\n")
		}
	} else {
		fmt.Fprintf(stdout, "  people  none: no web interface and no API, and upkeepctl only for root on the Upkeep server's machine\n")
	}
	if abs, _ := filepath.Abs(path); abs == server.DefaultPath {
		scrape.Server.Report(context.Background(), stdout, stderr)
	}
	printOther(stderr, other)
	printWarnings(stderr, warnings)
	if len(other) > 0 {
		return 1
	}
	return 0
}

func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

func printOther(w io.Writer, problems []string) {
	if len(problems) > 0 {
		fmt.Fprintln(w, "the Upkeep server could not start again, or would let nobody in:")
	}
	for _, p := range problems {
		fmt.Fprintf(w, "  %s\n", p)
	}
}

// account is the server's own user, with its groups.
type account struct {
	uid  uint32
	gids []uint32
}

// serverAccount finds the server's own user. Tests replace it.
var serverAccount = func() (account, bool) {
	u, err := user.Lookup(server.User)
	if err != nil {
		return account{}, false
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return account{}, false
	}
	a := account{uid: uint32(uid)}
	groups, _ := u.GroupIds()
	for _, g := range append(groups, u.Gid) {
		if id, err := strconv.ParseUint(g, 10, 32); err == nil {
			a.gids = append(a.gids, uint32(id))
		}
	}
	return a, true
}

// cannotRead says which of the files the account cannot read, for the mode of the file or of a directory on the way.
// A file that is not there, or cannot be looked at, is left to the other checks.
func (a account) cannotRead(paths ...string) []string {
	var problems []string
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			real = filepath.Clean(p) // as when this user cannot search a directory on the way either
		}
		parts := strings.Split(strings.TrimPrefix(real, "/"), "/")
		for i := range parts {
			at := "/" + strings.Join(parts[:i+1], "/")
			bit, need := os.FileMode(0o1), "search"
			if i == len(parts)-1 {
				bit, need = 0o4, "read"
			}
			if i == 0 {
				if ok, why := a.may(filepath.Dir(at), 0o1); !ok {
					problems = append(problems, fmt.Sprintf("%s: user %s cannot search /, %s", p, server.User, why))
					break
				}
			}
			if ok, why := a.may(at, bit); !ok {
				of := ""
				if at != p {
					of = p + ": "
				}
				problems = append(problems, fmt.Sprintf("%suser %s cannot %s %s, %s; the Upkeep server runs as that user", of, server.User, need, at, why))
				break
			}
		}
	}
	return problems
}

// may says whether the account has the permission bit, 1 to search or 4 to read, on path, and if not, why not.
func (a account) may(path string, bit os.FileMode) (bool, string) {
	fi, err := os.Stat(path)
	if err != nil {
		return true, ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return true, ""
	}
	mode := fi.Mode().Perm()
	why := fmt.Sprintf("which has mode %04o and belongs to user %d, group %d", mode, st.Uid, st.Gid)
	switch {
	case st.Uid == a.uid:
		return mode&(bit<<6) != 0, why
	case slices.Contains(a.gids, st.Gid):
		return mode&(bit<<3) != 0, why
	}
	return mode&bit != 0, why
}

func printWarnings(w io.Writer, warnings []string) {
	for _, p := range warnings {
		fmt.Fprintf(w, "warning: %s\n", p)
	}
}
