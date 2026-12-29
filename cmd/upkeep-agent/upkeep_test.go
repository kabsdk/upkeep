package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
)

// shows is showStatus without the line about the metrics, which systemd is asked for.
func shows(to io.Writer, s agent.Status) { showStatus(to, s, "") }

// answering is an agent that gives the same answer to everybody, and then hangs up or waits.
func answering(t *testing.T, hangUp bool, answer ...agent.Message) (socket string) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "agent.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = json.NewDecoder(conn).Decode(new(agent.Request))
			for _, m := range answer {
				_ = json.NewEncoder(conn).Encode(m)
			}
			if hangUp {
				conn.Close()
			}
		}
	}()
	return socket
}

func TestShow(t *testing.T) {
	const run = "patch #15"
	started := agent.Message{Kind: agent.Happened, Run: run, Text: "started, asked for by root"}
	output := agent.Message{Kind: agent.Output, Run: run, Text: "\x1b[1;32mInstalled\x1b[0m:\tkernel\x07\x1b]0;title\r"}
	step := agent.Message{Kind: agent.Happened, Run: run, Text: "step patch passed in 3m"}
	ended := func(as jobs.Result) agent.Message {
		return agent.Message{Kind: agent.Ended, Run: run, Text: string(as) + " after 3m", Result: as}
	}
	for _, c := range []struct {
		name           string
		do             string
		hangUp         bool
		answer         []agent.Message
		code           int
		stdout, stderr string
	}{
		{"a job that succeeds", "run", false, []agent.Message{started, output, step, ended(jobs.Succeeded)}, 0,
			"TIME patch #15 started, asked for by root\n  Installed:\tkernel]0;title\nTIME step patch passed in 3m\npatch #15 succeeded after 3m\n", ""},
		{"nothing to do", "run", false, []agent.Message{ended(jobs.NothingToDo)}, 0, "patch #15 nothing to do after 3m\n", ""},
		{"a reboot is pending", "run", false, []agent.Message{ended(jobs.RebootPending)}, 0, "patch #15 reboot pending after 3m\n", ""},
		{"deferred", "run", false, []agent.Message{ended(jobs.Deferred)}, 1, "patch #15 deferred after 3m\n", ""},
		{"blocked", "run", false, []agent.Message{{Kind: agent.Ended, Run: run, Text: "blocked after 3m", Result: jobs.Blocked, Folder: "/runs/patch-15"}}, 1,
			"patch #15 blocked after 3m\nThe output of each command is in /runs/patch-15\n", ""},
		{"with an older config", "run", false, []agent.Message{{Kind: agent.Notice, Text: "agent.yaml has changed"}, ended(jobs.Succeeded)}, 0,
			"patch #15 succeeded after 3m\n", "upkeep-agent: note: agent.yaml has changed\n"},
		{"somebody aborts it", "run", false, []agent.Message{ended(jobs.Aborted)}, 1, "patch #15 aborted after 3m\n", ""},
		{"an abort", "abort", false, []agent.Message{ended(jobs.Aborted)}, 0, "patch #15 aborted after 3m\n", ""},
		{"an abort that came too late", "abort", false, []agent.Message{ended(jobs.Succeeded)}, 1, "patch #15 succeeded after 3m\n", ""},
		{"refused", "run", false, []agent.Message{{Kind: agent.Refused, Text: "refused: it is blocked"}}, 1, "", "upkeep-agent: refused: it is blocked\n"},
		{"a resumed job", "resume", false, []agent.Message{ended(jobs.Succeeded)}, 0, "patch #15 succeeded after 3m\n", ""},
		{"a resumed job that fails again", "resume", false, []agent.Message{ended(jobs.Blocked)}, 1, "patch #15 blocked after 3m\n", ""},
		{"the agent stops", "run", true, []agent.Message{started}, 2, "TIME patch #15 started, asked for by root\n",
			"upkeep-agent: the agent has stopped answering, as when it restarts; patch #15 goes on if its first command had started\n" +
				"To see whether it does: sudo upkeep-agent status\nTo see it again:        sudo upkeep-agent watch\n" +
				"Why it stopped:         sudo journalctl -t upkeep-agent _UID=0 -n 20\n"},
		{"the machine reboots", "run", true, []agent.Message{started, {Kind: agent.Happened, Run: run, Text: "it reboots", Reboots: true}}, 2,
			"TIME patch #15 started, asked for by root\nTIME it reboots\n", "upkeep-agent: the machine reboots, and patch #15 goes on after the boot\n" +
				"To see it then:          sudo upkeep-agent watch\nTo see how it has ended: sudo upkeep-agent status\n"},
		{"the agent stops after a reboot that was skipped", "run", true, []agent.Message{{Kind: agent.Happened, Run: run, Text: "it reboots", Reboots: true}, step}, 2,
			"TIME patch #15 it reboots\nTIME step patch passed in 3m\n", "upkeep-agent: the agent has stopped answering, as when it restarts; patch #15 goes on if its first command had started\n" +
				"To see whether it does: sudo upkeep-agent status\nTo see it again:        sudo upkeep-agent watch\n" +
				"Why it stopped:         sudo journalctl -t upkeep-agent _UID=0 -n 20\n"},
		{"the agent stops before it answers an abort", "abort", true, nil, 2, "", "upkeep-agent: the agent has stopped answering, as when it restarts\n" +
			"If the job still runs, abort it again: sudo upkeep-agent abort\nWhy it stopped:  sudo journalctl -t upkeep-agent _UID=0 -n 20\n"},
		{"the agent stops before it answers", "run", true, nil, 2, "", "upkeep-agent: the agent has stopped answering, as when it restarts\n" +
			"If patch has not started yet, it will not start any more. To see whether it has: sudo upkeep-agent status\n" +
			"Why it stopped:  sudo journalctl -t upkeep-agent _UID=0 -n 20\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := ask(t.Context(), answering(t, c.hangUp, c.answer...), agent.Request{Do: c.do, Job: "patch"}, shows, &stdout, &stderr)
			got := regexp.MustCompile(`(?m)^\d\d:\d\d:\d\d `).ReplaceAllString(stdout.String(), "TIME ")
			if code != c.code || got != c.stdout || stderr.String() != c.stderr {
				t.Errorf("%d\n%q\n%q\nwant %d\n%q\n%q", code, got, stderr.String(), c.code, c.stdout, c.stderr)
			}
		})
	}
}

