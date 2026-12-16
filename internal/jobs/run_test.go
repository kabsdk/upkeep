package jobs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// The jobs of docs/agent.yaml and docs/architecture.md, with programs that are only names: /pre-check and so on.
const testJobs = `
  patch:
    steps:
      - {name: pre-check, run: [[/pre-check, a], [/pre-check, b]], timeout: 2m}
      - {name: patch, lease: true, run: [/patch]}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: post-check, lease: true, run: [/post-check], timeout: 2m, retry: {every: 30s, for: 2m}}
  k3s:
    steps:
      - {name: pre-check, run: [/pre-check]}
      - {name: drain, lease: true, undo: uncordon, run: [/drain], retry: {every: 1m, for: 5m}}
      - {name: patch, lease: true, run: [[/patch, 1], [/patch, 2]], retry: {every: 1m, for: 5m}}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: uncordon, lease: true, run: [/uncordon], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  pg:
    steps:
      - {name: pre-check, run: [/pre-check]}
      - {name: failover, lease: true, undo: failback, run: [[/failover, 1], [/failover, 2]]}
      - {name: check, lease: true, undo: none, run: [/check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: failback, lease: true, run: [/failback], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  move:
    steps:
      - {name: away, lease: true, undo: back, run: [/away]}
      - {name: look, lease: true, undo: none, run: [/look]}
      - {name: back, lease: true, undo: none, run: [/back], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, undo: none, run: [/post-check], retry: {every: 30s, for: 1m}}
  quiet:
    steps:
      - {name: silence, lease: false, undo: unsilence, run: [/silence]}
      - {name: hold, lease: false, undo: release, run: [/hold]}
      - {name: pre-check, run: [/pre-check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
      - {name: report, lease: false, run: [/report]}
      - {name: unsilence, lease: false, run: [/unsilence]}
      - {name: release, lease: false, run: [/release]}
  reboot:
    steps:
      - {name: pre-check, run: [/pre-check]}
      - {name: reboot, lease: true, reboot: always}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  unchecked:
    steps:
      - {name: patch, lease: true, run: [/patch]}
  backup:
    steps:
      - {name: dump, run: [/dump], retry: {every: 10m, for: 1h}}
      - {name: copy, run: [/copy]}
`

func testConfig(t testing.TB) *agentconfig.Config {
	t.Helper()
	c, err := agentconfig.Parse([]byte("version: 1\nagent_name: app01.example.com\nupkeep_server: {name: patch01.example.com}\njobs:" + testJobs))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var start = time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)

// Exits that aren't an exit code.
const (
	timedOut = -1
	killed   = -2
)

func exit(code int) runner.Exit {
	switch code {
	case timedOut:
		return runner.Exit{Code: -1, Note: "timed out"}
	case killed:
		return runner.Exit{Code: -1, Note: "killed by SIGKILL"}
	}
	return runner.Exit{Exited: true, Code: code}
}

// simulation plays systemd and the clock for a Run. Each command takes a second, or until it is stopped.
type simulation struct {
	exits map[string][]int // what a step's commands give, one after the other, and 0 after that
	abort string           // the step in whose first command somebody aborts the run, or "wait" for the first wait
	down  string           // the same for the machine going down
	trace []string         // the steps of the commands that ran, with each exit code but 0
	err   error            // what the abort said
	now   time.Time
}

