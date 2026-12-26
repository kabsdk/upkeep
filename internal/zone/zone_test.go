package zone

import (
	"testing"
	"time"
)

// The name is the one Go goes by: TZ when it is set, also empty, which is UTC, and a file under zoneinfo by its zone. One
// that cannot be loaded by name is the abbreviation of the zone that the process has, as Go reads TZ once.
func TestName(t *testing.T) {
	for tz, want := range map[string]string{
		"Europe/Copenhagen":                     "Europe/Copenhagen",
		":Europe/Oslo":                          "Europe/Oslo",
		":/usr/share/zoneinfo/America/New_York": "America/New_York",
		"":                                      "UTC",
		"CET-1CEST,M3.5.0,M10.5.0/3":            "", // a rule, which another machine cannot load by name
		":/etc/localtime":                       "", // a path that is not under zoneinfo
	} {
		if want == "" {
			t.Setenv("TZ", tz)
			want, _ = time.Now().Zone()
		}
		t.Setenv("TZ", tz)
		if got := Name(); got != want {
			t.Errorf("TZ=%q: %q, not %q", tz, got, want)
		}
	}
}
