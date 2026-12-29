package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/guidetest"
)

// fakeFleet is agents that start a run when asked, and end it when the test says so.
type fakeFleet struct {
	mu      sync.Mutex
	k       known
	conn    map[string]bool
	refuse  map[string]string
	noReply map[string]bool
	busy    map[string]bool
	n       map[string]int
	results map[string]string // agent/run → result, "" while it runs
	idle    map[string]bool   // agent/run → the agent says with its end that the run did not change the machine
	with    map[string]string // agent/run → the hash of the config that the run began with
	held    map[string]Held
	asked   []string // agent job: by: reason
	news    news
}

func newFleet() *fakeFleet {
	k := lab()
	f := &fakeFleet{k: k, conn: map[string]bool{}, refuse: map[string]string{}, noReply: map[string]bool{}, busy: map[string]bool{},
		n: map[string]int{}, results: map[string]string{}, idle: map[string]bool{}, with: map[string]string{}}
	for a, c := range k.configs {
		f.conn[a], c.FileSHA256 = true, "1"
	}
	return f
}

func (f *fakeFleet) ask(ctx context.Context, agent, job, by, reason string, may func() error) (string, int64, error) {
	if err := may(); err != nil {
		return "", 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !f.conn[agent]:
		return "", 0, ErrNotConnected
	case f.refuse[agent] != "":
		return "", 0, Refused{f.refuse[agent]}
	case f.noReply[agent]:
		return "", 0, fmt.Errorf("%s did not answer", agent)
	case f.busy[agent]:
		return "", 0, fmt.Errorf("%s %w", agent, errBusy)
	}
	f.n[agent]++
	run := fmt.Sprintf("%s-%d", job, f.n[agent])
	f.results[agent+"/"+run] = ""
	if c := f.k.configs[agent]; c != nil {
		f.with[agent+"/"+run] = c.FileSHA256
	}
	f.asked = append(f.asked, fmt.Sprintf("%s %s: %s: %s", agent, job, by, reason))
	return run, 0, nil
}

// began is how many runs an agent has begun.
func (f *fakeFleet) began(agent string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n[agent]
}

func (f *fakeFleet) connected(agent string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conn[agent]
}

func (f *fakeFleet) heldOf(agent string) Held {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[agent]
}

func (f *fakeFleet) endPauses(now time.Time) (next time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for a, h := range f.held {
		if h.Paused.over(now) {
			h.Paused = nil
			f.held[a] = h
		} else if h.Paused != nil && h.Paused.Until != 0 {
			next = sooner(next, time.UnixMilli(h.Paused.Until))
		}
	}
	return next
}

func (f *fakeFleet) view() known {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := known{listed: f.k.listed, configs: maps.Clone(f.k.configs), quarantined: map[string]bool{}}
	for a, h := range f.held {
		k.quarantined[a] = h.Quarantined != nil
	}
	return k
}

func (f *fakeFleet) follow(t Turn) (Turn, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return t, f.results[t.Agent+"/"+t.Run], nil
}

func (f *fakeFleet) unchanged(agent, run, config string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.results[agent+"/"+run] == "failed" && f.idle[agent+"/"+run] && config != "" && f.with[agent+"/"+run] == config
}

func (f *fakeFleet) wait(agent, run string) (<-chan struct{}, func()) { return f.news.wait(agent, run) }

// end ends an agent's run that goes on with a result.
func (f *fakeFleet) end(t *testing.T, agent, run, result string) {
	t.Helper()
	f.mu.Lock()
	r, ok := f.results[agent+"/"+run]
	if !ok || r != "" {
		f.mu.Unlock()
		t.Fatalf("%s's %s does not go on", agent, run)
	}
	f.results[agent+"/"+run] = result
	f.mu.Unlock()
	f.news.tell(agent, run)
	synctest.Wait()
}

// endIdle ends an agent's run that goes on with a result, and the agent says that the run did not change the machine.
func (f *fakeFleet) endIdle(t *testing.T, agent, run, result string) {
	t.Helper()
	f.mu.Lock()
	f.idle[agent+"/"+run] = true
	f.mu.Unlock()
	f.end(t, agent, run, result)
}

// running are the agents' runs that go on.
func (f *fakeFleet) running() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []string
	for k, r := range f.results {
		if r == "" {
			all = append(all, k)
		}
	}
	slices.Sort(all)
	return all
}

type schedWorld struct {
	t    *testing.T
	f    *fakeFleet
	st   Store
	logs *logs
	s    *scheduler
	stop context.CancelFunc
}

