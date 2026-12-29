package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/scrape"
	"github.com/kabsdk/upkeep/internal/text"
)

const usage = `Usage, as root:
  upkeep-agent status     show what is running, whether the agent is blocked or the machine needs a reboot, and how each job ended last
  upkeep-agent run JOB    start a job, and show its output until it ends; Ctrl+C only stops watching
      --ignore-reboot-limit   this run may reboot the machine whatever reboot_limit in the config says
  upkeep-agent watch      show the output of the job that is running, until it ends
  upkeep-agent abort      stop the job that is running; refused once a step with the lease has begun
  upkeep-agent resume     go on with the job that blocked the agent: run the step that failed again, and then every step after it
      --from-step STEP        begin at this step in its place, and leave out those before it
      --ignore-reboot-limit   as for run
  upkeep-agent lease      show whether this machine has its group's lease, and which other member may have it
  upkeep-agent lease take      take it to work on the machine by hand, so that no other member goes down for a job meanwhile
  upkeep-agent lease release   give it back, once the group's shared checks pass
  upkeep-agent lease forget NAME   forget the lease that this machine said yes to, of a member that is gone for good; with this
                                   machine's own name, one that it knows only from another member, if the config has no such job

  upkeep-agent register --server NAME HASH   have this machine's agent believe the Upkeep server of that name by its key, make the
                                    agent's own key if there is none, and print the command for the server's machine
                                    that lets the agent in
      --new                         also if that server has another key here, which goes, or another server is here, whose
                                    line stays
  upkeep-agent add [LINE]           put a line into ` + machines.Path + `, such as that of another member of the group; without LINE,
                                    any number of them from stdin
      --new                         also a line that takes the place of every other one of its name
  upkeep-agent key                  print this machine's line for the lists of the others, and make its key if there is none
      --new                         make another key in its place: the others need the new line then
  upkeep-agent check-key FILE HASH  say whether FILE would be this machine's key, with the hash HASH, and change nothing: for a
                                    key that was made elsewhere, before it is put in place
  upkeep-agent check-config [FILE]  check the agent's config (default ` + agentconfig.DefaultPath + `; - for stdin)
  upkeep-agent daemon               run the agent; the service upkeep-agent does this
  upkeep-agent version              print the version

It ends with exit code 0 if that went well, 1 if it did not or was refused, and 2 if it was called wrongly or could not read its
input or config, or if the agent could not be asked or has stopped answering, as when the job reboots the machine.
`

const (
	ignoreLimit  = "--ignore-reboot-limit"
	fromStep     = "--from-step"
	leaseCommand = "lease"
)

