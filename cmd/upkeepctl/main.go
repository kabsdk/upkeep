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
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/keys"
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
  upkeepctl run AGENT JOB --reason TEXT [--detach] [--despite-pause] [--despite-freeze]
                                                     ask the agent to run a job, and follow it
  upkeepctl watch AGENT RUN                          follow a run, such as patch-15, from its start
  upkeepctl abort AGENT RUN --reason TEXT            ask the agent to abort a run
  upkeepctl facts [AGENT] [--job JOB]                what each job last reported on the agent, or on all: the job, the fact, the
                                                     run that reported it and when, and the value
  upkeepctl config AGENT                             what the agent said of its config: its group and jobs
  upkeepctl config AGENT RUN                         the config file that a run began with, such as patch-15
  upkeepctl agent pause AGENT [--job JOB] --reason TEXT [--until TIME]
                                                     have the schedules skip the agent, or only that job on it, until then or until
                                                     somebody resumes it
  upkeepctl agent resume AGENT [--job JOB] --reason TEXT
                                                     have the schedules include it again; without --job, all its jobs
  upkeepctl agent quarantine AGENT --reason TEXT [--end [--same-key]]
                                                     drop the agent's connection and refuse it; --end lets it in again

  upkeepctl schedules                                the schedules, when each starts next, and what goes on with it
  upkeepctl schedules get                            the schedules and the freezes as JSON, to change and put back
  upkeepctl schedules check FILE                     what putting that file back would change, and what is wrong with it
  upkeepctl schedules put FILE --reason TEXT         put back what get wrote, changed; - reads it from stdin
  upkeepctl schedules changes [--before DATE]        who changed the schedules, when, why and what
  upkeepctl schedule runs NAME [--before RUN]        a schedule's runs, the latest first, with each agent's turn
  upkeepctl schedules coming                         what starts in the next seven days, and what may be in its way
  upkeepctl schedule now NAME                        what a run of the schedule would do now: on which agents, and why not on others
  upkeepctl schedule run NAME --reason TEXT [--at TIME] [--despite-pause] [--despite-freeze]
                                                     start a run of the schedule now, or once at that time
  upkeepctl schedule run NAME --reason TEXT --undo
                                                     do not start the one that somebody asked for with --at
  upkeepctl schedule skip NAME --reason TEXT [--undo]
                                                     skip the schedule's next start; --undo makes it after all
  upkeepctl schedule stop NAME RUN --reason TEXT     stop the run: the agents that run finish, and no other starts
  upkeepctl schedule stop-waiting NAME RUN --reason TEXT
                                                     wait no more for the agents of a stopped run: each counts as lost
  upkeepctl schedule pause NAME --reason TEXT [--until TIME]
                                                     start no run by itself, until then or until somebody resumes it
  upkeepctl schedule resume NAME --reason TEXT [--anyway]
                                                     end the pause; --anyway ends a block without the job's success
  upkeepctl sign-in                                  use upkeepctl as yourself: with a code that the web interface
                                                     gives you
  upkeepctl sign-out                                 end that
  upkeepctl token NAME --role ROLE --expires DATE --out FILE
                                                     make an API token in FILE, and say what server.yaml needs
  upkeepctl key agent NAME --out FILE                make a key for the machine NAME in FILE, to keep and to put on that
                                                     machine, and print the key's line for the list of machines
  upkeepctl key server NAME --out FILE [--pem FILE]  the same for an Upkeep server; --pem also writes what other programs,
                                                     such as a proxy, trust that Upkeep server by
  upkeepctl version