// newSched starts a scheduler in the test's bubble, whose clock starts at midnight UTC on Saturday 1 January 2000.
func newSched(t *testing.T, f *fakeFleet, st Store) *schedWorld {
	w := &schedWorld{t: t, f: f, st: st, logs: &logs{}}
	w.s = newScheduler(f, st, slog.New(slog.NewTextHandler(w.logs, nil)), time.Now, time.UTC)
	ctx, stop := context.WithCancel(context.Background())
	w.stop = stop
	t.Cleanup(stop)
	if err := w.s.start(ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *schedWorld) put(by string, scs ...Schedule) {
	w.t.Helper()
	doc, _ := w.s.status()
	if _, _, problems, err := w.s.put(doc.Revision, scs, doc.Freezes, by, "a test"); err != nil || len(problems) > 0 {
		w.t.Fatalf("put: %v %v", err, problems)
	}
}

// run is the schedule's run n as the store has it now.
func (w *schedWorld) run(name string, n int64) *SchedRun {
	w.t.Helper()
	synctest.Wait()
	runs, _ := w.st.SchedRuns(name, 0, 100)
	for _, r := range runs {
		if r.N == n {
			return r
		}
	}
	w.t.Fatalf("schedule %s has no run #%d", name, n)
	return nil
}

func states(r *SchedRun) string {
	var s []string
	for _, t := range r.Agents {
		s = append(s, strings.Split(t.Agent, ".")[0]+" "+t.State)
	}
	return strings.Join(s, ", ")
}

func (w *schedWorld) expect(name string, n int64, want string) *SchedRun {
	w.t.Helper()
	r := w.run(name, n)
	if got := states(r); got != want {
		w.t.Fatalf("schedule %s #%d: %s\nwant %s", name, n, got, want)
	}
	return r
}

func (w *schedWorld) status(name string) ScheduleStatus {
	w.t.Helper()
	_, all := w.s.status()
	for _, st := range all {
		if st.Name == name {
			return st
		}
	}
	w.t.Fatalf("no schedule %s", name)
	return ScheduleStatus{}
}

// A schedule starts at its time and asks its agents in their order: at most at_once at a time, and never two members of
// one group, so b waits for a while c runs beside it. The run ends once each has had its turn.
func TestScheduleRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00", AtOnce: 2})
		if next := w.status("lb").Next; next != time.Date(2000, 1, 1, 2, 0, 0, 0, time.UTC).UnixMilli() {
			t.Errorf("next start %s", time.UnixMilli(next).UTC())
		}
		time.Sleep(2*time.Hour - time.Second)
		synctest.Wait()
		if len(f.running()) > 0 {
			t.Fatal("started early")
		}
		time.Sleep(time.Second)
		w.expect("lb", 1, "a running, b waiting, c running")
		f.mu.Lock()
		if !slices.Contains(f.asked, "a.example.com patch: schedule lb: schedule lb #1") {
			t.Errorf("asked %v", f.asked)
		}
		f.mu.Unlock()
		f.end(t, "c.example.com", "patch-1", "succeeded")
		w.expect("lb", 1, "a running, b waiting, c succeeded")
		f.end(t, "a.example.com", "patch-1", "nothing to do")
		w.expect("lb", 1, "a nothing to do, b running, c succeeded")
		if st := w.status("lb"); st.Going != 1 || st.GoingSince != w.run("lb", 1).Started {
			t.Errorf("the run does not go on, or since another time: %+v", st)
		}
		f.end(t, "b.example.com", "patch-1", "reboot pending")
		r := w.expect("lb", 1, "a nothing to do, b reboot pending, c succeeded")
		if r.Result != "succeeded" || r.Summary != "3 of 3 agents passed" || r.Ended == 0 {
			t.Errorf("result %q, summary %q", r.Result, r.Summary)
		}
		if st := w.status("lb"); st.Going != 0 || st.GoingSince != 0 || st.Runs != 1 {
			t.Errorf("status %+v", st)
		}
		// The next day, the same.
		time.Sleep(24 * time.Hour)
		w.expect("lb", 2, "a running, b waiting, c running")
	})
}

// A failure skips the agents that are left and blocks the schedule, which then starts no run, until the job succeeds on
// the agent that failed. A run that had nothing to do is not enough, and neither is one of version 0.1.0 that only unblocked the agent.
func TestFailureBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		var told atomic.Int32 // how often the metrics were told of a change
		w.s.mu.Lock()
		w.s.changed = func() { told.Add(1) }
		w.s.mu.Unlock()
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00"})
		time.Sleep(2 * time.Hour)
		w.expect("lb", 1, "a running, b waiting, c waiting")
		before := told.Load()
		f.end(t, "a.example.com", "patch-1", "failed")
		r := w.expect("lb", 1, "a failed, b skipped, c skipped")
		if r.Result != "failed" || r.Agents[1].Note != "a.example.com failed" {
			t.Errorf("result %s, b: %s", r.Result, r.Agents[1].Note)
		}
		b := w.status("lb").Blocked
		if b == nil || b.Run != 1 || len(b.Failed) != 1 || b.Failed[0] != (Failure{"a.example.com", "patch-1", "patch-1 failed"}) {
			t.Fatalf("block %+v", b)
		}
		if got := w.s.blocked(); len(got) != 1 || got[0] != (blockedSchedule{"lb", "patch", "a.example.com", time.UnixMilli(b.At)}) {
			t.Errorf("the metrics have %+v", got)
		}
		if told.Load() == before {
			t.Error("the metrics were not told of the block")
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if w.status("lb").Runs != 1 {
			t.Fatal("a blocked schedule started")
		}
		w.logs.expect(t, "schedule lb did not start at 2000-01-02 02:00: it is blocked")
		w.s.succeeded("c.example.com", "patch", "patch-7") // another agent
		w.s.succeeded("a.example.com", "reboot", "reboot-3")
		if w.status("lb").Blocked == nil {
			t.Fatal("unblocked by another agent's or another job's success")
		}
		// The success of an older run, which the agent hands in only now. Its number is higher, as the machine was rebuilt after it.
		for run, at := range map[string]int64{"patch-8": 1000, "patch-1": 2000, "patch-2": 3000} {
			if _, err := w.st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{event(at, "started", "")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		w.s.succeeded("a.example.com", "patch", "patch-8")
		if w.status("lb").Blocked == nil {
			t.Fatal("unblocked by the success of a run before the one that failed")
		}
		w.s.succeeded("a.example.com", "patch", "patch-2")
		if w.status("lb").Blocked != nil {
			t.Fatal("still blocked")
		}
		w.logs.expect(t, "schedule lb is no longer blocked: patch-2 succeeded on a.example.com")
		if got := w.s.blocked(); len(got) != 0 {
			t.Errorf("the metrics have %+v", got)
		}

		// A schedule that goes on after a failure does not stop, nor block.
		no := false
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00", StopOnFailure: &no})
		time.Sleep(24 * time.Hour)
		w.expect("lb", 2, "a running, b waiting, c waiting")
		f.end(t, "a.example.com", "patch-2", "blocked")
		w.expect("lb", 2, "a blocked, b running, c waiting")
		if w.status("lb").Blocked != nil {
			t.Error("blocked")
		}
	})
}

