// Package zone says which time zone the machine keeps, by name, to show times and windows in it.
package zone

import (
	"os"
	"strings"
	"time"
)

// Name is the machine's time zone, such as Europe/Copenhagen, as far as it can tell: as Go takes it, by TZ, which may be
// a file under zoneinfo, and which is UTC if it is set but empty, by where /etc/localtime links to, or else by its
// abbreviation now, such as CET.
func Name() string {
	if tz, ok := os.LookupEnv("TZ"); ok {
		return name(strings.TrimPrefix(tz, ":"))
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if zone := name(target); zone != target {
			return zone
		}
	}
	abbr, _ := time.Now().Zone()
	return abbr
}

// name is the zone of TZ or of a link's target: the part after zoneinfo/ of a path.
func name(s string) string {
	if s == "" {
		return "UTC"
	}
	if _, zone, ok := strings.Cut(s, "zoneinfo/"); ok && zone != "" {
		return zone
	}
	return s
}