Where the Upkeep server is, and how upkeepctl knows it:
  UPKEEP_SERVER       https://upkeep01.infra.example.com:9443 and behind it, after a space, the hash of the server's key, as
                      sudo upkeep-server key prints it there. Without a hash the system's CAs check the server, as for
                      one with people.tls. (Default: what ~/.config/upkeep/server says, on one line too; without either,
                      root on the server's machine asks that server, as an admin and without a token)
  UPKEEP_TOKEN_FILE   an API token, in a file only you can read (default: your sign-in, or else ~/.config/upkeep/token, which
                      is for the server in ~/.config/upkeep/server and is sent to no other)

A long list comes a part at a time, and says on stderr which --before gives the next part. A date is a day such as 2026-12-17:
--before gives what was before it. A TIME for --until and --at is such as "2026-12-30 08:00", by the Upkeep server's clock.

run and schedule run start nothing that somebody has paused, and nothing in a freeze, unless --despite-pause or --despite-freeze
says that they may. A schedule that is blocked starts nothing either way.

run and watch exit 0 when the run succeeded, had nothing to do, or waits for a reboot, and 1 otherwise; run --detach and
abort, 0 once the agent was asked. Any command exits 1 when it fails, and 2 when it was called wrongly, or has no server
or token that it can use.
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
	detach := fs.Bool("detach", false, "do not follow the run")
	role := fs.String("role", "operator", "viewer, operator or admin")
	expires := fs.String("expires", "", "the date the token stops working, such as 2027-06-30")
	out := fs.String("out", "", "the file to write the token or the key to")
	pemOut := fs.String("pem", "", "with key server: the file to write what other programs trust that Upkeep server by")
	anyway := fs.Bool("anyway", false, "resume a blocked schedule without the job's success")
	end := fs.Bool("end", false, "end an agent's quarantine")
	sameKey := fs.Bool("same-key", false, "with --end: nobody else can have the key that the agent had before the quarantine")
	until := fs.String("until", "", "when the pause ends, by the Upkeep server's clock, such as \"2026-12-30 08:00\"")
	despitePause := fs.Bool("despite-pause", false, "start it though somebody has paused it")
	despiteFreeze := fs.Bool("despite-freeze", false, "start it though there is a freeze")
	at := fs.String("at", "", "when to start the run, by the Upkeep server's clock, such as \"2026-12-30 23:00\"")
	undo := fs.Bool("undo", false, "make the start that was to be skipped, or do not start the run that was asked for with --at")
	job := fs.String("job", "", "the runs or the facts of this job only, or the agents that have it")
	result := fs.String("result", "", "the runs that ended so, such as failed,blocked")
	before := fs.String("before", "", "what was before this day, or before what the last part of the list said")
	if hint := forLimit(args); hint != "" {
		fmt.Fprintln(stderr, "upkeepctl run:", hint)
		return 2
	}
	cmd := args[0]
	// A key for another machine is upkeepctl's to make. The line of a machine's own key is not.
	forOther := cmd == "key" && len(args) > 1 && (args[1] == string(keys.Agent) || args[1] == string(keys.Server))
	if slices.Contains(ownCommands, cmd) && !forOther { // whose flags parse does not know
		fmt.Fprintf(stderr, "upkeepctl %s: %s\n", cmd, forUpkeep(cmd, nil))
		return 2
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return 2
	}
	if (cmd == "schedules" || cmd == "schedule" || cmd == "agent" || cmd == "key") && len(pos) > 0 {
		cmd, pos = cmd+" "+pos[0], pos[1:]
	}
	want := map[string]int{"sign-in": 0, "sign-out": 0, "agents": 0, "facts": 0, "runs": 1, "run": 2, "watch": 2, "abort": 2, "token": 1, "version": 0, "config": 1,
		"schedules": 0, "schedules get": 0, "schedules put": 1, "schedules check": 1, "schedules changes": 0, "schedules coming": 0, "schedule now": 1, "schedule runs": 1, "schedule run": 1, "schedule skip": 1,
		"schedule stop": 2, "schedule stop-waiting": 2, "schedule pause": 1, "schedule resume": 1, "agent pause": 1, "agent resume": 1, "agent quarantine": 1,
		"key agent": 1, "key server": 1}
	n, ok := want[cmd]
	if cmd == "config" && len(pos) == 2 || cmd == "facts" && len(pos) == 1 { // of a run, or of one agent
		n = len(pos)
	}
	// A flag to which a script gave an empty variable: it would get the latest of all, start a run now, or pause without an end.
	empty := ""
	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" && slices.Contains([]string{"job", "result", "before", "until", "at", "pem"}, f.Name) {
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
	case *sameKey && !*end:
		fmt.Fprintf(stderr, "upkeepctl %s: --same-key is for agent quarantine with --end\n", cmd)
		return 2
	case *until != "" && cmd != "schedule pause" && cmd != "agent pause", *at != "" && cmd != "schedule run", *undo && cmd != "schedule skip" && cmd != "schedule run":
		fmt.Fprintf(stderr, "upkeepctl %s: --until is for schedule pause and agent pause, --at for schedule run, and --undo for schedule run and schedule skip\n", cmd)
		return 2
	case (*despitePause || *despiteFreeze) && (cmd != "run" && cmd != "schedule run" || *undo):
		fmt.Fprintf(stderr, "upkeepctl %s: --despite-pause and --despite-freeze are for run, and for schedule run without --undo\n", cmd)
		return 2
	case *pemOut != "" && cmd != "key server":
		fmt.Fprintf(stderr, "upkeepctl %s: --pem is for key server\n", cmd)
		return 2
	case *undo && *at != "":
		fmt.Fprintf(stderr, "upkeepctl %s: --at asks for a run, and --undo takes that back: give one of them\n", cmd)
		return 2
	case empty != "":
		fmt.Fprintf(stderr, "upkeepctl %s: --%s is given, and empty\n", cmd, empty)
		return 2
	case *job != "" && !slices.Contains([]string{"runs", "agents", "facts", "agent pause", "agent resume"}, cmd), *result != "" && cmd != "runs", *before != "" && cmd != "runs" && cmd != "schedule runs" && cmd != "schedules changes":
		fmt.Fprintf(stderr, "upkeepctl %s: --job is for runs, agents, facts, agent pause and agent resume, --result for runs, and --before for runs, schedule runs and schedules changes\n", cmd)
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
	case "key":
		return machineKey(keys.Kind(strings.TrimPrefix(cmd, "key ")), pos[0], *out, *pemOut, stdout, stderr)
	}
	c, err := newClient(stderr)
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl:", err)
		if _, ok := errors.AsType[down](err); ok { // a script may try again
			return 1
		}
		return 2
	}
	var despite server.Despite
	if *despitePause {
		despite = append(despite, "pause")
	}
	if *despiteFreeze {
		despite = append(despite, "freeze")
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
		err = c.schedRun(pos[0], *at, *why, *undo, despite, stdout)
	case "schedule skip":
		err = c.schedSkip(pos[0], *why, *undo, stdout)
	case "schedule pause":
		err = c.schedPause(pos[0], *until, *why, stdout)
	case "schedule stop", "schedule stop-waiting", "schedule resume":
		err = c.schedule(strings.TrimPrefix(cmd, "schedule "), pos, *why, *anyway, stdout)
	case "agent pause", "agent resume", "agent quarantine":
		if *end {
			err = c.endQuarantine(pos[0], *why, *sameKey, stdout)
		} else {
			err = c.hold(strings.TrimPrefix(cmd, "agent "), pos[0], *job, *until, *why, stdout)
		}
	case "runs":
		err = c.runs(pos[0], which, stdout, stderr)
	case "run":
		return c.start(pos[0], pos[1], *why, *detach, despite, stdout, stderr)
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

const there = "On the machine itself, root asks the agent: sudo upkeep-agent "

// forLimit is forUpkeep for the flag that only upkeep-agent has.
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
	return "the Upkeep server cannot go over a machine's reboot limit. " + there + "run " + job + " " + flag
}

