package zone

import "testing"

// The name is the one Go goes by: TZ when it is set, also empty, which is UTC, and a file under zoneinfo by its zone.
func TestName(t *testing.T) {
	for tz, want := range map[string]string{
		"Europe/Copenhagen":                     "Europe/Copenhagen",
		":Europe/Oslo":                          "Europe/Oslo",
		":/usr/share/zoneinfo/America/New_York": "America/New_York",
		"":                                      "UTC",
	} {
		t.Setenv("TZ", tz)
		if got := Name(); got != want {
			t.Errorf("TZ=%q: %q, not %q", tz, got, want)
		}
	}
}
