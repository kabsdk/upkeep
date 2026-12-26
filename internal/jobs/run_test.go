package jobs

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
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

// rebootFirst is a job whose first step with the lease is a reboot.
const rebootFirst = `  first:
    steps:
      - {name: pre-check, run: [/pre-check]}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`

// steady is a job with steps that have to go on passing: the closing check three times in a row.
const steady = `  steady:
    steps:
      - {name: pre-check, run: [/pre-check], retry: {every: 10s, for: 1m, stable: 10s}}
      - {name: drain, lease: true, undo: uncordon, run: [/drain]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: uncordon, lease: true, run: [/uncordon]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m, stable: 1m}}
`

func testConfig(t testing.TB, more ...string) *agentconfig.Config {
	t.Helper()
	c, err := agentconfig.Parse([]byte("version: 1\nagent_name: app01.example.com\nupkeep_server: {name: patch01.example.com}\njobs:" + testJobs + strings.Join(more, "")))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// testRun is a run on a single.
func testRun(c *agentconfig.Config, job string) *Run {
	r := newRun(runner.RunID{Job: job, Number: 15}, c.Jobs[job], "root", "a boot", start)
	r.limit = func(time.Time) string { return "" }
	return r
}

var start = time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)

// Exits that are not an exit code.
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
		return runner.Exit{Code: -1, Note: "it does not exist", NeverStarted: true}
	}
	return runner.Exit{Exited: true, Code: code}
}