// ownCommands are those that upkeep-agent and upkeep-server have, each about its own files. Only an agent has register, and key is
// upkeepctl's too when it names another machine.
var ownCommands = []string{"check-config", "check-key", "key", "add", "register"}

// forUpkeep says how root on a machine asks its agent, to somebody who gives upkeepctl the arguments of upkeep-agent.
func forUpkeep(cmd string, pos []string) string {
	switch {
	case cmd == "status":
		return "upkeepctl agents has the status of each machine. " + there + cmd
	case cmd == "resume":
		return "the Upkeep server cannot resume a job that blocked its agent. " + there + cmd + ". For a schedule that is paused: upkeepctl schedule resume NAME --reason TEXT. For one that is blocked, with --anyway too"
	case cmd == "lease":
		return "the Upkeep server cannot do this. " + there + strings.Join(append([]string{cmd}, pos...), " ")
	case cmd == "register":
		return "an agent registers. On the agent's machine: sudo upkeep-agent register --server NAME HASH. On the Upkeep server's, sudo upkeep-server key prints that command"
	case cmd == "key":
		return "takes agent or server, then NAME and --out FILE, and makes a key for that machine, for whoever keeps the keys. The line of the key that a machine has: " +
			"sudo upkeep-agent key there, or sudo upkeep-server key on the Upkeep server's"
	case slices.Contains(ownCommands, cmd):
		return "each machine does this for itself. On an agent's machine: sudo upkeep-agent " + cmd + ". On the Upkeep server's: sudo upkeep-server " + cmd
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
	address
	token string
	mine  bool   // the token is of a sign-in, and not an API token
	root  bool   // it asks the server on this machine, on root's socket
	login string // who logged in and is root, then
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
	at, fromEnv, err := theServer()
	if err != nil {
		return nil, err
	}
	tokenFile, named := os.LookupEnv("UPKEEP_TOKEN_FILE")
	if named && tokenFile == "" { // or a script whose variable is empty would ask as somebody else than it means
		return nil, errors.New("UPKEEP_TOKEN_FILE is set, and empty: give it the file with the API token, or unset it")
	}
	here := isSocket(socket)
	switch {
	case at.base != "":
	case !isRoot():
		return nil, noServer(here)
	case named:
		return nil, errors.New("UPKEEP_TOKEN_FILE names a token, and nothing says for which server: name it in UPKEEP_SERVER. Or unset UPKEEP_TOKEN_FILE, " +
			"to ask the Upkeep server on this machine as root")
	default:
		if s, err := readSession(home("session")); err == nil && isTerminal(stderr) {
			fmt.Fprintf(stderr, "upkeepctl: this asks the Upkeep server on this machine, as root. Your sign-in to %s is not used\n", s.Server)
		}
		return newRootClient()
	}
	c := connect(at)
	if here && isRoot() && isTerminal(stderr) { // who types this may think of the server that they are on
		says := home("server")
		if fromEnv {
			says = "UPKEEP_SERVER"
		}
		fmt.Fprintf(stderr, "upkeepctl: this asks %s, as %s says. Without that address, root asks the Upkeep server on this machine, and needs no token\n", c.base, says)
	}
	path := tokenFile
	if !named {
		if path = home("session"); path == "" {
			return nil, errors.New(noHome + ": name the file with the API token in UPKEEP_TOKEN_FILE")
		}
		if _, err := os.Lstat(path); err == nil {
			s, err := readSession(path)
			if err == nil && s.Server != at.String() {
				err = fmt.Errorf("you are signed in to %s, and this is for %s: sign in there with upkeepctl sign-in, or upkeepctl sign-out to use an API token", s.Server, at)
			}
			c.mine, c.token = true, s.Token
			return c, err
		}
		path = home("token")
		usual, err := usualServer()
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(path); err == nil && usual.base == "" {
			return nil, fmt.Errorf("the API token in %s is sent only to the Upkeep server that %s names, and there is no address in that. If the token is for %s, write that "+
				"there, or name the token's file in UPKEEP_TOKEN_FILE", path, home("server"), at)
		} else if err == nil && usual != at {
			return nil, fmt.Errorf("the API token in %s is for %s, which %s names, and UPKEEP_SERVER names %s: put the token for that one in a "+
				"file of its own and name it in UPKEEP_TOKEN_FILE, or sign in there with upkeepctl sign-in", path, usual, home("server"), at)
		}
	}
	c.token, err = readSecret(path)
	return c, err
}

// usualServer is what ~/.config/upkeep/server names, if there is one.
func usualServer() (address, error) {
	file := home("server")
	if file == "" { // it could name another server than the one on this machine
		return address{}, errors.New(noHome + ": say in HOME where .config/upkeep is, or name the Upkeep server in UPKEEP_SERVER")
	}
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return address{}, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return address{}, nil
	}
	return readAddress(file, string(data))
}