func TestStopWatching(t *testing.T) {
	socket := answering(t, false, agent.Message{Kind: agent.Happened, Run: "patch #15", Text: "started"})
	for do, want := range map[string]string{
		"run":   "\nupkeep-agent: stopped watching; patch #15 goes on\nTo see it again: sudo upkeep-agent watch\nTo stop it, until a step with the lease has begun: sudo upkeep-agent abort\n",
		"abort": "\nupkeep-agent: stopped watching; patch #15 goes on\nTo see it again: sudo upkeep-agent watch\n",
		// It cannot be aborted.
		"resume": "\nupkeep-agent: stopped watching; patch #15 goes on\nTo see it again: sudo upkeep-agent watch\n",
	} {
		ctx, interrupt := context.WithCancel(t.Context())
		var stderr bytes.Buffer
		stdout := writer(func(b []byte) { interrupt() })
		if code := ask(ctx, socket, agent.Request{Do: do}, shows, stdout, &stderr); code != 130 || stderr.String() != want {
			t.Errorf("%s: %d, %q", do, code, stderr.String())
		}
	}
	// Before the agent has said anything, nobody can tell whether the job has started.
	for do, want := range map[string]string{
		"run":    "\nupkeep-agent: stopped waiting; the agent has not answered yet\nIf patch has not started yet, it will not start any more. To see whether it has: sudo upkeep-agent status\n",
		"resume": "\nupkeep-agent: stopped waiting; the agent has not answered yet\nIf the resumed job has not started yet, it will not start any more. To see whether it has: sudo upkeep-agent status\n",
		"abort":  "\nupkeep-agent: stopped waiting; the agent has not answered yet\nIt may still abort the job once it answers again. If the agent restarts first, abort it again\n",
		"watch":  "\nupkeep-agent: stopped watching; what runs goes on\nTo see it again: sudo upkeep-agent watch\nTo stop it, until a step with the lease has begun: sudo upkeep-agent abort\n",
	} {
		ctx, interrupt := context.WithCancel(t.Context())
		interrupt()
		var stderr bytes.Buffer
		if code := ask(ctx, socket, agent.Request{Do: do, Job: "patch"}, shows, &stderr, &stderr); code != 130 || stderr.String() != want {
			t.Errorf("%s: %d, %q", do, code, stderr.String())
		}
	}
	var stderr bytes.Buffer
	if code := ask(t.Context(), socket+".gone", agent.Request{Do: "abort"}, shows, &stderr, &stderr); code != 2 ||
		!strings.HasPrefix(stderr.String(), "upkeep-agent: the agent does not answer") || !strings.HasSuffix(stderr.String(), "See sudo journalctl -t upkeep-agent _UID=0 -n 20\n") {
		t.Errorf("%d, %q", code, stderr.String())
	}
}

