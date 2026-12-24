package server

import (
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
		blocked := func(is bool, says string) {
			t.Helper()
			if w.status("ldap").Blocked != nil != is {
				t.Errorf("not so: %s", says)
			}
			got = append(got, "Upkeep server: "+says)
		}
		time.Sleep(2 * time.Hour)
		w.expect("ldap", 1, "a running, b waiting")
		f.end(t, "a.example.com", "patch-1", "blocked")
		got = append(got, "ldap01 > Upkeep server: patch failed: blocked")
		w.expect("ldap", 1, "a blocked, b skipped")
		blocked(true, "the schedule is blocked, and skips ldap02")
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if n := w.status("ldap").Runs; n != 1 || len(f.running()) > 0 || f.n["b.example.com"] > 0 {
			t.Errorf("a blocked schedule started: %d runs", n)
		}
		got = append(got, "ldap02: stays up, and serves")
		blocked(true, "the schedule is still blocked: you start patch on ldap01")
		got = append(got, "Upkeep server > ldap01: start patch", "ldap01 > Upkeep server: patch succeeded") // by hand, and not by the schedule
		w.s.succeeded("a.example.com", "patch", "patch-2", true)
		blocked(false, "the block is over: the next night is a normal one")
		if len(f.running()) > 0 {
			t.Error("the schedule starts something before the next night")
		}
		time.Sleep(24 * time.Hour)
		w.expect("ldap", 2, "a running, b waiting")
		f.end(t, "a.example.com", "patch-2", "nothing to do") // the fleet didn't count the one by hand
		w.expect("ldap", 2, "a nothing to do, b running")
	})
	guidetest.Same(t, got, want)
}
