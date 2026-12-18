package jobs

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// alone takes a machine out of its group, as its owner does when the others are gone for good. Its agent is stopped.
func (m *member) alone() { m.cfg.Group = nil }

// The machine goes down with the lease of a group of two, the other one is gone for good, and the owner makes this one a
// single before its run goes on. Nobody is left to ask, so it has the lease.
func TestGroupLeftAlone(t *testing.T) {
	for _, away := range []time.Duration{time.Minute, 3 * time.Hour} {
		t.Run(away.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, 2)
				defer n.down()
				one := n.all[0]
				one.cmds.exits["patch"] = []int{10}
				id := one.rebooting("patch")
				n.all[1].down()
				one.boots(away)
				time.Sleep(10 * time.Second)
				one.has("again for patch #1")
				one.down()
				one.alone()
				one.up()
				began := time.Now()
				one.Wait()
				one.ended(id, Succeeded, "", "pre-check pre-check peer app02 shared patch=10 peer app02 post-check")
				if took := time.Since(began); took > 10*time.Second {
					t.Errorf("it took %s", took)
				}
				one.has("")
			})
		})
	}
}

// A lease that root took stays until root ends it, also if the machine is in no group any more. The agent says so.
func TestByHandLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.hand(one.Take, Succeeded, handTaken)
		one.down()
		one.alone()
		one.up()
		_, err := one.Start("k3s", "root", false, here)
		refuses(t, err, "k3s needs the lease, and root has it since 2000-01-01 ")
		refuses(t, err, "When the machine is well again: sudo upkeep lease release")
		if s, err := one.Status(); err != nil || s.Lease == nil || s.Lease.Mine == nil || s.Lease.Group != "" {
			t.Errorf("the status says %+v, %v", s.Lease, err)
		}
		one.hand(one.Release, Succeeded, handReleased)
		if s, err := one.Status(); err != nil || s.Lease != nil {
			t.Errorf("the status still says %+v, %v", s.Lease, err)
		}
		one.start("k3s")
		one.Wait()
	})
}

// An agent from before lease.json has unblocked the machine, and has left that file as it was.
func TestLeaseOfAnOlderAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newGroup(t, 2)
		defer n.down()
		one := n.all[0]
		one.down()
		one.alone()
		one.up()
		one.cmds.exits["post-check"] = []int{1, 1, 1, 1, 1, 1, 1, 1}
		id := one.start("k3s")
		one.Wait()
		one.has("for k3s #1")
		if r := one.read(id); r.Result != Blocked {
			t.Fatalf("%s: %s", r.Result, r.reason())
		}
		file := filepath.Join(one.dir, "lease.json")
		old, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, unblock := range []bool{false, true} {
			if unblock {
				one.cmds.set(func(f *fakeCommands) { f.exits = map[string][]int{} })
				if _, err := one.Unblock("root", here); err != nil {
					t.Fatal(err)
				}
				one.Wait()
			}
			one.down()
			if err := os.WriteFile(file, old, 0o600); err != nil {
				t.Fatal(err)
			}
			one.up()
			if b := one.block(); (b == nil) != unblock {
				t.Errorf("unblocked: %t, and the block is %+v", unblock, b)
			}
		}
		one.has("")
	})
}