func TestShowStatus(t *testing.T) {
	at := time.Date(2026, 12, 16, 2, 0, 4, 0, time.Local)
	id := func(job string, n uint64) *runner.RunID { return &runner.RunID{Job: job, Number: n} }
	never := agent.Status{Status: jobs.Status{Jobs: []jobs.LastRun{{Job: "patch"}}}}
	busy := agent.Status{
		Status: jobs.Status{
			Running: &jobs.Running{Run: *id("backup", 312), By: "kabs as root", Since: at, Step: "dump", StepSince: at.Add(time.Minute)},
			Blocked: []jobs.Block{{Run: *id("patch", 17), Why: "step patch: command 03, /patch: exit code 1", Since: at.Add(-time.Hour), Step: "patch"},
				{Run: *id("backup", 309), Why: "its run.json is empty", Since: at.Add(-30 * time.Minute)}},
			Jobs: []jobs.LastRun{
				{Job: "backup", Run: id("backup", 311), Result: jobs.Succeeded, Ended: at.Add(-24 * time.Hour), Warned: []string{"dump"}},
				{Job: "find-updates", Run: id("find-updates", 3), Why: "it cannot be read: run.json: it is empty or cut off"},
				{Job: "patch", Run: id("patch", 15), Result: jobs.Blocked, Why: "step patch: exit code 1", Ended: at.Add(-48 * time.Hour)},
				{Job: "reboot", Run: id("reboot", 4), Result: jobs.RebootPending, Ended: at.Add(-48 * time.Hour), Rebooted: true},
			},
		},
		Changed: "/etc/upkeep/agent.yaml has changed",
	}
	busy.Reboot = &jobs.PendingReboot{Run: *id("patch", 15), Step: "patch", Since: at.Add(-48 * time.Hour)}
	stuck := agent.Status{Status: jobs.Status{Running: &jobs.Running{Run: *id("backup", 313), By: "root", Since: at, Step: "dump", StepSince: at, Try: 2,
		NextTry: at.Add(time.Minute), Failed: "command 02, /dump: exit code 1", Stuck: "it waits, because the disk is full"}}}
	resumed := agent.Status{Status: jobs.Status{
		Running: &jobs.Running{Run: *id("patch", 18), By: "root", Since: at, Step: "post-check", StepSince: at, Try: 3, Failed: "exit code 1", Resumes: id("patch", 17)},
		Blocked: []jobs.Block{{Run: *id("patch", 17), Why: "exit code 1", Since: at}},
	}}
	stray := jobs.Block{Run: *id("gone", 3), Why: "the machine had the lease for it. app02.example.com says so", Since: at, Forget: "app01.example.com"}
	pending := &jobs.PendingReboot{Run: *id("patch", 15), Step: "patch", Since: at}
	needsReboot := agent.Status{Status: jobs.Status{Reboot: pending}}
	blockedToo := agent.Status{Status: jobs.Status{Reboot: pending, Blocked: []jobs.Block{{Run: *id("patch", 15), Why: "exit code 1", Since: at}}}}
	unreadable := agent.Status{Status: jobs.Status{Running: &jobs.Running{Run: *id("patch", 18)}}}
	connected := agent.Status{Server: &agent.Connection{Up: true, Since: at}, Status: jobs.Status{Lease: &jobs.Lease{Group: "app"}}}
	why := "the Upkeep server at upkeep.example.com:8443 closed the connection"
	notConnected := agent.Status{Server: &agent.Connection{Why: why, Since: at},
		Status: jobs.Status{Lease: &jobs.Lease{Group: "app", Down: agent.NotConnected(why)}}}
	refused := agent.Status{Server: &agent.Connection{Why: why, Since: at, Add: "sudo upkeep-server add agent app01.example.com sha256//x=", Again: "1m"}}
	noCert := agent.Status{Server: &agent.Connection{Why: why, Since: at},
		Status: jobs.Status{Lease: &jobs.Lease{Group: "app", Down: "/etc/upkeep/machines has no line that counts for app02.example.com"}}}
	for want, s := range map[string]agent.Status{
		`Running:  nothing
Blocked:  no

JOB    LAST RUN  ENDED  RESULT
patch  never            
`: never,
		`Running:  backup #312 since 2026-12-16 02:00:04, asked for by kabs as root
          step dump since 2026-12-16 02:01:04
Blocked:  since 2026-12-16 01:00:04, by patch #17: step patch: command 03, /patch: exit code 1
          and since 2026-12-16 01:30:04, by backup #309: its run.json is empty
          Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step patch again and every step after it. This goes on with patch #17, and each of the others has to be resumed after it
Reboot:   pending since 2026-12-14 02:00:04, asked for by step patch of patch #15
Changed:  /etc/upkeep/agent.yaml has changed

JOB           LAST RUN  ENDED                RESULT
backup        #311      2026-12-15 02:00:04  succeeded, with a warning at step dump
find-updates  #3                             it cannot be read: run.json: it is empty or cut off
patch         #15       2026-12-14 02:00:04  blocked: step patch: exit code 1
reboot        #4        2026-12-14 02:00:04  reboot pending, rebooted since
`: busy,
		`Running:  nothing
Blocked:  since 2026-12-16 02:00:04, by gone #3: the machine had the lease for it. app02.example.com says so
          Look at the machine, as such a job may have left it half changed. Its config has no such job with a step that needs the lease, so there is nothing to resume. If nobody knows such a job, somebody may have broken into the member that says so: quarantine that one first, or it can say so again. Once the machine is well, run on app01.example.com, as root: sudo upkeep-agent lease forget app01.example.com

JOB  LAST RUN  ENDED  RESULT
`: {Status: jobs.Status{Blocked: []jobs.Block{stray}}},
		`Running:  nothing
Blocked:  since 2026-12-16 02:00:04, by gone #3: the machine had the lease for it. app02.example.com says so
          Look at the machine, as such a job may have left it half changed. Its config has no such job with a step that needs the lease, so there is nothing to resume. If nobody knows such a job, somebody may have broken into the member that says so: quarantine that one first, or it can say so again. Once the machine is well, run on app01.example.com, as root: sudo upkeep-agent lease forget app01.example.com
          and since 2026-12-16 02:00:04, by patch #17: exit code 1
          Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step patch again and every step after it. This goes on with patch #17

JOB  LAST RUN  ENDED  RESULT
`: {Status: jobs.Status{Blocked: []jobs.Block{stray, {Run: *id("patch", 17), Step: "patch", Why: "exit code 1", Since: at}}}},
		`Running:  backup #313 since 2026-12-16 02:00:04, asked for by root
          step dump since 2026-12-16 02:00:04
          its last try failed: command 02, /dump: exit code 1
          try 3 starts at 2026-12-16 02:01:04
          it waits, because the disk is full
Blocked:  no

JOB  LAST RUN  ENDED  RESULT
`: stuck,
		`Running:  patch #18, which goes on with patch #17, since 2026-12-16 02:00:04, asked for by root
          step post-check since 2026-12-16 02:00:04
          its last try failed: exit code 1
          this is try 3
Blocked:  since 2026-12-16 02:00:04, by patch #17: exit code 1

JOB  LAST RUN  ENDED  RESULT
`: resumed,
		`Running:  nothing
Blocked:  no
Reboot:   pending since 2026-12-16 02:00:04, asked for by step patch of patch #15
          The next run that gets to a reboot step does it. To do it now: sudo upkeep-agent run JOB --ignore-reboot-limit,
          with a job that has one, or sudo systemctl reboot

JOB  LAST RUN  ENDED  RESULT
`: needsReboot,
		`Running:  nothing
Blocked:  since 2026-12-16 02:00:04, by patch #15: exit code 1
          Look at the machine, repair what is wrong, and name the step to go on from: sudo upkeep-agent resume --from-step STEP
Reboot:   pending since 2026-12-16 02:00:04, asked for by step patch of patch #15
          To do it now: sudo systemctl reboot

JOB  LAST RUN  ENDED  RESULT
`: blockedToo,
		`Running:  patch #18
Blocked:  no

JOB  LAST RUN  ENDED  RESULT
`: unreadable,
		`Running:  nothing
Blocked:  no
Server:   connected since 2026-12-16 02:00:04
Lease:    this machine does not have the lease of group app

JOB  LAST RUN  ENDED  RESULT
`: connected,
		`Running:  nothing
Blocked:  no
Server:   not connected since 2026-12-16 02:00:04: the Upkeep server at upkeep.example.com:8443 closed the connection
Lease:    this machine does not have the lease of group app

JOB  LAST RUN  ENDED  RESULT
`: notConnected,
		`Running:  nothing
Blocked:  no
Server:   not connected since 2026-12-16 02:00:04: the Upkeep server at upkeep.example.com:8443 closed the connection
          To let this machine in, on the Upkeep server's:
  sudo upkeep-server add agent app01.example.com sha256//x=
          The agent tries again by itself, at the latest after 1m. The server looks every 30 seconds at a list that was written by hand.

JOB  LAST RUN  ENDED  RESULT
`: refused,
		`Running:  nothing
Blocked:  no
Server:   not connected since 2026-12-16 02:00:04: the Upkeep server at upkeep.example.com:8443 closed the connection
Lease:    this machine does not have the lease of group app
          /etc/upkeep/machines has no line that counts for app02.example.com

JOB  LAST RUN  ENDED  RESULT
`: noCert,
		`Running:  nothing
Blocked:  no
Lease:    this machine does not have the lease of group app
          another member may have it: app02.example.com, since 2026-12-16 02:00:04, for patch #7, asked for by root. This machine said yes to that, and has not heard that it is over
Reboot:   pending since 2026-12-16 02:00:04, asked for by step patch of patch #15
          The next run that gets to a reboot step does it. To do it now: sudo upkeep-agent run JOB --ignore-reboot-limit,
          with a job that has one, or sudo upkeep-agent lease take, and then sudo systemctl reboot

JOB  LAST RUN  ENDED  RESULT
`: {Status: jobs.Status{Reboot: pending, Lease: &jobs.Lease{Group: "app", Others: []jobs.Other{
			{Member: "app02.example.com", Lease: lease.Lease{ID: "a", Run: *id("patch", 7), By: "root", Since: at}}}}}},
	} {
		var stdout, stderr bytes.Buffer
		if code := ask(t.Context(), answering(t, false, agent.Message{Kind: agent.State, Status: &s}), agent.Request{Do: "status"}, shows, &stdout, &stderr); code != 0 || stderr.Len() > 0 {
			t.Errorf("%d, %q", code, stderr.String())
		}
		if stdout.String() != want {
			t.Errorf("got\n%s", stdout.String())
		}
	}
}

