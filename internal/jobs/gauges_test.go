package jobs

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

func TestStepLimit(t *testing.T) {
	for _, c := range []struct {
		name string
		step Step
		want time.Duration
	}{
		{"one try", Step{Timeout: 2 * time.Minute}, 2 * time.Minute},
		{"with a retry", Step{Timeout: 2 * time.Minute, Every: 30 * time.Second, For: 5 * time.Minute}, 7 * time.Minute},
		// The last try begins at 5m and takes 2m. Then two more passes, each 30s later and 2m long.
		{"to stay well", Step{Timeout: 2 * time.Minute, Every: 30 * time.Second, For: 5 * time.Minute, Passes: 3}, 12 * time.Minute},
		{"with shared checks", Step{Timeout: time.Minute, Shared: 2, CheckTimeout: 10 * time.Second}, 80 * time.Second},
		// The peer checks first, and then the boot.
		{"a reboot", Step{Reboot: agentconfig.RebootAlways, Timeout: time.Minute}, 19 * time.Minute},
	} {
		if got := c.step.limit(15*time.Minute, 4*time.Minute); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// The agent notes when it first had each job, and when each last succeeded: also across a restart, and from the runs of
// an older agent that did not note it.
func TestDates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["pre-check"] = []int{0, 0, 1} // the second run fails at its pre-check, which blocks nothing
		m.up()
		began := time.Now()
		jobs := m.Gauges().Jobs
		if !slices.Equal(slices.Sorted(maps.Keys(jobs)), slices.Sorted(maps.Keys(m.cfg.Jobs))) {
			t.Fatalf("jobs %v", slices.Sorted(maps.Keys(jobs)))
		}
		for job, d := range jobs {
			if !d.Known.Equal(began) || !d.Succeeded.IsZero() {
				t.Errorf("%s at first: %+v", job, d)
			}
		}

		time.Sleep(time.Minute)
		ok := m.start("patch")
		m.Wait()
		ended := m.read(ok).Ended
		if d := m.Gauges().Jobs["patch"]; !d.Known.Equal(began) || ended.IsZero() || !d.Succeeded.Equal(ended) {
			t.Errorf("after a success: %+v, want it to end %s", d, ended)
		}
		m.start("patch") // it fails, and the run before it is still the last success
		m.Wait()
		if d := m.Gauges().Jobs["patch"]; !d.Succeeded.Equal(ended) {
			t.Errorf("after a failure: %+v", d)
		}

		// After a restart it still knows.
		m.down()
		time.Sleep(time.Hour)
		m.up()
		if d := m.Gauges().Jobs["patch"]; !d.Known.Equal(began) || !d.Succeeded.Equal(ended) {
			t.Errorf("after a restart: %+v", d)
		}

		// agent.json has nothing of it: an older agent can use that file as it is.
		if b, err := os.ReadFile(m.agentFile()); err != nil || strings.Contains(string(b), "succeeded") || strings.Contains(string(b), "known") {
			t.Errorf("agent.json: %s, %v", b, err)
		}

		// An older agent ran patch meanwhile, and did not note it in jobs.json.
		m.down()
		b, err := os.ReadFile(m.datesFile())
		if err != nil {
			t.Fatal(err)
		}
		m.up()
		later := m.start("patch")
		m.Wait()
		m.down()
		if err := os.WriteFile(m.datesFile(), b, 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		if d := m.Gauges().Jobs["patch"]; !d.Known.Equal(began) || !d.Succeeded.Equal(m.read(later).Ended) {
			t.Errorf("after an older agent: %+v", d)
		}
		ended = m.read(later).Ended

		// jobs.json is gone, and a job is gone from the config.
		m.down()
		if err := os.Remove(m.datesFile()); err != nil {
			t.Fatal(err)
		}
		delete(m.cfg.Jobs, "k3s")
		time.Sleep(time.Hour)
		m.up()
		defer m.down()
		jobs = m.Gauges().Jobs
		if d := jobs["patch"]; !d.Known.Equal(time.Now()) || !d.Succeeded.Equal(ended) {
			t.Errorf("from the runs: %+v", d)
		}
		if d, ok := jobs["k3s"]; ok {
			t.Errorf("a job that is gone: %+v", d)
		}

		// jobs.json cannot be read: the runs count.
		m.down()
		if err := os.WriteFile(m.datesFile(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.up()
		if d := m.Gauges().Jobs["patch"]; !d.Succeeded.Equal(ended) {
			t.Errorf("with a damaged jobs.json: %+v", d)
		}
	})
}

// One that goes on with a blocked run to the job's end is a success, and one that ends as reboot pending is not.
func TestDatesOfSuccesses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.exits["post-check"] = []int{1, 1, 1, 1, 1, 1, 1, 1}
		m.up()
		defer m.down()
		m.start("patch")
		m.Wait()
		if g := m.Gauges(); len(g.Blocked) != 1 || g.Blocked[0].Run.Job != "patch" {
			t.Fatalf("blocked: %+v", g.Blocked)
		}
		m.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
		resumed := m.goOn("")
		m.Wait()
		succeeded := m.read(resumed).Ended
		if g := m.Gauges(); len(g.Blocked) > 0 || !g.Jobs["patch"].Succeeded.Equal(succeeded) {
			t.Errorf("resumed: %+v, %+v", g.Blocked, g.Jobs["patch"])
		}

		// patch asks for a reboot, and the machine has been up for less than the reboot limit's min_uptime.
		m.cmds.set(func(f *fakeCommands) { f.exits["patch"] = []int{10} })
		id := m.start("patch")
		m.Wait()
		if r := m.read(id); r.Result != RebootPending {
			t.Fatalf("%s: %s", r.Result, r.reason())
		}
		g := m.Gauges()
		if d := g.Jobs["patch"]; !d.Succeeded.Equal(succeeded) {
			t.Errorf("after reboot pending: %+v", d)
		}
		if p := g.Reboot; p == nil || p.Run != id || p.Step != "patch" || !p.Since.Equal(m.read(id).Steps[1].Ended) {
			t.Errorf("the reboot that is pending: %+v", p)
		}
	})
}