// A run that failed and did not change the machine, as its agent says, stops that run of its schedule, and does not block the
// schedule: the next run starts as if nothing had been (decision 92). The agent's word alone counts, not where the run failed: it says
// so also of one whose steps with the lease had nothing to do, and that failed in a step after them (TestChanged of the jobs). The
// same failure blocks as before when the job has no step with the lease there, when the server does not have the agent's config, and
// when the run blocked the agent.
func TestFailureThatChangedNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		var told atomic.Int32
		w.s.mu.Lock()
		w.s.changed = func() { told.Add(1) }
		w.s.mu.Unlock()
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00"})
		time.Sleep(2 * time.Hour)
		w.expect("lb", 1, "a running, b waiting, c waiting")
		before := told.Load()
		f.endIdle(t, "a.example.com", "patch-1", "failed")
		r := w.expect("lb", 1, "a failed, b skipped, c skipped")
		if r.Result != "failed" || r.Ended == 0 || r.Agents[1].Note != "a.example.com failed" || r.Summary != "0 of 3 agents passed; a.example.com failed, b.example.com skipped, c.example.com skipped" {
			t.Errorf("result %s, b: %s, summary %s", r.Result, r.Agents[1].Note, r.Summary)
		}
		if note := r.Agents[0].Note; note != "the run did not change the machine, so the schedule is not blocked, and tries again at its next run" {
			t.Errorf("a's turn says %q", note)
		}
		if st := w.status("lb"); st.Blocked != nil || len(w.s.blocked()) != 0 || told.Load() != before {
			t.Fatalf("blocked: %+v, and the metrics have %+v", st.Blocked, w.s.blocked())
		}
		w.logs.expect(t, "schedule lb is not blocked, and goes on with its next run: patch-1 failed on a.example.com, and the agent says that the run did not change the machine")
		if strings.Contains(w.logs.String(), "schedule lb is blocked") {
			t.Errorf("the log says that it is blocked:\n%s", w.logs.String())
		}
		if alerts, err := w.st.Entries(t.Context(), EntryQuery{Kinds: []string{actAlert}, Limit: 10}); err != nil || len(alerts) != 0 {
			t.Errorf("Activity has an alert: %+v, %v", alerts, err)
		}

		// The next night it starts again. One that changed the machine and then failed blocks it.
		time.Sleep(24 * time.Hour)
		w.expect("lb", 2, "a running, b waiting, c waiting")
		f.end(t, "a.example.com", "patch-2", "failed")
		if r := w.expect("lb", 2, "a failed, b skipped, c skipped"); r.Agents[0].Note != "" {
			t.Errorf("a's turn says %q", r.Agents[0].Note)
		}
		if b := w.status("lb").Blocked; b == nil || b.Run != 2 {
			t.Fatalf("not blocked by a run that may have changed the machine: %+v", b)
		}
		// Nobody starts a run of it then, now or for later. Its job on a is what ends the block, or somebody resumes it anyway.
		at := time.Date(2000, 1, 2, 5, 0, 0, 0, time.UTC)
		no := "it is blocked by the failure on a.example.com. patch has to succeed there: sudo upkeep-agent resume if the agent is blocked too, else upkeepctl run AGENT patch. Or somebody resumes the schedule anyway: upkeepctl schedule resume lb --anyway"
		if _, err := w.s.runNow("lb", "ann", "x", aPause, aFreeze); !errors.Is(err, errConflict) || !strings.HasSuffix(err.Error(), no) {
			t.Errorf("run now: %v", err)
		}
		if err := w.s.plan("lb", at.UnixMilli(), "ann", "x", aPause, aFreeze); !errors.Is(err, errConflict) || !strings.HasSuffix(err.Error(), no) {
			t.Errorf("run at a time: %v", err)
		}
		w.must(w.s.resumeAnyway("lb", "ann", "x"))
		w.must(w.s.plan("lb", at.UnixMilli(), "ann", "x"))

		// A failure that did not change the machine leaves the block that another one of the same run made, and the log does not say otherwise.
		lb := Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb", "c.example.com"}, At: "02:00"}
		both := lb
		both.AtOnce = 2
		w.put("kabs", both)
		if _, err := w.s.runNow("lb", "ann", "x"); err != nil {
			t.Fatal(err)
		}
		w.expect("lb", 3, "a running, b waiting, c running")
		f.end(t, "c.example.com", "patch-1", "failed")
		f.endIdle(t, "a.example.com", "patch-3", "failed")
		if r := w.expect("lb", 3, "a failed, b skipped, c failed"); r.Agents[0].Note != "the run did not change the machine, so this failure does not block the schedule" {
			t.Errorf("a's turn says %q", r.Agents[0].Note)
		}
		if st := w.status("lb"); st.OnceOff != "blocked" || st.Blocked == nil || len(st.Blocked.Failed) != 1 || st.Blocked.Failed[0].Agent != "c.example.com" {
			t.Fatalf("the run that ann asked for is off as %q, and the block is %+v", st.OnceOff, st.Blocked)
		}
		w.logs.expect(t, "schedule lb is not blocked by this failure: patch-3 failed on a.example.com, and the agent says that the run did not change the machine")
		if strings.Count(w.logs.String(), "goes on with its next run") != 1 {
			t.Errorf("the log says of a schedule that is blocked that it goes on:\n%s", w.logs.String())
		}
		w.must(w.s.resumeAnyway("lb", "ann", "x"))
		w.put("kabs", lb)
		time.Sleep(time.Until(at))
		w.expect("lb", 4, "a running, b waiting, c waiting")
		f.end(t, "a.example.com", "patch-4", "succeeded")
		f.end(t, "b.example.com", "patch-1", "succeeded")
		w.s.succeeded("a.example.com", "patch", "patch-4")
		w.expect("lb", 4, "a succeeded, b succeeded, c running")

		// c's patch has no step with the lease: the agent says of each of its runs that it changed nothing.
		f.endIdle(t, "c.example.com", "patch-2", "failed")
		w.expect("lb", 4, "a succeeded, b succeeded, c failed")
		if b := w.status("lb").Blocked; b == nil || len(b.Failed) != 1 || b.Failed[0] != (Failure{"c.example.com", "patch-2", "patch-2 failed"}) {
			t.Fatalf("not blocked by a job without a step with the lease: %+v", b)
		}
		if err := w.s.resumeAnyway("lb", "kabs", "x"); err != nil {
			t.Fatal(err)
		}

		// A run that blocked the agent, whatever the agent says of it, and one of an agent whose config the server does not have.
		time.Sleep(24 * time.Hour)
		w.expect("lb", 5, "a running, b waiting, c waiting")
		f.endIdle(t, "a.example.com", "patch-5", "blocked")
		w.expect("lb", 5, "a blocked, b skipped, c skipped")
		if b := w.status("lb").Blocked; b == nil || b.Run != 5 {
			t.Fatalf("not blocked by a run that blocked the agent: %+v", b)
		}
		if err := w.s.resumeAnyway("lb", "kabs", "x"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(24 * time.Hour)
		w.expect("lb", 6, "a running, b waiting, c waiting")
		f.mu.Lock()
		delete(f.k.configs, "a.example.com") // as after a restart of the server, while the agent has not connected again
		f.mu.Unlock()
		f.endIdle(t, "a.example.com", "patch-6", "failed")
		w.expect("lb", 6, "a failed, b skipped, c skipped")
		if b := w.status("lb").Blocked; b == nil || b.Run != 6 {
			t.Fatalf("not blocked by the failure of an agent whose config the server does not have: %+v", b)
		}
	})
}