func TestShowMetrics(t *testing.T) {
	for want, s := range map[string]agent.Status{
		"\nMetrics:  on 127.0.0.1:9138, for this machine only\n":                                                {},
		"\nMetrics:  the agent cannot write them: no room. They are on 127.0.0.1:9138, for this machine only\n": {NoMetrics: "no room"},
	} {
		var out bytes.Buffer
		if showStatus(&out, s, "on 127.0.0.1:9138, for this machine only"); !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

func TestShowLease(t *testing.T) {
	const dropped = "A machine that was taken out of the group may have it: app03.example.com, since 2026-12-16 02:00:04, for patch #7, asked for " +
		"by root. This machine said yes to that, and has not heard that it is over. It may be down in the middle of its run, so no job that needs " +
		"the lease runs here, and no other member gets it from this machine, until it says that it is over. If it cannot, put it back in the " +
		"group, or if it will never come back: sudo upkeep-agent lease forget app03.example.com\n"
	at := time.Date(2026, 12, 16, 2, 0, 4, 0, time.Local)
	patch := &lease.Lease{ID: "a", Run: runner.RunID{Job: "patch", Number: 7}, By: "root", Since: at}
	byHand := &lease.Lease{ID: "b", Run: runner.RunID{Job: lease.JobByHand, Number: 3}, By: "kabs as \x1b[1mroot", Since: at}
	for want, l := range map[string]*jobs.Lease{
		"This machine is in no group, so there is no lease.\n":                                                 nil,
		"This machine does not have the lease of group app\nNo server\n":                                       {Group: "app", Down: "no server"},
		"This machine has the lease of group app since 2026-12-16 02:00:04, for patch #7, asked for by root\n": {Group: "app", Mine: patch, Held: true},
		"This machine has the lease of group app since 2026-12-16 02:00:04, to work on it by hand, asked for by kabs as root\n" +
			"When the machine is well again: sudo upkeep-agent lease release\n": {Group: "app", Mine: byHand, Held: true},
		"This machine had the lease of group app, to work on it by hand, asked for by kabs as root, before it booted, its group changed or it lost its files. " +
			"It is not sure of it, and asks the others again: app02 did not answer\n" +
			"Do not go on before this says that the machine has it. Or give it up: sudo upkeep-agent lease release\n": {Group: "app", Mine: byHand, Again: true, Waits: "app02 did not answer"},
		"This machine has every other member's yes to the lease of group app, to work on it by hand, asked for by kabs as root, and checks now whether they are well. " +
			"Do not start yet\n": {Group: "app", Mine: byHand, Held: true, Checks: jobs.ChecksRun},
		"This machine has the lease of group app since 2026-12-16 02:00:04, to work on it by hand, asked for by kabs as root\n" +
			"But it has no record that the checks of the other members passed, so nobody knows whether they are well. Before you take this one down: sudo upkeep-agent lease release, " +
			"and then sudo upkeep-agent lease take\n": {Group: "app", Mine: byHand, Held: true, Checks: jobs.ChecksCut},
		"This machine is in no group any more, and root has the lease since 2026-12-16 02:00:04, to work on it by hand, asked for by kabs as root. Until it is over, " +
			"no job runs that needs it\nWhen the machine is well again: sudo upkeep-agent lease release\n": {Mine: byHand, Held: true},
		"This machine does not have the lease of group app\nThis machine answers no other member, so none of them gets the lease: no space left\n": {Group: "app", Mute: "no space left"},
		"This machine asks for the lease of group app, for patch #7: app02 did not answer\n":                                                       {Group: "app", Mine: patch, Waits: "app02 did not answer"},
		"This machine does not have the lease of group app\nA lease message that says it is from app02, at 2026-12-16 02:00:04, has another key, " + (keys.Hash{1}).Short() + ", than this machine has for it, " +
			"so it got no answer. If that machine has a new key, nobody in the group gets the lease until this one has its line: sudo upkeep-agent key there prints it, and here: sudo upkeep-agent add --new, " +
			"and then restart the agent\n": {Group: "app", OtherKeys: []jobs.OtherKey{{Member: "app02", Key: keys.Hash{1}, At: at}}},
		"This machine does not have the lease of group app\nA lease message from app02, at 2026-12-16 02:00:04, is for another key, " + (keys.Hash{1}).Short() + ", than this machine has, " +
			"so it got no answer. If app02 still has that one for this machine, nobody in the group gets the lease until it has the new line: sudo upkeep-agent key here prints it, and there: " +
			"sudo upkeep-agent add --new, and then restart the agent\n": {Group: "app", OtherKeys: []jobs.OtherKey{{Member: "app02", Key: keys.Hash{1}, Mine: true, At: at}}},
		"This machine does not have the lease of group app\n" + dropped: {Group: "app", Dropped: []jobs.Other{{Member: "app03.example.com", Lease: *patch}}},
		"This machine is in no group any more\n" + dropped:              {Dropped: []jobs.Other{{Member: "app03.example.com", Lease: *patch}}},
	} {
		var out bytes.Buffer
		showLease(&out, agent.Status{Status: jobs.Status{Lease: l}})
		if out.String() != want {
			t.Errorf("got\n%s, want\n%s", out.String(), want)
		}
	}
	var out bytes.Buffer
	showLease(&out, agent.Status{Status: jobs.Status{Lease: &jobs.Lease{Group: "app", Mine: byHand, Held: true}, Blocked: []jobs.Block{{Run: patch.Run, Since: at, Why: "exit code 1"}}}})
	if want := "\nThe agent is blocked too, by patch #7. The machine keeps the lease until you have run these, in this order: sudo upkeep-agent resume, and then " +
		"sudo upkeep-agent lease release\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("got\n%s, want\n%s", out.String(), want)
	}
	out.Reset()
	showLease(&out, agent.Status{Status: jobs.Status{Lease: &jobs.Lease{Group: "app", Mine: byHand, Held: true},
		Blocked: []jobs.Block{{Run: runner.RunID{Job: "gone", Number: 1}, Forget: "app01.example.com"}, {Run: patch.Run}, {Run: runner.RunID{Job: "k3s", Number: 2}}}}})
	if want := " in this order: sudo upkeep-agent lease forget app01.example.com, and then sudo upkeep-agent resume, and then sudo upkeep-agent lease release\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("got\n%s, want\n%s", out.String(), want)
	}
}

