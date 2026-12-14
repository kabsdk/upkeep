// Command upkeep-agent is Upkeep's agent. So far it checks its config:
//
//	upkeep-agent check-config [FILE]   check the config, /etc/upkeep/agent.yaml if no FILE is given, or stdin for -
//	upkeep-agent version               print the version
//
// check-config exits 0 when the config can be used, 1 when it can't, and 2 when it was called wrongly or couldn't
// read the file, as when it isn't run as root. Ansible runs it on every new config before putting it in place.
package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-agent check-config [FILE]   check the agent's config (default ` + agentconfig.DefaultPath + `; - for stdin)
  upkeep-agent version               print the version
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
		path := agentconfig.DefaultPath
		if len(args) == 2 {
			path = args[1]
		}
		if path == "-" {
			return checkConfigData(stdin, agentconfig.Machine, stdout, stderr)
		}
		return checkConfig(path, agentconfig.Machine, stdout, stderr)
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
		fmt.Fprintf(stdout, "  group   %s: %d members, keeper %s, hash %s\n", g.Name, len(g.Members), g.Keeper(),
			g.Hash()[:12])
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

// describe says in a few words what a job does, with the config's own keys.
func describe(j *agentconfig.Job) string {
	var parts []string
	if j.Disruptive {
		parts = append(parts, "disruptive")
	}
	var phases []string
	if len(j.PreCheck) > 0 {
		phases = append(phases, "pre_check")
	}
	if len(j.Drain) > 0 {
		phases = append(phases, "drain")
	}
	if len(j.Run) > 0 {
		phases = append(phases, "run")
	}
	if j.Reboot != agentconfig.RebootNever {
		phases = append(phases, "reboot: "+string(j.Reboot))
	}
	if len(j.Undrain) > 0 {
		phases = append(phases, "undrain")
	}
	if len(j.PostCheck) > 0 {
		phases = append(phases, "post_check")
	}
	parts = append(parts, strings.Join(phases, ", "))
	if !j.RemoteAllowed() {
		parts = append(parts, "remote: false")
	}
	return strings.Join(parts, "; ")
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