// A failure is spared only if its run began with the config that the agent has now. A run that began while the job had no step with
// the lease says of itself that it changed nothing, whatever the job has since.
func TestFailureAfterTheConfigChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, stop := newFleet(), true
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "c", Job: "patch", Targets: []string{"c.example.com"}, At: "02:00", StopOnFailure: &stop})
		time.Sleep(2 * time.Hour)
		w.expect("c", 1, "c running")
		f.mu.Lock()
		f.k.configs["c.example.com"] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Remote: true, Lease: true}}, FileSHA256: "2"}
		f.mu.Unlock()
		f.endIdle(t, "c.example.com", "patch-1", "failed")
		if r := w.expect("c", 1, "c failed"); r.Agents[0].Note != "" {
			t.Errorf("c's turn says %q", r.Agents[0].Note)
		}
		if b := w.status("c").Blocked; b == nil || b.Run != 1 {
			t.Fatalf("not blocked by a run that began with another config: %+v", b)
		}
		if err := w.s.resumeAnyway("c", "kabs", "x"); err != nil {
			t.Fatal(err)
		}
		// The next run begins with the config that has the step.
		time.Sleep(24 * time.Hour)
		w.expect("c", 2, "c running")
		f.endIdle(t, "c.example.com", "patch-2", "failed")
		w.expect("c", 2, "c failed")
		if b := w.status("c").Blocked; b != nil {
			t.Fatalf("blocked by a run that began with the agent's config: %+v", b)
		}
	})
}

// Turning the switch off, changing the job, or taking the agent that failed out of the schedule ends its block; a person
// can end it anyway.
func TestBlockEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		lb := Schedule{Name: "lb", Job: "patch", Targets: []string{"c.example.com", "group:lb"}, At: "02:00"}
		block := func(agent string) {
			t.Helper()
			n := w.status("lb").Runs + 1
			if _, err := w.s.runNow("lb", "kabs", "a test"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			for _, a := range []string{"c.example.com", "a.example.com", "b.example.com"} {
				res := "succeeded"
				if a == agent {
					res = "failed"
				}
				f.mu.Lock()
				run := fmt.Sprintf("patch-%d", f.n[a])
				f.mu.Unlock()
				f.end(t, a, run, res)
				if a == agent {
					break
				}
			}
			if r := w.run("lb", n); r.Ended == 0 || w.status("lb").Blocked == nil {
				t.Fatalf("not blocked by %s: %s", agent, states(r))
			}
		}
		w.put("kabs", lb)
		block("a.example.com")
		yes := true // c's patch has no step with the lease, so stop_on_failure would be off by default
		lb.Targets, lb.StopOnFailure = []string{"c.example.com"}, &yes
		w.put("kabs", lb)
		if w.status("lb").Blocked != nil {
			t.Error("still blocked by an agent that is not in the schedule")
		}
		block("c.example.com")
		no := false
		lb.StopOnFailure = &no
		w.put("kabs", lb)
		if w.status("lb").Blocked != nil {
			t.Error("still blocked with stop_on_failure off")
		}
		lb.StopOnFailure = &yes
		w.put("kabs", lb)
		block("c.example.com")
		if err := w.s.resumeAnyway("lb", "kabs", "the update is good"); err != nil || w.status("lb").Blocked != nil {
			t.Errorf("resume anyway: %v", err)
		}
		if err := w.s.resumeAnyway("lb", "kabs", "again"); err == nil {
			t.Error("resumed a schedule that is not blocked")
		}
		w.logs.expect(t, "kabs resumed schedule lb anyway, which the failure on c.example.com had blocked")
	})
}