// How to do a reboot that is still needed, by what the machine has. Two members may not be down at once.
func TestShowPendingReboot(t *testing.T) {
	at := time.Date(2026, 12, 16, 2, 0, 4, 0, time.Local)
	pending := &jobs.PendingReboot{Run: runner.RunID{Job: "patch", Number: 15}, Step: "patch", Since: at}
	mine := &lease.Lease{ID: "b", Run: runner.RunID{Job: lease.JobByHand, Number: 3}, By: "root", Since: at}
	blocked := []jobs.Block{{Run: pending.Run, Since: at, Why: "exit code 1"}}
	const now, take, not = "To do it now: sudo systemctl reboot\n", "or sudo upkeep-agent lease take, and then sudo systemctl reboot\n",
		"Do not do it before the machine has the lease: another member may be down\n"
	for _, c := range []struct {
		name string
		s    jobs.Status
		want string
	}{
		{"in no group", jobs.Status{}, "or sudo systemctl reboot\n"},
		{"in no group, blocked", jobs.Status{Blocked: blocked}, now},
		{"in a group", jobs.Status{Lease: &jobs.Lease{Group: "app"}}, take},
		{"root has the lease", jobs.Status{Lease: &jobs.Lease{Group: "app", Mine: mine, Held: true}}, now},
		{"blocked", jobs.Status{Blocked: blocked, Lease: &jobs.Lease{Group: "app", Mine: mine, Held: true}}, now},
		{"blocked, and not sure of the lease", jobs.Status{Blocked: blocked, Lease: &jobs.Lease{Group: "app", Mine: mine, Again: true}}, not},
		{"not sure of the lease", jobs.Status{Lease: &jobs.Lease{Group: "app", Mine: mine, Again: true}}, not},
		{"it cannot ask", jobs.Status{Lease: &jobs.Lease{Group: "app", Down: "no server"}},
			"The machine cannot ask for the lease. To do it now, see that every other member is well, and then: sudo systemctl reboot\n"},
		{"one that was taken out may have it", jobs.Status{Lease: &jobs.Lease{Dropped: []jobs.Other{{Member: "app03", Lease: *mine}}}},
			"Do not do it before the lease of the machine that was taken out of the group is over: it may be down\n"},
	} {
		var out bytes.Buffer
		c.s.Reboot = pending
		shows(&out, agent.Status{Status: c.s})
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%s: no %q in\n%s", c.name, c.want, out.String())
		}
	}
}

