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
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/runner"
)

// The jobs of docs/agent.yaml and docs/architecture.md, with programs that are only names: /pre-check and so on.
const testJobs = `
  patch:
    steps:
      - {name: pre-check, lease: false, run: [[/pre-check, a], [/pre-check, b]], timeout: 2m}
      - {name: patch, lease: true, run: [/patch]}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: post-check, lease: true, run: [/post-check], timeout: 2m, retry: {every: 30s, for: 2m}}
  k3s:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: drain, lease: true, run: [/drain], retry: {every: 1m, for: 5m}}
      - {name: patch, lease: true, run: [[/patch, 1], [/patch, 2]], retry: {every: 1m, for: 5m}}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: uncordon, lease: true, run: [/uncordon], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  pg:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: failover, lease: true, run: [[/failover, 1], [/failover, 2]]}
      - {name: check, lease: true, run: [/check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: failback, lease: true, run: [/failback], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  move:
    steps:
      - {name: away, lease: true, run: [/away]}
      - {name: look, lease: true, run: [/look]}
      - {name: back, lease: true, run: [/back], retry: {every: 30s, for: 1m}}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  quiet:
    steps:
      - {name: silence, lease: false, run: [/silence]}
      - {name: hold, lease: false, run: [/hold]}
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
      - {name: report, lease: false, run: [/report]}
      - {name: unsilence, lease: false, run: [/unsilence]}
      - {name: release, lease: false, run: [/release]}
  reboot:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: reboot, lease: true, reboot: always}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
  unchecked:
    steps:
      - {name: patch, lease: true, run: [/patch]}
  backup:
    steps:
      - {name: dump, lease: false, run: [/dump], retry: {every: 10m, for: 1h}}
      - {name: copy, lease: false, run: [/copy]}
`

// rebootFirst is a job whose first step with the lease is a reboot.
const rebootFirst = `  first:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check]}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: patch, lease: true, run: [/patch]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m}}
`

// steady is a job with steps that have to go on passing: its last one three times in a row.
const steady = `  steady:
    steps:
      - {name: pre-check, lease: false, run: [/pre-check], retry: {every: 10s, for: 1m, stable: 10s}}
      - {name: drain, lease: true, run: [/drain]}
      - {name: patch, lease: true, run: [/patch]}
      - {name: uncordon, lease: true, run: [/uncordon]}
      - {name: post-check, lease: true, run: [/post-check], retry: {every: 30s, for: 1m, stable: 1m}}
`