// An agent that goes away during its run, and is not back within its boot_timeout, is lost, which is a failure. One that
// is back in time goes on.
func TestLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		f.k.configs["c.example.com"].BootTimeout = Duration(5 * time.Minute)
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "c", Job: "patch", Targets: []string{"c.example.com", "group:lb"}, At: "02:00"})
		time.Sleep(2 * time.Hour)
		w.expect("c", 1, "c running, a waiting, b waiting")
		set := func(agent string, up bool) {
			f.mu.Lock()
			f.conn[agent] = up
			f.mu.Unlock()
		}
		set("c.example.com", false)
		time.Sleep(4 * time.Minute)
		set("c.example.com", true)
		time.Sleep(4 * time.Minute)
		w.expect("c", 1, "c running, a waiting, b waiting")
		set("c.example.com", false)
		f.mu.Lock()
		delete(f.k.configs, "c.example.com") // it leaves the server's list, and its boot_timeout still counts
		f.mu.Unlock()
		time.Sleep(5*time.Minute + lookAgain)
		r := w.expect("c", 1, "c lost, a skipped, b skipped")
		if !strings.Contains(r.Agents[0].Note, "longer than its boot_timeout of 5m0s, while it ran patch-1") {
			t.Errorf("note %s", r.Agents[0].Note)
		}
		if w.status("c").Blocked == nil {
			t.Error("not blocked")
		}
	})
}

// The agent says that nobody knows any more how its run ended. Whoever finds the schedule blocked reads why.
func TestLostByTheAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, stop := newFleet(), true
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "c", Job: "patch", Targets: []string{"c.example.com"}, At: "02:00", StopOnFailure: &stop})
		time.Sleep(2 * time.Hour)
		w.expect("c", 1, "c running")
		f.end(t, "c.example.com", "patch-1", "lost")
		w.expect("c", 1, "c lost")
		if b := w.status("c").Blocked; b == nil || b.Failed[0].Why != "nobody knows how patch-1 ended: the agent has lost what it kept of it" {
			t.Errorf("blocked: %+v", b)
		}
	})
}

// An agent that is not connected is skipped, one that says no is refused, and neither is a failure. An agent that does not
// answer may have started the job: lost. No agent starts after the window closes.
func TestSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		f.conn["c.example.com"] = false
		f.refuse["a.example.com"] = "it is 02:00 by this machine's clock, and remote_limit.window is 22:00-01:00"
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"c.example.com", "group:lb", "d.example.com"},
			Window: "02:00-03:00"})
		time.Sleep(2 * time.Hour)
		r := w.expect("w", 1, "c skipped, a refused, b running, d waiting")
		if !strings.Contains(r.Agents[1].Note, "remote_limit.window") || r.Agents[0].Note != "it is not connected to the Upkeep server" {
			t.Errorf("notes %+v", r.Agents)
		}
		time.Sleep(time.Hour)
		f.end(t, "b.example.com", "backup-1", "succeeded")
		r = w.expect("w", 1, "c skipped, a refused, b succeeded, d skipped")
		if r.Result != "incomplete" || r.Agents[3].Note != "the schedule's window closed at 03:00" || w.status("w").Blocked != nil {
			t.Errorf("result %s, d: %s", r.Result, r.Agents[3].Note)
		}
		if got, want := lastOf(r).NotPassed, []NotPassed{{"c.example.com", "skipped"}, {"a.example.com", "refused"}, {"d.example.com", "skipped"}}; !slices.Equal(got, want) {
			t.Errorf("who did not pass: %v", got)
		}

		f.mu.Lock()
		f.noReply["c.example.com"], f.conn["c.example.com"] = true, true
		f.mu.Unlock()
		time.Sleep(23 * time.Hour)
		synctest.Wait()
		r = w.expect("w", 2, "c lost, a skipped, b skipped, d skipped")
		if !strings.Contains(r.Agents[0].Note, "does not know whether it started the job") {
			t.Errorf("c: %s", r.Agents[0].Note)
		}
	})
}

// The wait between two agents: from one's end to the next one's start.
func TestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"c.example.com", "a.example.com"}, At: "02:00", Wait: "10m"})
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		f.end(t, "c.example.com", "backup-1", "succeeded")
		time.Sleep(10*time.Minute - time.Second)
		w.expect("w", 1, "c succeeded, a waiting")
		time.Sleep(time.Second)
		w.expect("w", 1, "c succeeded, a running")
	})
}