type writer func([]byte)

func (w writer) Write(b []byte) (int, error) { w(b); return len(b), nil }

func TestArguments(t *testing.T) {
	for _, c := range []struct {
		args string
		code int
	}{
		{"", 2}, {"run", 2}, {"run patch now", 2}, {"run --help", 2}, {"abort patch", 2}, {"resume now", 2}, {"resume --from-step", 2}, {"resume --from-step=patch", 2}, {"resume --from-step --ignore-reboot-limit", 2}, {"resume patch --from-step", 2}, {"unblock", 2}, {"watch patch", 2}, {"status -v", 2}, {"start patch", 2}, {"lease take now", 2}, {"lease steal", 2}, {"lease forget", 2}, {"lease forget a b", 2}, {"lease forget --all", 2},
		{"run --ignore-reboot-limit", 2}, {"run patch now --ignore-reboot-limit", 2}, {"status --ignore-reboot-limit", 2}, {"run patch --ignore-reboot-limits", 2},
		{"help", 0}, {"--help", 0}, {"version", 0},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(c.args), nil, &stdout, &stderr); code != c.code || (stdout.Len() > 0) != (code == 0) || (stderr.Len() > 0) == (code == 0) {
			t.Errorf("upkeep-agent %s: %d, %q, %q", c.args, code, stdout.String(), stderr.String())
		}
		if hint := strings.HasPrefix(stderr.String(), "upkeep-agent: resume goes on with the job that blocked the agent, and takes no name: "); hint != strings.HasPrefix(c.args, "resume") {
			t.Errorf("upkeep-agent %s: %q", c.args, stderr.String())
		}
		if unknown := strings.HasPrefix(stderr.String(), `upkeep-agent: there is no command "start"`); unknown != (c.args == "start patch") {
			t.Errorf("upkeep-agent %s: %q", c.args, stderr.String())
		}
	}
	if os.Geteuid() == 0 {
		return
	}
	for _, args := range []string{"resume", "resume --from-step patch", "resume --ignore-reboot-limit", "resume --from-step reboot --ignore-reboot-limit",
		"lease", "lease take", "lease release", "lease forget app02.example.com", "run patch --ignore-reboot-limit",
		"run --ignore-reboot-limit patch"} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), nil, &stdout, &stderr); code != 2 || stderr.String() != "upkeep-agent: only root may do this: sudo upkeep-agent "+args+"\n" {
			t.Errorf("upkeep-agent %s: %d, %q", args, code, stderr.String())
		}
	}
}

