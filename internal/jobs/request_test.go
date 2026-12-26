package jobs

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// A request of the Upkeep server's starts its job once, whatever is asked again, and only the next number counts.
func TestRequested(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the clock begins at midnight UTC, inside at-night's window
		m := newMachine(t)
		m.cfg = testConfig(t, limited)
		m.up()
		defer func() { m.down() }()
		want := func(got, want Answer) {
			t.Helper()
			same := got.Started.Equal(want.Started) // the zone that agent.json gives back is another value for the same one
			if got.Started = want.Started; got != want || !same {
				t.Errorf("answer = %+v, want %+v", got, want)
			}
		}
		started := func() int {
			t.Helper()
			n, err := m.numbers()
			if err != nil {
				t.Fatal(err)
			}
			return len(n["at-night"])
		}

		want(m.Requested(2, m.boot, "at-night", "kabs"), Answer{Job: "at-night", Refused: "request 2 is not the next one: the agent's last was 0"})
		if m.LastRequest() != 0 {
			t.Fatal("a refused number that is not the next one was written down")
		}
		run := runner.RunID{Job: "at-night", Number: 1}
		began := time.Now()
		want(m.Requested(1, m.boot, "at-night", "kabs"), Answer{Job: "at-night", Run: run, Last: 1, Started: began})
		m.Wait()
		want(m.Requested(1, m.boot, "at-night", "kabs"), Answer{Job: "at-night", Run: run, Last: 1, Started: began}) // its answer was lost
		m.Wait()
		if n := started(); n != 1 {
			t.Fatalf("%d runs of at-night, want 1", n)
		}

		m.down() // the agent restarts: the answer is in agent.json
		m.up()
		want(m.Requested(1, m.boot, "at-night", "kabs"), Answer{Job: "at-night", Run: run, Last: 1, Started: began})
		want(m.Requested(2, m.boot, "ours", "kabs"), Answer{Job: "ours", Last: 2,
			Refused: "the config has remote: false for ours, so only root on this machine can start it: sudo upkeep-agent run ours"})
		want(m.Requested(2, m.boot, "at-night", "kabs"), Answer{Job: "ours", Last: 2,
			Refused: "the config has remote: false for ours, so only root on this machine can start it: sudo upkeep-agent run ours"})
		want(m.Requested(3, "an older boot", "at-night", "kabs"), Answer{Job: "at-night", Last: 3, Refused: "it was asked for before the machine's last boot"})
		want(m.Requested(4, m.boot, "at-night", "kabs"), Answer{Job: "at-night", Run: runner.RunID{Job: "at-night", Number: 2}, Last: 4, Started: time.Now()})
		m.Wait()
		if r := m.read(runner.RunID{Job: "at-night", Number: 2}); r.By != "the Upkeep server, for kabs" {
			t.Errorf("By = %q", r.By)
		}
		if n := started(); n != 2 {
			t.Fatalf("%d runs of at-night, want 2", n)
		}
	})
}
