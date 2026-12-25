// upkeepctl is the Upkeep server's API on the command line: the agents, their runs, running a job, following its
// output, and aborting it. It is a thin client: the server and the agent decide everything.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/text"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeepctl agents [--job JOB]                       the agents: each one's status, such as lost, blocked or online, and why;
                                                     with --job, those that have the job, and its last run, its last
                                                     success and its next run on each
  upkeepctl runs AGENT [--job JOB] [--result RESULT] [--before DATE]
                                                     an agent's runs, the latest first, such as with --result failed,blocked
  upkeepctl run AGENT JOB --reason TEXT [--detach]   ask the agent to run a job, and follow it
  upkeepctl watch AGENT RUN                          follow a run, such as patch-15, from its start
  upkeepctl abort AGENT RUN --reason TEXT            ask the agent to abort a run
  upkeepctl facts [AGENT] [--job JOB]                what each job last reported on the agent, or on all: the job, the fact, the
                                                     run that reported it and when, and the value
  upkeepctl config AGENT                             what the agent said of its config: its group and jobs
  upkeepctl config AGENT RUN                         the config file that a run began with, such as patch-15
  upkeepctl agent pause AGENT --reason TEXT [--until TIME]
                                                     have the schedules skip the agent, until then or until somebody resumes it
  upkeepctl agent resume AGENT --reason TEXT         have the schedules include it again
  upkeepctl agent quarantine AGENT --reason TEXT [--end]
                                                     drop the agent's connection and refuse it; --end lets it in again

  upkeepctl schedules                                the schedules, when each starts next, and what goes on with it
  upkeepctl schedules get                            the schedules and the freezes as JSON, to change and put back
  upkeepctl schedules check FILE                     what putting that file back would change, and what is wrong with it
  upkeepctl schedules put FILE --reason TEXT         put back what get wrote, changed; - reads it from stdin
  upkeepctl schedules changes [--before DATE]        who changed the schedules, when, why and what
  upkeepctl schedule runs NAME [--before RUN]        a schedule's runs, the latest first, with each agent's turn
  upkeepctl schedules coming                         what starts in the next seven days, and what may be in its way
  upkeepctl schedule now NAME                        what a run of the schedule would do now: on which agents, and why not on others
  upkeepctl schedule run NAME --reason TEXT [--at TIME]
                                                     start a run of the schedule now, or once at that time
  upkeepctl schedule run NAME --reason TEXT --undo
                                                     don't start the one that somebody asked for with --at
  upkeepctl schedule skip NAME --reason TEXT [--undo]
                                                     skip the schedule's next start; --undo makes it after all
  upkeepctl schedule stop NAME RUN --reason TEXT     stop the run: the agents that run finish, and no other starts
  upkeepctl schedule stop-waiting NAME RUN --reason TEXT
                                                     wait no more for the agents of a stopped run: each counts as lost
  upkeepctl schedule pause NAME --reason TEXT [--until TIME]
                                                     start no run by itself, until then or until somebody resumes it
  upkeepctl schedule resume NAME --reason TEXT [--anyway]
                                                     end the pause; --anyway ends a block without the job's success
  upkeepctl sign-in                                  use upkeepctl as yourself: with a code that the page gives you
  upkeepctl sign-out                                 end that
  upkeepctl token NAME --role ROLE --expires DATE --out FILE
                                                     make an API token in FILE, and say what server.yaml needs
  upkeepctl version

