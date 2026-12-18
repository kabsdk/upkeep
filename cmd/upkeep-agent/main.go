// Command upkeep-agent is Upkeep's agent.
//
//	upkeep-agent daemon                run the agent, as the upkeep-agent service does
//	upkeep-agent check-config [FILE]   check the config, /etc/upkeep/agent.yaml if no FILE is given, or stdin for -
//	upkeep-agent certificates          how it is with the agent's certificates; with --requests, what has to be signed
//	upkeep-agent version               print the version
//
// check-config exits 0 when the config can be used, 1 when it can't, and 2 when it was called wrongly or couldn't
// read the file, as when it isn't run as root. Ansible runs it on every new config before putting it in place.
//
// upkeep-agent unit is for systemd alone: the units of a job's commands run it. See internal/runner.
//
// Under the name upkeep, it is the command with which root on the machine asks the agent for something: see upkeep. One
// program file under two names can't be of two versions.
package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-agent daemon                run the agent; the service upkeep-agent does this
  upkeep-agent check-config [FILE]   check the agent's config (default ` + agentconfig.DefaultPath + `; - for stdin)
  upkeep-agent certificates          show until when the CA and the agent's certificates are good, and what is revoked
  upkeep-agent certificates --requests [--dry-run]
                                     make the keys that aren't there yet, and print as JSON what the CA has to sign;
                                     with --dry-run, make nothing, and print only what it would ask for
  upkeep-agent version               print the version
`

func main() {
	if filepath.Base(os.Args[0]) == "upkeep" {
		os.Exit(upkeep(os.Args[1:], os.Stdout, os.Stderr))
	}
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
		path := agentconfig.DefaultPath
		if len(args) == 2 {
			path = args[1]
		}
		if path == "-" {
			return checkConfigData(stdin, agentconfig.Machine, stdout, stderr)
		}
		return checkConfig(path, agentconfig.Machine, stdout, stderr)
	case "certificates":
		ask, dryRun := len(args) > 1 && args[1] == "--requests", len(args) > 2 && args[2] == "--dry-run"
		if len(args) > 3 || len(args) > 1 && !ask || len(args) > 2 && !dryRun {
			fmt.Fprint(stderr, usage)
			return 2
		}
		return certificates(agentconfig.DefaultPath, agentconfig.Machine, ask, dryRun, stdout, stderr)
	case "daemon":
		if len(args) > 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// Else a write to stderr would kill the agent while the journal at its other end is stopped.
		signal.Ignore(syscall.SIGPIPE)
		log := journal.Logger(stderr, os.Getenv, "upkeep-agent")
		if err := agent.Daemon(ctx, log); err != nil {
			log.Error("the agent can't run", "error", err)
			return 1
		}
		return 0
	case "unit":
		return runner.UnitCommand(args[1:], agentconfig.Machine, os.Getenv, stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, "upkeep-agent", version.Version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "upkeep-agent: unknown command %q\n%s", args[0], usage)
		return 2
	}
}

// checkConfig prints what the config says when it can be used, and every problem when it can't. Warnings go to
// stderr either way.
func checkConfig(path string, files agentconfig.Files, stdout, stderr io.Writer) int {
	return report(path, agentconfig.CheckFile(path, files), stdout, stderr)
}

// checkConfigData checks a config read from stdin, such as the one an Ansible run in check mode would write.
func checkConfigData(stdin io.Reader, files agentconfig.Files, stdout, stderr io.Writer) int {
	data, err := io.ReadAll(io.LimitReader(stdin, agentconfig.MaxSize+1))
	if err != nil {
		fmt.Fprintf(stderr, "stdin: %v\n", err)
		return 2
	}
	return report("stdin", agentconfig.CheckData(data, files), stdout, stderr)
}

func report(path string, r *agentconfig.Report, stdout, stderr io.Writer) int {
	if r.NotRead != nil {
		fmt.Fprintf(stderr, "%s\n", r.Problems[0])
		return 2
	}
	if !r.OK() {
		n := len(r.Problems)
		fmt.Fprintf(stderr, "%s: %d %s; the agent can't use it\n", path, n, plural(n, "problem", "problems"))
		for _, p := range r.Problems {
			fmt.Fprintf(stderr, "  %s\n", p)
		}
		printWarnings(stderr, r.Warnings)
		return 1
	}
	c := r.Config
	fmt.Fprintf(stdout, "%s: ok\n", path)
	fmt.Fprintf(stdout, "  agent   %s\n", c.AgentName)
	fmt.Fprintf(stdout, "  server  %s at %s\n", c.UpkeepServer.Name, c.UpkeepServer.Address)
	if g := c.Group; g != nil {
		fmt.Fprintf(stdout, "  group   %s: %s; hash %s\n", g.Name, strings.Join(g.Members, ", "), g.Hash()[:12])
	} else {
		fmt.Fprintf(stdout, "  group   none: a single agent\n")
	}
	names := slices.Sorted(maps.Keys(c.Jobs))
	width := 0
	for _, n := range names {
		width = max(width, len(n))
	}
	for i, n := range names {
		label := "jobs"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(stdout, "  %-7s %-*s  %s\n", label, width, n, describe(c.Jobs[n]))
	}
	printWarnings(stderr, r.Warnings)
	return 0
}

// describe lists a job's steps, and says which of them hold the group's lease: a forgotten lease: true shows here.
func describe(j *agentconfig.Job) string {
	from, to := j.LeaseSteps()
	names := make([]string, len(j.Steps))
	for i, s := range j.Steps {
		names[i] = s.Name
		if s.Reboot == agentconfig.RebootIfRequested {
			names[i] += " (if requested)"
		}
		if s.Retry != nil && s.Retry.Passes() > 1 {
			names[i] += fmt.Sprintf(" (until well for %s)", s.Retry.Stable)
		}
	}
	list := func(s []string) string { return strings.Join(s, ", ") }
	var parts []string
	if to == 0 {
		parts = append(parts, list(names)+"; never with the lease")
	} else {
		if from > 0 {
			parts = append(parts, list(names[:from]))
		}
		parts = append(parts, "with the lease: "+list(names[from:to]))
		if to < len(names) {
			parts = append(parts, "then: "+list(names[to:]))
		}
	}
	if i := j.NoReturn(); i >= 0 {
		parts = append(parts, "point of no return: "+j.Steps[i].Name)
	}
	if !j.RemoteAllowed() {
		return strings.Join(append(parts, "only root can start it"), "; ")
	}
	limit := "the Upkeep server may start it"
	if l := j.RemoteLimit; l == nil {
		limit += " at any time"
	} else {
		if l.Window != "" {
			limit += " " + l.Window
		}
		if l.MinInterval.Duration > 0 {
			limit += fmt.Sprintf(" at most every %s", l.MinInterval)
		}
	}
	return strings.Join(append(parts, limit), "; ")
}

func printWarnings(w io.Writer, warnings []agentconfig.Problem) {
	for _, p := range warnings {
		fmt.Fprintf(w, "warning: %s\n", p)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