const noHome = "HOME is not set, and this account has no directory in /etc/passwd"

// address is where a server is, and how it is known: by the hash of its key, or, without one, by the system's CAs.
type address struct {
	base string
	key  keys.Hash
}

func (a address) String() string {
	if a.key == (keys.Hash{}) {
		return a.base
	}
	return a.base + " " + a.key.String()
}

// readAddress reads an address as where has it: the hash follows it on the same line.
func readAddress(where, line string) (a address, err error) {
	f := strings.Fields(line)
	base := strings.TrimRight(f[0], "/")
	switch u, err := url.Parse(base); {
	case err != nil || u.Scheme != "https" || u.Host == "":
		return a, fmt.Errorf("%s is not the address of an Upkeep server, such as https://upkeep01.infra.example.com:9443", where)
	case u.User != nil: // not shown: there may be a password in it
		return a, fmt.Errorf("%s has a user in the Upkeep server's address: upkeepctl shows who it is with a sign-in or a token", where)
	case len(f) > 2:
		return a, fmt.Errorf("%s has more than one address and the hash of that server's key", where)
	}
	if len(f) == 2 {
		if a.key, err = keys.ParseHash(f[1]); err != nil {
			return a, fmt.Errorf("%s, behind the address: %w", where, err)
		}
	} else if left, away := ownCA(); left != "" {
		return a, fmt.Errorf("%s, and upkeepctl does not go by it any more, so nothing was sent. Put the hash of the Upkeep server's key behind the address in %s: "+
			"sudo upkeep-server key prints it on the server's machine. Or, if the system's CAs are to check the server, as with people.tls, %s", left, where, away)
	}
	a.base = base
	return a, nil
}

// ownCA says what is left of the one CA that version 0.1 went by for an address without a hash, and how that goes away. Whoever has it is
// stopped, as every CA of the system's would count.
func ownCA() (left, away string) {
	if os.Getenv("UPKEEP_CA") != "" {
		return "UPKEEP_CA is set", "unset it"
	}
	if ca := home("ca.pem"); ca != "" && isThere(ca) {
		return ca + " is there", "remove that file"
	}
	return "", ""
}

// theServer is the one that the environment or the config names, if either does.
func theServer() (a address, fromEnv bool, err error) {
	if line, set := os.LookupEnv("UPKEEP_SERVER"); set {
		if strings.TrimSpace(line) == "" { // a script whose variable is empty would ask another server than it means
			return a, true, errors.New("UPKEEP_SERVER is set, and empty: give it the Upkeep server's address, or unset it")
		}
		a, err = readAddress("UPKEEP_SERVER", line)
		return a, true, err
	}
	a, err = usualServer()
	return a, false, err
}

