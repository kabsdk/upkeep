package jobs

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/runner"
)

// What the agent does when it has lost its own records.

// With agent.json and a run's own file lost, no other job runs beside the command of that run that still goes on. When it has ended, a
// job without the lease may.
func TestLostRecords(t *testing.T) {
	for _, kind := range []string{"cut", "gone"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				m.cmds.takes = time.Minute
				m.up()
				id := m.start("patch")
				time.Sleep(125 * time.Second)
				m.down()
				if err := os.Remove(m.agentFile()); err != nil {
					t.Fatal(err)
				}
				var err error
				if kind == "cut" {
					err = os.WriteFile(m.runFile(id), []byte(`{"format":1`), 0600)
				} else {
					err = os.Remove(m.runFile(id))
				}
				if err != nil {
					t.Fatal(err)
				}
				if last, err := m.cmds.Last(id); err != nil || last != 3 {
					t.Fatal("missing simulated patch command")
				}
				stillUntil := m.cmds.find(id, 3).ends
				m.up()
				defer m.down()
				_, err = m.Start("backup", "root", false, here)
				refuses(t, err, "it is running patch #1")
				time.Sleep(time.Until(stillUntil) + time.Second)
				m.cmds.set(func(f *fakeCommands) { f.takes = 0 })
				m.start("backup")
				m.Wait()
				_, err = m.Start("patch", "root", false, here)
				refuses(t, err, "agent.json is gone, and this run cannot be read")
			})
		})
	}
}

// As long as nobody can say that a command will never start, its run waits for it and says why, and starts nothing twice.
func TestWaitsForACommandThatMayStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cmds.mayStart = 3
		m.up()
		defer m.down()
		id := m.start("backup")
		time.Sleep(retryDisk / 2)
		if s, err := m.Status(); err != nil || !strings.Contains(fmt.Sprintf("%+v", s.Running), "it waits for command 01: "+runner.ErrMayStart.Error()) {
			t.Errorf("%+v, %v", s, err)
		}
		time.Sleep(4 * retryDisk)
		if s, err := m.Status(); err != nil || strings.Contains(fmt.Sprintf("%+v", s.Running), "it waits for command") {
			t.Errorf("it still waits: %+v, %v", s, err)
		}
		m.Wait()
		if r := m.read(id); r.Result != Succeeded || m.cmds.twice {
			t.Errorf("%s: %s", r.Result, r.reason())
		}
	})
}
