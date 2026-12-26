package jobs

import (
	"errors"
	"os"
	"testing"
	"testing/synctest"
)

// A run that had the lease is not forgotten when both agent.json and the run's folder are gone: lease.json still names it.
func TestBothFilesGoneWithTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := blocked(t)
		id := m.agent.blocked().Run
		m.down()
		if err := errors.Join(os.Remove(m.runFile(id)), os.Remove(m.agentFile())); err != nil {
			t.Fatal(err)
		}
		m.up()
		defer m.down()
		m.Wait() // for its last command, which has ended
		_, err := m.Start("patch", "root", false, here)
		refuses(t, err, "it is blocked since")
	})
}
