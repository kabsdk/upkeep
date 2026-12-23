// Package zone says which time zone the machine keeps, by name, to show times and windows in it.
package zone

import (
	"os"
	"strings"
	"time"
)

// Name is the machine's time zone, such as Europe/Copenhagen, as far as it can tell: as Go takes it, by TZ, which may be
// a file under zoneinfo, and which is UTC if it is set but empty, or by where /etc/localtime links to. Only a name that
// Go can load counts, so that another machine can too; else it is the zone's abbreviation now, such as CET.
func Name() string {
	if tz, ok := os.LookupEnv("TZ"); ok {
		if n := name(strings.TrimPrefix(tz, ":")); loadable(n) {
			return n
		}
	} else if target, err := os.Readlink("/etc/localtime"); err == nil {
		if n := name(target); n != target && loadable(n) {
			return n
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

func loadable(name string) bool {
	_, err := time.LoadLocation(name)
	return err == nil && !strings.HasPrefix(name, "/")
}