func testConfig(t testing.TB, more ...string) *agentconfig.Config {
	t.Helper()
	c, err := agentconfig.Parse([]byte("version: 1\nagent_name: app01.example.com\nupkeep_server: {name: upkeep01.example.com}\njobs:" + testJobs + strings.Join(more, "")))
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
		{"a 10, and then nothing to do", "patch", exits{"pre-check": {10}, "patch": {11}}, "", "", "pre-check=10 pre-check patch=11 reboot post-check", Succeeded, ""},
		{"a 10, and a later check has nothing to do", "patch", exits{"pre-check": {10, 11}}, "", "", "pre-check=10 pre-check=11", RebootPending,
			"step pre-check: command 02, /pre-check b: exit code 11 (nothing to do); a reboot is still needed: step pre-check asked for it, and the run ended before its reboot step"},
		{"the last step with the lease fails after the reboot", "patch", exits{"patch": {10}, "post-check": {1, 1, 1, 1}}, "", "", "pre-check pre-check patch=10 reboot post-check=1 30s post-check=1 30s post-check=1 30s post-check=1", Blocked,
			"step post-check, try 4 in 1m34s: command 07, /post-check: exit code 1"},
		{"a 10 in a job without a reboot step", "pg", exits{"patch": {10}}, "", "", "pre-check failover failover check patch=10 failback post-check", RebootPending,
			"a reboot is still needed: step patch asked for it, and this job has no reboot step"},
		{"two steps ask for a reboot", "pg", exits{"pre-check": {10}, "patch": {10}}, "", "", "pre-check=10 failover failover check patch=10 failback post-check", RebootPending,
			"a reboot is still needed: step pre-check asked for it, and this job has no reboot step"},
		{"a 10 and then a failure", "patch", exits{"pre-check": {10}, "patch": {1}}, "", "", "pre-check=10 pre-check patch=1", Blocked,
			"step patch: command 03, /patch: exit code 1; a reboot is still needed: step pre-check asked for it, and the run ended before its reboot step"},
		{"without the lease", "backup", nil, "", "", "dump copy", Succeeded, ""},
		{"nothing after the patch", "unchecked", nil, "", "", "patch", Succeeded, ""},

		// Exit 11 and 12.
		{"nothing to do, in a check", "k3s", exits{"pre-check": {11}}, "", "", "pre-check=11", NothingToDo, "step pre-check: command 01, /pre-check: exit code 11 (nothing to do)"},
		{"not now, in a check", "k3s", exits{"pre-check": {12}}, "", "", "pre-check=12", Deferred, "step pre-check: command 01, /pre-check: exit code 12 (not now)"},
		{"nothing to do, at the first step with the lease", "patch", exits{"patch": {11}}, "", "", "pre-check pre-check patch=11 post-check", Succeeded, ""},
		{"not now, at the first step with the lease", "k3s", exits{"drain": {12}}, "", "", "pre-check drain=12 1m0s drain patch patch uncordon post-check", Succeeded, ""},
		{"not now, at its only try", "patch", exits{"patch": {12}}, "", "", "pre-check pre-check patch=12", Blocked,
			"step patch: command 03, /patch: exit code 12 (not now), but a step with the lease has begun, so the run cannot wait"},
		{"not now, in a check with the lease", "pg", exits{"check": {12}}, "", "", "pre-check failover failover check=12", Blocked,
			"step check: command 04, /check: exit code 12 (not now), but a step with the lease has begun, so the run cannot wait"},
		{"nothing to do, in its second command", "k3s", exits{"patch": {0, 11}}, "", "", "pre-check drain patch patch=11 uncordon post-check", Succeeded, ""},
		{"nothing to do, in its first command at the second try", "k3s", exits{"patch": {0, 1, 11}}, "", "", "pre-check drain patch patch=1 1m0s patch=11 patch uncordon post-check", Succeeded, ""},
		{"nothing to do, in the last step with the lease", "patch", exits{"post-check": {11}}, "", "", "pre-check pre-check patch post-check=11", Succeeded, ""},
		{"not now, in the last step with the lease", "move", exits{"post-check": {12}}, "", "", "away look back post-check=12 30s post-check", Succeeded, ""},
		{"not now, until its tries are used up", "move", exits{"post-check": {12, 12}}, "", "", "away look back post-check=12 30s post-check=12", Blocked,
			"step post-check, try 2 in 32s: command 05, /post-check: exit code 12 (not now), but a step with the lease has begun, so the run cannot wait"},
		{"not now, after the lease", "quiet", exits{"report": {12}}, "", "", "silence hold pre-check patch post-check report=12", Failed,
			"step report: command 06, /report: exit code 12 (not now), but a step with the lease has begun, so the run cannot wait"},
		{"not now, without the lease", "backup", exits{"copy": {12}}, "", "", "dump copy=12", Deferred, "step copy: command 02, /copy: exit code 12 (not now)"},

		// Failures. Whatever the steps before did stays: Upkeep cannot know what would revert it.
		{"a check fails", "patch", exits{"pre-check": {0, 1}}, "", "", "pre-check pre-check=1", Failed, "step pre-check: command 02, /pre-check b: exit code 1"},
		{"a step without the lease fails", "quiet", exits{"pre-check": {1}}, "", "", "silence hold pre-check=1", Failed, "step pre-check: command 03, /pre-check: exit code 1"},
		{"a step with the lease fails", "quiet", exits{"patch": {killed}}, "", "", "silence hold pre-check patch=-2", Blocked, "step patch: command 04, /patch: killed by SIGKILL"},
		{"its second command fails", "pg", exits{"failover": {0, 1}}, "", "", "pre-check failover failover=1", Blocked, "step failover: command 03, /failover 2: exit code 1"},
		{"a step after the lease fails", "quiet", exits{"report": {1}}, "", "", "silence hold pre-check patch post-check report=1", Failed, "step report: command 06, /report: exit code 1"},

		// A command that never started has changed nothing. Only before the first one with the lease does the run end without blocking the agent.
		{"the first step with the lease never starts", "patch", exits{"patch": {never}}, "", "", "pre-check pre-check patch=-3", Failed,
			"step patch: command 03, /patch: it does not exist; the step has changed nothing"},
		{"nor at any try", "k3s", exits{"drain": {never, never, never, never, never, never}}, "", "", "pre-check drain=-3 1m0s drain=-3 1m0s drain=-3 1m0s drain=-3 1m0s drain=-3", Failed,
			"step drain, try 5 in 4m5s: command 06, /drain: it does not exist; the step has changed nothing"},
		{"it says not now at its second try, which is its first command", "k3s", exits{"drain": {never, 12}}, "", "", "pre-check drain=-3 1m0s drain=12 1m0s drain patch patch uncordon post-check", Succeeded, ""},
		{"it starts at its second try", "k3s", exits{"drain": {never}}, "", "", "pre-check drain=-3 1m0s drain patch patch uncordon post-check", Succeeded, ""},
		{"it ran, and then never starts again", "k3s", exits{"drain": {1, never, never, never, never, never}}, "", "", "pre-check drain=1 1m0s drain=-3 1m0s drain=-3 1m0s drain=-3 1m0s drain=-3", Blocked,
			"step drain, try 5 in 4m5s: command 06, /drain: it does not exist"},
		{"its second command never starts", "pg", exits{"failover": {0, never}}, "", "", "pre-check failover failover=-3", Blocked, "step failover: command 03, /failover 2: it does not exist"},
		{"a later step never starts", "pg", exits{"patch": {never}}, "", "", "pre-check failover failover check patch=-3", Blocked, "step patch: command 05, /patch: it does not exist"},
		{"the last step with the lease never starts", "patch", exits{"post-check": {never, never, never, never}}, "", "",
			"pre-check pre-check patch post-check=-3 30s post-check=-3 30s post-check=-3 30s post-check=-3", Blocked, "step post-check, try 4 in 1m34s: command 07, /post-check: it does not exist"},
		{"without the lease", "quiet", exits{"hold": {never}}, "", "", "silence hold=-3", Failed, "step hold: command 02, /hold: it does not exist"},

		// Tries and timeouts. A try starts at most `for` after the step began.
		{"the last try passes", "patch", exits{"post-check": {1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check", Succeeded, ""},
		{"the tries are used up", "patch", exits{"post-check": {1, 1, 1, 1, 1}}, "", "", "pre-check pre-check patch post-check=1 30s post-check=1 30s post-check=1 30s post-check=1", Blocked,
			"step post-check, try 4 in 1m34s: command 07, /post-check: exit code 1"},
		{"a timeout uses up the time for tries", "patch", exits{"post-check": {timedOut}}, "", "", "pre-check pre-check patch post-check=-1", Blocked, "step post-check: command 04, /post-check: timed out; the timeout of the step is 2m"},
		{"a command without the lease is tried again", "backup", exits{"dump": {1}}, "", "", "dump=1 10m0s dump copy", Succeeded, ""},

		// Aborts.
		{"a check is stopped at once", "patch", nil, "pre-check", "", "pre-check stopped", Aborted, "aborted by root"},
		{"a step without the lease, and what went before stays", "quiet", nil, "hold", "", "silence hold stopped", Aborted, "aborted by root"},
		{"while the first step with the lease, which never started, waits for its next try", "k3s", exits{"drain": {never}}, "wait", "", "pre-check drain=-3", Aborted, "aborted by root"},
		{"without the lease", "backup", nil, "copy", "", "dump copy stopped", Aborted, "aborted by root"},

		// The machine goes down by itself. Nothing is tried again.
		{"under a check", "quiet", nil, "", "pre-check", "silence hold pre-check!", Failed, "step pre-check: the machine rebooted, and not because the agent rebooted it"},
		{"which was asked for", "k3s", exits{"pre-check": {10}}, "", "drain", "pre-check=10 drain!", Blocked, "step drain: the machine rebooted, and not because the agent rebooted it"},
		{"under a step with the lease", "patch", nil, "", "patch", "pre-check pre-check patch!", Blocked, "step patch: the machine rebooted, and not because the agent rebooted it"},
		{"while a step that never started waits for its next try", "k3s", exits{"patch": {never}}, "", "wait", "pre-check drain patch=-3 wait!", Blocked,
			"step patch: the machine rebooted, and not because the agent rebooted it"},
		{"while a step waits for its next try", "patch", exits{"post-check": {1}}, "", "wait", "pre-check pre-check patch post-check=1 wait!", Blocked,
			"step post-check: the machine rebooted, and not because the agent rebooted it"},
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
		{"it had nothing to do", "patch", exits{"patch": {11}}, false, false, Succeeded, false},
		{"a check says that there is nothing to do", "patch", exits{"pre-check": {11}}, false, false, NothingToDo, false},
		{"it had nothing to do, and an earlier reboot waits", "patch", exits{"patch": {11}}, true, true, RebootPending, false},
		{"it had nothing to do, and rebooted for an earlier run", "patch", exits{"patch": {11}}, false, true, Succeeded, true},
		{"not now", "patch", exits{"patch": {12}}, false, false, Blocked, true},
		{"its last step with the lease fails", "patch", exits{"post-check": {1, 1, 1, 1, 1}}, false, false, Blocked, true},
		{"nothing to do, and its last step with the lease fails", "patch", exits{"patch": {11}, "post-check": {1, 1, 1, 1, 1}}, false, false, Blocked, false},
		{"a check before the lease fails", "patch", exits{"pre-check": {1}}, false, false, Failed, false},
		{"the patch never starts", "patch", exits{"patch": {never}}, false, false, Failed, false},
		{"a step after the lease fails", "quiet", exits{"report": {1}}, false, false, Failed, true},
		{"nothing to do, and a step after the lease fails", "quiet", exits{"patch": {11}, "report": {1}}, false, false, Failed, false},
		{"it rebooted", "reboot", nil, false, false, Succeeded, true},
		{"it skipped its reboot", "reboot", nil, true, false, RebootPending, false},
		{"it skipped its reboot, and patched", "first", exits{"pre-check": {10}}, true, false, RebootPending, true},
		{"one of its commands had something to do", "k3s", exits{"drain": {11}, "patch": {11, 0}, "uncordon": {11}}, false, false, Succeeded, true},
		{"none had", "k3s", exits{"drain": {11}, "patch": {11, 11}, "uncordon": {11}}, false, false, Succeeded, false},
		{"it had nothing to do at its second try, and nobody knows of the first", "k3s", exits{"drain": {11}, "patch": {1, 11, 11}, "uncordon": {11}}, false, false, Succeeded, true},
		{"its only step with the lease", "unchecked", nil, false, false, Succeeded, true},
		{"it never needs the lease", "backup", nil, false, false, Succeeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRun(testConfig(t, rebootFirst), tc.job)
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
	guidetest.Says(t, "last-change", `a run counts if a step with lease: true started a command and did not end with 11, "nothing to do".`,
		"The last of these steps does not count, because it is the check, unless the job has only that one.")
	// The last step with the lease alone changes nothing, also in a resumed run.
	r := newResume(runner.RunID{Job: "patch", Number: 16}, runner.RunID{Job: "patch", Number: 15}, testConfig(t).Jobs["patch"], 3, "", "root", "a boot", start)
	(&simulation{exits: exits{}, now: start}).run(t, r)
	if e := r.verdict(start, nil); r.Result != Succeeded || *e.Changed {
		t.Errorf("a check changed the machine: %+v", e)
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
		{"aborted between two checks", nil, "wait", "", "pre-check", Aborted, "aborted by root"},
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

// Whether the agent was away, or waited for room on the disk: once a step with the lease has begun, each step still gets all its tries, and before
// that none is tried again after its time.
func TestLate(t *testing.T) {
	play := func(t *testing.T, job string) *player { return &player{t, testRun(testConfig(t), job), start} }
	const run = time.Hour // the timeout of a step that has none
	check := func(t *testing.T) *player {
		p := play(t, "k3s")
		p.Plan.Steps[0].Every, p.Plan.Steps[0].For = time.Minute, 5*time.Minute
		p.starts("pre-check", run)
		return p
	}
	// ends checks that the run ends because it was too late to try the check again.
	ends := func(p *player, heldUp string) {
		p.Helper()
		p.next(p.now)
		p.due(p.now)
		if p.Running || p.Command != 1 || p.Held {
			p.Errorf("command %d, running: %v, has the lease: %v", p.Command, p.Running, p.Held)
		}
		if p.Result != Deferred || p.Why != "step pre-check: command 01, /pre-check: exit code 1; then held up for "+heldUp+", and it was too late for another try" {
			p.Errorf("%s: %s", p.Result, p.Why)
		}
	}

	t.Run("a step fails while the agent is away for longer than its retry", func(t *testing.T) {
		p := check(t)
		p.ends(1, 10*time.Minute)
		ends(p, "9m in all"+agentAway) // the wait for its next try is not standing still
		if rec := p.Steps[0]; rec.Ended.Sub(rec.Started) < 10*time.Minute || rec.Failed || rec.Note != "command 01, /pre-check: exit code 1" {
			t.Errorf("%+v", rec)
		}
	})
	t.Run("it waits while the agent is away for longer than its retry", func(t *testing.T) {
		p := check(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(10 * time.Minute)
		p.back = p.now
		ends(p, "9m in all"+agentAway)
	})
	t.Run("the disk is full before its second try, for longer than its retry", func(t *testing.T) {
		p := check(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		if a := p.next(p.now); a.argv == nil {
			t.Fatalf("%+v", a)
		}
		p.now = p.now.Add(10 * time.Minute)
		ends(p, "10m in all"+stoodStill)
	})
	t.Run("and for less than that", func(t *testing.T) {
		p := check(t)
		p.ends(1, 0)
		p.now = p.now.Add(5*time.Minute + 5*time.Second)
		p.starts("pre-check", run)
		p.ends(0, 0)
	})
	t.Run("a step with the lease has begun", func(t *testing.T) {
		p := check(t)
		p.ends(0, 0)
		p.starts("drain", run)
		for range 4 {
			p.ends(1, 5*time.Hour)
			p.starts("drain", run)
		}
		if p.ends(1, 0); p.Result != Blocked || p.Why != "step drain, try 5 in 4m5s: command 06, /drain: exit code 1" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("a step with the lease begins at its second try, after the run stood still", func(t *testing.T) {
		p := check(t)
		p.ends(0, 0)
		p.starts("drain", run)
		p.ends(never, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(3 * time.Minute)
		p.starts("drain", run)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute)
		p.starts("drain", run)
		if p.ends(1, time.Hour); p.Result != "" || !p.Held { // it has tried for 5 minutes, and could not for 2 of them
			t.Errorf("%s: %s", p.Result, p.Why)
		}
		p.starts("drain", run)
		p.ends(0, 0)
		p.starts("patch", run)
	})
	t.Run("the first step with the lease has never started", func(t *testing.T) {
		p := check(t)
		p.ends(0, 0)
		p.starts("drain", run)
		p.ends(never, 0)
		p.now = p.now.Add(10 * time.Minute)
		p.next(p.now)
		p.due(p.now)
		if p.Result != Deferred || p.Held || p.Why != "step drain: command 02, /drain: it does not exist; then held up for 9m in all"+stoodStill+", and it was too late for another try" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("its tries never started, because the agent was away", func(t *testing.T) {
		for _, tries := range []int{1, 2} {
			p := check(t)
			if tries == 2 {
				p.ends(1, 0)
				p.waits(time.Minute)
				p.now = p.now.Add(time.Minute)
				p.starts("pre-check", run)
			}
			p.now = p.now.Add(10 * time.Minute)
			p.back = p.now
			p.ended(runner.Exit{Code: -1, Note: "never started", NeverStarted: true, At: p.now}, p.now)
			if p.Result != Deferred || !strings.HasSuffix(p.Why, "never started; then held up for 10m in all"+agentAway+", and it was too late for another try") {
				t.Errorf("%s: %s", p.Result, p.Why)
			}
		}
	})
	t.Run("its time is up, and not because the run stood still", func(t *testing.T) {
		p := check(t)
		p.ends(1, 0)
		p.waits(time.Minute)
		p.now = p.now.Add(time.Minute + 30*time.Second)
		p.starts("pre-check", run)
		p.now = p.now.Add(4 * time.Minute) // the check itself took that long
		p.ends(1, 0)
		if p.Result != Failed || !strings.HasSuffix(p.Why, "/pre-check: exit code 1") {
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
		p := check(t)
		p.ends(1, 3*time.Minute)
		p.starts("pre-check", run)
		if _, err := p.abort("root", p.now); err != nil {
			t.Fatal(err)
		}
		p.now = p.now.Add(90 * time.Second)
		p.ends(1, 0)
		if p.Result != Aborted || p.Why != "aborted by root" {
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
	t.Run("the last step with the lease", func(t *testing.T) {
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
		"nobody saw the end of the last step with the lease": {Code: -1, Note: "cut off"},
		"the last step with the lease never started":         {Code: -1, Note: "never started", NeverStarted: true, At: start.Add(9 * time.Hour)},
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
	t.Run("the last step with the lease ended while the agent was away", func(t *testing.T) {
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
}

// A run that was held up for long before its first step with the lease does not go on (decision 28).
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

	t.Run("once it is underway", func(t *testing.T) { // an agent of 0.1.0 counted that time too
		p := play(t, "k3s", "pre-check", "drain")
		p.Away = 24 * time.Hour
		if p.starts("patch", run); p.Result != "" {
			t.Errorf("%s: %s", p.Result, p.Why)
		}
	})
	t.Run("before its first command", func(t *testing.T) {
		p := play(t, "k3s")
		p.now = p.now.Add(long)
		p.back = p.now
		deferred(p, "15m1s in all"+agentAway, "drain")
		ran(p, "")
	})
	t.Run("a job without the lease", func(t *testing.T) {
		p := play(t, "backup")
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
		deferred(p, "8h in all"+agentAway, "drain")
		ran(p, "pre-check")
	})
	t.Run("the disk is full before the first step with the lease", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		for p.next(p.now); p.Result == ""; p.due(p.now) { // each time it tries to write the run down
			p.now = p.now.Add(retryDisk)
		}
		deferred(p, "15m5s in all"+stoodStill, "drain")
		ran(p, "pre-check")
	})
	t.Run("a bit at a time", func(t *testing.T) {
		p := play(t, "quiet")
		p.starts("silence", run)
		p.ends(0, 8*time.Minute)
		p.starts("hold", run)
		p.ends(0, 8*time.Minute)
		deferred(p, "16m in all"+agentAway, "patch")
		ran(p, "silence hold")
	})
	t.Run("while a step waits for its next try", func(t *testing.T) {
		p := play(t, "k3s")
		p.Plan.Steps[0].Every, p.Plan.Steps[0].For = time.Minute, 2*time.Hour
		p.starts("pre-check", run)
		p.ends(1, 0)
		p.waits(time.Minute) // which is not standing still
		p.now = p.now.Add(time.Minute + long)
		p.next(p.now)
		p.due(p.now)
		deferred(p, "15m1s in all"+stoodStill, "drain")
		ran(p, "pre-check")
	})
	t.Run("the first step with the lease never started, because the agent was away", func(t *testing.T) {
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
		deferred(p, "15m1s in all"+agentAway, "drain")
		ran(p, "pre-check")
	})
	t.Run("the agent was away, and then the disk is full", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, 8*time.Minute)
		p.next(p.now)
		p.now = p.now.Add(8 * time.Minute)
		p.due(p.now)
		deferred(p, "16m in all because the agent was away and the machine stood still", "drain")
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
		deferred(p, "16m in all because the agent was away and the machine stood still", "drain")
		ran(p, "pre-check") // it had taken the lease
	})
	t.Run("a reboot is the first step with the lease", func(t *testing.T) {
		p := play(t, "reboot")
		p.starts("pre-check", run)
		p.ends(0, long)
		deferred(p, "15m1s in all"+agentAway, "reboot")
		ran(p, "pre-check")
	})

	// The agent looks every 200 ms whether a command has ended, so it always sees that a moment late.
	t.Run("thousands of quick tries", func(t *testing.T) {
		p := play(t, "k3s")
		p.Plan.Steps[0].Every, p.Plan.Steps[0].For = time.Second, 12*time.Hour
		for range 10000 {
			p.starts("pre-check", run)
			e := exit(1)
			e.At = p.now.Add(time.Second)
			p.now = e.At.Add(200 * time.Millisecond)
			p.ended(e, p.now)
			p.now = p.now.Add(p.next(p.now).wait + 100*time.Millisecond)
		}
		p.starts("pre-check", run)
		p.ends(0, 0)
		p.starts("drain", run)
	})
	t.Run("not for that long", func(t *testing.T) {
		p := play(t, "k3s")
		p.starts("pre-check", run)
		p.ends(0, short)
		p.starts("drain", run)
	})
	t.Run("once the first step with the lease has begun", func(t *testing.T) {
		p := play(t, "k3s", "pre-check")
		p.starts("drain", run)
		p.ends(0, 8*time.Hour)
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
	t.Run("in a job without the lease that has begun", func(t *testing.T) {
		p := play(t, "backup")
		p.starts("dump", run)
		p.ends(0, 8*time.Hour)
		p.starts("copy", run)
	})
}

// Thousands of runs in which anything goes wrong at any time. Whatever happens, what is written down can be read back, no
// step runs in a group with a lease that the run has not got, the lease is only given back after its last step with it has
// passed or before the first one has begun, and that one does not begin after the run stood still for too long. It reboots only if a step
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
		now, group, limited := start, one(3), false
		first, last := r.Plan.LeaseFrom, r.Plan.LeaseTo-1
		resumed, free := last >= 0 && one(3), false // free asks nobody
		if resumed {
			step := first + rnd.IntN(last-first+1)
			free = step == last && one(2)
			confirm := Confirm("")
			switch {
			case free:
				confirm = ConfirmNever
			case group:
				confirm = ConfirmMust
			}
			r = newResume(r.ID, runner.RunID{Job: r.ID.Job, Number: 14}, c.Jobs[r.ID.Job], step, confirm, "root", r.BootID, start)
		}
		if one(5) {
			r.Pending = &PendingReboot{Run: runner.RunID{Job: "patch", Number: 7}, Step: "patch", Since: start, BootID: r.BootID}
		}
		r.IgnoreLimit = one(5)
		var trace []string
		fail := func(format string, a ...any) {
			t.Fatalf("seed %d, %s: %s\n%s\n%s: %s", seed, r.ID, fmt.Sprintf(format, a...), strings.Join(trace, " "), r.Result, r.reason())
		}
		var got time.Time                  // when it got past the guard of the lease, since the agent started
		again := 0                         // how often the machine should have rebooted and has the same boot ID
		unsure := false                    // it went on after a boot, and nobody has said that it still has the lease
		asked := resumed && group && !free // it has booted in a group or is to be resumed, and has not asked for the lease again
		leased := false                    // it has run a command with the lease
		closed := false                    // the last one was one of its last step with it, and passed
		inARow := 0                        // how many times that step has passed since it last failed
		var before bool                    // leased, before the reboot was asked for
		var stood time.Duration            // how long it stood still before that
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
			group = group || !free && one(4)
			r.group, r.limit = was.group, was.limit
			r.group.others, got = group, time.Time{}
			trace = append(trace, "restart")
		}
		r.group.others = group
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
				if !group || free || r.Held != (r.Guard != GuardLease) || r.Running || (r.Guard == GuardPeers) != (resumed && !asked && r.Guard != GuardBoot) {
					fail("it has to get past a guard: %+v", r)
				}
				trace = append(trace, "guard:"+string(r.Guard))
				took := time.Duration(rnd.IntN(200)) * time.Second
				now = now.Add(took)
				switch {
				case one(10):
					restart(false)
					stands(took)
				case one(10): // it cannot always be aborted, such as once a step with the lease has begun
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
					if r.Guard != GuardBoot {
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
			withLease := step >= first && step <= last
			if r.atReboot() {
				switch {
				case r.RebootBy == "" && r.Pending == nil:
					fail("it reboots, and no step asked for that")
				case limited && !r.IgnoreLimit:
					fail("it reboots, and the limit does not allow it")
				case group && !free && !leased && now.Sub(got) > fresh || asked:
					fail("it reboots in a group, without its lease, or with old checks")
				case again >= maxReboots:
					fail("it reboots for ever")
				case !resumed && !leased && stood > maxHeldUp:
					fail("it reboots after the run stood still for %s", stood)
				}
				if r.Try == 1 {
					before = leased
				}
				r.begun = true
				now = now.Add(time.Minute)
				trace = append(trace, "reboots")
				if one(8) {
					leased = before // the machine is as it was
					r.notRebooted("systemd says no", now)
					readable()
					continue
				}
				if one(8) { // it is not as if the reboot had begun
					leased = before
					again++
					restart(false)
					r.rebootAgain(now)
					readable()
					continue
				}
				leased, closed = true, false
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
				if withLease && group && !free && !leased && now.Sub(got) > fresh || asked {
					fail("step %s runs in a group, without its lease, or with old checks", name)
				}
				if withLease && !resumed && !leased && stood > maxHeldUp {
					fail("step %s starts after the run stood still for %s", name, stood)
				}
				if withLease {
					leased, closed = true, step == last && (code == 0 || code == runner.ExitReboot || code == runner.ExitNothing)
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
		case r.Result != Blocked && (leased || resumed) && !closed:
			fail("it has given the lease back before its last step with it has passed")
		case r.Result != Blocked && leased && inARow < r.Plan.Steps[last].Passes:
			fail("it has given the lease back after that step passed %d times in a row", inARow)
		case (leased || resumed) && slices.Contains([]Result{NothingToDo, Deferred, Aborted}, r.Result):
			fail("it has begun a step with the lease")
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
		{"k3s", 1, "pre-check"},             // drain has not run
		{"quiet", 1, "silence"},             // nor has hold
		{"patch", 1, "pre-check"},           // in the middle of a step
		{"patch", 2, "pre-check pre-check"}, // patch, the first step with the lease, has not run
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

// Once a step with the lease has started a command, nobody aborts the run, also not between two steps.
func TestNoAbortWithTheLease(t *testing.T) {
	for after := 2; after <= 6; after++ {
		r := testRun(testConfig(t), "pg")
		s := &simulation{exits: map[string][]int{}, now: start}
		for range after {
			r.next(s.now)
			r.due(s.now)
			r.begun = true
			r.ended(exit(0), s.now)
		}
		_, err := r.abort("root", s.now)
		if err == nil || err.Error() != "pg #15 has begun its first step with the lease, failover: the machine may be half changed, so the run goes on to its end" || r.AbortedBy != "" {
			t.Errorf("after %d commands: %v", after, err)
		}
		if s.run(t, r); r.Result != Succeeded {
			t.Errorf("after %d commands: %s: %s", after, r.Result, r.reason())
		}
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
		{"quiet", 1, "silence", Failed},  // hold has not run
		{"k3s", 1, "pre-check", Blocked}, // it has the lease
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