// connect is a client for this server that nobody is known by yet.
func connect(a address) *client {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if a.key != (keys.Hash{}) {
		cfg.InsecureSkipVerify = true // no CA has to know it
		cfg.VerifyConnection = a.verify
	}
	// No redirect is followed: the token, or a code, would go along to where it points.
	dial := &net.Dialer{Timeout: 10 * time.Second}
	return &client{address: a, http: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ResponseHeaderTimeout: 60 * time.Second,
		DialContext: dial.DialContext, TLSHandshakeTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// verify refuses a server that shows another key. That it also has the key that it shows, the handshake says, before anything is sent.
func (a address) verify(cs tls.ConnectionState) error {
	_, key, err := keys.Shown(cs)
	if err != nil {
		return fmt.Errorf("the Upkeep server does not show the key whose hash is behind its address: %w. With people.tls, or with a proxy in front, "+
			"leave the hash out, and the system's CAs check it", err)
	}
	if key != a.key {
		return fmt.Errorf("the Upkeep server has another key, %s, than the one whose hash is behind its address, %s, so nothing was sent to it. "+
			"If it was given a new one, sudo upkeep-server key says there which", key.Short(), a.key.Short())
	}
	return nil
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
		return "", fmt.Errorf("%s does not hold one API token", path)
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

// errEnded is a sign-in that the server does not take any more.
var errEnded = errors.New("you are not signed in any more: run upkeepctl sign-in again, or upkeepctl sign-out to use the API token in ~/.config/upkeep/token")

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
			why := "Set UPKEEP_SERVER, or ~/.config/upkeep/server, to the Upkeep server's own address"
			if to.Host == req.URL.Host {
				why = "Is a name in the command empty, or does a proxy in front of the Upkeep server ask for a sign-in?"
			}
			return nil, fmt.Errorf("%s sends upkeepctl on to %q, and it does not go there: what it sends is for the Upkeep server only. %s",
				c.base, to.Scheme+"://"+to.Host+to.EscapedPath(), why)
		}
		if c.mine && resp.StatusCode == http.StatusUnauthorized {
			return nil, errEnded
		}
		var e struct {
			Error    string         `json:"error"`
			Problems []string       `json:"problems"`
			Despite  server.Despite `json:"despite"`
		}
		_ = decode(io.LimitReader(resp.Body, 1<<20), &e)
		switch {
		case len(e.Problems) > 0:
			e.Error = "the schedules were not changed:\n  " + strings.Join(e.Problems, "\n  ")
		case e.Error == "":
			e.Error = text.Line(resp.Status)
		case len(e.Despite) > 0:
			e.Error += ". To start it all the same: --despite-" + strings.Join(e.Despite, " --despite-")
		}
		return nil, errors.New(e.Error)
	}
	return resp, nil
}

// These are far more than any answer has but a run's messages. Whoever has the server's process must not be able to take the memory of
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
		return 0, fmt.Errorf("the Upkeep server's answer is longer than %d MB, so it is not read", maxAnswer>>20)
	}
	return n, err
}

// noAnswer says what to do about a server that the system's CAs do not know, and about an address without a port.
func (c *client) noAnswer(err error) error {
	if c.root {
		return notHere(err)
	}
	err = unknown(said{err})
	dial, name := (*net.OpError)(nil), (*net.DNSError)(nil)
	if u, perr := url.Parse(c.base); perr == nil && u.Port() == "" && errors.As(err, &dial) && dial.Op == "dial" && !errors.As(err, &name) {
		return fmt.Errorf("%w. %s has no port, which means 443: the Upkeep server is on 9443 unless people.listen in server.yaml says otherwise", err, c.base)
	}
	return err
}

// unknown says what to do about a certificate that the system's CAs do not answer for.
func unknown(err error) error {
	bad := (*tls.CertificateVerificationError)(nil)
	if !errors.As(err, &bad) {
		return err
	}
	if _, _, no := keys.Shown(tls.ConnectionState{PeerCertificates: bad.UnverifiedCertificates}); no == nil {
		return fmt.Errorf("%w: it shows the key of an Upkeep server, which no CA answers for. Put the key's hash behind the address, on the same "+
			"line: sudo upkeep-server key prints it on the server's machine", err)
	} else if errors.As(err, new(x509.UnknownAuthorityError)) {
		return fmt.Errorf("%w: without a key's hash behind the address, the system's CAs check the Upkeep server. A CA of your own has to be among them", err)
	}
	return err
}

// said is an error with words from the other end in it, such as the names in its certificate, as one line of text.
type said struct{ error }

func (e said) Error() string { return text.Line(e.error.Error()) }
func (e said) Unwrap() error { return e.error }