// Whoever gives upkeep-agent what upkeepctl takes is told so, with the command to use.
func TestForUpkeepctl(t *testing.T) {
	for args, want := range map[string]string{
		"agents":                                           "which asks the Upkeep server: upkeepctl agents\n",
		"schedule pause nightly --reason x":                "upkeepctl schedule\n",
		"config":                                           "upkeep-agent: for the config of the machine that you are on: sudo upkeep-agent check-config. What the Upkeep server knows of another's: upkeepctl config AGENT\n",
		"run app01 patch --reason x":                       "sudo upkeep-agent run patch. Through the Upkeep server, on another one: upkeepctl run app01 patch --reason TEXT\n",
		"run app01 patch":                                  "upkeepctl run app01 patch --reason TEXT\n",
		"run --reason x app01 patch":                       "upkeepctl run app01 patch --reason TEXT\n",
		"run --reason=x --detach app01 patch":              "upkeepctl run app01 patch --reason TEXT\n",
		"run app01 patch --reason x --ignore-reboot-limit": "upkeepctl run app01 patch --reason TEXT\n",
		"abort app01 patch-5":                              "sudo upkeep-agent abort. Through the Upkeep server, for another one: upkeepctl abort AGENT RUN\n",
		"watch app01":                                      "upkeepctl watch AGENT RUN\n",
		"abort --reason x patch-5":                         "upkeepctl abort AGENT RUN\n",
		"run patch --reason x":                             "",
		"run app01":                                        "",
		"resume app01":                                     "",
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), nil, &stdout, &stderr); want != "" && (code != 2 || stdout.Len() > 0 || !strings.HasSuffix(stderr.String(), want)) {
			t.Errorf("upkeep-agent %s: %d, %q", args, code, stderr.String())
		}
		if strings.Contains(stderr.String(), "upkeepctl") != (want != "") {
			t.Errorf("upkeep-agent %s: %q", args, stderr.String())
		}
	}
}