// askAgent asks the agent on its local socket, for root on the machine, and decides nothing itself. Where the metrics are it asks
// systemd and the kernel, as the agent's unit does not let the agent ask.
func askAgent(args []string, stdout, stderr io.Writer) int {
	var req agent.Request
	show := func(to io.Writer, s agent.Status) { showStatus(to, s, scrape.Agent.Say(context.Background())) }
	asked := strings.Join(args, " ")
	if i := slices.Index(args, ignoreLimit); i > 0 && (args[0] == agent.DoRun && len(args) == 3 || args[0] == agent.DoResume) {
		args, req.IgnoreLimit = slices.Delete(slices.Clone(args), i, i+1), true
	}
	switch {
	case len(args) == 2 && args[0] == agent.DoRun && !strings.HasPrefix(args[1], "-"):
		req.Do, req.Job = agent.DoRun, args[1]
	case len(args) == 1 && args[0] == agent.DoResume:
		req.Do = agent.DoResume
	case len(args) == 3 && args[0] == agent.DoResume && args[1] == fromStep && !strings.HasPrefix(args[2], "-"):
		req.Do, req.Step = agent.DoResume, args[2]
	case len(args) == 1 && slices.Contains([]string{agent.DoWatch, agent.DoAbort, agent.DoStatus}, args[0]):
		req = agent.Request{Do: args[0]}
	case len(args) == 1 && args[0] == leaseCommand:
		req.Do, show = agent.DoStatus, showLease
	case len(args) == 2 && args[0] == leaseCommand && (args[1] == agent.DoTake || args[1] == agent.DoRelease):
		req.Do = args[1]
	case len(args) == 3 && args[0] == leaseCommand && args[1] == agent.DoForget && !strings.HasPrefix(args[2], "-"):
		req.Do, req.Member, show = agent.DoForget, args[2], showLease
	default:
		hint := forUpkeepctl(args)
		if args[0] == agent.DoResume {
			hint = "resume goes on with the job that blocked the agent, and takes no name: sudo upkeep-agent resume. To say at which step it begins: sudo upkeep-agent resume --from-step STEP"
		}
		if hint != "" {
			fmt.Fprintf(stderr, "upkeep-agent: %s\n", hint)
			return 2
		}
		if !slices.Contains([]string{agent.DoRun, agent.DoWatch, agent.DoAbort, agent.DoResume, agent.DoStatus, leaseCommand}, args[0]) {
			fmt.Fprintf(stderr, "upkeep-agent: there is no command %q\n", args[0])
		}
		fmt.Fprint(stderr, usage)
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(stderr, "upkeep-agent: only root may do this: sudo upkeep-agent %s\n", asked)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return ask(ctx, agentconfig.Socket, req, show, stdout, stderr)
}

// forUpkeepctl says how to ask the Upkeep server, to somebody who gives upkeep-agent the arguments of upkeepctl.
func forUpkeepctl(args []string) string {
	var words []string // without flags and their values
	for i := 0; i < len(args); i++ {
		if a := args[i]; !strings.HasPrefix(a, "-") {
			words = append(words, a)
		} else if a != ignoreLimit && !strings.HasSuffix(a, "-detach") && !strings.Contains(a, "=") {
			i++
		}
	}
	switch {
	case len(words) == 0:
	case words[0] == "config":
		return "for the config of the machine that you are on: sudo upkeep-agent check-config. What the Upkeep server knows of another's: upkeepctl config AGENT"
	case slices.Contains([]string{"agent", "agents", "facts", "runs", "schedule", "schedules", "sign-in", "sign-out", "token"}, words[0]):
		return "this is about the machine that you are on. For all of them there is upkeepctl, which asks the Upkeep server: upkeepctl " + words[0]
	case words[0] == agent.DoRun && len(words) == 3:
		return fmt.Sprintf("this starts a job on the machine that you are on, and takes only the job: sudo upkeep-agent run %s. Through the Upkeep server, on another one: "+
			"upkeepctl run %s %s --reason TEXT", words[2], words[1], words[2])
	case (words[0] == agent.DoWatch || words[0] == agent.DoAbort) && len(words) > 1:
		return fmt.Sprintf("this is about the job that runs on the machine that you are on: sudo upkeep-agent %s. Through the Upkeep server, for another one: "+
			"upkeepctl %s AGENT RUN", words[0], words[0])
	}
	return ""
}

// ask asks the agent, and shows its answer until the run has ended. show is for its status.
func ask(ctx context.Context, socket string, req agent.Request, show func(io.Writer, agent.Status), stdout, stderr io.Writer) int {
	run, code, reboots := "", 1, false
	err := agent.Ask(ctx, socket, req, func(m agent.Message) {
		switch m.Kind {
		case agent.Output:
			fmt.Fprintln(stdout, "  "+text.Line(m.Text))
		case agent.Refused:
			fmt.Fprintln(stderr, "upkeep-agent: "+text.Line(m.Text))
		case agent.Notice:
			if req.Do == agent.DoForget { // what was done
				fmt.Fprintln(stdout, capital(text.Line(m.Text)))
				break
			}
			fmt.Fprintln(stderr, "upkeep-agent: note: "+text.Line(m.Text))
		case agent.Ended:
			fmt.Fprintln(stdout, m.Run, text.Line(m.Text))
			if m.Folder != "" {
				fmt.Fprintln(stdout, "The output of each command is in "+m.Folder)
			}
			if wanted(req, m.Result) {
				code = 0
			}
		case agent.State:
			show(stdout, *m.Status)
			code = 0
		default:
			if run == "" {
				m.Text = m.Run + " " + m.Text
			}
			run, reboots = m.Run, m.Reboots
			fmt.Fprintln(stdout, m.At.Local().Format(time.TimeOnly), text.Line(m.Text))
		}
	})
	goesOn, starts := run+" goes on", ""
	if run == "" {
		goesOn = "what runs goes on"
		switch req.Do {
		case agent.DoRun:
			starts = "If " + req.Job + " has not started yet, it will not start any more. To see whether it has: sudo upkeep-agent status\n"
		case agent.DoResume:
			starts = "If the resumed job has not started yet, it will not start any more. To see whether it has: sudo upkeep-agent status\n"
		case agent.DoTake, agent.DoRelease:
			starts = "If that has not started yet, it will not start any more. To see whether the machine has the lease: sudo upkeep-agent lease\n"
		case agent.DoAbort:
			starts = "It may still abort the job once it answers again. If the agent restarts first, abort it again\n"
		}
	}
	switch {
	case err == nil:
		return code
	case ctx.Err() != nil && starts != "":
		fmt.Fprintf(stderr, "\nupkeep-agent: stopped waiting; the agent has not answered yet\n%s", starts)
		return 130
	case ctx.Err() != nil:
		goesOn += "\nTo see it again: sudo upkeep-agent watch"
		if req.Do != agent.DoAbort && req.Do != agent.DoResume { // a resumed one cannot be aborted
			goesOn += "\nTo stop it, until a step with the lease has begun: sudo upkeep-agent abort"
		}
		fmt.Fprintf(stderr, "\nupkeep-agent: stopped watching; %s\n", goesOn)
		return 130
	case errors.Is(err, agent.ErrCutOff) && starts != "":
		if req.Do == agent.DoAbort { // a new agent does not know of it, unless the run had taken it in
			starts = "If the job still runs, abort it again: sudo upkeep-agent abort\n"
		}
		fmt.Fprintf(stderr, "upkeep-agent: %v, as when it restarts\n%sWhy it stopped:  %s\n", err, starts, seeLog)
	case errors.Is(err, agent.ErrCutOff) && reboots:
		fmt.Fprintf(stderr, "upkeep-agent: the machine reboots, and %s after the boot\nTo see it then:          sudo upkeep-agent watch\n"+
			"To see how it has ended: sudo upkeep-agent status\n", goesOn)
	case errors.Is(err, agent.ErrCutOff):
		fmt.Fprintf(stderr, "upkeep-agent: %v, as when it restarts; %s if its first command had started\nTo see whether it does: sudo upkeep-agent status\n"+
			"To see it again:        sudo upkeep-agent watch\nWhy it stopped:         %s\n", err, goesOn, seeLog)
	case errors.Is(err, os.ErrDeadlineExceeded):
		fmt.Fprintf(stderr, "upkeep-agent: the agent runs, but has not answered in 30 seconds. Its disk may hang. A job that is running carries on, also "+
			"if you restart the agent.\n%sWhat it said last:   %s\nTo restart it:       sudo systemctl restart upkeep-agent\n", starts, seeLog)
	default:
		fmt.Fprintf(stderr, "upkeep-agent: %v\nIs it running? See %s\n", err, seeLog)
	}
	return 2
}

// seeLog shows what the agent said last. systemctl status does not, once an agent that cannot start has ended.
const seeLog = "sudo journalctl -t upkeep-agent _UID=0 -n 20"

// wanted says whether a run ended as whoever asked for it wanted.
func wanted(req agent.Request, as jobs.Result) bool {
	switch as {
	case jobs.Succeeded, jobs.RebootPending, jobs.NothingToDo:
		return req.Do != agent.DoAbort
	}
	return req.Do == agent.DoAbort && as == jobs.Aborted
}

func at(t time.Time) string { return t.Local().Format(time.DateTime) }

// leaseLines say what the agent knows of its group's lease, beginning with this machine. blocked is what blocks it.
func leaseLines(l jobs.Lease, blocked []jobs.Block) (lines []string) {
	switch m := l.Mine; {
	case l.Group == "" && m == nil:
		lines = append(lines, "this machine is in no group any more")
	case l.Group == "" && m != nil:
		lines = append(lines, fmt.Sprintf("this machine is in no group any more, and root has the lease since %s, %s, asked for by %s. Until it is over, "+
			"no job runs that needs it", at(m.Since), m.Purpose(), text.Line(m.By)))
	case m == nil:
		lines = append(lines, "this machine does not have the lease of group "+l.Group)
	case l.Held && l.Checks == jobs.ChecksRun:
		lines = append(lines, fmt.Sprintf("this machine has every other member's yes to the lease of group %s, %s, asked for by %s, and checks now whether "+
			"they are well. Do not start yet", l.Group, m.Purpose(), text.Line(m.By)))
	case l.Held:
		lines = append(lines, fmt.Sprintf("this machine has the lease of group %s since %s, %s, asked for by %s", l.Group, at(m.Since), m.Purpose(), text.Line(m.By)))
	case l.Again:
		lines = append(lines, fmt.Sprintf("this machine had the lease of group %s, %s, asked for by %s, before it booted, its group changed or it lost its files. "+
			"It is not sure of it, and asks the others again: %s", l.Group, m.Purpose(), text.Line(m.By), text.Line(l.Waits)))
	default:
		lines = append(lines, fmt.Sprintf("this machine asks for the lease of group %s, %s: %s", l.Group, m.Purpose(), text.Line(l.Waits)))
	}
	if m := l.Mine; m != nil && m.ByHand() {
		switch {
		case len(blocked) > 0:
			lines = append(lines, "the agent is blocked too, by "+blocked[0].Run.Title()+". The machine keeps the lease until you have run these, in this order: "+
				jobs.Ends(blocked)+", and then sudo upkeep-agent lease release")
		case !l.Held && l.Again:
			lines = append(lines, "do not go on before this says that the machine has it. Or give it up: sudo upkeep-agent lease release")
		case !l.Held || l.Checks == jobs.ChecksRun:
		case l.Checks == jobs.ChecksCut:
			lines = append(lines, "but it has no record that the checks of the other members passed, so nobody knows whether they are well. Before you take this one down: "+
				"sudo upkeep-agent lease release, and then sudo upkeep-agent lease take")
		default:
			lines = append(lines, "when the machine is well again: sudo upkeep-agent lease release")
		}
	}
	for _, o := range l.Others {
		lines = append(lines, fmt.Sprintf("another member may have it: %s, since %s, %s, asked for by %s. This machine said yes to that, and has not heard "+
			"that it is over", o.Member, at(o.Since), o.Purpose(), text.Line(o.By)))
	}
	for _, o := range l.Dropped {
		lines = append(lines, fmt.Sprintf("a machine that was taken out of the group may have it: %s, since %s, %s, asked for by %s. This machine "+
			"said yes to that, and has not heard that it is over. It may be down in the middle of its run, so no job that needs the lease runs here, "+
			"and no other member gets it from this machine, until it says that it is over. If it cannot, put it back in the group, or if it will "+
			"never come back: sudo upkeep-agent lease forget %s", o.Member, at(o.Since), o.Purpose(), text.Line(o.By), o.Member))
	}
	for _, o := range l.OtherKeys {
		if o.Mine {
			lines = append(lines, fmt.Sprintf("a lease message from %s, at %s, is for another key, %s, than this machine has, so it got no answer. "+
				"If %[1]s still has that one for this machine, nobody in the group gets the lease until it has the new line: sudo upkeep-agent key here prints it, and there: "+
				"sudo upkeep-agent add --new, and then restart the agent", o.Member, at(o.At), o.Key.Short()))
			continue
		}
		lines = append(lines, fmt.Sprintf("a lease message that says it is from %s, at %s, has another key, %s, than this machine has for it, so it got no answer. "+
			"If that machine has a new key, nobody in the group gets the lease until this one has its line: sudo upkeep-agent key there prints it, and here: sudo upkeep-agent add --new, and then restart the agent", o.Member, at(o.At), o.Key.Short()))
	}
	if l.Mute != "" {
		lines = append(lines, "this machine answers no other member, so none of them gets the lease: "+text.Line(l.Mute))
	}
	if l.Down != "" {
		lines = append(lines, text.Line(l.Down))
	}
	return lines
}

// showLease prints what the agent knows of its group's lease.
func showLease(to io.Writer, s agent.Status) {
	if s.Lease == nil {
		fmt.Fprintln(to, "This machine is in no group, so there is no lease.")
		return
	}
	for _, l := range leaseLines(*s.Lease, s.Blocked) {
		fmt.Fprintln(to, capital(l))
	}
}

// capital begins a line with a capital letter.
func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// showStatus prints the agent's status, with where Prometheus gets its metrics.
func showStatus(to io.Writer, s agent.Status, metrics string) {
	if r := s.Running; r == nil {
		fmt.Fprintln(to, "Running:  nothing")
	} else {
		fmt.Fprint(to, "Running:  ", r.Run.Title())
		if r.Resumes != nil {
			fmt.Fprintf(to, ", which goes on with %s,", r.Resumes.Title())
		}
		if r.By != "" { // else the run cannot be read
			fmt.Fprintf(to, " since %s, asked for by %s", at(r.Since), text.Line(r.By))
		}
		fmt.Fprintln(to)
		if !r.StepSince.IsZero() {
			fmt.Fprintf(to, "          step %s since %s\n", r.Step, at(r.StepSince))
		}
		if r.Failed != "" {
			fmt.Fprintf(to, "          its last try failed: %s\n", text.Line(r.Failed))
		}
		if r.Passed > 0 {
			fmt.Fprintf(to, "          it has passed %d of %d times in a row\n", r.Passed, r.Passes)
		}
		if !r.NextTry.IsZero() {
			fmt.Fprintf(to, "          try %d starts at %s\n", r.Try+1, at(r.NextTry))
		} else if r.Try > 1 {
			fmt.Fprintf(to, "          this is try %d\n", r.Try)
		}
		if r.Stuck != "" {
			fmt.Fprintf(to, "          %s\n", text.Line(r.Stuck))
		}
	}
	if len(s.Blocked) == 0 {
		fmt.Fprintln(to, "Blocked:  no")
	}
	for i, b := range s.Blocked {
		label := "Blocked:  "
		if i > 0 {
			label = "          and "
		}
		fmt.Fprintf(to, "%ssince %s, by %s: %s\n", label, at(b.Since), b.Run.Title(), text.Line(b.Why))
		if b.Forget != "" {
			fmt.Fprintln(to, "          "+text.Line(b.Then()))
		}
	}
	resumed := slices.DeleteFunc(slices.Clone(s.Blocked), func(b jobs.Block) bool { return b.Forget != "" })
	if len(resumed) > 0 && (s.Running == nil || s.Running.Resumes == nil) {
		then := resumed[0].Then()
		switch {
		case len(resumed) > 1:
			then += ". This goes on with " + resumed[0].Run.Title() + ", and each of the others has to be resumed after it"
		case len(s.Blocked) > 1:
			then += ". This goes on with " + resumed[0].Run.Title()
		}
		fmt.Fprintln(to, "          "+then)
	}
	if c := s.Server; c != nil && c.Up {
		fmt.Fprintf(to, "Server:   connected since %s\n", at(c.Since))
	} else if c != nil {
		fmt.Fprintf(to, "Server:   not connected since %s: %s\n", at(c.Since), text.Line(c.Why))
		if c.Add != "" {
			fmt.Fprintf(to, "          To let this machine in, on the Upkeep server's:\n  %s\n          The agent tries again by itself, at the latest after %s. The server looks every 30 seconds at a list that was written by hand.\n", c.Add, c.Again)
		}
	}
	if s.Lease != nil {
		l := *s.Lease
		if c := s.Server; c != nil && l.Down == agent.NotConnected(c.Why) { // the line above says it
			l.Down = ""
		}
		for i, line := range leaseLines(l, s.Blocked) {
			fmt.Fprintln(to, []string{"Lease:    ", "          "}[min(i, 1)]+line)
		}
	}
	if p := s.Reboot; p != nil {
		fmt.Fprintf(to, "Reboot:   pending since %s, asked for by step %s of %s\n", at(p.Since), p.Step, p.Run.Title())
		switch l, first := s.Lease, ""; {
		case s.Running != nil: // a reboot would cut it off
		case l != nil && !l.Held && (l.Mine != nil || len(s.Blocked) > 0):
			fmt.Fprintln(to, "          Do not do it before the machine has the lease: another member may be down")
		case len(s.Blocked) > 0 || l != nil && l.Held:
			fmt.Fprintln(to, "          To do it now: sudo systemctl reboot")
		case l != nil && len(l.Dropped) > 0:
			fmt.Fprintln(to, "          Do not do it before the lease of the machine that was taken out of the group is over: it may be down")
		case l != nil && l.Down != "":
			fmt.Fprintln(to, "          The machine cannot ask for the lease. To do it now, see that every other member is well, and then: sudo systemctl reboot")
		default:
			if l != nil {
				first = "sudo upkeep-agent lease take, and then "
			}
			fmt.Fprintln(to, "          The next run that gets to a reboot step does it. To do it now: sudo upkeep-agent run JOB --ignore-reboot-limit,\n"+
				"          with a job that has one, or "+first+"sudo systemctl reboot")
		}
	}
	if metrics != "" {
		fmt.Fprint(to, "Metrics:  ")
		if s.NoMetrics != "" {
			fmt.Fprintf(to, "the agent cannot write them: %s. They are ", text.Line(s.NoMetrics))
		}
		fmt.Fprintln(to, text.Line(metrics))
	}
	if s.Changed != "" {
		fmt.Fprintln(to, "Changed: ", s.Changed)
	}
	fmt.Fprintln(to)
	t := tabwriter.NewWriter(to, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "JOB\tLAST RUN\tENDED\tRESULT")
	for _, l := range s.Jobs {
		if l.Run == nil {
			fmt.Fprintf(t, "%s\tnever\t\t\n", l.Job)
			continue
		}
		ended, result := "", []string{}
		if !l.Ended.IsZero() {
			ended = at(l.Ended)
		}
		for _, s := range []string{string(l.Result) + jobs.WithWarning(l.Warned), text.Line(l.Why)} {
			if s != "" {
				result = append(result, s)
			}
		}
		if l.Rebooted {
			result[0] += ", rebooted since"
		}
		fmt.Fprintf(t, "%s\t#%d\t%s\t%s\n", l.Job, l.Run.Number, ended, strings.Join(result, ": "))
	}
	t.Flush()
}