func (s *simulation) run(t *testing.T, r *Run) {
	t.Helper()
	stopped := false
	for range 1000 {
		a := r.next(s.now)
		at := "wait"
		if a.argv != nil {
			at = r.Plan.Steps[r.Step].Name
			if a.argv[0] != "/"+at {
				t.Fatalf("step %s runs %v", at, a.argv)
			}
		} else if a.wait == 0 {
			return
		}
		if at == s.abort {
			s.abort = ""
			stopped, s.err = r.abort("root", s.now)
			if at == "wait" {
				continue
			}
		}
		if at == s.down {
			s.down = ""
			s.trace = append(s.trace, at+"!")
			s.now = s.now.Add(5 * time.Minute)
			r.rebooted("another boot", s.now)
			continue
		}
		if at == "wait" {
			s.trace = append(s.trace, a.wait.String())
			s.now = s.now.Add(a.wait)
			continue
		}
		s.now = s.now.Add(time.Second)
		code := 0
		if c := s.exits[at]; len(c) > 0 {
			code, s.exits[at] = c[0], c[1:]
		}
		if code == timedOut {
			s.now = s.now.Add(a.timeout)
		}
		if stopped {
			s.trace = append(s.trace, at+" stopped")
			r.ended(runner.Exit{Code: -1, Note: "stopped"}, s.now)
			stopped = false
			continue
		}
		if code == 0 {
			s.trace = append(s.trace, at)
		} else {
			s.trace = append(s.trace, fmt.Sprintf("%s=%d", at, code))
		}
		r.ended(exit(code), s.now)
	}
	t.Fatal("the run doesn't end")
}