// simulation plays systemd and the clock for a Run. Each command takes a second, or until it is stopped, and a reboot takes
// a minute.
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
		if err := r.usable(r.ID); err != nil {
			t.Fatalf("it cannot be read back: %v: %+v", err, r)
		}
		r.begun = r.Running
		at := "wait"
		if a.reboot && !r.Running { // the reboot limit said no
			continue
		}
		if a.reboot {
			s.trace = append(s.trace, "reboot")
			s.now = s.now.Add(time.Minute)
			r.booted("another boot", 15*time.Minute, s.now)
			continue
		}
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
	t.Fatal("the run does not end")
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
		{"the patch asks for a reboot", "patch", exits{"patch": {10}}, "", "", "pre-check pre-check patch=10 reboot post-check", Succeeded, ""},
		{"a 10 from a check counts too", "patch", exits{"pre-check": {10}}, "", "", "pre-check=10 pre-check patch reboot post-check", Succeeded, ""},
		{"a 10 after the reboot step", "patch", exits{"post-check": {10}}, "", "", "pre-check pre-check patch post-check=10", RebootPending, "a reboot is still needed: step post-check asked for it after the job's reboot step"},
		{"a 10 after the reboot", "patch", exits{"patch": {10}, "post-check": {10}}, "", "", "pre-check pre-check patch=10 reboot post-check=10", RebootPending, "a reboot is still needed: step post-check asked for it after the job's reboot step"},
		{"a 10 from a try that failed", "k3s", exits{"patch": {10, 1}}, "", "", "pre-check drain patch=10 patch=1 1m0s patch patch reboot uncordon post-check", Succeeded, ""},
		{"a reboot always", "reboot", nil, "", "", "pre-check reboot post-check", Succeeded, ""},
		{"a 10, and then nothing to do", "patch", exits{"pre-check": {10}, "patch": {11}}, "", "", "pre-check=10 pre-check patch=11 post-check", RebootPending,
			"step patch: command 03, /patch: exit code 11 (nothing to do); a reboot is still needed: step pre-check asked for it, and the run ended before its reboot step"},
		{"the same in a job without a reboot step", "pg", exits{"pre-check": {10}, "check": {11}}, "", "", "pre-check=10 failover failover check=11 failback post-check", NothingToDo,
			"step check: command 04, /check: exit code 11 (nothing to do); a reboot is still needed: step pre-check asked for it, and this job has no reboot step"},
		{"the closing check fails after the reboot", "patch", exits{"patch": {10}, "post-check": {1, 1, 1, 1}}, "", "", "pre-check pre-check patch=10 reboot post-check=1 30s post-check=1 30s post-check=1 30s post-check=1", Blocked,
			"step post-check, try 4 in 1m34s: command 07, /post-check: exit code 1"},
		{"a 10 in a job without a reboot step", "pg", exits{"patch": {10}}, "", "", "pre-check failover failover check patch=10 failback post-check", RebootPending,
			"a reboot is still needed: step patch asked for it, and this job has no reboot step"},
		{"two steps ask for a reboot", "pg", exits{"pre-check": {10}, "patch": {10}}, "", "", "pre-check=10 failover failover check patch=10 failback post-check", RebootPending,
			"a reboot is still needed: step pre-check asked for it, and this job has no reboot step"},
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
		{"not now, in its first command at the second try", "k3s", exits{"patch": {0, 1, 12, 12, 12, 12}}, "", "", "pre-check drain patch patch=1 1m0s patch=12 1m0s patch=12 1m0s patch=12 1m0s patch=12", Blocked,
			"step patch, try 5 in 4m6s: command 08, /patch 1: exit code 12 (not now), but the run is past its point of no return, step patch"},
		{"not now, in the only command of the point of no return", "pg", exits{"patch": {12}}, "", "", "pre-check failover failover check patch=12 failback post-check", Deferred, "step patch: command 05, /patch: exit code 12 (not now)"},
		{"nothing to do, after it", "k3s", exits{"uncordon": {11}}, "", "", "pre-check drain patch patch uncordon=11 post-check", Succeeded, ""},
		{"not now, after it", "k3s", exits{"uncordon": {12, 12}}, "", "", "pre-check drain patch patch uncordon=12 30s uncordon=12", Blocked,
			"step uncordon, try 2 in 32s: command 06, /uncordon: exit code 12 (not now), but the run is past its point of no return, step patch"},
		{"nothing to do is not healthy", "patch", exits{"post-check": {11}}, "", "", "pre-check pre-check patch post-check=11 30s post-check", Succeeded, ""},
		{"nor in a job without a point of no return", "move", exits{"post-check": {11}}, "", "", "away look back post-check=11 30s post-check", Succeeded, ""},
		{"nor is not now", "move", exits{"post-check": {12}}, "", "", "away look back post-check=12 30s post-check", Succeeded, ""},
		{"nor is not now, until its tries are used up", "move", exits{"post-check": {12, 12}}, "", "", "away look back post-check=12 30s post-check=12", Blocked,
			"step post-check, try 2 in 32s: command 05, /post-check: exit code 12 (not now), but the closing check passes only with 0 or 10"},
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
			"step patch: command 05, /patch: it does not exist; the step has changed nothing"},
		{"nor at any try", "k3s", exits{"patch": {never, never, never, never, never, never}}, "", "",
			"pre-check drain patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 uncordon post-check", Failed,
			"step patch, try 5 in 4m5s: command 07, /patch 1: it does not exist; the step has changed nothing"},
		{"it says not now at its second try, which is its first command", "k3s", exits{"patch": {never, 12}}, "", "", "pre-check drain patch=-3 1m0s patch=12 uncordon post-check", Deferred,
			"step patch, try 2 in 1m2s: command 04, /patch 1: exit code 12 (not now)"},
		{"it starts at its second try", "k3s", exits{"patch": {never}}, "", "", "pre-check drain patch=-3 1m0s patch patch uncordon post-check", Succeeded, ""},
		{"it ran, and then never starts again", "k3s", exits{"patch": {1, never, never, never, never, never}}, "", "",
			"pre-check drain patch=1 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3 1m0s patch=-3", Blocked, "step patch, try 5 in 4m5s: command 07, /patch 1: it does not exist"},
		{"its second command never starts", "k3s", exits{"patch": {0, never, 0, never, 0, never, 0, never, 0, never, 0, never}}, "", "",
			"pre-check drain patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3 1m0s patch patch=-3", Blocked,
			"step patch, try 5 in 4m10s: command 12, /patch 2: it does not exist"},
		{"a step with an undo never starts", "pg", exits{"failover": {never}}, "", "", "pre-check failover=-3 post-check", Failed,
			"step failover: command 02, /failover 1: it does not exist; the step has changed nothing"},
		{"half of a step with an undo never starts", "pg", exits{"failover": {0, never}}, "", "", "pre-check failover failover=-3", Blocked,
			"step failover: command 03, /failover 2: it does not exist"},
		{"a check before the point of no return never starts", "pg", exits{"check": {never}}, "", "", "pre-check failover failover check=-3 failback post-check", Failed,
			"step check: command 04, /check: it does not exist; the step has changed nothing"},
		{"a step after it never starts", "pg", exits{"failback": {never, never}}, "", "", "pre-check failover failover check patch failback=-3 30s failback=-3", Blocked,
			"step failback, try 2 in 32s: command 07, /failback: it does not exist"},
		{"the closing check never starts", "patch", exits{"post-check": {never, never, never, never}}, "", "",
			"pre-check pre-check patch post-check=-3 30s post-check=-3 30s post-check=-3 30s post-check=-3", Blocked, "step post-check, try 4 in 1m34s: command 07, /post-check: it does not exist"},
		{"nothing was changed, and the closing check fails", "pg", exits{"patch": {never}, "post-check": {1, 1}}, "", "",
			"pre-check failover failover check patch=-3 failback post-check=1 30s post-check=1", Blocked,
			"step patch: command 05, /patch: it does not exist; the step has changed nothing; then step post-check, try 2 in 32s: command 08, /post-check: exit code 1"},
		{"what puts things back never starts", "pg", exits{"check": {12}, "failback": {never, never}}, "", "", "pre-check failover failover check=12 failback=-3 30s failback=-3", Blocked,
			"step check: command 04, /check: exit code 12 (not now); then step failback, try 2 in 32s: command 06, /failback: it does not exist"},
		{"nor in a job without such a point", "move", exits{"look": {12}, "back": {never, never}}, "", "", "away look=12 back=-3 30s back=-3", Blocked,
			"step look: command 02, /look: exit code 12 (not now); then step back, try 2 in 32s: command 04, /back: it does not exist"},
		{"a step of a job without such a point never starts", "move", exits{"look": {never}}, "", "", "away look=-3 back post-check", Failed,
			"step look: command 02, /look: it does not exist; the step has changed nothing"},
		{"without the lease", "quiet", exits{"hold": {never}}, "", "", "silence hold=-3 unsilence", Failed, "step hold: command 02, /hold: it does not exist"},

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
		{"while the patch, which never started, waits for its next try", "k3s", exits{"patch": {never}}, "wait", "", "pre-check drain patch=-3 uncordon post-check", Aborted, "aborted by root"},
		{"an undo step finishes its try, and is not run again", "move", nil, "back", "", "away look back post-check", Aborted, "aborted by root"},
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
			if r.Result != tc.want || r.reason() != tc.why || s.err != nil {
				t.Errorf("%s: %s (%v)\nwant %s: %s", r.Result, r.reason(), s.err, tc.want, tc.why)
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

// Whether a run may have changed the machine, which its result alone does not say.
func TestChanged(t *testing.T) {
	type exits = map[string][]int
	for _, tc := range []struct {
		name  string
		job   string
		exits exits
		limit bool // the reboot limit says no
		waits bool // a reboot that an earlier run asked for has not happened
		want  Result
		is    bool
	}{
		{"it patched", "patch", nil, false, false, Succeeded, true},
		{"it patched, and its reboot waits", "patch", exits{"patch": {10}}, true, false, RebootPending, true},
		{"it had nothing to do", "patch", exits{"patch": {11}}, false, false, NothingToDo, false},
		{"it had nothing to do, and an earlier reboot waits", "patch", exits{"patch": {11}}, false, true, RebootPending, false},
		{"not now, once the patch looked", "patch", exits{"patch": {12}}, false, false, Deferred, false},
		{"its closing check fails", "patch", exits{"post-check": {1, 1, 1, 1, 1}}, false, false, Blocked, true},
		{"nothing to do, and its closing check fails", "patch", exits{"patch": {11}, "post-check": {1, 1, 1, 1, 1}}, false, false, Blocked, false},
		{"a check before the lease fails", "patch", exits{"pre-check": {1}}, false, false, Failed, false},
		{"a step after the lease fails", "quiet", exits{"report": {1}}, false, false, Failed, true},
		{"it rebooted", "reboot", nil, false, false, Succeeded, true},
		{"it skipped its reboot", "reboot", nil, true, false, RebootPending, false},
		{"it skipped its reboot, and patched", "first", exits{"pre-check": {10}}, true, false, RebootPending, true},
		{"it moved the primary and put it back", "move", nil, false, false, Succeeded, false},
		{"it could not put the primary back", "move", exits{"back": {1, 1, 1, 1}}, false, false, Blocked, true},
		{"drained, and the patch says not now", "k3s", exits{"patch": {12}}, false, false, Deferred, false},
		{"drained, nothing to do, and the uncordon fails", "k3s", exits{"patch": {11}, "uncordon": {1, 1, 1, 1}}, false, false, Blocked, true},
		{"drained, the patch says not now, and the uncordon fails", "k3s", exits{"patch": {12}, "uncordon": {1, 1, 1, 1}}, false, false, Blocked, true},
		{"the drain failed, and the uncordon too", "k3s", exits{"drain": {1, 1, 1, 1, 1, 1, 1, 1}, "uncordon": {1, 1, 1, 1}}, false, false, Blocked, true},
		{"drained, and the reboot skipped", "drained", nil, true, false, RebootPending, false},
		{"it never needs the lease", "backup", nil, false, false, Succeeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRun(testConfig(t, rebootFirst, `  drained:
    steps:
      - {name: drain, lease: true, undo: uncordon, run: [/drain]}
      - {name: reboot, lease: true, reboot: always}
      - {name: uncordon, lease: true, run: [/uncordon]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`), tc.job)
			if tc.limit {
				r.limit = func(time.Time) string { return "not yet" }
			}
			if tc.waits {
				r.Pending = &PendingReboot{Run: runner.RunID{Job: "patch", Number: 1}, Step: "patch"}
			}
			s := &simulation{exits: tc.exits, now: start}
			if s.exits == nil {
				s.exits = exits{}
			}
			s.run(t, r)
			e := r.verdict(s.now, nil)
			if r.Result != tc.want || e.Changed == nil || *e.Changed != tc.is {
				t.Errorf("%s: %s, %v; want %s, %v (%s)", r.Result, r.reason(), *e.Changed, tc.want, tc.is, strings.Join(s.trace, " "))
			}
		})
	}
	r := newUnblock(runner.RunID{Job: "patch", Number: 16}, runner.RunID{Job: "patch", Number: 15}, testConfig(t).Jobs["patch"], "root", "a boot", start)
	(&simulation{exits: exits{}, now: start}).run(t, r)
	if e := r.verdict(start, nil); r.Result != Succeeded || *e.Changed {
		t.Errorf("an unblock changed the machine: %+v", e)
	}
}

