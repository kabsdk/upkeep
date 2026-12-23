package runner

import (
	"path/filepath"
	"testing"
)

// Only a name that String writes is a run's: what comes from the Upkeep server becomes a folder's name after this.
func TestParseRunID(t *testing.T) {
	for _, s := range []string{"patch-1", "find-updates-15", "a-1-2", "patch-9007199254740992"} {
		id, ok := ParseRunID(s)
		if !ok || id.String() != s || filepath.Base(s) != s {
			t.Errorf("%q: %+v, %v", s, id, ok)
		}
	}
	for _, s := range []string{"", "-", "-1", "patch", "patch-", "patch-0", "patch-01", "patch-+1", "patch--1x", "patch-1 ", "patch-1\n", " patch-1",
		"Patch-1", "../patch-1", "a/b-1", "/patch-1", ".-1", "..-1", "patch.x-1", "patch-1/..", "patch-9007199254740993", "patch-18446744073709551617",
		"pat\x00ch-1", "patch\n-1", "%n-1", "$x-1"} {
		if id, ok := ParseRunID(s); ok {
			t.Errorf("%q is taken for %+v", s, id)
		}
	}
}