// A paused schedule misses its starts, and a run now starts it anyway; not twice at once. A person can stop a run: the
// agents that run finish, and no other starts.
func TestPauseRunNowStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "p", Job: "backup", Targets: []string{"c.example.com", "d.example.com"}, At: "02:00"})
		if err := w.s.pause("p", true, 0, "kabs", "the network is down"); err != nil {
			t.Fatal(err)
		}
		if err := w.s.pause("p", true, 0, "kabs", "again"); err == nil {
			t.Error("paused twice")
		}
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		w.logs.expect(t, "schedule p did not start at 2000-01-01 02:00: it is paused")
		w.put("kabs", Schedule{Name: "p", Job: "backup", Targets: []string{"c.example.com", "d.example.com"}, At: "02:30"})
		if w.status("p").Paused == nil {
			t.Error("a change resumed it")
		}
		if _, err := w.s.runNow("p", "kabs", "try it", aFreeze); err == nil || err.Error() != "it is paused, by kabs on 2000-01-01 00:00: the network is down" {
			t.Errorf("run now of a schedule that is paused, unsaid: %v", err)
		}
		r, err := w.s.runNow("p", "kabs", "try it", aPause)
		if err != nil || r.N != 1 {
			t.Fatalf("run now: %v", err)
		}
		if _, err := w.s.runNow("p", "kabs", "again"); err == nil {
			t.Error("started twice at once")
		}
		w.expect("p", 1, "c running, d waiting")
		f.mu.Lock()
		if got := f.asked[0]; got != "c.example.com backup: schedule p, run now by kabs: schedule p #1: try it" {
			t.Errorf("asked %s", got)
		}
		f.mu.Unlock()
		if _, err := w.s.stop("p", 2, false, "kabs", "wrong run"); err == nil {
			t.Error("stopped a run that does not go on")
		}
		if _, err := w.s.stop("p", 1, false, "kabs", "enough"); err != nil {
			t.Fatal(err)
		}
		w.expect("p", 1, "c running, d skipped")
		f.end(t, "c.example.com", "backup-1", "succeeded")
		r = w.expect("p", 1, "c succeeded, d skipped")
		if r.Result != "stopped" || r.Stopped == nil || r.Stopped.By != "kabs" {
			t.Errorf("result %s, stopped %+v", r.Result, r.Stopped)
		}
		if err := w.s.pause("p", false, 0, "kabs", "it is back"); err != nil || w.status("p").Paused != nil {
			t.Errorf("resume: %v", err)
		}
		if _, err := w.s.runNow("q", "kabs", "x"); err != errNoSchedule {
			t.Errorf("run now of no schedule: %v", err)
		}
	})
}

// A change names the revision it was made from, and makes a new one only if it changes something; the store keeps who,
// when, why and what.
func TestPut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := NewMemoryStore()
		w := newSched(t, newFleet(), st)
		sc := Schedule{Name: "a", Job: "patch", Targets: []string{"c.example.com"}, At: "02:00"}
		doc, what, _, err := w.s.put(0, []Schedule{sc}, nil, "kabs", "the first")
		if err != nil || doc.Revision != 1 || len(what) != 1 {
			t.Fatalf("put: %v, %d, %v", err, doc.Revision, what)
		}
		if _, _, _, err := w.s.put(0, []Schedule{sc}, nil, "other", "late"); err == nil || !strings.Contains(err.Error(), "revision 1") {
			t.Errorf("a change from an old revision: %v", err)
		}
		if doc, what, _, _ := w.s.put(1, []Schedule{sc}, nil, "kabs", "the same"); doc.Revision != 1 || len(what) != 0 {
			t.Errorf("no change made revision %d: %v", doc.Revision, what)
		}
		sc.Targets = []string{"e.example.com"}
		if doc, _, problems, _ := w.s.put(1, []Schedule{sc}, nil, "kabs", "bad"); doc.Revision != 1 || len(problems) != 1 {
			t.Errorf("a bad change: revision %d, %v", doc.Revision, problems)
		}
		if doc, _, _, _ := w.s.put(1, []Schedule{}, nil, "kabs", "none"); doc.Revision != 2 {
			t.Errorf("revision %d", doc.Revision)
		}
		changes, _ := st.Changes(t.Context(), place{}, 10)
		if len(changes) != 2 || changes[0].What[0] != "removed a" || changes[1].By != "kabs" || changes[1].Reason != "the first" {
			t.Errorf("changes %+v", changes)
		}
	})
}

// After a restart, the server carries on with a run that went on: it follows the agents that it had started, which count,
// and starts no other. One it was asking may have started the job: lost. The document, the pause and the block are kept.
func TestRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		st := NewMemoryStore()
		w := newSched(t, f, st)
		w.put("kabs", Schedule{Name: "r", Job: "patch", Targets: []string{"c.example.com", "d.example.com"}, At: "02:00"},
			Schedule{Name: "s", Job: "backup", Targets: []string{"c.example.com"}, At: "05:00"})
		if err := w.s.pause("s", true, 0, "kabs", "kept"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Hour)
		w.expect("r", 1, "c running, d waiting")
		w.stop()
		synctest.Wait()
		// As if the server had stopped while it asked d for the job.
		r := w.run("r", 1)
		r.Agents[1].State = turnAsking
		st.SaveRun(r)

		w2 := newSched(t, f, st)
		if w2.status("s").Paused == nil {
			t.Error("the pause is gone")
		}
		w2.expect("r", 1, "c running, d lost")
		if c, d := w2.s.follows("c.example.com"), w2.s.follows("d.example.com"); len(c) != 1 || c[0] != "patch-1" || len(d) != 0 {
			t.Errorf("it follows %v of c and %v of d", c, d)
		}
		if w2.status("r").Blocked == nil {
			t.Error("not blocked by the job that d may have started")
		}
		f.end(t, "c.example.com", "patch-1", "succeeded")
		r = w2.expect("r", 1, "c succeeded, d lost")
		if r.Result != "failed" {
			t.Errorf("result %s", r.Result)
		}
		w2.logs.expect(t, "schedule r #1 went on when the Upkeep server stopped")
	})
}