// upkeep-agent lease forget says what the machine forgot, and then what it knows of the lease now.
func TestForget(t *testing.T) {
	socket := answering(t, false, agent.Message{Kind: agent.Notice, Text: "this machine has forgotten that app02.example.com has the lease"},
		agent.Message{Kind: agent.State, Status: &agent.Status{Status: jobs.Status{Lease: &jobs.Lease{Group: "app"}}}})
	var stdout, stderr bytes.Buffer
	req := agent.Request{Do: agent.DoForget, Member: "app02.example.com"}
	if code := ask(t.Context(), socket, req, showLease, &stdout, &stderr); code != 0 || stderr.Len() > 0 || stdout.String() !=
		"This machine has forgotten that app02.example.com has the lease\nThis machine does not have the lease of group app\n" {
		t.Errorf("%d, %q, %q", code, stdout.String(), stderr.String())
	}
	socket = answering(t, false, agent.Message{Kind: agent.Refused, Text: "this machine has noted no lease of app02.example.com"})
	stdout.Reset()
	if code := ask(t.Context(), socket, req, showLease, &stdout, &stderr); code != 1 || stderr.String() != "upkeep-agent: this machine has noted no lease of app02.example.com\n" {
		t.Errorf("%d, %q, %q", code, stdout.String(), stderr.String())
	}
}
