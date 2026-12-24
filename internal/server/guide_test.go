package server

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// What a schedule does on the night of the guide's second picture. TestGuideFailedNight in internal/jobs has what ldap01 does.
func TestGuideFailedNight(t *testing.T) {
	var want, got []string
	for _, l := range guidetest.Picture(t, "failed-night") {
		if l = strings.TrimPrefix(l, "* "); strings.Contains(l, "Upkeep server") || strings.HasPrefix(l, "ldap02") {
			want = append(want, l)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		f := newFleet() // of its group lb, a is ldap01 and b is ldap02
		w := newSched(t, f, NewMemoryStore())
		w.put("kabs", Schedule{Name: "ldap", Job: "patch", Targets: []string{"group:lb"}, At: "02:00"})
		ends := func(agent, run, result, says string) {
			t.Helper()
			f.end(t, agent, run, result)
			got = append(got, "ldap01 > Upkeep server: patch "+says)
		}
		starts := func(states, member string) {
			t.Helper()
			w.expect("ldap", w.status("ldap").Runs, states)
			got = append(got, "Upkeep server > "+member+": start patch")
		}
		blocked := func(is bool, says string) {
			t.Helper()
			if w.status("ldap").Blocked != nil != is {
				t.Errorf("not so: %s", says)
			}
			got = append(got, "Upkeep server: "+says)
		}
		time.Sleep(2 * time.Hour)
		w.expect("ldap", 1, "a running, b waiting")
		ends("a.example.com", "patch-1", "blocked", "failed: blocked")
		w.expect("ldap", 1, "a blocked, b skipped")
		blocked(true, "the schedule is blocked, and skips ldap02")
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if n := w.status("ldap").Runs; n != 1 || len(f.running()) > 0 || f.n["b.example.com"] > 0 {
			t.Errorf("a blocked schedule started: %d runs", n)
		}
		got = append(got, "ldap02: stays up, and serves")
		blocked(true, "the schedule is still blocked: you start it by hand")
		if _, err := w.s.runNow("ldap", "kabs", "ldap01 is repaired"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		starts("a running, b waiting", "ldap01")
		ends("a.example.com", "patch-2", "succeeded", "succeeded")
		w.s.succeeded("a.example.com", "patch", "patch-2", true)
		blocked(false, "the block is over")
		starts("a succeeded, b running", "ldap02")
	})
	if !slices.Equal(got, want) {
		t.Errorf("it goes\n%s\n\nand the picture says\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