func (l *logs) expect(t *testing.T, says string) {
	t.Helper()
	if !strings.Contains(l.String(), says) {
		t.Errorf("the log does not say %q:\n%s", says, l.String())
	}
}

// A start that the server sees late is not made up: an exact time a minute after it is missed, and a window's start still
// counts until the window closes, which ends the run's starts as before. A start while the last run goes on is missed.
func TestLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		var skew atomic.Int64 // how far behind the server is, as when it was busy or its machine was paused
		w := &schedWorld{t: t, f: f, st: NewMemoryStore(), logs: &logs{}}
		w.s = newScheduler(f, w.st, slog.New(slog.NewTextHandler(w.logs, nil)), func() time.Time {
			return time.Now().Add(time.Duration(skew.Load()))
		}, time.UTC)
		ctx, stop := context.WithCancel(context.Background())
		t.Cleanup(stop)
		if err := w.s.start(ctx); err != nil {
			t.Fatal(err)
		}
		w.put("kabs", Schedule{Name: "exact", Job: "patch", Targets: []string{"c.example.com"}, At: "02:00"},
			Schedule{Name: "window", Job: "backup", Targets: []string{"a.example.com"}, Window: "02:00-04:00"})
		time.Sleep(time.Hour + 50*time.Minute)
		skew.Store(int64(90 * time.Minute))
		time.Sleep(time.Minute)
		synctest.Wait()
		if st := w.status("exact"); st.Runs != 0 || !strings.Contains(w.logs.String(),
			"schedule exact did not start at 2000-01-01 02:00: the Upkeep server was down or busy then") {
			t.Errorf("exact: %+v\n%s", st, w.logs.String())
		}
		if r := w.expect("window", 1, "a running"); r.Until != time.Date(2000, 1, 1, 4, 0, 0, 0, time.UTC).UnixMilli() {
			t.Errorf("until %s", time.UnixMilli(r.Until).UTC())
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if !strings.Contains(w.logs.String(), "schedule window did not start at 2000-01-02 02:00: schedule window #1 still goes on") {
			t.Errorf("a start while the run goes on:\n%s", w.logs.String())
		}
		// The next start is timed by the clock as it is now, so it is on time.
		if r := w.expect("exact", 1, "c running"); r.Started != time.Date(2000, 1, 2, 2, 0, 0, 0, time.UTC).UnixMilli() {
			t.Errorf("exact's next start at %s", time.UnixMilli(r.Started).UTC())
		}
	})
}

// Stopped, a run's agents that run finish, and no other starts. When a person asks for that, the server stops waiting for
// them: each is lost, which blocks the schedule, and the agent's later success clears it.
func TestStopAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "p", Job: "patch", Targets: []string{"c.example.com", "group:lb"}, Window: "02:00-04:00"})
		time.Sleep(2 * time.Hour)
		w.expect("p", 1, "c running, a waiting, b waiting")
		if _, err := w.s.stop("p", 1, true, "kabs", "enough"); !errors.Is(err, errConflict) || !strings.Contains(err.Error(), "stop it first") {
			t.Fatalf("stop waiting before it is stopped: %v", err)
		}
		if what, err := w.s.stop("p", 1, false, "kabs", "enough"); err != nil || what != "the agents that run finish, and no other starts" {
			t.Fatalf("stop: %q, %v", what, err)
		}
		// Somebody else stops it too, or the first got no answer: that is no more than the first stop.
		if _, err := w.s.stop("p", 1, false, "alice", "enough"); !errors.Is(err, errConflict) || !strings.Contains(err.Error(), "kabs stopped it already") {
			t.Fatalf("stop again: %v", err)
		}
		w.expect("p", 1, "c running, a skipped, b skipped")
		time.Sleep(3 * 24 * time.Hour) // c never says that its run has ended, and stays connected
		w.expect("p", 1, "c running, a skipped, b skipped")
		what, err := w.s.stop("p", 1, true, "kabs", "c hangs")
		if err != nil || !strings.Contains(what, "no longer waits for c.example.com: each is lost") {
			t.Fatalf("stop waiting: %q, %v", what, err)
		}
		r := w.expect("p", 1, "c lost, a skipped, b skipped")
		if r.Result != "failed" || !strings.Contains(r.Agents[0].Note, "kabs stopped waiting for it") {
			t.Errorf("result %s, note %q", r.Result, r.Agents[0].Note)
		}
		if b := w.status("p").Blocked; b == nil || b.Failed[0].Agent != "c.example.com" {
			t.Fatalf("blocked: %+v", b)
		}
		if _, err := w.s.stop("p", 1, true, "kabs", "once more"); !errors.Is(err, errConflict) {
			t.Errorf("a run that ended was stopped: %v", err)
		}
		guidetest.Says(t, "ends-a-block", "Its job ends as Succeeded on each agent on which it failed, whoever starts it.")
		w.s.succeeded("c.example.com", "patch", "patch-1")
		if w.status("p").Blocked != nil {
			t.Error("c's success did not clear the block")
		}
	})
}