// While a step runs, the gauges say which, since when, and its limit.
func TestGaugesOfAStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		if g := m.Gauges(); g.Step != nil || g.Group != "" || g.Lease != nil || len(g.Noted) > 0 {
			t.Errorf("at first: %+v", g)
		}
		id := m.start("patch")
		began := time.Now()
		time.Sleep(2500 * time.Millisecond) // under patch
		want := m.read(id).Plan.Steps[1].Timeout
		if s := m.Gauges().Step; s == nil || s.Job != "patch" || s.Step != "patch" || !s.Since.Equal(began.Add(2*time.Second)) || s.Limit != want {
			t.Errorf("under patch: %+v, want a limit of %s", s, want)
		}
		m.Wait()
		if s := m.Gauges().Step; s != nil {
			t.Errorf("after it: %+v", s)
		}
	})
}

// A single has its own lease while it runs, which holds nobody up: the gauges leave it out.
func TestGaugesOfASingle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.up()
		defer m.down()
		m.start("patch")
		time.Sleep(2500 * time.Millisecond) // under patch, which needs the lease
		if v := m.Member().View(); v.Mine == nil || !v.Held {
			t.Fatalf("the single has no lease: %+v", v)
		}
		if g := m.Gauges(); g.Lease != nil || g.Group != "" {
			t.Errorf("%+v", g)
		}
		m.Wait()
	})
}

// In a group, the gauges say who has the lease: this machine, or another that it has said yes to.
func TestGaugesOfTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.start("k3s")
		time.Sleep(4500 * time.Millisecond) // it drains
		g := one.Gauges()
		if g.Group != "app" || g.Lease == nil || g.Lease.Run.Job != "k3s" || len(g.Noted) > 0 {
			t.Errorf("the one with the lease: %+v", g)
		}
		g = two.Gauges()
		if g.Lease != nil || len(g.Noted) != 1 || g.Noted[0].Member != one.name || g.Noted[0].Run.Job != "k3s" {
			t.Errorf("the other one: %+v", g)
		}
		one.Wait()
		time.Sleep(time.Second)
		if g := one.Gauges(); g.Lease != nil {
			t.Errorf("after the run: %+v", g.Lease)
		}
		if g := two.Gauges(); len(g.Noted) > 0 {
			t.Errorf("after the run, the other one: %+v", g.Noted)
		}
	})
}