func TestRun(t *testing.T) {
	type exits = map[string][]int
	for _, tc := range []struct {
		name  string
		job   string
		exits exits
		abort string
		down  string
		trace string
		want  Result
		why   string // the whole of it
	}{
		// All is well.
		{"all is well", "patch", nil, "", "", "pre-check pre-check patch post-check", Succeeded, ""},
		{"a reboot this version can't do", "patch", exits{"patch": {10}}, "", "", "pre-check pre-check patch=10 post-check", RebootPending, ""},
		{"a 10 from a check counts too", "patch", exits{"pre-check": {10}}, "", "", "pre-check=10 pre-check patch post-check", RebootPending, ""},
		{"a 10 after the reboot step", "patch", exits{"post-check": {10}}, "", "", "pre-check pre-check patch post-check=10", RebootPending, ""},
		{"a 10 from a try that failed", "k3s", exits{"patch": {10, 1}}, "", "", "pre-check drain patch=10 patch=1 1m0s patch patch uncordon post-check", RebootPending, ""},
		{"a reboot always", "reboot", nil, "", "", "pre-check post-check", RebootPending, ""},
		{"without the lease", "backup", nil, "", "", "dump copy", Succeeded, ""},
		{"no closing check", "unchecked", nil, "", "", "patch", Succeeded, ""},

		// Exit 11 and 12.
		{"nothing to do, in a check", "k3s", exits{"pre-check": {11}}, "", "", "pre-check=11", NothingToDo, "command 01, /pre-check: exit code 11"},
		{"not now, in a check", "k3s", exits{"pre-check": {12}}, "", "", "pre-check=12", Deferred, "command 01, /pre-check: exit code 12"},
		{"not now, in a step with an undo", "k3s", exits{"drain": {12}}, "", "", "pre-check drain=12 uncordon post-check", Deferred, "command 02, /drain: exit code 12"},
		{"not now, at its second try", "k3s", exits{"drain": {1, 12}}, "", "", "pre-check drain=1 1m0s drain=12 uncordon post-check", Deferred, "command 03, /drain: exit code 12"},
		{"not now, in a check that comes after", "pg", exits{"check": {12}}, "", "", "pre-check failover failover check=12 failback post-check", Deferred, "command 04, /check: exit code 12"},
		{"nothing to do, at the point of no return", "patch", exits{"patch": {11}}, "", "", "pre-check pre-check patch=11 post-check", NothingToDo, "command 03, /patch: exit code 11"},
		{"not now, at the point of no return", "k3s", exits{"patch": {12}}, "", "", "pre-check drain patch=12 uncordon post-check", Deferred, "command 03, /patch: exit code 12"},
		{"nothing to do, in its second command", "k3s", exits{"patch": {0, 11}}, "", "", "pre-check drain patch patch=11 uncordon post-check", Succeeded, ""},
		{"nothing to do, in its first command at the second try", "k3s", exits{"patch": {0, 1, 11}}, "", "", "pre-check drain patch patch=1 1m0s patch=11 patch uncordon post-check", Succeeded, ""},
		{"not now, in its second command", "k3s", exits{"patch": {0, 12}}, "", "", "pre-check drain patch patch=12 1m0s patch patch uncordon post-check", Succeeded, ""},
		{"not now, in its first command at the second try", "pg", exits{"patch": {12}}, "", "", "pre-check failover failover check patch=12 failback post-check", Deferred, "command 05, /patch: exit code 12"},
		{"nothing to do, after it", "k3s", exits{"uncordon": {11}}, "", "", "pre-check drain patch patch uncordon=11 post-check", Succeeded, ""},
		{"not now, after it", "k3s", exits{"uncordon": {12, 12}}, "", "", "pre-check drain patch patch uncordon=12 30s uncordon=12", Blocked,
			"step uncordon: command 06, /uncordon: exit code 12"},
		{"nothing to do isn't healthy", "patch", exits{"post-check": {11}}, "", "", "pre-check pre-check patch post-check=11 30s post-check", Succeeded, ""},
		{"nothing to do, in the closing check before any change", "move", exits{"post-check": {11, 11}}, "", "", "away look back post-check=11 post-check=11 30s post-check", NothingToDo, "command 04, /post-check: exit code 11"},
		{"not now, without the lease, after it", "quiet", exits{"report": {12}}, "", "", "silence hold pre-check patch post-check report=12 unsilence release", Failed,
			"step report: command 06, /report: exit code 12"},
		{"not now, without the lease", "backup", exits{"copy": {12}}, "", "", "dump copy=12", Deferred, "command 02, /copy: exit code 12"},

		// Failures.
		{"a check fails", "patch", exits{"pre-check": {0, 1}}, "", "", "pre-check pre-check=1", Failed, "step pre-check: command 02, /pre-check: exit code 1"},
		{"a step without the lease fails", "quiet", exits{"pre-check": {1}}, "", "", "silence hold pre-check=1 unsilence release", Failed, "step pre-check: command 03, /pre-check: exit code 1"},
		{"only what has started is put back", "quiet", exits{"silence": {1}}, "", "", "silence=1 unsilence", Failed, "step silence: command 01, /silence: exit code 1"},
		{"a step with the lease fails", "quiet", exits{"patch": {killed}}, "", "", "silence hold pre-check patch=-2", Blocked, "step patch: command 04, /patch: killed by SIGKILL"},
		{"a step with an undo fails with the lease", "pg", exits{"failover": {0, 1}}, "", "", "pre-check failover failover=1", Blocked, "step failover: command 03, /failover: exit code 1"},
		{"a step after the lease fails", "quiet", exits{"report": {1}}, "", "", "silence hold pre-check patch post-check report=1 unsilence release", Failed, "step report: command 06, /report: exit code 1"},
		{"an undo step fails in its own place", "quiet", exits{"unsilence": {1}}, "", "", "silence hold pre-check patch post-check report unsilence=1 unsilence release", Failed, "step unsilence: command 07, /unsilence: exit code 1"},
		{"one undo step fails, and the other runs", "quiet", exits{"pre-check": {12}, "unsilence": {1}}, "", "", "silence hold pre-check=12 unsilence=1 release", Failed,
			"command 03, /pre-check: exit code 12; then step unsilence: command 04, /unsilence: exit code 1"},
		{"an undo step fails with the lease", "k3s", exits{"drain": {12}, "uncordon": {1, 1}}, "", "", "pre-check drain=12 uncordon=1 30s uncordon=1", Blocked,
			"command 02, /drain: exit code 12; then step uncordon: command 04, /uncordon: exit code 1"},
		{"putting back says not now", "k3s", exits{"drain": {12}, "uncordon": {12}}, "", "", "pre-check drain=12 uncordon=12 30s uncordon post-check", Deferred, "command 02, /drain: exit code 12"},
		{"the closing check fails after an early end", "pg", exits{"check": {11}, "post-check": {1, 1}}, "", "", "pre-check failover failover check=11 failback post-check=1 30s post-check=1", Blocked,
			"command 04, /check: exit code 11; then step post-check: command 07, /post-check: exit code 1"},

		// Tries and timeouts. A try starts at most `for` after the step began.
		{"the last try passes", "patch", exits{"post-check": {1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check", Succeeded, ""},
		{"the tries are used up", "patch", exits{"post-check": {1, 1, 1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check=1", Blocked,
			"step post-check: command 07, /post-check: exit code 1"},
		{"a timeout uses up the time for tries", "patch", exits{"post-check": {timedOut}}, "", "", "pre-check pre-check patch post-check=-1", Blocked, "step post-check: command 04, /post-check: timed out"},
		{"a command without the lease is tried again", "backup", exits{"dump": {1}}, "", "", "dump=1 10m0s dump copy", Succeeded, ""},

		// Aborts.
		{"a check is stopped at once", "patch", nil, "pre-check", "", "pre-check stopped", Aborted, "aborted by root"},
		{"a check with the lease is stopped at once", "pg", nil, "check", "", "pre-check failover failover check stopped failback post-check", Aborted, "aborted by root"},
		{"a step with an undo finishes its try", "pg", nil, "failover", "", "pre-check failover failover failback post-check", Aborted, "aborted by root"},
		{"and its try says not now", "pg", exits{"failover": {12}}, "failover", "", "pre-check failover=12 failback post-check", Aborted, "aborted by root"},
		{"and its only try fails", "pg", exits{"failover": {1}}, "failover", "", "pre-check failover=1", Blocked, "step failover: command 02, /failover: exit code 1"},
		{"and its try fails, but not its last", "k3s", exits{"drain": {1}}, "drain", "", "pre-check drain=1 uncordon post-check", Aborted, "aborted by root"},
		{"while it waits for its next try", "k3s", exits{"drain": {1}}, "wait", "", "pre-check drain=1 uncordon post-check", Aborted, "aborted by root"},
		{"an undo step finishes its try, and isn't run again", "move", nil, "back", "", "away look back post-check", Aborted, "aborted by root"},
		{"the closing check, before any change", "move", nil, "post-check", "", "away look back post-check stopped post-check", Aborted, "aborted by root"},
		{"an undo step fails", "pg", exits{"failback": {1, 1}}, "check", "", "pre-check failover failover check stopped failback=1 30s failback=1", Blocked,
			"aborted by root; then step failback: command 06, /failback: exit code 1"},
		{"without the lease", "backup", nil, "copy", "", "dump copy stopped", Aborted, "aborted by root"},

		// The machine goes down by itself. Nothing is tried again.
		{"under a check", "quiet", nil, "", "pre-check", "silence hold pre-check! unsilence release", Failed, "step pre-check: the machine rebooted, and not because the agent rebooted it"},
		{"under a step with the lease", "patch", nil, "", "patch", "pre-check pre-check patch!", Blocked, "step patch: the machine rebooted, and not because the agent rebooted it"},
		{"while a step waits for its next try", "patch", exits{"post-check": {1}}, "", "wait", "pre-check pre-check patch post-check=1 wait!", Blocked,
			"step post-check: the machine rebooted, and not because the agent rebooted it"},
		{"while things are put back", "quiet", exits{"pre-check": {12}}, "", "unsilence", "silence hold pre-check=12 unsilence! release", Failed,
			"command 03, /pre-check: exit code 12; then step unsilence: the machine rebooted, and not because the agent rebooted it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t)
			r := newRun(runner.RunID{Job: tc.job, Number: 15}, c.Jobs[tc.job], "root", "a boot", start)
			s := &simulation{exits: tc.exits, abort: tc.abort, down: tc.down, now: start}
			if s.exits == nil {
				s.exits = exits{}
			}
			s.run(t, r)
			if got := strings.Join(s.trace, " "); got != tc.trace {
				t.Errorf("ran  %s\nwant %s", got, tc.trace)
			}
			if r.Result != tc.want || r.Why != tc.why || s.err != nil {
				t.Errorf("%s: %s (%v)\nwant %s: %s", r.Result, r.Why, s.err, tc.want, tc.why)
			}
			if r.Held != (r.Result == Blocked) {
				t.Errorf("%s, and has the lease: %v", r.Result, r.Held)
			}
			for i, rec := range r.Steps {
				if rec.Started.IsZero() != rec.Ended.IsZero() || rec.Ended.Before(rec.Started) {
					t.Errorf("step %s: %+v", r.Plan.Steps[i].Name, rec)
				}
			}
		})
	}
}