// decode reads an answer of the server's. Every text in it is one line without what a terminal would take for more than text:
// scripts, agents and people said it, and the server is not always the one that it should be. So whatever is printed of it is safe.
func decode(r io.Reader, v any) error {
	answer, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if !utf8.Valid(answer) {
		return errors.New("the Upkeep server's answer is not text, so it is not read")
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

// count refuses an answer that has too much in it, and one that it cannot read to its end.
func count(answer []byte) error {
	d := json.NewDecoder(bytes.NewReader(answer))
	d.UseNumber() // as decode: else a number that is too large would end the count here, and not there
	tooMuch := errors.New("the Upkeep server's answer has more in it than an Upkeep server says, so it is not read")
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

// postDespite is postWith for a start, which names what it passes.
func (c *client) postDespite(path, why string, more map[string]any, despite server.Despite, v any) error {
	if len(despite) == 0 {
		return c.postWith(path, why, more, v)
	}
	all := map[string]any{"despite": despite}
	maps.Copy(all, more)
	return olderFor("--despite-pause and --despite-freeze", "despite", c.postWith(path, why, all, v))
}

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

// endQuarantine has the server take an agent again, and says with which key.
func (c *client) endQuarantine(agent, why string, same bool, stdout io.Writer) error {
	var more map[string]any
	if same {
		more = map[string]any{"same_key": true}
	}
	var is server.EndedQuarantine
	if err := olderFor("--same-key", "same_key", c.postWith("/api/v1/agents/"+url.PathEscape(agent)+"/quarantine/end", why, more, &is)); err != nil {
		return err
	}
	switch {
	case is.NoKey:
		fmt.Fprintf(stdout, "the quarantine of %s has ended, and the list of machines has no key for it, so nobody can connect as it; the keys that it had stay out\n", agent)
	case is.Key == nil: // a server from before it noted the keys
		fmt.Fprintf(stdout, "%s may connect again\n", agent)
	case same:
		fmt.Fprintf(stdout, "%s may connect again, and keeps its key, %s\n", agent, is.Key.Short())
		if len(is.Also) > 0 {
			fmt.Fprintf(stdout, "so may %s\n", strings.Join(is.Also, ", "))
		}
	default:
		fmt.Fprintf(stdout, "%s may connect again, with the key %s, which the list of machines has had%s; those that it had before stay out. sudo upkeep-agent key prints on that machine the one that it really has\n", agent, is.Key, since(is.Since))
	}
	return nil
}

// hold has the schedules skip an agent, or one job on it, or the server refuse the agent, or ends a pause.
func (c *client) hold(what, agent, job, until, why string, stdout io.Writer) error {
	path, said := "/"+what, map[string]string{"pause": "the schedules skip %s until somebody resumes it; a run that goes on finishes",
		"resume": "the schedules include %s again", "quarantine": "the Upkeep server refuses %s until an admin ends that with --end; if its key " +
			"may be stolen, it needs a new one before that"}[what]
	var more map[string]any
	if until != "" {
		said = "the schedules skip %s until " + until + " by the Upkeep server's clock, or until somebody resumes it before; a run that goes on finishes"
		more = map[string]any{"until": until}
	}
	whom, flag := agent, "until"
	if job != "" {
		path, whom, flag = "/jobs/"+url.PathEscape(job)+path, job+" on "+agent, "job"
	}
	var is struct {
		Also  []string
		Jobs  map[string]server.Pause
		Agent *server.Pause
	}
	if err := olderFor("--"+flag, flag, c.postWith("/api/v1/agents/"+url.PathEscape(agent)+path, why, more, &is)); err != nil {
		return err
	}
	if is.Agent != nil && what == "resume" {
		said = "the pause of %s has ended"
	}
	fmt.Fprintf(stdout, said+"\n", whom)
	if is.Agent != nil {
		fmt.Fprintf(stdout, "%s itself is paused too, %s\n", agent, pausedT(*is.Agent))
	}
	for _, j := range slices.Sorted(maps.Keys(is.Jobs)) {
		if p := pausedT(is.Jobs[j]); what == "pause" {
			fmt.Fprintf(stdout, "%s is already paused on its own, %s. Resuming %s ends that too\n", j, p, agent)
		} else {
			fmt.Fprintf(stdout, "%s was also paused on its own, %s. That has ended too. If it should stay paused: upkeepctl agent pause %s --job %s --reason TEXT\n", j, p, agent, j)
		}
	}
	if len(is.Also) > 0 {
		fmt.Fprintf(stdout, "%s had the same key in the list of machines, now or before, so the Upkeep server refuses that key there too\n", strings.Join(is.Also, ", "))
	}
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
		return errors.New("the Upkeep server is older than this upkeepctl and cannot list the agents by --job: update the server, or leave --job out")
	}
	for _, a := range r.Agents {
		said := says(a)
		if job != "" {
			said = append(said, ofJob(a, job)...)
		}
		fmt.Fprintf(stdout, "%-40s %s\n", a.Name, strings.Join(said, "; "))
	}
	if why := r.ListProblem; why != "" {
		then := "no agent can connect"
		if len(r.Agents)+len(r.Without)+len(r.Unknown) > 0 {
			then = "it goes on with the one that it had, until it restarts"
		}
		fmt.Fprintf(stderr, "the Upkeep server cannot use its list of machines, so %s: %s\n", then, why)
	}
	for _, l := range r.ListLines {
		fmt.Fprintf(stderr, "the Upkeep server's list of machines: %s\n", l)
	}
	for _, x := range r.Refused {
		if x.Name == "" { // it left before it gave one
			fmt.Fprintf(stderr, "somebody at %s refused the Upkeep server at %s: %s\n", x.From, stamp(x.At), x.Why)
			continue
		}
		fmt.Fprintf(stderr, "the Upkeep server refused %s at %s, from %s: %s\n", x.Name, stamp(x.At), x.From, x.Why)
	}
	for _, q := range r.AlsoQuarantined {
		fmt.Fprintf(stderr, "%s is quarantined too, and is not in the Upkeep server's list of machines: by %s%s: %s\n", q.Name, q.By, since(q.At), q.Reason)
	}
	switch {
	case len(r.Agents) > 0:
	case job != "":
		fmt.Fprintf(stderr, "no agent is known to have the job %s\n", job)
	case r.ListProblem == "":
		fmt.Fprintln(stderr, "the Upkeep server's list of machines has no agent")
	}
	for _, x := range []struct {
		names []string
		what  string
	}{{r.Without, "do not have the job"}, {r.Unknown, "may have it, as the Upkeep server does not know their configs"}} {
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
						return errors.New("the Upkeep server is older than this upkeepctl and cannot say which run reported a fact: update the server")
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
		case n.Off == "job paused":
			next = "next: none while the job is paused on it"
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
		state += ": group " + a.DiffersIn + "'s members have different group configs, or different keys for each other; see upkeepctl config on each"
	}
	if q := a.Quarantined; q != nil {
		also("quarantined", "quarantined", "by "+q.By+since(q.At)+": "+q.Reason)
	}
	if k := a.Key; k != nil && k.Of != "" {
		then := ": put in the line that sudo upkeep-agent key prints on that machine; if that has the same key, it needs another one"
		if a.Quarantined != nil {
			then = ", which stays out"
		}
		parts = append(parts, "the list of machines has a key for it, "+k.Hash.Short()+since(k.Since)+", that a quarantine of "+k.Of+" put out"+then)
	} else if k != nil && k.Newer != nil { // which only one has that is out
		until := ""
		if a.Quarantined == nil {
			until = " that a quarantine put out"
		}
		parts = append(parts, "the list of machines has an old key for it again"+until+", "+k.Hash.Short()+since(k.Since)+": put the line with "+k.Newer.Key.Short()+" back, which sudo upkeep-agent key prints on that machine")
	} else if k != nil && k.Out != 0 && a.Quarantined != nil && !k.Before {
		parts = append(parts, "the list of machines has an old key for it, "+k.Hash.Short()+since(k.Since)+", which stays out")
	} else if k != nil && k.Out != 0 && a.Quarantined != nil && k.Since > a.Quarantined.At {
		parts = append(parts, "the list of machines has "+k.Hash.Short()+since(k.Since)+", which counts as the key from before that")
	} else if k != nil && k.Out != 0 && a.Quarantined != nil {
		parts = append(parts, "the list of machines still has the key from before that, "+k.Hash.Short()+since(k.Since))
	} else if k != nil && a.Quarantined != nil {
		parts = append(parts, "the list of machines has another key for it, "+k.Hash.Short()+since(k.Since))
	} else if k != nil && k.Out != 0 {
		parts = append(parts, "a quarantine put its key out, "+k.Hash.Short()+". It needs another one, or its line has to go")
	}
	if p := a.Paused; p != nil {
		also("paused", "paused", pausedT(*p))
	}
	for _, job := range slices.Sorted(maps.Keys(a.PausedJobs)) {
		parts = append(parts, job+" is paused on it "+pausedT(a.PausedJobs[job]))
	}
	refused := ""
	if r := a.Refused; r != nil {
		refused = "somebody with its name was refused at " + stamp(r.At) + ", from " + r.From
	}
	if a.NoKey {
		parts = append(parts, "the Upkeep server's list of machines has no key for it")
	} else if refused != "" && (a.Key == nil || a.Key.Out == 0) { // or it is said already
		refused += ": " + a.Refused.Why
	}
	if refused != "" {
		parts = append(parts, refused)
	}
	held := len(parts) // what follows is what the agent said
	if b := a.Blocked; len(b) > 0 {
		rest := "by " + b[0].Run + since(b[0].Since) + ": " + b[0].Why
		if more := len(b) - 1 + a.MoreBlocked; more > 0 {
			rest += fmt.Sprintf(" (and by %d more)", more)
		}
		if b[0].Then != "" {
			rest += ". " + b[0].Then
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

func stamp(ms int64) string { return time.UnixMilli(ms).Local().Format(time.DateTime) }

// since is " since" a time, or nothing for one that the agent did not know, which it says as 0.
func since(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return " since " + stamp(ms)
}

// pausedT says who paused something, since when, until when and why.
func pausedT(p server.Pause) string {
	return "by " + p.By + since(p.At) + untilT(p.Until) + ": " + p.Reason
}

// untilT is " until" a pause's end, or nothing for one without. It names the zone, as whoever gave the end went by the server's clock.
func untilT(ms int64) string {
	if ms == 0 {
		return ""
	}
	return " until " + time.UnixMilli(ms).Local().Format("2006-01-02 15:04 MST")
}

// placeText is what the last part of a list says as more: a time in Unix milliseconds, and what stood there. 17.2.2026 is not one: only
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

// errOlder is for an answer that has what was not asked for: a server from before these questions gives the latest of all.
var errOlder = errors.New("the Upkeep server is older than this upkeepctl and cannot list by --result or --before: update the server, or leave them out")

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
// does not know itself: which one that may be is not known here, but none of those that servers have always had.
func ended(result string, which url.Values) bool {
	asked := strings.Split(which.Get("result"), ",")
	return !which.Has("result") || slices.Contains(asked, result) ||
		slices.Contains(asked, "unknown") && !slices.Contains([]string{"", "succeeded", "nothing to do", "reboot pending", "failed", "blocked", "deferred", "aborted"}, result)
}

// goesOn says how to get the next part of a list, beside what was asked for, or what there is none of. It does so on stderr: what reads
// the list need not skip it.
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

func (c *client) start(agent, job, why string, detach bool, despite server.Despite, stdout, stderr io.Writer) int {
	var r server.AskedAnswer
	err := c.postDespite(fmt.Sprintf("/api/v1/agents/%s/jobs/%s/run", url.PathEscape(agent), url.PathEscape(job)), why, nil, despite, &r)
	if err != nil {
		fmt.Fprintf(stderr, "upkeepctl: %s did not start %s: %v\n", agent, job, err)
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
		fmt.Fprintln(stderr, "upkeepctl token: cannot write", out)
		return 1
	}
	sum := sha256.Sum256([]byte(secret))
	fmt.Fprintf(stdout, "The token is in %s. Add this to people.tokens in the Upkeep server's server.yaml:\n\n"+
		"    - name: %s\n      role: %s\n      sha256: %s\n      expires: %q\n", out, name, role, hex.EncodeToString(sum[:]), expires)
	return 0
}

// machineKey makes a key for a machine that is not this one, for whoever keeps the keys of their machines (decision 91): its file as the
// machine's own program writes it, and on stdout the key's line for the list of machines and nothing else. With pemOut, what other programs
// trust a server by goes to that file. It asks nobody. Each file is its owner's alone from the start, and none is written over: if one is
// there already, none is made. None is kept if the line cannot be printed: no command prints the line of a file that is not on its machine.
func machineKey(kind keys.Kind, name, out, pemOut string, stdout, stderr io.Writer) int {
	fail := func(code int, why any) int {
		fmt.Fprintln(stderr, "upkeepctl key:", why)
		return code
	}
	if why := keys.NameProblem(name); why != "" {
		return fail(2, why)
	}
	if out == "" {
		return fail(2, "--out is the file to write the key to; it is never printed")
	}
	k, err := keys.New(kind, name)
	var file, certificates []byte
	if err == nil {
		file, err = k.File()
	}
	if err == nil && pemOut != "" {
		certificates, err = k.PEM()
	}
	if err != nil {
		return fail(1, err)
	}
	type made struct {
		flag, path string
		data       []byte
		f          *os.File
	}
	files := []*made{{flag: "--out", path: out, data: file}}
	if pemOut != "" {
		files = append(files, &made{flag: "--pem", path: pemOut, data: certificates})
	}
	undo := func() {
		for _, m := range files {
			if m.f != nil {
				m.f.Close()
				os.Remove(m.path)
			}
		}
	}
	reason := func(err error) error {
		if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
			return pe.Err
		}
		return err
	}
	for _, m := range files {
		if m.f, err = os.OpenFile(m.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			continue
		}
		// What is at the name, before the first file goes again: under another spelling it may be that one.
		there, missing := os.Lstat(m.path)
		same := false
		if m != files[0] && missing == nil {
			first, err := files[0].f.Stat()
			same = err == nil && os.SameFile(first, there)
		}
		undo()
		switch {
		case missing != nil: // nothing is there, so it is something else
			return fail(1, err)
		case same:
			return fail(2, "--out and --pem name the same file, and the key and the certificates are two")
		case there.Mode().IsRegular():
			return fail(1, m.path+" is there already, so nothing is written. If nobody needs what is in it, delete it and run this again, or name another file")
		}
		what := "not a regular file"
		if there.IsDir() {
			what = "a directory"
		} else if there.Mode()&fs.ModeSymlink != 0 {
			what = "a symbolic link"
		}
		return fail(1, fmt.Sprintf("%s is %s, and %s takes a new file, so nothing is written", m.path, what, m.flag))
	}
	for _, m := range files {
		_, err := m.f.Write(m.data)
		if err == nil {
			err = m.f.Sync()
		}
		if err != nil {
			undo()
			return fail(1, fmt.Sprintf("cannot write %s, so nothing is written: %v", m.path, reason(err)))
		}
	}
	for _, m := range files {
		m.f.Close()
	}
	where, whose := keys.AgentFile, "root's"
	if kind == keys.Server {
		where, whose = keys.ServerFile, "the user "+keys.ServerUser+"'s"
	}
	signal.Ignore(syscall.SIGPIPE) // or a reader that is gone would end the program at the line, and the files would stay
	fmt.Fprintf(stderr, "%s is made, for %s. On that machine it is %s, %s, with mode 0600.\n", out, name, where, whose)
	if pemOut != "" {
		fmt.Fprintf(stderr, "%s is made: other programs, such as a proxy, trust the Upkeep server by it.\n", pemOut)
	}
	if _, err := fmt.Fprintln(stdout, k.Line()); err != nil {
		undo()
		return fail(1, fmt.Sprintf("cannot print the key's line, so nothing is kept: %v", reason(err)))
	}
	return 0
}
