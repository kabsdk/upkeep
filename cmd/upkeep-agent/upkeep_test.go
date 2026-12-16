package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/jobs"
)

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
		{"blocked", "run", false, []agent.Message{ended(jobs.Blocked)}, 1, "patch #15 blocked after 3m\n", ""},
		{"somebody aborts it", "run", false, []agent.Message{ended(jobs.Aborted)}, 1, "patch #15 aborted after 3m\n", ""},
		{"an abort", "abort", false, []agent.Message{ended(jobs.Aborted)}, 0, "patch #15 aborted after 3m\n", ""},
		{"an abort that came too late", "abort", false, []agent.Message{ended(jobs.Succeeded)}, 1, "patch #15 succeeded after 3m\n", ""},
		{"refused", "run", false, []agent.Message{{Kind: agent.Refused, Text: "refused: it is blocked"}}, 1, "", "upkeep: refused: it is blocked\n"},
		{"unblocked without a check", "unblock", false, []agent.Message{{Kind: agent.Ended, Text: "the agent takes every job again", Result: jobs.Succeeded}}, 0,
			"the agent takes every job again\n", ""},
		{"the agent stops", "run", true, []agent.Message{started}, 2, "TIME patch #15 started, asked for by root\n",
			"upkeep: the agent has stopped answering; patch #15 goes on when it is back: see journalctl -t upkeep-agent\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := ask(t.Context(), answering(t, c.hangUp, c.answer...), agent.Request{Do: c.do}, &stdout, &stderr)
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
		"run":   "\nupkeep: stopped watching; patch #15 goes on. To stop it: sudo upkeep abort\n",
		"abort": "\nupkeep: stopped watching; patch #15 goes on\n",
	} {
		ctx, interrupt := context.WithCancel(t.Context())
		var stderr bytes.Buffer
		stdout := writer(func(b []byte) { interrupt() })
		if code := ask(ctx, socket, agent.Request{Do: do}, stdout, &stderr); code != 130 || stderr.String() != want {
			t.Errorf("%s: %d, %q", do, code, stderr.String())
		}
	}
	var stderr bytes.Buffer
	if code := ask(t.Context(), socket+".gone", agent.Request{Do: "abort"}, &stderr, &stderr); code != 2 ||
		!strings.HasPrefix(stderr.String(), "upkeep: the agent doesn't answer") || !strings.HasSuffix(stderr.String(), "See systemctl status upkeep-agent\n") {
		t.Errorf("%d, %q", code, stderr.String())
	}
}

type writer func([]byte)

func (w writer) Write(b []byte) (int, error) { w(b); return len(b), nil }

func TestUpkeepArguments(t *testing.T) {
	for _, c := range []struct {
		args string
		code int
	}{
		{"", 2}, {"run", 2}, {"run patch now", 2}, {"run --help", 2}, {"abort patch", 2}, {"unblock now", 2}, {"start patch", 2},
		{"help", 0}, {"--help", 0}, {"version", 0},
	} {
		var stdout, stderr bytes.Buffer
		if code := upkeep(strings.Fields(c.args), &stdout, &stderr); code != c.code || (stdout.Len() > 0) != (code == 0) || (stderr.Len() > 0) == (code == 0) {
			t.Errorf("upkeep %s: %d, %q, %q", c.args, code, stdout.String(), stderr.String())
		}
	}
}