Where the server is, and how upkeepctl knows it:
  UPKEEP_SERVER       https://upkeep01.infra.example.com:9443 (default: what ~/.config/upkeep/server says; without either,
                      root on the server's machine asks that server, as an admin and without a token)
  UPKEEP_CA           the CA's certificate, to check the server's (default ~/.config/upkeep/ca.pem; without
                      it, the system's CAs check it, as for a server with people.tls). A crl.pem beside it, the
                      CA's too, says which certificates were revoked
  UPKEEP_TOKEN_FILE   an API token, in a file only you can read (default: your sign-in, or else ~/.config/upkeep/token, which
                      is for the server in ~/.config/upkeep/server and is sent to no other)

A long list comes a part at a time, and says on stderr which --before gives the next part. A date is a day such as 2026-12-17:
--before gives what was before it. A TIME for --until and --at is such as "2026-12-30 08:00", by the Upkeep server's clock.

run and watch exit 0 when the run succeeded, had nothing to do, or waits for a reboot, and 1 otherwise; run --detach and
abort, 0 once the agent was asked. Any command exits 1 when it fails, and 2 when it was called wrongly, or has no server,
token or CA that it can use.
`

func main() { os.Exit(runWith(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	return runWith(args, strings.NewReader(""), stdout, stderr)
}

func runWith(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("upkeepctl "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	why := fs.String("reason", "", "why, for the audit log")
	detach := fs.Bool("detach", false, "don't follow the run")
	role := fs.String("role", "operator", "viewer, operator or admin")
	expires := fs.String("expires", "", "the date the token stops working, such as 2027-06-30")
	out := fs.String("out", "", "the file to write the token to")
	anyway := fs.Bool("anyway", false, "resume a blocked schedule without the job's success")
	end := fs.Bool("end", false, "end an agent's quarantine")
	until := fs.String("until", "", "when the pause ends, by the server's clock, such as \"2026-12-30 08:00\"")
	at := fs.String("at", "", "when to start the run, by the server's clock, such as \"2026-12-30 23:00\"")
	undo := fs.Bool("undo", false, "make the start that was to be skipped, or don't start the run that was asked for with --at")
	job := fs.String("job", "", "the runs or the facts of this job only, or the agents that have it")
	result := fs.String("result", "", "the runs that ended so, such as failed,blocked")
	before := fs.String("before", "", "what was before this day, or before what the last part of the list said")
	if hint := forLimit(args); hint != "" {
		fmt.Fprintln(stderr, "upkeepctl run:", hint)
		return 2
	}
	cmd := args[0]
	if slices.Contains(ownCommands, cmd) { // whose flags parse doesn't know
		fmt.Fprintf(stderr, "upkeepctl %s: %s\n", cmd, forUpkeep(cmd, nil))
		return 2
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return 2
	}
	if (cmd == "schedules" || cmd == "schedule" || cmd == "agent") && len(pos) > 0 {
		cmd, pos = cmd+" "+pos[0], pos[1:]
	}
	want := map[string]int{"sign-in": 0, "sign-out": 0, "agents": 0, "facts": 0, "runs": 1, "run": 2, "watch": 2, "abort": 2, "token": 1, "version": 0, "config": 1,
		"schedules": 0, "schedules get": 0, "schedules put": 1, "schedules check": 1, "schedules changes": 0, "schedules coming": 0, "schedule now": 1, "schedule runs": 1, "schedule run": 1, "schedule skip": 1,
		"schedule stop": 2, "schedule stop-waiting": 2, "schedule pause": 1, "schedule resume": 1, "agent pause": 1, "agent resume": 1, "agent quarantine": 1}
	n, ok := want[cmd]
	if cmd == "config" && len(pos) == 2 || cmd == "facts" && len(pos) == 1 { // of a run, or of one agent
		n = len(pos)
	}
	// A flag to which a script gave an empty variable: it would get the latest of all, start a run now, or pause without an end.
	empty := ""
	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" && slices.Contains([]string{"job", "result", "before", "until", "at"}, f.Name) {
			empty = f.Name
		}
	})
	switch {
	case args[0] == "help" || args[0] == "-h" || args[0] == "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case (!ok || len(pos) != n) && forUpkeep(cmd, pos) != "":
		fmt.Fprintf(stderr, "upkeepctl %s: %s\n", cmd, forUpkeep(cmd, pos))
		return 2
	case !ok:
		fmt.Fprintf(stderr, "upkeepctl: unknown command %q\n%s", cmd, usage)
		return 2
	case len(pos) != n && cmd == "config":
		fmt.Fprintf(stderr, "upkeepctl config: takes AGENT, or AGENT and RUN\n%s", usage)
		return 2
	case len(pos) != n && cmd == "facts":
		fmt.Fprintf(stderr, "upkeepctl facts: takes one AGENT, or none for all\n%s", usage)
		return 2
	case len(pos) != n:
		fmt.Fprintf(stderr, "upkeepctl %s: takes %d arguments\n%s", cmd, n, usage)
		return 2
	case *end && cmd != "agent quarantine", *anyway && cmd != "schedule resume":
		fmt.Fprintf(stderr, "upkeepctl %s: --end is for agent quarantine, and --anyway for schedule resume\n", cmd)
		return 2
	case *until != "" && cmd != "schedule pause" && cmd != "agent pause", *at != "" && cmd != "schedule run", *undo && cmd != "schedule skip" && cmd != "schedule run":
		fmt.Fprintf(stderr, "upkeepctl %s: --until is for schedule pause and agent pause, --at for schedule run, and --undo for schedule run and schedule skip\n", cmd)
		return 2
	case *undo && *at != "":
		fmt.Fprintf(stderr, "upkeepctl %s: --at asks for a run, and --undo takes that back: give one of them\n", cmd)
		return 2
	case empty != "":
		fmt.Fprintf(stderr, "upkeepctl %s: --%s is given, and empty\n", cmd, empty)
		return 2
	case *job != "" && cmd != "runs" && cmd != "agents" && cmd != "facts", *result != "" && cmd != "runs", *before != "" && cmd != "runs" && cmd != "schedule runs" && cmd != "schedules changes":
		fmt.Fprintf(stderr, "upkeepctl %s: --job is for runs, agents and facts, --result for runs, and --before for runs, schedule runs and schedules changes\n", cmd)
		return 2
	}
	which := url.Values{}
	for k, v := range map[string]string{"job": *job, "result": *result, "before": *before} {
		if v != "" {
			which.Set(k, v)
		}
	}
	if *before != "" {
		if err := checkBefore(cmd, which); err != nil {
			fmt.Fprintf(stderr, "upkeepctl %s: %v\n", cmd, err)
			return 2
		}
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "upkeepctl", version.Version)
		return 0
	case "sign-in":
		return signIn(stdin, stdout, stderr)
	case "sign-out":
		return signOut(stdout, stderr)
	case "token":
		return token(pos[0], *role, *expires, *out, stdout, stderr)
	}
	c, err := newClient(stderr)
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl:", err)
		if _, ok := errors.AsType[down](err); ok { // a script may try again
			return 1
		}
		return 2
	}
	switch cmd {
	case "agents":
		err = c.agents(*job, stdout, stderr)
	case "facts":
		err = c.facts(strings.Join(pos, ""), *job, stdout, stderr)
	case "config":
		if len(pos) == 2 {
			err = c.runConfig(pos[0], pos[1], stdout)
		} else {
			err = c.config(pos[0], stdout)
		}
	case "schedules":
		err = c.schedules(stdout)
	case "schedules get":
		err = c.getSchedules(stdout)
	case "schedules put":
		err = c.putSchedules(pos[0], *why, stdout)
	case "schedules check":
		err = c.checkSchedules(pos[0], stdout)
	case "schedules changes":
		err = c.changes(which, stdout, stderr)
	case "schedules coming":
		err = c.coming(stdout)
	case "schedule now":
		err = c.schedNow(pos[0], stdout)
	case "schedule runs":
		err = c.schedRuns(pos[0], which, stdout, stderr)
	case "schedule run":
		err = c.schedRun(pos[0], *at, *why, *undo, stdout)
	case "schedule skip":
		err = c.schedSkip(pos[0], *why, *undo, stdout)
	case "schedule pause":
		err = c.schedPause(pos[0], *until, *why, stdout)
	case "schedule stop", "schedule stop-waiting", "schedule resume":
		err = c.schedule(strings.TrimPrefix(cmd, "schedule "), pos, *why, *anyway, stdout)
	case "agent pause", "agent resume", "agent quarantine":
		err = c.hold(strings.TrimPrefix(cmd, "agent "), pos[0], *until, *why, *end, stdout)
	case "runs":
		err = c.runs(pos[0], which, stdout, stderr)
	case "run":
		return c.start(pos[0], pos[1], *why, *detach, stdout, stderr)
	case "watch":
		var result string
		result, err = c.follow(pos[0], pos[1], stdout)
		if err == nil {
			return exitFor(result)
		}
	case "abort":
		err = c.post(fmt.Sprintf("/api/v1/agents/%s/runs/%s/abort", url.PathEscape(pos[0]), url.PathEscape(pos[1])), *why, nil)
		if err == nil {
			fmt.Fprintf(stdout, "asked %s to abort %s; upkeepctl watch %s %s says what became of it\n", pos[0], pos[1], pos[0], pos[1])
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl:", err)
		return 1
	}
	return 0
}

const there = "On the machine itself, root asks the agent: sudo upkeep "

// forLimit is forUpkeep for the flag that only upkeep has.
func forLimit(args []string) string {
	const flag = "--ignore-reboot-limit"
	job := "JOB"
	for i, a := range args[1:] {
		if !strings.HasPrefix(a, "-") && !strings.HasSuffix(args[i], "-reason") {
			job = a
		}
	}
	if args[0] != "run" || !slices.Contains(args, flag) {
		return ""
	}
	return "the Upkeep server can't go over a machine's reboot limit. " + there + "run " + job + " " + flag
}

// ownCommands are those that upkeep and upkeep-server have, each about its own files.
var ownCommands = []string{"check-config", "key", "add", "certificates"}

// forUpkeep says how root on a machine asks its agent, to somebody who gives upkeepctl the arguments of upkeep.
func forUpkeep(cmd string, pos []string) string {
	switch {
	case cmd == "status":
		return "upkeepctl agents has the status of each machine. " + there + cmd
	case cmd == "unblock":
		return "the Upkeep server can't do this. " + there + cmd
	case cmd == "lease":
		return "the Upkeep server can't do this. " + there + strings.Join(append([]string{cmd}, pos...), " ")
	case slices.Contains(ownCommands, cmd):
		return "each machine does this for itself. On an agent's machine: sudo upkeep " + cmd + ". On the server's: sudo upkeep-server " + cmd
	case cmd == "run" && len(pos) == 1:
		return "takes AGENT and JOB. " + there + "run " + pos[0]
	case (cmd == "watch" || cmd == "abort") && len(pos) == 0:
		return "takes AGENT and RUN. " + there + cmd
	}
	return ""
}

// parse reads flags before, between and after the arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}

type client struct {
	base  string
	token string
	mine  bool   // the token is of a sign-in, and not an API token
	root  bool   // it asks the server on this machine, on root's socket
	login string // who logged in and is root, then
	ca    string // the file with the CA that checks the server's certificate, if there is one
	http  *http.Client
}

// home is a file of whoever runs this. A service of systemd's may have no HOME: the account has a directory all the same.
func home(name string) string {
	h := os.Getenv("HOME")
	if h == "" {
		if u, err := account(); err == nil {
			h = u.HomeDir
		}
	}
	if h == "" {
		return ""
	}
	return filepath.Join(h, ".config", "upkeep", name)
}

// account is whoever runs this. Tests replace it.
var account = func() (*user.User, error) { return user.LookupId(strconv.Itoa(os.Geteuid())) }

// newClient is a client with what says who asks: the API token of UPKEEP_TOKEN_FILE, or the sign-in, or the usual API token. Root who
// names no server asks the one on this machine, which needs none of them.
func newClient(stderr io.Writer) (*client, error) {
	base, fromEnv, err := address()
	if err != nil {
		return nil, err
	}
	tokenFile, named := os.LookupEnv("UPKEEP_TOKEN_FILE")
	if named && tokenFile == "" { // or a script whose variable is empty would ask as somebody else than it means
		return nil, errors.New("UPKEEP_TOKEN_FILE is set, and empty: give it the file with the API token, or unset it")
	}
	here := isSocket(socket)
	switch {
	case base != "":
	case !isRoot():
		return nil, noServer(here)
	case named:
		return nil, errors.New("UPKEEP_TOKEN_FILE names a token, and nothing says for which server: name it in UPKEEP_SERVER. Or unset UPKEEP_TOKEN_FILE, " +
			"to ask the server on this machine as root")
	default:
		if s, err := readSession(home("session")); err == nil && isTerminal(stderr) {
			fmt.Fprintf(stderr, "upkeepctl: this asks the server on this machine, as root. Your sign-in to %s isn't used\n", s.Server)
		}
		return newRootClient()
	}
	c, err := connect(base)
	if err != nil {
		return nil, err
	}
	if here && isRoot() && isTerminal(stderr) { // who types this may think of the server that they are on
		says := home("server")
		if fromEnv {
			says = "UPKEEP_SERVER"
		}
		fmt.Fprintf(stderr, "upkeepctl: this asks %s, as %s says. Without that address, root asks the server on this machine, and needs no token\n", c.base, says)
	}
	path := tokenFile
	if !named {
		if path = home("session"); path == "" {
			return nil, errors.New(noHome + ": name the file with the API token in UPKEEP_TOKEN_FILE")
		}
		if _, err := os.Lstat(path); err == nil {
			s, err := readSession(path)
			if err == nil && s.Server != c.base {
				err = fmt.Errorf("you are signed in to %s, and this is for %s: sign in there with upkeepctl sign-in, or upkeepctl sign-out to use an API token", s.Server, c.base)
			}
			c.mine, c.token = true, s.Token
			return c, err
		}
		path = home("token")
		usual, err := usualServer()
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(path); err == nil && usual == "" {
			return nil, fmt.Errorf("the API token in %s is sent only to the server that %s names, and there is no address in that. If the token is for %s, write that "+
				"there, or name the token's file in UPKEEP_TOKEN_FILE", path, home("server"), c.base)
		} else if err == nil && usual != c.base {
			return nil, fmt.Errorf("the API token in %s is for %s, which %s names, and UPKEEP_SERVER names %s: put the token for that one in a "+
				"file of its own and name it in UPKEEP_TOKEN_FILE, or sign in there with upkeepctl sign-in", path, usual, home("server"), c.base)
		}
	}
	c.token, err = readSecret(path)
	return c, err
}

// usualServer is the address in ~/.config/upkeep/server, or "" if there is none.
func usualServer() (string, error) {
	file := home("server")
	if file == "" { // it could name another server than the one on this machine
		return "", errors.New(noHome + ": say in HOME where .config/upkeep is, or name the server in UPKEEP_SERVER")
	}
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return trimmed(string(data)), nil
}

const noHome = "HOME isn't set, and this account has no directory in /etc/passwd"

func trimmed(base string) string { return strings.TrimRight(strings.TrimSpace(base), "/") }

// address is the server's address that the environment or the config names, or "" if neither does.
func address() (base string, fromEnv bool, err error) {
	if base, set := os.LookupEnv("UPKEEP_SERVER"); set {
		if base = trimmed(base); base == "" { // a script whose variable is empty would ask another server than it means
			return "", true, errors.New("UPKEEP_SERVER is set, and empty: give it the server's address, or unset it")
		}
		return base, true, nil
	}
	base, err = usualServer()
	return base, false, err
}

// connect is a client for this server that nobody is known by yet.
func connect(base string) (*client, error) {
	base = strings.TrimRight(base, "/")
	if u, err := url.Parse(base); base == "" || err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("UPKEEP_SERVER, or ~/.config/upkeep/server, isn't the server's address, such as https://upkeep01.infra.example.com:9443")
	}
	if u, _ := url.Parse(base); u.User != nil { // not shown: there may be a password in it
		return nil, errors.New("UPKEEP_SERVER, or ~/.config/upkeep/server, has a user in the server's address: upkeepctl shows who it is with a sign-in or a token")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	ca := os.Getenv("UPKEEP_CA")
	if ca == "" {
		ca = home("ca.pem")
	}
	if pem, err := os.ReadFile(ca); err == nil {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s has no certificate", ca)
		}
		if cfg.VerifyConnection, err = notRevoked(pem, filepath.Join(filepath.Dir(ca), "crl.pem")); err != nil {
			return nil, err
		}
	} else if os.Getenv("UPKEEP_CA") != "" {
		return nil, err
	} else {
		ca = "" // the system's CAs check it
	}
	// No redirect is followed: the token, or a code, would go along to where it points.
	dial := &net.Dialer{Timeout: 10 * time.Second}
	return &client{base: base, ca: ca, http: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ResponseHeaderTimeout: 60 * time.Second,
		DialContext: dial.DialContext, TLSHandshakeTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// notRevoked looks whether the server's certificate was revoked, by the CRL beside the CA's certificate; without one, nothing
// does. It comes after the check that every TLS client makes, and before anything is sent.
func notRevoked(caPEM []byte, path string) (func(tls.ConnectionState) error, error) {
	crl, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ca, err := identity.ReadCA(caPEM)
	if err == nil {
		err = ca.ReadCRL(crl)
	}
	if err != nil {
		return nil, fmt.Errorf("%s, which says what the CA beside it has revoked, can't be used: %w. Take crl.pem again from the CA's folder", path, err)
	}
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the server has no certificate")
		}
		err := ca.CheckRevoked(cs.PeerCertificates[0])
		if errors.As(err, new(*identity.RevokedError)) {
			return fmt.Errorf("the server's certificate is revoked, by %s: whoever answers there may not be the Upkeep server any more, so "+
				"nothing was sent to it", path)
		} else if err != nil {
			return fmt.Errorf("nobody can say whether the server's certificate was revoked, by %s: %w. Take crl.pem again from the CA's folder", path, err)
		}
		return nil
	}, nil
}

// readSecret reads the API token from a file that only its owner can read, as ssh reads a key.
func readSecret(path string) (string, error) {
	data, err := readOwn(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the API token: %w; sign in with upkeepctl sign-in, or set UPKEEP_TOKEN_FILE, or put it there", err)
	} else if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" || strings.ContainsAny(secret, " \t\r\n") {
		return "", fmt.Errorf("%s doesn't hold one API token", path)
	}
	return secret, nil
}

// readOwn reads a file that only its owner can read.
func readOwn(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by others than you (mode %04o); chmod 600 it", path, fi.Mode().Perm())
	}
	return os.ReadFile(path)
}

// errEnded is a sign-in that the server doesn't take any more.
var errEnded = errors.New("you aren't signed in any more: run upkeepctl sign-in again, or upkeepctl sign-out to use the API token in ~/.config/upkeep/token")

func (c *client) do(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.root {
		req.Header.Set(server.LoginHeader, c.login)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.noAnswer(err)
	}
	resp.Body = &atMost{resp.Body, maxAnswer}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		if to, err := resp.Location(); err == nil && resp.StatusCode < 400 {
			why := "Set UPKEEP_SERVER, or ~/.config/upkeep/server, to the server's own address"
			if to.Host == req.URL.Host {
				why = "Is a name in the command empty, or does a proxy in front of the server ask for a sign-in?"
			}
			return nil, fmt.Errorf("%s sends upkeepctl on to %q, and it doesn't go there: what it sends is for the Upkeep server only. %s",
				c.base, to.Scheme+"://"+to.Host+to.EscapedPath(), why)
		}
		if c.mine && resp.StatusCode == http.StatusUnauthorized {
			return nil, errEnded
		}
		var e struct {
			Error    string   `json:"error"`
			Problems []string `json:"problems"`
		}
		_ = decode(io.LimitReader(resp.Body, 1<<20), &e)
		switch {
		case len(e.Problems) > 0:
			e.Error = "the schedules weren't changed:\n  " + strings.Join(e.Problems, "\n  ")
		case e.Error == "":
			e.Error = text.Line(resp.Status)
		}
		return nil, errors.New(e.Error)
	}
	return resp, nil
}

// These are far more than any answer has but a run's messages. Whoever has the server's process mustn't be able to take the memory of
// root's machine, also not with a few bytes that stand for much.
const (
	maxAnswer  = 64 << 20
	maxTokens  = 3_000_000 // names, values and brackets
	maxEntries = 100_000   // in one list
)

// atMost is an answer that may be so long and no longer.
type atMost struct {
	io.ReadCloser
	left int
}

func (a *atMost) Read(p []byte) (int, error) {
	n, err := a.ReadCloser.Read(p[:min(len(p), a.left+1)])
	if a.left -= n; a.left < 0 {
		return 0, fmt.Errorf("the server's answer is longer than %d MB, so it isn't read", maxAnswer>>20)
	}
	return n, err
}

// noAnswer says what to do about a certificate that isn't from the CA that this uses, and about an address without a port.
func (c *client) noAnswer(err error) error {
	if c.root {
		return notHere(err)
	}
	err = c.unknownCA(err)
	dial, name := (*net.OpError)(nil), (*net.DNSError)(nil)
	if u, perr := url.Parse(c.base); perr == nil && u.Port() == "" && errors.As(err, &dial) && dial.Op == "dial" && !errors.As(err, &name) {
		return fmt.Errorf("%w. %s has no port, which means 443: the Upkeep server is on 9443 unless people.listen in server.yaml says otherwise", err, c.base)
	}
	return err
}

// unknownCA says what to do about a certificate that isn't from the CA that this uses. The CA alone checks the server, so that no
// other can stand in for it; a server with people.tls has a certificate from another.
func (c *client) unknownCA(err error) error {
	err = said{err}
	if unknown := (x509.UnknownAuthorityError{}); c.ca == "" || !errors.As(err, &unknown) {
		return err
	}
	return fmt.Errorf("%w: the server's certificate isn't from the CA in %s. If the server has people.tls, its "+
		"certificate is from a CA that the system knows: remove %s, or set UPKEEP_CA to that CA's certificate. If the Upkeep "+
		"CA was replaced, put the new one's certificate there", err, c.ca, c.ca)
}

// said is an error with words from the other end in it, such as the names in its certificate, as one line of text.
type said struct{ error }

func (e said) Error() string { return text.Line(e.error.Error()) }
func (e said) Unwrap() error { return e.error }

// decode reads an answer of the server's. Every text in it is one line without what a terminal would take for more than text:
// scripts, agents and people said it, and the server isn't always the one that it should be. So whatever is printed of it is safe.
func decode(r io.Reader, v any) error {
	answer, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if !utf8.Valid(answer) {
		return errors.New("the server's answer isn't text, so it isn't read")
	}
	if err := count(answer); err != nil {
		return err
	}
	var all any
	d := json.NewDecoder(bytes.NewReader(answer))
	d.UseNumber()
	if err := d.Decode(&all); err != nil {
		return err
	}
	var data bytes.Buffer
	e := json.NewEncoder(&data)
	e.SetEscapeHTML(false) // it makes six bytes of one
	if err := e.Encode(lines(all)); err != nil {
		return err
	}
	return json.Unmarshal(data.Bytes(), v)
}

// count refuses an answer that has too much in it, and one that it can't read to its end.
func count(answer []byte) error {
	d := json.NewDecoder(bytes.NewReader(answer))
	d.UseNumber() // as decode: else a number that is too large would end the count here, and not there
	tooMuch := errors.New("the server's answer has more in it than an Upkeep server says, so it isn't read")
	var open []int // how many entries each open list has so far; an object's names and values are only counted in all
	for range maxTokens {
		t, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if t == json.Delim(']') || t == json.Delim('}') {
			open = open[:len(open)-1]
			continue
		}
		if n := len(open) - 1; n >= 0 {
			if open[n]++; open[n] > maxEntries {
				return tooMuch
			}
		}
		switch t {
		case json.Delim('['):
			open = append(open, 0)
		case json.Delim('{'):
			open = append(open, math.MinInt)
		}
	}
	return tooMuch
}

// lines is what JSON stands for, with each of its texts as a line.
func lines(v any) any {
	switch v := v.(type) {
	case string:
		return text.Line(v)
	case []any:
		for i := range v {
			v[i] = lines(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = lines(v[k])
		}
	}
	return v
}

func (c *client) get(path string, v any) error {
	resp, err := c.do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decode(resp.Body, v)
}

func (c *client) post(path, why string, v any) error { return c.postWith(path, why, nil, v) }

// postWith is post with more than the reason, such as until when.
func (c *client) postWith(path, why string, more map[string]any, v any) error {
	if strings.TrimSpace(why) == "" {
		return errors.New("--reason is needed: every action says why, for the audit log")
	}
	all := map[string]any{"reason": why}
	maps.Copy(all, more)
	body, _ := json.Marshal(all)
	resp, err := c.do(http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if v == nil {
		return nil
	}
	return decode(resp.Body, v)
}

// hold has the schedules skip an agent, or the server refuse it, or ends that.
func (c *client) hold(what, agent, until, why string, end bool, stdout io.Writer) error {
	path, said := "/"+what, map[string]string{"pause": "the schedules skip %s until somebody resumes it; a run that goes on finishes",
		"resume": "the schedules include %s again", "quarantine": "the server refuses %s until an admin ends that with --end; if its key " +
			"may be stolen, revoke its certificate too"}[what]
	if what == "quarantine" && end {
		path, said = "/quarantine/end", "%s may connect again"
	}
	var more map[string]any
	if until != "" {
		said = "the schedules skip %s until " + until + " by the server's clock, or until somebody resumes it before; a run that goes on finishes"
		more = map[string]any{"until": until}
	}
	if err := olderFor("--until", "until", c.postWith("/api/v1/agents/"+url.PathEscape(agent)+path, why, more, nil)); err != nil {
		return err
	}
	fmt.Fprintf(stdout, said+"\n", agent)
	return nil
}

func (c *client) agents(job string, stdout, stderr io.Writer) error {
	var r server.AgentsAnswer
	path := "/api/v1/agents"
	if job != "" {
		path += "?job=" + url.QueryEscape(job)
	}
	if err := c.get(path, &r); err != nil {
		return err
	}
	if r.Job != job { // it would be all agents, each with the last run of any job
		return errors.New("the Upkeep server is older than this upkeepctl and can't list the agents by --job: update the server, or leave --job out")
	}
	for _, a := range r.Agents {
		said := says(a)
		if job != "" {
			said = append(said, ofJob(a, job)...)
		}
		fmt.Fprintf(stdout, "%-40s %s\n", a.Name, strings.Join(said, "; "))
	}
	if job != "" && len(r.Agents) == 0 {
		fmt.Fprintf(stderr, "no agent is known to have the job %s\n", job)
	}
	for _, x := range []struct {
		names []string
		what  string
	}{{r.Without, "don't have the job"}, {r.Unknown, "may have it, as the server doesn't know their configs"}} {
		if len(x.names) > 0 {
			fmt.Fprintf(stderr, "%d %s: %s\n", len(x.names), x.what, strings.Join(x.names, ", "))
		}
	}
	return nil
}

// facts prints what each job last reported, on one agent or on all, the value last, as it may be long.
func (c *client) facts(agent, job string, stdout, stderr io.Writer) error {
	of := map[string][]server.AgentFact{}
	if agent != "" {
		var r server.AgentFactsAnswer
		if err := c.get("/api/v1/agents/"+url.PathEscape(agent)+"/facts", &r); err != nil {
			return err
		}
		of[""] = r.Facts
	} else {
		var r server.FactsAnswer
		if err := c.get("/api/v1/facts", &r); err != nil {
			return err
		}
		for a, jobs := range r.Agents {
			for j, facts := range jobs {
				for key, value := range facts {
					from, ok := r.From[a][j][key]
					if !ok {
						return errors.New("the Upkeep server is older than this upkeepctl and can't say which run reported a fact: update the server")
					}
					of[a] = append(of[a], server.AgentFact{Job: j, Key: key, Value: value, Run: from.Run, At: from.At, Old: from.Old})
				}
			}
		}
	}
	out, n := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0), 0
	for _, a := range slices.Sorted(maps.Keys(of)) {
		slices.SortFunc(of[a], func(x, y server.AgentFact) int { return cmp.Or(cmp.Compare(x.Job, y.Job), cmp.Compare(x.Key, y.Key)) })
		for _, f := range of[a] {
			if job != "" && f.Job != job {
				continue
			}
			if n++; a != "" {
				fmt.Fprintf(out, "%s\t", text.Line(a))
			}
			old := ""
			if f.Old {
				old = ", not reported since"
			}
			fmt.Fprintf(out, "%s\t%s\t%s at %s%s\t%s\n", text.Line(f.Job), text.Line(f.Key), text.Line(f.Run), stamp(f.At), old, text.Line(f.Value))
		}
	}
	if n == 0 {
		fmt.Fprintln(stderr, "no fact was reported"+map[bool]string{true: " by the job " + job}[job != ""])
	}
	return out.Flush()
}

// ofJob says when a job last ran on the agent, when it last succeeded and when it runs next.
func ofJob(a server.AgentInfo, job string) []string {
	last, success, next := "never ran", "never succeeded", "not scheduled"
	if r := a.Last; r != nil {
		last = "last run " + r.Run + " " + r.Result + " at " + stamp(r.Ended)
		if a.LastReboot == "done" {
			last += ", rebooted since"
		}
	}
	if r := a.LastSuccess; r != nil {
		success = "last success " + r.Run + " at " + stamp(r.Ended)
	}
	if a.RunsUnknown != "" {
		last, success = "", "" // says has that they are unknown
	}
	if len(a.Next) > 0 {
		switch n := a.Next[0]; {
		case a.Status == "blocked" && n.Lease:
			next = "next: none while the agent is blocked"
		case n.Waits > 0:
			next = fmt.Sprintf("next now: waiting in schedule %s #%d", n.Schedule, n.Waits)
		case strings.HasPrefix(n.Off, "agent "):
			next = "next: none while the " + strings.Replace(n.Off, "agent ", "agent is ", 1)
		case n.Off != "":
			next = "next: none while schedule " + n.Schedule + " is " + n.Off
		case n.At > 0:
			next = "next at " + stamp(n.At)
		}
	}
	return slices.DeleteFunc([]string{last, success, next}, func(s string) bool { return s == "" })
}

// says are the agent's status with why, and then what else the server knows of it.
func says(a server.AgentInfo) []string {
	state, parts := a.Status, []string(nil)
	// also says what the agent said of itself beside its status: right after it when that is what the status is.
	also := func(is, what, rest string) {
		if a.Status == is {
			state += " " + rest
		} else {
			parts = append(parts, what+" "+rest)
		}
	}
	switch {
	case state == "": // a server from before the page says only whether it is connected
		state = map[bool]string{true: "online", false: "lost"}[a.Connected]
	case a.Status == "running" && a.Running != nil:
		state += " " + a.Running.Run
	case a.NeverConnected:
		state += ", never connected"
	case a.Status == "lost" && a.LostSince > 0:
		state += " since " + stamp(a.LostSince)
	case a.Status == "down" && a.DownSince > 0:
		state += ", rebooting since " + stamp(a.DownSince)
	case a.Status == "config differs" && a.Outside:
		state += ": it says that it is in group " + a.DiffersIn + ", and none of that group's members names it"
	case a.Status == "config differs" && a.DiffersIn != "":
		state += ": group " + a.DiffersIn + "'s members have different group configs; see upkeepctl config on each"
	}
	if q := a.Quarantined; q != nil {
		also("quarantined", "quarantined", "by "+q.By+since(q.At)+": "+q.Reason)
	}
	if p := a.Paused; p != nil {
		also("paused", "paused", "by "+p.By+since(p.At)+untilT(p.Until)+": "+p.Reason)
	}
	held := len(parts) // what follows is what the agent said
	if b := a.Blocked; len(b) > 0 {
		rest := "by " + b[0].Run + since(b[0].Since) + ": " + b[0].Why
		if more := len(b) - 1 + a.MoreBlocked; more > 0 {
			rest += fmt.Sprintf(" (and by %d more)", more)
		}
		also("blocked", "blocked", rest)
	}
	if r := a.Reboot; r != nil {
		rest := "for step " + r.Step + " of " + r.Run + since(r.Since)
		if r.Window != "" {
			rest += ", may reboot " + r.Window
		}
		also("reboot pending", "reboot pending", rest)
	}
	if e := a.Expires; e != nil && a.Status == "certificate expires" {
		state += ": " + certWord[e.Use] + " on " + stamp(e.Until)
	} else if e != nil {
		parts = append(parts, certWord[e.Use]+" expires on "+stamp(e.Until))
	}
	if l := a.Lease; l != nil && l.Held {
		parts = append(parts, "has the group's lease for "+l.Run+since(l.Since))
	} else if l != nil && l.Waits != "" {
		parts = append(parts, "asks for the group's lease for "+l.Run+": "+l.Waits)
	} else if l != nil {
		parts = append(parts, "asks for the group's lease for "+l.Run)
	}
	if len(parts) > held && a.SaidAt > 0 {
		parts[held] = "as it said at " + stamp(a.SaidAt) + ": " + parts[held]
	}
	if a.StateUnknown != "" {
		also("state unknown", "its own state unknown", "("+a.StateUnknown+")")
	}
	if a.RunsUnknown != "" {
		also("runs unknown", "its runs unknown", "("+a.RunsUnknown+")")
	}
	return append([]string{state}, parts...)
}

// certWord names the certificate an agent says will expire soon.
var certWord = map[string]string{"connection": "its connection certificate", "lease": "its certificate for lease messages",
	"ca": "the CA's certificate"}

func stamp(ms int64) string { return time.UnixMilli(ms).Local().Format(time.DateTime) }

// since is " since" a time, or nothing for one that the agent didn't know, which it says as 0.
func since(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return " since " + stamp(ms)
}

// untilT is " until" a pause's end, or nothing for one without. It names the zone, as whoever gave the end went by the server's clock.
func untilT(ms int64) string {
	if ms == 0 {
		return ""
	}
	return " until " + time.UnixMilli(ms).Local().Format("2006-01-02 15:04 MST")
}

// placeText is what the last part of a list says as more: a time in Unix milliseconds, and what stood there. 17.2.2026 isn't one: only
// a run, which goes by its machine's clock, may have such an early time.
var placeText = regexp.MustCompile(`^([0-9]{1,16}\.1\.[^ /]+/[^ /]+|[0-9]{13,16}\.[02]\.[0-9]+)$`)

// checkBefore checks what --before says: a run's number for a schedule's runs, else a day or what the last part of the list said.
func checkBefore(cmd string, which url.Values) error {
	before := which.Get("before")
	if cmd == "schedule runs" {
		n := strings.TrimPrefix(before, "#")
		if i, err := strconv.ParseUint(n, 10, 64); err != nil || i == 0 {
			return errors.New("--before is the number of a run here, such as 55")
		}
		which.Set("before", n)
		return nil
	}
	if _, err := time.Parse(time.DateOnly, before); err != nil && !placeText.MatchString(before) {
		return errors.New("--before is a day such as 2026-12-17, or what the last part of the list said")
	}
	return nil
}

// from puts the start of the day in --before in its place, by the clock of loc.
func from(which url.Values, loc *time.Location) {
	if day, err := time.ParseInLocation(time.DateOnly, which.Get("before"), loc); err == nil {
		which.Set("before", strconv.FormatInt(day.UnixMilli(), 10))
	}
}

// errOlder is for an answer that has what wasn't asked for: a server from before these questions gives the latest of all.
var errOlder = errors.New("the Upkeep server is older than this upkeepctl and can't list by --result or --before: update the server, or leave them out")

// isBefore says whether a time, or a schedule's run, is one that --before asked for. Beside a place in a list others have the same time.
func isBefore(n int64, which url.Values) bool {
	if !which.Has("before") {
		return true
	}
	text, _, place := strings.Cut(which.Get("before"), ".")
	before, err := strconv.ParseInt(text, 10, 64)
	return err == nil && (n < before || place && n == before)
}

// ended says whether a run's result, or none while it goes on, is one that --result asked for. With unknown the server gives each that it
// doesn't know itself: which one that may be isn't known here, but none of those that servers have always had.
func ended(result string, which url.Values) bool {
	asked := strings.Split(which.Get("result"), ",")
	return !which.Has("result") || slices.Contains(asked, result) ||
		slices.Contains(asked, "unknown") && !slices.Contains([]string{"", "succeeded", "nothing to do", "reboot pending", "failed", "blocked", "deferred", "aborted"}, result)
}

// goesOn says how to get the next part of a list, beside what was asked for, or what there is none of. It does so on stderr: what reads
// the list needn't skip it.
func goesOn(n int, more, none string, stderr io.Writer) {
	if more != "" {
		fmt.Fprintln(stderr, "there are older ones: --before", text.Line(more))
	} else if n == 0 {
		fmt.Fprintln(stderr, none)
	}
}

// with says which part of a list was asked for, by its flags.
func with(which url.Values) string {
	flags := ""
	for _, name := range []string{"job", "result", "before"} {
		if which.Has(name) {
			flags += " --" + name + " " + strconv.Quote(which.Get(name))
		}
	}
	if flags != "" {
		return " with" + flags
	}
	return ""
}

func (c *client) runs(agent string, which url.Values, stdout, stderr io.Writer) error {
	var r server.RunsAnswer
	none := agent + " has no runs" + with(which)
	from(which, time.Local)
	if err := c.get("/api/v1/agents/"+url.PathEscape(agent)+"/runs?"+which.Encode(), &r); err != nil {
		return err
	}
	for _, x := range r.Runs {
		if !isBefore(x.Started, which) || !ended(x.Result, which) {
			return errOlder
		}
	}
	defer goesOn(len(r.Runs), r.More, none, stderr)
	for _, x := range r.Runs {
		result := x.Result
		if result == "" {
			result = "running"
		}
		fmt.Fprintf(stdout, "%-24s %s  %s\n", x.Run, time.UnixMilli(x.Started).Local().Format(time.DateTime), result)
	}
	return nil
}

func (c *client) start(agent, job, why string, detach bool, stdout, stderr io.Writer) int {
	var r server.AskedAnswer
	err := c.post(fmt.Sprintf("/api/v1/agents/%s/jobs/%s/run", url.PathEscape(agent), url.PathEscape(job)), why, &r)
	if err != nil {
		fmt.Fprintf(stderr, "upkeepctl: %s didn't start %s: %v\n", agent, job, err)
		return 1
	}
	fmt.Fprintf(stdout, "%s started %s\n", agent, r.Run)
	inFreeze(r.Frozen, stdout)
	if detach {
		return 0
	}
	result, err := c.follow(agent, r.Run, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl:", err)
		return 1
	}
	return exitFor(result)
}

// follow writes a run's messages as they come, until it has ended, and says how it ended. When the server's answer
// ends with nothing new, it asks again after a while, longer each time.
func (c *client) follow(agent, run string, stdout io.Writer) (string, error) {
	from, pause := uint64(1), time.Duration(0)
	for {
		time.Sleep(pause)
		before := from
		resp, err := c.do(http.MethodGet, fmt.Sprintf("/api/v1/agents/%s/runs/%s/messages?follow=1&from=%d", url.PathEscape(agent),
			url.PathEscape(run), from), nil)
		if err != nil {
			return "", err
		}
		s := bufio.NewScanner(resp.Body)
		s.Buffer(make([]byte, 64<<10), 1<<20)
		for s.Scan() && s.Err() == nil { // else this is half a line: the connection broke, or this is more than one answer may have
			var m server.Msg
			if err := decode(bytes.NewReader(s.Bytes()), &m); err != nil {
				resp.Body.Close()
				return "", err
			}
			from = m.N + 1
			at := time.UnixMilli(m.At).Local().Format(time.TimeOnly)
			if m.Command > 0 {
				fmt.Fprintf(stdout, "%s   %s\n", at, m.Text)
			} else {
				fmt.Fprintf(stdout, "%s == %s\n", at, m.Text)
			}
			if m.Result != "" {
				resp.Body.Close()
				return m.Result, nil
			}
		}
		resp.Body.Close() // the server ends a follow after hours too: ask again from where it was
		if from == before {
			pause = min(max(2*pause, time.Second), 30*time.Second)
		} else {
			pause = 0
		}
	}
}

// exitFor is upkeepctl's exit code for a run's result.
func exitFor(result string) int {
	switch result {
	case "succeeded", "nothing to do", "reboot pending":
		return 0
	}
	return 1
}

// token makes a new API token in a file that only its owner can read, and says the lines server.yaml needs for it: its
// SHA-256, never the token.
func token(name, role, expires, out string, stdout, stderr io.Writer) int {
	if why := server.TokenProblem(name, role); why != "" {
		fmt.Fprintln(stderr, "upkeepctl token:", why)
		return 2
	}
	end, err := time.Parse(time.DateOnly, expires)
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl token: --expires is a date, such as 2027-06-30: every token has an end")
		return 2
	}
	if !end.After(time.Now()) {
		fmt.Fprintf(stderr, "upkeepctl token: --expires is %s, and the token works until the day before it: give a later day\n", expires)
		return 2
	}
	if out == "" {
		fmt.Fprintln(stderr, "upkeepctl token: --out is the file to write it to; it is never printed")
		return 2
	}
	b := make([]byte, 32)
	rand.Read(b)
	secret := base64.RawURLEncoding.EncodeToString(b)
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		fmt.Fprintf(stderr, "upkeepctl token: %s is there already. If nobody needs the token in it, delete it and run this again, or give another --out\n", out)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl token:", err)
		return 1
	}
	if _, err := f.WriteString(secret + "\n"); err != nil || f.Close() != nil {
		fmt.Fprintln(stderr, "upkeepctl token: can't write", out)
		return 1
	}
	sum := sha256.Sum256([]byte(secret))
	fmt.Fprintf(stdout, "The token is in %s. Add this to people.tokens in the server's server.yaml:\n\n"+
		"    - name: %s\n      role: %s\n      sha256: %s\n      expires: %q\n", out, name, role, hex.EncodeToString(sum[:]), expires)
	return 0
}
