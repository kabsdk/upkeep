package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/version"
)

const upkeepUsage = `Usage, as root:
  upkeep run JOB    start a job, and show its output until it ends; Ctrl+C only stops watching
  upkeep abort      stop the job that is running, and put back what it did
  upkeep unblock    run the closing check of the job that blocked the agent; if it passes, the agent takes every job again
  upkeep version    print the version

It ends with exit code 0 if that went well, 1 if it didn't or was refused, and 2 if the agent couldn't be asked.
`

// upkeep is the command for root on the machine. It asks the agent on its local socket, and decides nothing itself.
func upkeep(args []string, stdout, stderr io.Writer) int {
	var req agent.Request
	switch {
	case len(args) == 2 && args[0] == agent.DoRun && !strings.HasPrefix(args[1], "-"):
		req = agent.Request{Do: agent.DoRun, Job: args[1]}
	case len(args) == 1 && (args[0] == agent.DoAbort || args[0] == agent.DoUnblock):
		req = agent.Request{Do: args[0]}
	case len(args) == 1 && (args[0] == "version" || args[0] == "--version"):
		fmt.Fprintln(stdout, "upkeep", version.Version)
		return 0
	case len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help"):
		fmt.Fprint(stdout, upkeepUsage)
		return 0
	default:
		fmt.Fprint(stderr, upkeepUsage)
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(stderr, "upkeep: only root may do this: sudo upkeep %s\n", strings.Join(args, " "))
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return ask(ctx, localSocket(), req, stdout, stderr)
}

// localSocket is where the config says that the agent listens. A config that can't be read now doesn't matter: the agent
// may run with the one before it, and has to be reached.
func localSocket() string {
	if r := agentconfig.CheckFile(agentconfig.DefaultPath, agentconfig.Machine); r.Config != nil {
		return r.Config.LocalSocket
	}
	return agentconfig.DefaultSocket
}

// ask asks the agent, and shows its answer until the run has ended.
func ask(ctx context.Context, socket string, req agent.Request, stdout, stderr io.Writer) int {
	run, code := "", 1
	err := agent.Ask(ctx, socket, req, func(m agent.Message) {
		switch m.Kind {
		case agent.Output:
			fmt.Fprintln(stdout, "  "+plain(m.Text))
		case agent.Refused:
			fmt.Fprintln(stderr, "upkeep: "+plain(m.Text))
		case agent.Ended:
			if m.Run != "" {
				m.Text = m.Run + " " + m.Text
			}
			fmt.Fprintln(stdout, plain(m.Text))
			if wanted(req, m.Result) {
				code = 0
			}
		default:
			if run == "" {
				m.Text = m.Run + " " + m.Text
			}
			run = m.Run
			fmt.Fprintln(stdout, m.At.Local().Format(time.TimeOnly), plain(m.Text))
		}
	})
	goesOn := run + " goes on"
	if run == "" {
		goesOn = "what runs goes on"
	}
	switch {
	case err == nil:
		return code
	case ctx.Err() != nil:
		if req.Do == agent.DoRun {
			goesOn += ". To stop it: sudo upkeep abort"
		}
		fmt.Fprintf(stderr, "\nupkeep: stopped watching; %s\n", goesOn)
		return 130
	case errors.Is(err, agent.ErrCutOff):
		fmt.Fprintf(stderr, "upkeep: %v; %s when it is back: see journalctl -t upkeep-agent\n", err, goesOn)
	default:
		fmt.Fprintf(stderr, "upkeep: %v\nIs it running? See systemctl status upkeep-agent\n", err)
	}
	return 2
}

// wanted says whether a run ended as whoever asked for it wanted.
func wanted(req agent.Request, as jobs.Result) bool {
	switch as {
	case jobs.Succeeded, jobs.RebootPending, jobs.NothingToDo:
		return req.Do != agent.DoAbort
	}
	return req.Do == agent.DoAbort && as == jobs.Aborted
}

// escape is a terminal's control sequence, such as a colour.
var escape = regexp.MustCompile(`\x1b\[[0-9:;<=>?]*[ -/]*[@-~]`)

// plain is text without what a terminal would take for more than text. A script's output may have anything in it.
func plain(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) && c != '\t' {
			return -1
		}
		return c
	}, escape.ReplaceAllString(s, ""))
}