// A service may come up and go down again. A step that has to stay well is tried until it has passed often enough in a row.
func TestSteady(t *testing.T) {
	type exits = map[string][]int
	const before, well = "pre-check 10s pre-check drain patch uncordon ", "post-check 30s post-check 30s post-check"
	for _, tc := range []struct {
		name  string
		exits exits
		abort string
		down  string
		trace string
		want  Result
		why   string
	}{
		{"it stays well", nil, "", "", before + well, Succeeded, ""},
		{"it needs a while", exits{"post-check": {1}}, "", "", before + "post-check=1 30s " + well, Succeeded, ""},
		{"it goes down again", exits{"post-check": {0, 0, 1}}, "", "", before + "post-check 30s post-check 30s post-check=1", Blocked,
			"step post-check, try 3 in 1m3s: it had passed 2 times in a row, and then command 08, /post-check: exit code 1"},
		{"it goes down again, with no time left for another try", exits{"post-check": {0, 1}}, "", "", before + "post-check 30s post-check=1", Blocked,
			"step post-check, try 2 in 32s: it had passed once, and then command 07, /post-check: exit code 1"},
		{"it goes down again, with time for another try", exits{"pre-check": {0, 1}}, "", "", "pre-check 10s pre-check=1 10s " + before + well, Succeeded, ""},
		{"it is well at the last moment", exits{"post-check": {1, 0, 0, 0}}, "", "", before + "post-check=1 30s " + well, Succeeded, ""},
		{"a reboot is wanted all the time", exits{"post-check": {10, 10, 10}}, "", "", before + "post-check=10 30s post-check=10 30s post-check=10", RebootPending,
			"a reboot is still needed: step post-check asked for it, and this job has no reboot step"},
		{"it ends early, after a drain", exits{"patch": {12}}, "", "", "pre-check 10s pre-check drain patch=12 uncordon " + well, Deferred,
			"step patch: command 04, /patch: exit code 12 (not now)"},
		{"aborted between two checks", nil, "wait", "", "pre-check", Aborted, "aborted by root"},
		{"aborted under the drain", nil, "drain", "", "pre-check 10s pre-check drain uncordon " + well, Aborted, "aborted by root"},
		{"the machine goes down between two checks", exits{"pre-check": {0, 0}}, "", "post-check", before + "post-check!", Blocked,
			"step post-check: the machine rebooted, and not because the agent rebooted it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRun(testConfig(t, steady), "steady")
			s := &simulation{exits: tc.exits, abort: tc.abort, down: tc.down, now: start}
			if s.exits == nil {
				s.exits = exits{}
			}
			s.run(t, r)
			if got := strings.Join(s.trace, " "); got != tc.trace {
				t.Errorf("ran  %s\nwant %s", got, tc.trace)
			}
			if r.Result != tc.want || r.reason() != tc.why || s.err != nil || r.Held != (r.Result == Blocked) {
				t.Errorf("%s: %s (%v), held %v\nwant %s: %s", r.Result, r.reason(), s.err, r.Held, tc.want, tc.why)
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

// Why a run was held up.
const (
	agentAway  = " because the agent was away"
	stoodStill = " because the machine stood still"
)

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
	if away > 0 {
		p.back = p.now
	}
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
	// turnsBack checks that the run puts things back because it was too late to try drain again.
	turnsBack := func(p *player, heldUp string) {
		p.Helper()
		p.next(p.now)
		p.due(p.now)
		if p.Running || p.Command != 2 {
			p.Errorf("command %d, running: %v", p.Command, p.Running)
		}
		p.starts("uncordon", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Deferred || p.Why != "step drain: command 02, /drain: exit code 1; then held up for "+heldUp+", and it was too late for another try" {
			p.Errorf("%s: %s", p.Result, p.Why)
		}
	}

	t.Run("a step fails while the agent is away for longer than its retry", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 10*time.Minute)
		turnsBack(p, "9m in all"+agentAway) // the wait for its next try is not standing still
		if rec := p.Steps[1]; rec.Ended.Sub(rec.Started) < 10*time.Minute || rec.Failed || rec.Note != "command 02, /drain: exit code 1" {
			t.Errorf("%+v", rec)
		}
	})
	t.Run("it waits while the agent is away for longer than its retry", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(10 * time.Minute)
		p.back = p.now
		turnsBack(p, "9m in all"+agentAway)
	})
	t.Run("the disk is full before its second try, for longer than its retry", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		if a := p.next(p.now); a.argv == nil {
			t.Fatalf("%+v", a)
		}
		p.now = p.now.Add(10 * time.Minute)
		turnsBack(p, "10m in all"+stoodStill)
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
		p.now = p.now.Add(10 * time.Minute)
		p.starts("uncordon", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Deferred || p.Why != "step patch: command 03, /patch 1: it does not exist; then held up for 9m in all"+stoodStill+", and it was too late for another try" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("its tries never started, because the agent was away", func(t *testing.T) {
		for _, tries := range []int{1, 2} {
			p := drain(t)
			if tries == 2 {
				p.ends(1, 0)
				p.waits(time.Minute)
				p.now = p.now.Add(time.Minute)
				p.starts("drain", run)
			}
			p.now = p.now.Add(10 * time.Minute)
			p.back = p.now
			p.ended(runner.Exit{Code: -1, Note: "never started", NeverStarted: true, At: p.now}, p.now)
			if tries == 2 {
				p.starts("uncordon", run)
				p.ends(0, 0)
			}
			p.starts("post-check", run)
			p.ends(0, 0)
			if p.Result != Deferred || !strings.HasSuffix(p.Why, "never started; then held up for 10m in all"+agentAway+", and it was too late for another try") {
				t.Errorf("%s: %s", p.Result, p.Why)
			}
		}
	})
	t.Run("its time is up, and not because the run stood still", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute + 30*time.Second)
		p.starts("drain", run)
		p.now = p.now.Add(4 * time.Minute) // the drain itself took that long
		p.ends(1, 0)
		if p.Result != Blocked || !strings.HasSuffix(p.Why, "/drain: exit code 1") {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("the time that an earlier step lost is not this one's", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 4*time.Minute)
		p.starts("drain", run)
		p.now = p.now.Add(5 * time.Minute)
		p.ends(1, 0)
		if p.Result != Blocked {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("it is aborted in a try that came late", func(t *testing.T) {
		p := drain(t)
		p.ends(1, 3*time.Minute)
		p.starts("drain", run)
		if _, err := p.abort("root", p.now); err != nil {
			t.Fatal(err)
		}
		p.now = p.now.Add(90 * time.Second)
		p.ends(1, 0)
		p.starts("uncordon", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Aborted || p.Why != "aborted by root" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("a check before the lease", func(t *testing.T) {
		p := play(t, "k3s")
		p.Plan.Steps[0].Every, p.Plan.Steps[0].For = time.Minute, 5*time.Minute
		p.starts("pre-check", run)
		p.ends(1, 10*time.Minute)
		p.next(p.now)
		p.due(p.now)
		if p.Result != Deferred || p.Why != "step pre-check: command 01, /pre-check: exit code 1; then held up for 9m in all"+agentAway+", and it was too late for another try" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("the patch has started", func(t *testing.T) {
		p := drain(t)
		p.ends(0, 0)
		p.starts("patch", run)
		p.ends(1, 10*time.Minute)
		p.next(p.now)
		p.due(p.now)
		if p.Result != Blocked || p.Why != "step patch: command 03, /patch 1: exit code 1; by the time the agent could try again, it was too late for that" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("a job without the lease", func(t *testing.T) {
		p := play(t, "backup")
		p.starts("dump", run)
		p.ends(1, 2*time.Hour)
		p.next(p.now)
		p.due(p.now)
		if p.Result != Failed || p.Why != "step dump: command 01, /dump: exit code 1; by the time the agent could try again, it was too late for that" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("with the lease, in a job without a point of no return", func(t *testing.T) {
		p := play(t, "move")
		p.Plan.Steps[0].Every, p.Plan.Steps[0].For = time.Minute, 5*time.Minute
		p.starts("away", run)
		p.ends(1, 10*time.Minute)
		p.next(p.now)
		p.due(p.now)
		p.starts("back", run)
		p.ends(0, 0)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Deferred || p.Why != "step away: command 01, /away: exit code 1; then held up for 9m in all"+agentAway+", and it was too late for another try" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("a step that puts things back, in its own place in such a job", func(t *testing.T) {
		p := play(t, "move")
		p.starts("away", run)
		p.ends(0, 0)
		p.starts("look", run)
		p.ends(0, 0)
		p.starts("back", run)
		p.ends(1, 10*time.Minute) // it keeps its time, so it cannot miss a try
		p.starts("back", run)
		p.ends(1, 0)
		if p.Result != Blocked {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("the disk is full before its first try", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 0)
		p.next(p.now)
		for range 3 { // each time it tries to write the run down
			p.now = p.now.Add(4 * time.Minute)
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
		p.ends(0, 3*time.Minute)
		p.starts("failover", run)
		p.ends(0, 3*time.Minute)
		p.next(p.now)
		p.now = p.now.Add(3 * time.Minute)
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
	// The agent was away, and nobody can say when the command ended, or it never started. It lost no time of its own.
	for name, e := range map[string]runner.Exit{
		"nobody saw the end of the closing check": {Code: -1, Note: "cut off"},
		"the closing check never started":         {Code: -1, Note: "never started", NeverStarted: true, At: start.Add(9 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			p := healthy(t, []string{"/post-check"})
			p.starts("post-check", 2*time.Minute)
			p.now = start.Add(9 * time.Hour)
			p.back = p.now
			p.ended(e, p.now)
			for range 3 { // it still gets all its tries
				p.waits(30 * time.Second)
				p.now = p.now.Add(30 * time.Second)
				p.starts("post-check", 2*time.Minute)
				p.ends(1, 0)
			}
			if p.next(p.now); p.Result != Blocked {
				t.Errorf("%s: %s", p.Result, p.Why)
			}
		})
	}
	t.Run("the closing check ended while the agent was away", func(t *testing.T) {
		p := healthy(t, []string{"/post-check"})
		p.starts("post-check", 2*time.Minute)
		began := p.now
		p.now = start.Add(9 * time.Hour)
		p.back = p.now
		// It ran for two of the minutes that it has for its tries, so there is no other.
		p.ended(runner.Exit{Code: -1, Note: runner.NoteTimedOut, At: began.Add(2 * time.Minute)}, p.now)
		if p.next(p.now); p.Result != Blocked {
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

// A run that was held up for long before its point of no return does not go on (decision 28).
func TestHeldUp(t *testing.T) {
	const run = time.Hour
	long, short := maxHeldUp+time.Second, maxHeldUp-time.Second
	deferred := func(p *player, d, step string) {
		p.Helper()
		why := "held up for " + d + "; its checks are old by now, so step " + step + " is not started until the job runs again"
		for p.next(p.now); p.Result == ""; p.next(p.now) {
			p.due(p.now)
			p.begun = true
			p.ends(0, 24*time.Hour) // from here on it does not matter how long it takes
		}
		if p.Result != Deferred || p.Why != why || p.Held {
			p.Errorf("%s: %s\nwant %s", p.Result, p.Why, why)
		}
	}
	ran := func(p *player, want string) {
		p.Helper()
		var got []string
		for i, rec := range p.Steps {
			if rec.Commands > 0 {
				got = append(got, p.Plan.Steps[i].Name)
			}
		}
		if s := strings.Join(got, " "); s != want {
			p.Errorf("ran %s, want %s", s, want)
		}
	}
	play := func(t *testing.T, job string, commands ...string) *player {
		p := &player{t, testRun(testConfig(t), job), start}
		for _, step := range commands {
			p.starts(step, run)
			p.ends(0, 0)
		}
		return p
	}

	t.Run("before its first command", func(t *testing.T) {
		p := play(t, "k3s")
		p.now = p.now.Add(long)
		p.back = p.now
		deferred(p, "15m1s in all"+agentAway, "patch")
		ran(p, "")
	})
	t.Run("a job without a point of no return", func(t *testing.T) {
		p := play(t, "backup")
		if p.Plan.NoReturn >= 0 {
			t.Fatal("it has one")
		}
		p.now = p.now.Add(long)
		p.back = p.now
		if p.next(p.now); p.Result != Deferred || p.Why != "held up for 15m1s in all"+agentAway+"; it had run nothing yet, and is not started this late" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
		p = play(t, "backup")
		p.starts(p.Plan.Steps[0].Name, run)
		p.ends(0, 8*time.Hour)
		if p.next(p.now); p.Result == Deferred {
			t.Errorf("it had begun: %s", p.Why)
		}
	})
	t.Run("a check ended while the agent was away", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 8*time.Hour)
		deferred(p, "8h in all"+agentAway, "patch")
		ran(p, "pre-check")
	})
	t.Run("the step before the patch did", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.starts("drain", run)
		p.ends(0, long)
		deferred(p, "15m1s in all"+agentAway, "patch")
		ran(p, "pre-check drain uncordon post-check")
	})
	t.Run("the disk is full before the patch", func(t *testing.T) {
		p := play(t, "k3s", "pre-check", "drain")
		for p.next(p.now); p.Phase == Forward; p.due(p.now) { // each time it tries to write the run down
			p.now = p.now.Add(retryDisk)
		}
		deferred(p, "15m5s in all"+stoodStill, "patch")
		ran(p, "pre-check drain uncordon post-check")
	})
	t.Run("a bit at a time", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 8*time.Minute)
		p.starts("drain", run)
		p.ends(0, 8*time.Minute)
		deferred(p, "16m in all"+agentAway, "patch")
		ran(p, "pre-check drain uncordon post-check")
	})
	t.Run("while a step waits for its next try", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.starts("drain", run)
		p.ends(1, 0)
		p.waits(time.Minute) // which is not standing still
		p.now = p.now.Add(time.Minute + long)
		p.next(p.now)
		p.due(p.now)
		deferred(p, "15m1s in all"+stoodStill, "patch")
		ran(p, "pre-check drain uncordon post-check")
	})
	t.Run("a step never started, because the agent was away", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.Plan.Steps[1].For = 2 * time.Hour
		p.starts("drain", run)
		p.now = p.now.Add(long)
		p.back = p.now
		p.ended(runner.Exit{Code: -1, Note: "never started", NeverStarted: true, At: p.now}, p.now)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		p.next(p.now)
		p.due(p.now)
		deferred(p, "15m1s in all"+agentAway, "patch")
		ran(p, "pre-check post-check")
	})
	t.Run("halfway through a step with an undo", func(t *testing.T) {
		p := play(t, "pg", "pre-check")
		p.starts("failover", run)
		p.ends(0, long)
		p.starts("failover", run-time.Second)
		p.ends(0, 0)
		deferred(p, "15m1s in all"+agentAway, "patch")
		if p.Command != 5 || p.Steps[2].Commands != 0 { // check, the next step, has not run
			t.Errorf("%d commands: %+v", p.Command, p.Steps)
		}
	})
	t.Run("and then somebody aborts it", func(t *testing.T) {
		p := play(t, "pg", "pre-check")
		p.starts("failover", run)
		p.ends(0, long)
		p.next(p.now)
		p.due(p.now)
		if _, err := p.abort("root", p.now); err != nil {
			t.Fatal(err)
		}
		for _, step := range []string{"failover", "failback", "post-check"} {
			if p.starts(step, p.next(p.now).timeout); p.Plan.Steps[p.Step].Name != step {
				t.Errorf("it is at %s, want %s", p.Plan.Steps[p.Step].Name, step)
			}
			p.ends(0, 0)
		}
		if p.Result != Aborted || p.Why != "aborted by root" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("the agent was away, and then the disk is full", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 8*time.Minute)
		p.next(p.now)
		p.now = p.now.Add(8 * time.Minute)
		p.due(p.now)
		deferred(p, "16m in all because the agent was away and the machine stood still", "patch")
	})
	t.Run("a step could not be started, soon after the agent went away", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.Plan.Steps[1].For = 2 * time.Hour
		p.starts("drain", run)
		at := p.now.Add(time.Second)
		p.now = p.now.Add(10 * time.Minute)
		p.back = p.now
		p.ended(runner.Exit{Code: -1, Note: "could not be started", NeverStarted: true, At: at}, p.now)
		p.starts("drain", run)
		if p.Away != 9*time.Minute-time.Second {
			t.Errorf("away for %s", p.Away)
		}
	})
	t.Run("somebody aborts it between two tries of such a step", func(t *testing.T) {
		p := play(t, "pg", "pre-check")
		p.Plan.Steps[1].Every, p.Plan.Steps[1].For = time.Minute, 5*time.Minute
		p.starts("failover", run)
		p.ends(0, 0)
		p.starts("failover", run-time.Second)
		p.ends(1, 0)
		p.waits(time.Minute)
		if _, err := p.abort("root", p.now); err != nil {
			t.Fatal(err)
		}
		p.starts("failback", run) // there is no try to finish
	})
	t.Run("and the clock is set back meanwhile", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 8*time.Minute)
		p.next(p.now)
		p.back = time.Time{}                                             // the agent's own clock is not set back
		for _, d := range []time.Duration{-time.Hour, 8 * time.Minute} { // each time it tries to write the run down
			p.now = p.now.Add(d)
			p.due(p.now)
		}
		deferred(p, "16m in all because the agent was away and the machine stood still", "patch")
		ran(p, "pre-check post-check") // it had taken the lease
	})
	t.Run("a reboot is the point of no return", func(t *testing.T) {
		p := play(t, "reboot")
		p.starts("pre-check", run)
		p.ends(0, long)
		deferred(p, "15m1s in all"+agentAway, "reboot")
		ran(p, "pre-check")
	})

	// The agent looks every 200 ms whether a command has ended, so it always sees that a moment late.
	t.Run("thousands of quick tries", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.Plan.Steps[1].Every, p.Plan.Steps[1].For = time.Second, 12*time.Hour
		for range 10000 {
			p.starts("drain", run)
			e := exit(1)
			e.At = p.now.Add(time.Second)
			p.now = e.At.Add(200 * time.Millisecond)
			p.ended(e, p.now)
			p.now = p.now.Add(p.next(p.now).wait + 100*time.Millisecond)
		}
		p.starts("drain", run)
		p.ends(0, 0)
		p.starts("patch", run)
	})
	t.Run("not for that long", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.starts("drain", run)
		p.ends(0, short)
		p.starts("patch", run)
	})
	t.Run("in the middle of the patch", func(t *testing.T) {
		p := play(t, "k3s", "pre-check", "drain")
		p.starts("patch", run)
		p.ends(0, 8*time.Hour)
		p.starts("patch", run-time.Second)
		p.ends(0, 8*time.Hour)
		p.starts("uncordon", run)
		p.ends(0, 8*time.Hour)
		p.starts("post-check", run)
		p.ends(0, 0)
		if p.Result != Succeeded || p.Away+p.Waited != 0 {
			t.Errorf("%s: %s, after %s", p.Result, p.Why, p.Away+p.Waited)
		}
	})
	t.Run("in a job without such a point", func(t *testing.T) {
		p := play(t, "backup")
		p.starts("dump", run)
		p.ends(0, 8*time.Hour)
		p.starts("copy", run)
	})
}

// Thousands of runs in which anything goes wrong at any time. Whatever happens, what is written down can be read back, no
// step on the way forward runs in a group with a lease that the run has not got, the lease is only given back after a
// closing check that passed, and the machine is not patched after the run stood still for too long. It reboots only if a step
// asked for that and the reboot limit allows it, and not for ever, and a reboot that is still needed is never left unsaid.
func TestRandomRuns(t *testing.T) {
	c := testConfig(t, rebootFirst, steady)
	jobs := slices.Sorted(maps.Keys(c.Jobs))
	results := map[Result]int{}
	rebooted := 0
	for seed := range uint64(20000) {
		rnd := rand.New(rand.NewPCG(seed, 15))
		one := func(in int) bool { return rnd.IntN(in) == 0 }
		r := testRun(c, jobs[rnd.IntN(len(jobs))])
		n, now, group, limited := r.Plan.NoReturn, start, false, false
		if one(5) {
			r.Pending = &PendingReboot{Run: runner.RunID{Job: "patch", Number: 7}, Step: "patch", Since: start, BootID: r.BootID}
		}
		r.IgnoreLimit = one(5)
		var trace []string
		fail := func(format string, a ...any) {
			t.Fatalf("seed %d, %s: %s\n%s\n%s: %s", seed, r.ID, fmt.Sprintf(format, a...), strings.Join(trace, " "), r.Result, r.reason())
		}
		var got time.Time       // when it got past the guard of the lease, since the agent started
		again := 0              // how often the machine should have rebooted and has the same boot ID
		unsure := false         // it went on after a boot, and nobody has said that it still has the lease
		asked := false          // it has booted in a group, and has not asked for the lease again
		leased := false         // it has run a command with the lease
		closed := false         // the last one was a closing check that passed
		inARow := 0             // how many times the closing check has passed since it last failed
		var before [2]bool      // leased and patched, before the reboot was asked for
		patched := false        // the point of no return has run a command
		turned := false         // the first one, and it said 11 or 12
		var stood time.Duration // how long it stood still before that
		still := func() (d time.Duration) {
			if one(20) {
				d = time.Duration(rnd.IntN(int(10 * time.Minute)))
				switch rnd.IntN(5) {
				case 0:
					d /= 100
				case 1:
					d *= 10
				}
				now = now.Add(d)
				trace = append(trace, d.String())
			}
			return d
		}
		// stands counts it. Moments do not count: see late.
		stands := func(d time.Duration) {
			if d >= retryDisk/2 {
				stood += d
			}
		}
		readable := func() {
			if err := r.usable(r.ID); err != nil {
				fail("it cannot be read back: %v: %+v", err, r)
			}
		}
		// restart is what is left of the run when the agent comes back.
		restart := func(begun bool) {
			b, err := json.Marshal(r)
			if err != nil {
				fail("%v", err)
			}
			was := r
			r = new(Run)
			if err := json.Unmarshal(b, r); err != nil {
				fail("%v", err)
			}
			r.begun, r.back = begun, now
			group = group || one(4)
			r.group, r.limit = was.group, was.limit
			r.group.others, got = group, time.Time{}
			trace = append(trace, "restart")
		}
		if one(3) {
			group, r.group.others = true, true
		}
		r.group.gone = func() string {
			if unsure && one(10) {
				return "app02 has it"
			}
			return ""
		}
		r.group.third = func() bool { return unsure && one(10) }
		r.limit = func(time.Time) string {
			if limited {
				return "it may not"
			}
			return ""
		}
		for steps := 0; ; steps++ {
			if steps > 2000 {
				fail("it does not end")
			}
			limited = one(3)
			a := r.next(now)
			readable()
			if r.Guard != "" {
				if !group || r.Held != (r.Guard == GuardBoot) || r.Running {
					fail("it has to get past a guard: %+v", r)
				}
				trace = append(trace, "guard:"+string(r.Guard))
				took := time.Duration(rnd.IntN(200)) * time.Second
				now = now.Add(took)
				switch {
				case one(10):
					restart(false)
					stands(took)
				case one(10): // it cannot always be aborted, such as after its point of no return
					if _, err := r.abort("root", now); err == nil && r.Confirm == "" {
						readable()
						if one(2) {
							restart(false)
						} else {
							r.pass(now)
						}
					}
				case one(40): // nobody knows whether it had the lease already
					r.rebooted("another boot", now)
				case r.Guard == GuardLease && one(5):
					r.notNow(needsLease, "has to wait", now)
				case r.Guard == GuardBoot && one(5):
					asked = false
					r.lose("app02 has it", now)
				default:
					asked = asked && r.Guard != GuardBoot
					unsure = r.Guard == GuardBoot && one(2)
					if r.Guard == GuardLease {
						got = now
					}
					r.checked = got
					r.pass(now)
				}
				readable()
				continue
			}
			if d := still(); r.WaitUntil.IsZero() {
				stands(d)
			} else {
				stands(d - a.wait)
				a.wait = max(0, a.wait-d)
			}
			r.due(now)
			readable()
			if r.Result != "" {
				break
			}
			if one(40) {
				_, _ = r.abort("root", now)
				readable()
				continue
			}
			if !r.Running {
				now = now.Add(a.wait)
				if one(10) {
					restart(false)
				}
				continue
			}
			if one(20) { // its files cannot be made
				now = now.Add(retryDisk)
				stands(retryDisk)
				if one(3) && !r.atReboot() {
					stands(still())
					restart(false)
				}
				continue
			}
			step, name := r.Step, r.Plan.Steps[r.Step].Name
			withLease := step >= r.Plan.LeaseFrom && step < r.Plan.LeaseTo
			if r.atReboot() {
				switch {
				case r.RebootBy == "" && r.Pending == nil:
					fail("it reboots, and no step asked for that")
				case limited && !r.IgnoreLimit:
					fail("it reboots, and the limit does not allow it")
				case group && !leased && now.Sub(got) > fresh || asked:
					fail("it reboots in a group, without its lease, or with old checks")
				case again >= maxReboots:
					fail("it reboots for ever")
				case step == n && !patched && stood > maxHeldUp:
					fail("it reboots after the run stood still for %s", stood)
				}
				if r.Try == 1 {
					before = [2]bool{leased, patched}
				}
				r.begun = true
				now = now.Add(time.Minute)
				trace = append(trace, "reboots")
				if one(8) {
					leased, patched = before[0], before[1] // the machine is as it was
					r.notRebooted("systemd says no", now)
					readable()
					continue
				}
				if one(8) { // it is not as if the reboot had begun
					leased, patched = before[0], before[1]
					again++
					restart(false)
					r.rebootAgain(now)
					readable()
					continue
				}
				leased, closed, patched = true, false, patched || step == n
				switch {
				case one(8):
					r.stillUp("it is still up", now)
				default:
					r.booted("another boot", 15*time.Minute, now)
					rebooted++
					asked = group && r.Held
				}
				readable()
				continue
			}
			r.begun = true
			code := []int{0, 0, 0, 0, 0, 0, 1, 10, 11, 12, timedOut, killed, never}[rnd.IntN(13)]
			if code != never {
				if r.Phase == Forward && withLease && group && !leased && now.Sub(got) > fresh || asked {
					fail("step %s runs in a group, without its lease, or with old checks", name)
				}
				if r.Phase == Forward && step == n && !patched && stood > maxHeldUp {
					fail("step %s starts after the run stood still for %s", name, stood)
				}
				if r.Phase == Forward && step == n {
					turned = !patched && (code == runner.ExitNothing || code == runner.ExitNotNow)
					patched = true
				}
				if withLease {
					leased, closed = true, step == r.Plan.Closing && (code == 0 || code == runner.ExitReboot)
					if inARow++; !closed {
						inARow = 0
					}
				}
			}
			trace = append(trace, fmt.Sprintf("%s=%d", name, code))
			now = now.Add(time.Second)
			switch {
			case one(40):
				r.rebooted("another boot", now)
				trace = append(trace, "reboot")
				closed = closed && !withLease
				continue
			case one(10):
				restart(true)
			}
			e := exit(code)
			e.At = now
			d := still()
			if r.ended(e, now); r.WaitUntil.IsZero() {
				stands(d)
			} else {
				stands(now.Sub(r.WaitUntil))
			}
			readable()
		}
		results[r.Result]++
		switch {
		case r.Held != (r.Result == Blocked):
			fail("it has the lease: %v", r.Held)
		case r.Result != Blocked && leased && !closed && r.Plan.Closing >= 0:
			fail("it has given the lease back without a closing check that passed")
		case r.Result != Blocked && leased && r.Plan.Closing >= 0 && inARow < r.Plan.Steps[r.Plan.Closing].Passes:
			fail("it has given the lease back after its closing check passed %d times in a row", inARow)
		case patched && !turned && slices.Contains([]Result{NothingToDo, Deferred, Aborted}, r.Result):
			fail("it has patched the machine")
		}
		reboots := slices.ContainsFunc(r.Plan.Steps, func(s Step) bool { return s.Reboot != "" })
		needed := r.RebootBy != "" || reboots && r.Pending != nil
		well := r.Result == Succeeded || r.Result == NothingToDo && reboots
		if well && needed || r.Result == RebootPending && !needed || r.RebootBy != "" && !strings.Contains(r.reason(), "a reboot is still needed") {
			fail("step %q asked for a reboot, and an earlier run: %+v", r.RebootBy, r.Pending)
		}
	}
	for _, want := range []Result{Succeeded, RebootPending, NothingToDo, Deferred, Aborted, Failed, Blocked} {
		if results[want] < 200 {
			t.Errorf("only %d runs %s: %v", results[want], want, results)
		}
	}
	if rebooted < 500 {
		t.Errorf("only %d reboots", rebooted)
	}
}

// An abort while the disk is full, so that the next command could not be started yet.
func TestAbortBeforeTheStart(t *testing.T) {
	for _, tc := range []struct {
		job   string
		after int // how many commands ran before
		want  string
	}{
		{"k3s", 0, ""},
		{"k3s", 1, "pre-check post-check"}, // drain has not run, so there is nothing to put back
		{"pg", 2, "pre-check failover failover failback post-check"}, // a step with an undo finishes its try
		{"pg", 3, "pre-check failover failover failback post-check"}, // check has not run
		{"move", 2, "away look back post-check"},                     // neither has back, in its own place
		{"quiet", 1, "silence unsilence"},                            // hold has not run
		{"patch", 1, "pre-check"},                                    // in the middle of a step without an undo
		{"patch", 2, "pre-check pre-check post-check"},               // patch, the point of no return, has not run
		{"pg", 4, "pre-check failover failover check failback post-check"},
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
			if got := strings.Join(s.trace, " "); got != tc.want || r.Result != Aborted || r.reason() != "aborted by root" {
				t.Errorf("%s: %s: %s\nwant %s", r.Result, r.reason(), got, tc.want)
			}
			for _, step := range s.trace {
				i := slices.IndexFunc(r.Plan.Steps, func(s Step) bool { return s.Name == step })
				if rec := r.Steps[i]; rec.Started.IsZero() || rec.Tries != 1 || rec.Commands == 0 {
					t.Errorf("step %s has run: %+v", step, rec)
				}
			}
			if want := len(s.trace); r.Command != want {
				t.Errorf("its last command is %d, want %d; it was %d at the abort", r.Command, want, n)
			}
		})
	}
}

// The machine goes down after a step was written down, and before its command was started.
func TestRebootedBeforeTheStart(t *testing.T) {
	for _, tc := range []struct {
		job   string
		after int // how many commands ran before
		want  string
		as    Result
	}{
		{"quiet", 0, "", Failed},
		{"quiet", 1, "silence unsilence", Failed}, // hold has not run
		{"k3s", 1, "pre-check", Blocked},          // it has the lease
	} {
		t.Run(fmt.Sprintf("%s after %d", tc.job, tc.after), func(t *testing.T) {
			r := testRun(testConfig(t), tc.job)
			s := &simulation{exits: map[string][]int{}, now: start}
			for range tc.after {
				r.next(s.now)
				s.trace = append(s.trace, r.Plan.Steps[r.Step].Name)
				r.due(s.now)
				r.ended(exit(0), s.now)
			}
			r.next(s.now)
			r.due(s.now)
			r.begun = false
			r.rebooted("another boot", s.now)
			r.back = s.now
			s.run(t, r)
			if got := strings.Join(s.trace, " "); got != tc.want || r.Result != tc.as || r.Held != (tc.as == Blocked) || r.Command != len(s.trace) {
				t.Errorf("%s: %s: %s, %d commands; has the lease: %v", r.Result, r.reason(), got, r.Command, r.Held)
			}
		})
	}
}

// An undo step may have one of its own. It ran, and then cannot be started to put things back: what it did before is
// still put back.
func TestUndoOfAnUndo(t *testing.T) {
	r := testRun(testConfig(t), "backup")
	step := func(name string, undo int) Step {
		return Step{Name: name, Run: [][]string{{"/" + name}}, Undo: undo, Timeout: time.Hour}
	}
	r.Plan = Plan{Steps: []Step{step("a", 1), step("b", 2), step("c", 0)}, NoReturn: -1, Closing: -1}
	r.Steps = make([]StepRecord, 3)
	s := &simulation{exits: map[string][]int{"b": {1, never}}, now: start}
	s.run(t, r)
	if got := strings.Join(s.trace, " "); got != "a b=1 b=-3 c" || r.Result != Failed {
		t.Errorf("%s: %s: %s", r.Result, r.reason(), got)
	}

	// The same, and the machine goes down when b was about to put things back.
	r.Result, r.Why, r.Needs, r.Early, r.Phase, r.Step, r.Try, r.Steps = "", "", "", "", Forward, 0, 0, make([]StepRecord, 3)
	for _, code := range []int{0, 1} {
		r.next(start)
		r.due(start)
		r.ended(exit(code), start)
	}
	r.next(start)
	r.due(start)
	r.begun = false
	r.rebooted("another boot", start)
	s = &simulation{exits: map[string][]int{"b": {never}}, now: start}
	s.run(t, r)
	if got := strings.Join(s.trace, " "); got != "b=-3 c" || r.Result != Failed {
		t.Errorf("after the machine went down: %s: %s: %s", r.Result, r.reason(), got)
	}
}

func TestShowArgv(t *testing.T) {
	for want, argv := range map[string][]string{
		"/tcp 127.0.0.1:636":                    {"/tcp", "127.0.0.1:636"},
		`/say "two words" "" "a\nb" "\u202e" ø`: {"/say", "two words", "", "a\nb", "\u202e", "ø"},
		"/" + strings.Repeat("ø", 199) + "…":    {"/" + strings.Repeat("ø", 300)},
	} {
		if got := ShowArgv(argv); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}