// A start that is still open when the server starts again is made: a window's until it closes, an exact time's for a
// minute. One that it made already is not made again, nor one before the schedule was added; one that closed while the
// server was down is kept as missed, and said once.
func TestRestartInWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		st := NewMemoryStore()
		w := newSched(t, f, st)
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"c.example.com"}, Window: "02:00-05:00"},
			Schedule{Name: "e", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00"})
		time.Sleep(time.Hour)
		w.stop()
		time.Sleep(time.Hour + 20*time.Second) // down over 02:00, as when its own machine rebooted

		w2 := newSched(t, f, st)
		w2.expect("w", 1, "c running")
		w2.expect("e", 1, "a running")
		f.end(t, "c.example.com", "backup-1", "succeeded")
		f.end(t, "a.example.com", "patch-1", "succeeded")
		time.Sleep(10 * time.Minute)
		w2.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"c.example.com"}, Window: "02:00-05:00"},
			Schedule{Name: "e", Job: "patch", Targets: []string{"a.example.com"}, At: "02:00"},
			Schedule{Name: "late", Job: "backup", Targets: []string{"c.example.com"}, Window: "02:00-05:00"})
		w2.stop()
		time.Sleep(10 * time.Minute)

		w3 := newSched(t, f, st)
		synctest.Wait()
		if a, b, c := w3.status("w").Runs, w3.status("e").Runs, w3.status("late").Runs; a != 1 || b != 1 || c != 0 {
			t.Fatalf("after a restart in the window: runs %d, %d, %d; want 1, 1, 0", a, b, c)
		}
		w3.stop()
		time.Sleep(27 * time.Hour) // down over the next night's window, until 05:20

		w4 := newSched(t, f, st)
		synctest.Wait()
		m := w4.status("w").Missed
		if m == nil || m.Why != "the Upkeep server was down or busy then, or its clock was set forward" || m.Start != time.Date(2000, 1, 2, 2, 0, 0, 0, time.UTC).UnixMilli() {
			t.Errorf("missed: %+v", m)
		}
		if w4.status("w").Runs != 1 {
			t.Errorf("a window that closed while the server was down was made up")
		}
		w4.stop()
		w5 := newSched(t, f, st)
		synctest.Wait()
		if strings.Contains(w5.logs.String(), "did not start") {
			t.Errorf("a missed start was said again:\n%s", w5.logs.String())
		}
	})
}

// A run whose group cannot be expanded, as its members no longer agree, asks nobody of it, and ends incomplete, saying why;
// the warnings say it too.
func TestNobodyToAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "lb", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"})
		f.mu.Lock()
		b := *f.k.configs["b.example.com"]
		b.Members = []string{"a.example.com", "b.example.com", "e.example.com"}
		f.k.configs["b.example.com"] = &b
		f.mu.Unlock()
		time.Sleep(2 * time.Hour)
		r := w.expect("lb", 1, "")
		if r.Result != "incomplete" || !strings.Contains(r.Summary, "0 of 0 agents passed; the members of group lb do not agree") {
			t.Errorf("%s: %s", r.Result, r.Summary)
		}
		if warn := strings.Join(w.s.warnings(), "\n"); !strings.Contains(warn, "a.example.com says a.example.com, b.example.com, and "+
			"b.example.com says a.example.com, b.example.com, e.example.com, so its run skips the group") {
			t.Errorf("warnings: %s", warn)
		}
	})
}

// A removed schedule's run is stopped, as a person stops it, and still shown; a failure in it does not block a schedule
// added again under its name for another job.
func TestRemovedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "p", Job: "patch", Targets: []string{"c.example.com", "a.example.com"}, At: "02:00"})
		time.Sleep(2 * time.Hour)
		w.expect("p", 1, "c running, a waiting")
		w.put("kabs")
		w.expect("p", 1, "c running, a skipped")
		_, all := w.s.status()
		if len(all) != 1 || !all[0].Removed || all[0].Going != 1 || all[0].GoingSince == 0 {
			t.Errorf("status: %+v", all)
		}
		w.put("kabs", Schedule{Name: "p", Job: "backup", Targets: []string{"c.example.com"}, At: "03:00"})
		f.end(t, "c.example.com", "patch-1", "failed")
		if r := w.expect("p", 1, "c failed, a skipped"); r.Stopped == nil || !strings.Contains(r.Stopped.Reason, "the schedule was removed") {
			t.Errorf("stopped: %+v", r.Stopped)
		}
		if w.status("p").Blocked != nil {
			t.Error("the old job's failure blocked the new schedule")
		}
	})
}

// The wait follows only a run: after an agent that said no, or that was too busy to be asked, the next starts at once.
func TestWaitOnlyAfterARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet()
		f.refuse["c.example.com"] = "it is 02:00 by this machine's clock, and remote_limit.window is 22:00-01:00"
		f.busy["a.example.com"] = true
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "w", Job: "backup", Targets: []string{"c.example.com", "a.example.com", "b.example.com"},
			Window: "02:00-02:20", Wait: "30m"})
		time.Sleep(2 * time.Hour)
		r := w.expect("w", 1, "c refused, a skipped, b running")
		if !strings.Contains(r.Agents[1].Note, "does not take the Upkeep server's messages fast enough, so it was not asked") {
			t.Errorf("note %q", r.Agents[1].Note)
		}
	})
}
