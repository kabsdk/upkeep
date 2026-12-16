package jobs

import (
	"fmt"
	"slices"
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

// testRun is a run on a single.
func testRun(c *agentconfig.Config, job string) *Run {
	r := newRun(runner.RunID{Job: job, Number: 15}, c.Jobs[job], "root", "a boot", start)
	r.noLease = func() string { return "" }
	return r
}

var start = time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)

const cantReboot = "; not rebooted: this version of the agent can't reboot the machine yet"

// Exits that aren't an exit code.
const (
	timedOut = -1
	killed   = -2
	never    = -3
)

func exit(code int) runner.Exit {
	switch code {
	case timedOut:
		return runner.Exit{Code: -1, Note: runner.NoteTimedOut}
	case killed:
		return runner.Exit{Code: -1, Note: "killed by SIGKILL"}
	case never:
		return runner.Exit{Code: -1, Note: "it doesn't exist", NeverStarted: true}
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
		r.due(s.now)
		r.begun = r.Running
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
		{"a reboot this version can't do", "patch", exits{"patch": {10}}, "", "", "pre-check pre-check patch=10 post-check", RebootPending, "a reboot is still needed: step patch asked for it" + cantReboot},
		{"a 10 from a check counts too", "patch", exits{"pre-check": {10}}, "", "", "pre-check=10 pre-check patch post-check", RebootPending, "a reboot is still needed: step pre-check asked for it" + cantReboot},
		{"a 10 after the reboot step", "patch", exits{"post-check": {10}}, "", "", "pre-check pre-check patch post-check=10", RebootPending, "a reboot is still needed: step post-check asked for it after the job's reboot step"},
		{"a 10 from a try that failed", "k3s", exits{"patch": {10, 1}}, "", "", "pre-check drain patch=10 patch=1 1m0s patch patch uncordon post-check", RebootPending, "a reboot is still needed: step patch asked for it" + cantReboot},
		{"a reboot always", "reboot", nil, "", "", "pre-check post-check", RebootPending, "a reboot is still needed: step reboot asked for it" + cantReboot},
		{"a 10 in a job without a reboot step", "pg", exits{"patch": {10}}, "", "", "pre-check failover failover check patch=10 failback post-check", RebootPending,
			"a reboot is still needed: step patch asked for it, and this job has no reboot step"},
		{"a 10 and then a failure", "patch", exits{"pre-check": {10}, "patch": {1}}, "", "", "pre-check=10 pre-check patch=1", Blocked,
			"step patch: command 03, /patch: exit code 1; a reboot is still needed: step pre-check asked for it, and the run ended before its reboot step"},
		{"without the lease", "backup", nil, "", "", "dump copy", Succeeded, ""},
		{"no closing check", "unchecked", nil, "", "", "patch", Succeeded, ""},

		// Exit 11 and 12.
		{"nothing to do, in a check", "k3s", exits{"pre-check": {11}}, "", "", "pre-check=11", NothingToDo, "step pre-check: command 01, /pre-check: exit code 11 (nothing to do)"},
		{"not now, in a check", "k3s", exits{"pre-check": {12}}, "", "", "pre-check=12", Deferred, "step pre-check: command 01, /pre-check: exit code 12 (not now)"},
		{"not now, in a step with an undo", "k3s", exits{"drain": {12}}, "", "", "pre-check drain=12 uncordon post-check", Deferred, "step drain: command 02, /drain: exit code 12 (not now)"},
		{"not now, at its second try", "k3s", exits{"drain": {1, 12}}, "", "", "pre-check drain=1 1m0s drain=12 uncordon post-check", Deferred, "step drain, try 2 in 1m2s: command 03, /drain: exit code 12 (not now)"},
		{"not now, in a check that comes after", "pg", exits{"check": {12}}, "", "", "pre-check failover failover check=12 failback post-check", Deferred, "step check: command 04, /check: exit code 12 (not now)"},
		{"nothing to do, at the point of no return", "patch", exits{"patch": {11}}, "", "", "pre-check pre-check patch=11 post-check", NothingToDo, "step patch: command 03, /patch: exit code 11 (nothing to do)"},
		{"not now, at the point of no return", "k3s", exits{"patch": {12}}, "", "", "pre-check drain patch=12 uncordon post-check", Deferred, "step patch: command 03, /patch 1: exit code 12 (not now)"},
		{"nothing to do, in its second command", "k3s", exits{"patch": {0, 11}}, "", "", "pre-check drain patch patch=11 uncordon post-check", Succeeded, ""},
		{"nothing to do, in its first command at the second try", "k3s", exits{"patch": {0, 1, 11}}, "", "", "pre-check drain patch patch=1 1m0s patch=11 patch uncordon post-check", Succeeded, ""},
		{"not now, in its second command", "k3s", exits{"patch": {0, 12}}, "", "", "pre-check drain patch patch=12 1m0s patch patch uncordon post-check", Succeeded, ""},
		{"not now, in its first command at the second try", "pg", exits{"patch": {12}}, "", "", "pre-check failover failover check patch=12 failback post-check", Deferred, "step patch: command 05, /patch: exit code 12 (not now)"},
		{"nothing to do, after it", "k3s", exits{"uncordon": {11}}, "", "", "pre-check drain patch patch uncordon=11 post-check", Succeeded, ""},
		{"not now, after it", "k3s", exits{"uncordon": {12, 12}}, "", "", "pre-check drain patch patch uncordon=12 30s uncordon=12", Blocked,
			"step uncordon, try 2 in 32s: command 06, /uncordon: exit code 12 (not now), but the run is past its point of no return, step patch"},
		{"nothing to do isn't healthy", "patch", exits{"post-check": {11}}, "", "", "pre-check pre-check patch post-check=11 30s post-check", Succeeded, ""},
		{"nothing to do, in the closing check before any change", "move", exits{"post-check": {11, 11}}, "", "", "away look back post-check=11 post-check=11 30s post-check", NothingToDo, "step post-check: command 04, /post-check: exit code 11 (nothing to do)"},
		{"not now, without the lease, after it", "quiet", exits{"report": {12}}, "", "", "silence hold pre-check patch post-check report=12 unsilence release", Failed,
			"step report: command 06, /report: exit code 12 (not now), but the run is past its point of no return, step patch"},
		{"not now, without the lease", "backup", exits{"copy": {12}}, "", "", "dump copy=12", Deferred, "step copy: command 02, /copy: exit code 12 (not now)"},

		// Failures.
		{"a check fails", "patch", exits{"pre-check": {0, 1}}, "", "", "pre-check pre-check=1", Failed, "step pre-check: command 02, /pre-check b: exit code 1"},
		{"a step without the lease fails", "quiet", exits{"pre-check": {1}}, "", "", "silence hold pre-check=1 unsilence release", Failed, "step pre-check: command 03, /pre-check: exit code 1"},
		{"only what has started is put back", "quiet", exits{"silence": {1}}, "", "", "silence=1 unsilence", Failed, "step silence: command 01, /silence: exit code 1"},
		{"a step with the lease fails", "quiet", exits{"patch": {killed}}, "", "", "silence hold pre-check patch=-2", Blocked, "step patch: command 04, /patch: killed by SIGKILL"},
		{"a step with an undo fails with the lease", "pg", exits{"failover": {0, 1}}, "", "", "pre-check failover failover=1", Blocked, "step failover: command 03, /failover 2: exit code 1"},
		{"a step after the lease fails", "quiet", exits{"report": {1}}, "", "", "silence hold pre-check patch post-check report=1 unsilence release", Failed, "step report: command 06, /report: exit code 1"},
		{"an undo step fails in its own place", "quiet", exits{"unsilence": {1}}, "", "", "silence hold pre-check patch post-check report unsilence=1 unsilence release", Failed, "step unsilence: command 07, /unsilence: exit code 1"},
		{"one undo step fails, and the other runs", "quiet", exits{"pre-check": {12}, "unsilence": {1}}, "", "", "silence hold pre-check=12 unsilence=1 release", Failed,
			"step pre-check: command 03, /pre-check: exit code 12 (not now); then step unsilence: command 04, /unsilence: exit code 1"},
		{"an undo step fails with the lease", "k3s", exits{"drain": {12}, "uncordon": {1, 1}}, "", "", "pre-check drain=12 uncordon=1 30s uncordon=1", Blocked,
			"step drain: command 02, /drain: exit code 12 (not now); then step uncordon, try 2 in 32s: command 04, /uncordon: exit code 1"},
		{"putting back says not now", "k3s", exits{"drain": {12}, "uncordon": {12}}, "", "", "pre-check drain=12 uncordon=12 30s uncordon post-check", Deferred, "step drain: command 02, /drain: exit code 12 (not now)"},
		{"the closing check fails after an early end", "pg", exits{"check": {11}, "post-check": {1, 1}}, "", "", "pre-check failover failover check=11 failback post-check=1 30s post-check=1", Blocked,
			"step check: command 04, /check: exit code 11 (nothing to do); then step post-check, try 2 in 32s: command 07, /post-check: exit code 1"},

		// A command that never started has changed nothing. Until the point of no return has begun, what was done is put back.
		{"the patch never starts", "pg", exits{"patch": {never}}, "", "", "pre-check failover failover check patch=-3 failback post-check", Failed,
			"step patch: command 05, /patch: it doesn't exist"},
		{"nor at any try", "k3s", exits{"patch": {never, never, never, never, never, never}}, "", "",
			"pre-check drain patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 uncordon post-check", Failed,
			"step patch, try 5 in 4m5s: command 07, /patch 1: it doesn't exist"},
		{"it starts at its second try", "k3s", exits{"patch": {never}}, "", "", "pre-check drain patch=-3 1m0s patch patch uncordon post-check", Succeeded, ""},
		{"it ran, and then never starts again", "k3s", exits{"patch": {1, never, never, never, never, never}}, "", "",
			"pre-check drain patch=1 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3", Blocked, "step patch, try 5 in 4m5s: command 07, /patch 1: it doesn't exist"},
		{"its second command never starts", "k3s", exits{"patch": {0, never, 0, never, 0, never, 0, never, 0, never, 0, never}}, "", "",
			"pre-check drain patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3", Blocked,
			"step patch, try 5 in 4m10s: command 12, /patch 2: it doesn't exist"},
		{"a step with an undo never starts", "pg", exits{"failover": {never}}, "", "", "pre-check failover=-3 post-check", Failed,
			"step failover: command 02, /failover 1: it doesn't exist"},
		{"half of a step with an undo never starts", "pg", exits{"failover": {0, never}}, "", "", "pre-check failover failover=-3", Blocked,
			"step failover: command 03, /failover 2: it doesn't exist"},
		{"a check before the point of no return never starts", "pg", exits{"check": {never}}, "", "", "pre-check failover failover check=-3 failback post-check", Failed,
			"step check: command 04, /check: it doesn't exist"},
		{"a step after it never starts", "pg", exits{"failback": {never, never}}, "", "", "pre-check failover failover check patch failback=-3 30s failback=-3", Blocked,
			"step failback, try 2 in 32s: command 07, /failback: it doesn't exist"},
		{"the closing check never starts", "patch", exits{"post-check": {never, never, never, never}}, "", "",
			"pre-check pre-check patch post-check=-3 30s post-check=-3 30s post-check=-3 30s post-check=-3", Blocked, "step post-check, try 4 in 1m34s: command 07, /post-check: it doesn't exist"},
		{"nothing was changed, and the closing check fails", "pg", exits{"patch": {never}, "post-check": {1, 1}}, "", "",
			"pre-check failover failover check patch=-3 failback post-check=1 30s post-check=1", Blocked,
			"step patch: command 05, /patch: it doesn't exist; then step post-check, try 2 in 32s: command 08, /post-check: exit code 1"},
		{"what puts things back never starts", "pg", exits{"check": {12}, "failback": {never, never}}, "", "", "pre-check failover failover check=12 failback=-3 30s failback=-3", Blocked,
			"step check: command 04, /check: exit code 12 (not now); then step failback, try 2 in 32s: command 06, /failback: it doesn't exist"},
		{"nor in a job without such a point", "move", exits{"look": {12}, "back": {never, never}}, "", "", "away look=12 back=-3 30s back=-3", Blocked,
			"step look: command 02, /look: exit code 12 (not now); then step back, try 2 in 32s: command 04, /back: it doesn't exist"},
		{"a step of a job without such a point never starts", "move", exits{"look": {never}}, "", "", "away look=-3 back post-check", Failed,
			"step look: command 02, /look: it doesn't exist"},
		{"without the lease", "quiet", exits{"hold": {never}}, "", "", "silence hold=-3 unsilence", Failed, "step hold: command 02, /hold: it doesn't exist"},

		// Tries and timeouts. A try starts at most `for` after the step began.
		{"the last try passes", "patch", exits{"post-check": {1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check", Succeeded, ""},
		{"the tries are used up", "patch", exits{"post-check": {1, 1, 1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check=1", Blocked,
			"step post-check, try 4 in 1m34s: command 07, /post-check: exit code 1"},
		{"a timeout uses up the time for tries", "patch", exits{"post-check": {timedOut}}, "", "", "pre-check pre-check patch post-check=-1", Blocked, "step post-check: command 04, /post-check: timed out; the timeout of the step is 2m"},
		{"a command without the lease is tried again", "backup", exits{"dump": {1}}, "", "", "dump=1 10m0s dump copy", Succeeded, ""},

		// Aborts.
		{"a check is stopped at once", "patch", nil, "pre-check", "", "pre-check stopped", Aborted, "aborted by root"},
		{"a check with the lease is stopped at once", "pg", nil, "check", "", "pre-check failover failover check stopped failback post-check", Aborted, "aborted by root"},
		{"a step with an undo finishes its try", "pg", nil, "failover", "", "pre-check failover failover failback post-check", Aborted, "aborted by root"},
		{"and its try says not now", "pg", exits{"failover": {12}}, "failover", "", "pre-check failover=12 failback post-check", Aborted, "aborted by root"},
		{"and its only try fails", "pg", exits{"failover": {1}}, "failover", "", "pre-check failover=1", Blocked, "step failover: command 02, /failover 1: exit code 1"},
		{"and its try fails, but not its last", "k3s", exits{"drain": {1}}, "drain", "", "pre-check drain=1 uncordon post-check", Aborted, "aborted by root"},
		{"while it waits for its next try", "k3s", exits{"drain": {1}}, "wait", "", "pre-check drain=1 uncordon post-check", Aborted, "aborted by root"},
		{"an undo step finishes its try, and isn't run again", "move", nil, "back", "", "away look back post-check", Aborted, "aborted by root"},
		{"the closing check, before any change", "move", nil, "post-check", "", "away look back post-check stopped post-check", Aborted, "aborted by root"},
		{"an undo step fails", "pg", exits{"failback": {1, 1}}, "check", "", "pre-check failover failover check stopped failback=1 30s failback=1", Blocked,
			"aborted by root; then step failback, try 2 in 32s: command 06, /failback: exit code 1"},
		{"without the lease", "backup", nil, "copy", "", "dump copy stopped", Aborted, "aborted by root"},

		// The machine goes down by itself. Nothing is tried again.
		{"under a check", "quiet", nil, "", "pre-check", "silence hold pre-check! unsilence release", Failed, "step pre-check: the machine rebooted, and not because the agent rebooted it"},
		{"which was asked for", "k3s", exits{"pre-check": {10}}, "", "drain", "pre-check=10 drain!", Blocked, "step drain: the machine rebooted, and not because the agent rebooted it"},
		{"under a step with the lease", "patch", nil, "", "patch", "pre-check pre-check patch!", Blocked, "step patch: the machine rebooted, and not because the agent rebooted it"},
		{"while a step that never started waits for its next try", "k3s", exits{"patch": {never}}, "", "wait", "pre-check drain patch=-3 wait!", Blocked,
			"step patch: the machine rebooted, and not because the agent rebooted it"},
		{"while a step waits for its next try", "patch", exits{"post-check": {1}}, "", "wait", "pre-check pre-check patch post-check=1 wait!", Blocked,
			"step post-check: the machine rebooted, and not because the agent rebooted it"},
		{"while things are put back", "quiet", exits{"pre-check": {12}}, "", "unsilence", "silence hold pre-check=12 unsilence! release", Failed,
			"step pre-check: command 03, /pre-check: exit code 12 (not now); then step unsilence: the machine rebooted, and not because the agent rebooted it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t)
			r := testRun(c, tc.job)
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
				if rec.Started.IsZero() != rec.Ended.IsZero() || rec.Ended.Before(rec.Started) || rec.Commands > 0 && rec.Tries == 0 {
					t.Errorf("step %s: %+v", r.Plan.Steps[i].Name, rec)
				}
			}
		})
	}
}

// player takes a run through its steps at the times that a test says.
type player struct {
	*testing.T
	*Run
	now time.Time
}

// starts checks that a command of a step is started now, and how long it gets.
func (p *player) starts(step string, timeout time.Duration) {
	p.Helper()
	a := p.next(p.now)
	if p.due(p.now); !p.Running { // it was too late for the try that next gave
		a = p.next(p.now)
		p.due(p.now)
	}
	if p.Result != "" || !p.Running || p.Plan.Steps[p.Step].Name != step || a.timeout != timeout {
		p.Fatalf("step %s, %+v, %s: %s; want %s started, with %s", p.Plan.Steps[p.Step].Name, a, p.Result, p.Why, step, timeout)
	}
	p.begun = true
}

// ends says how the command ended after a second. The agent sees it after it was away for some time.
func (p *player) ends(code int, away time.Duration) {
	e := exit(code)
	e.At = p.now.Add(time.Second)
	p.now = e.At.Add(away)
	p.ended(e, p.now)
}

// waits checks that the next try is so long from now.
func (p *player) waits(d time.Duration) {
	p.Helper()
	if a := p.next(p.now); a.wait != d {
		p.Fatalf("%+v, %s: %s; want it to wait for %s", a, p.Result, p.Why, d)
	}
}

// Whether the agent was away, or waited for room on the disk: the closing check and the steps that put things back still
// get all their tries, and no other step is tried again after its time.
func TestLate(t *testing.T) {
	play := func(t *testing.T, job string) *player { return &player{t, testRun(testConfig(t), job), start} }
	const run = time.Hour // the timeout of a step that has none
	drain := func(t *testing.T) *player {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 0)
		p.starts("drain", run)
		return p
	}
	// blocked checks that the run has ended because it was too late to try drain again.
	blocked := func(p *player) {
		p.Helper()
		p.next(p.now)
		p.due(p.now)
		if p.Result != Blocked || p.Running || p.Command != 2 || p.Why != "step drain: command 02, /drain: exit code 1; by the time the agent could try again, it was too late for that" {
			p.Errorf("command %d, %s: %s", p.Command, p.Result, p.Why)
		}
	}

	t.Run("a step fails while the agent is away for hours", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 3*time.Hour)
		blocked(p)
		if rec := p.Steps[1]; rec.Ended.Sub(rec.Started) < 3*time.Hour || !rec.Failed {
			t.Errorf("%+v", rec)
		}
	})
	t.Run("it waits while the agent is away for hours", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(3 * time.Hour)
		blocked(p)
	})
	t.Run("the disk is full for hours before its second try", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		if a := p.next(p.now); a.argv == nil {
			t.Fatalf("%+v", a)
		}
		p.now = p.now.Add(3 * time.Hour)
		blocked(p)
	})
	t.Run("and for less than that", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.now = p.now.Add(5*time.Minute + 5*time.Second)
		p.starts("drain", run)
		p.ends(0, 0)
		// A second try that has begun goes on, however late it is.
		p.starts("patch", run)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		p.starts("patch", run)
		p.ends(0, 5*time.Hour)
		p.starts("patch", run-time.Second)
	})
	t.Run("it has never started", func(t *testing.T) {
		p := drain(t)
		p.ends(0, 0)
		p.starts("patch", run)
		p.ends(never, 0)
		p.now = p.now.Add(3 * time.Hour)
		p.starts("uncordon", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Failed || p.Why != "step patch: command 03, /patch 1: it doesn't exist; by the time the agent could try again, it was too late for that" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("the disk is full before its first try", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 0)
		p.next(p.now)
		for range 3 { // each time it tries to write the run down
			p.now = p.now.Add(time.Hour)
			p.due(p.now)
		}
		p.begun = true
		if !p.Steps[1].Started.Equal(p.now) {
			t.Errorf("drain started at %s", p.Steps[1].Started)
		}
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		p.starts("drain", run)
	})
	t.Run("the next command of a try", func(t *testing.T) {
		p := play(t, "pg")
		p.starts("pre-check", run)
		p.ends(0, 5*time.Hour)
		p.starts("failover", run)
		p.ends(0, 5*time.Hour)
		p.next(p.now)
		p.now = p.now.Add(5 * time.Hour)
		p.starts("failover", run-time.Second) // only what its first command used is gone
		p.ends(0, 0)
		p.starts("check", run)
	})

	healthy := func(t *testing.T, commands ...[]string) *player {
		p := play(t, "patch")
		p.Plan.Steps[3].Run = commands
		p.starts("pre-check", 2*time.Minute)
		p.ends(0, 0)
		p.starts("pre-check", 2*time.Minute-time.Second)
		p.ends(0, 0)
		p.starts("patch", run)
		p.ends(0, 0)
		return p
	}
	t.Run("the closing check", func(t *testing.T) {
		p := healthy(t, []string{"/post-check", "1"}, []string{"/post-check", "2"}, []string{"/post-check", "3"})
		for range 4 {
			p.starts("post-check", 2*time.Minute)
			p.ends(0, 5*time.Hour)
			p.next(p.now)
			for range 3 { // each time it tries to write the run down
				p.now = p.now.Add(5 * time.Hour)
				p.due(p.now)
			}
			p.starts("post-check", 2*time.Minute-time.Second)
			p.ends(0, 0)
			p.starts("post-check", 2*time.Minute-2*time.Second)
			p.ends(1, 10*time.Second)
			if p.Result == "" {
				p.waits(20 * time.Second)
				p.now = p.now.Add(5 * time.Hour)
			}
		}
		if p.next(p.now); p.Result != Blocked || p.Why != "step post-check, try 4 in 1m42s: command 15, /post-check 3: exit code 1" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("putting things back", func(t *testing.T) {
		p := drain(t)
		p.ends(12, 0)
		p.starts("uncordon", run)
		p.ends(1, 5*time.Hour)
		p.starts("uncordon", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Deferred {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
}

// An abort while the disk is full, so that the next command could not be started yet.
func TestAbortBeforeTheStart(t *testing.T) {
	for _, tc := range []struct {
		job   string
		after int // how many commands ran before
		want  string
	}{
		{"k3s", 0, ""},
		{"k3s", 1, "pre-check post-check"}, // drain hasn't run, so there is nothing to put back
		{"pg", 2, "pre-check failover failover failback post-check"}, // a step with an undo finishes its try
		{"pg", 3, "pre-check failover failover failback post-check"}, // check hasn't run
		{"move", 2, "away look back post-check"},                     // neither has back, in its own place
		{"quiet", 1, "silence unsilence"},                            // hold hasn't run
		{"patch", 1, "pre-check"},                                    // in the middle of a step without an undo
		{"backup", 1, "dump"},
	} {
		t.Run(fmt.Sprintf("%s after %d", tc.job, tc.after), func(t *testing.T) {
			r := testRun(testConfig(t), tc.job)
			s := &simulation{exits: map[string][]int{}, now: start}
			for range tc.after {
				r.next(s.now)
				step := r.Plan.Steps[r.Step].Name
				r.due(s.now)
				r.begun = true
				s.now = s.now.Add(time.Second)
				r.ended(exit(0), s.now)
				s.trace = append(s.trace, step)
			}
			r.next(s.now)
			r.due(s.now)
			n := r.Command
			if stop, err := r.abort("root", s.now); stop || err != nil {
				t.Errorf("abort: %v, %v", stop, err)
			}
			s.run(t, r)
			if got := strings.Join(s.trace, " "); got != tc.want || r.Result != Aborted || r.Why != "aborted by root" {
				t.Errorf("%s: %s: %s\nwant %s", r.Result, r.Why, got, tc.want)
			}
			for _, step := range s.trace {
				i := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Name == step })
				if rec := r.Steps[i]; rec.Started.IsZero() || rec.Tries != 1 {
					t.Errorf("step %s has run: %+v", step, rec)
				}
			}
			if want := len(s.trace); r.Command != want {
				t.Errorf("its last command is %d, want %d; it was %d at the abort", r.Command, want, n)
			}
		})
	}
}

func TestShowArgv(t *testing.T) {
	for want, argv := range map[string][]string{
		"/tcp 127.0.0.1:636":                    {"/tcp", "127.0.0.1:636"},
		`/say "two words" "" "a\nb" "\u202e" ø`: {"/say", "two words", "", "a\nb", "\u202e", "ø"},
		"/" + strings.Repeat("ø", 199) + "…":    {"/" + strings.Repeat("ø", 300)},
	} {
		if got := showArgv(argv); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}
