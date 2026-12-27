package keys

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NameProblem says what is wrong with name as a machine's full, lower-case DNS name, or "".
func NameProblem(name string) string {
	if len(name) > 253 {
		return fmt.Sprintf("%.40q… is longer than 253 characters", name)
	}
	if strings.ToLower(name) != name {
		return fmt.Sprintf("%q has capital letters; write the name in lower case, as everywhere else in Upkeep", name)
	}
	if net.ParseIP(name) != nil {
		return fmt.Sprintf("%q is an IP address; use the machine's full DNS name", name)
	}
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	if strings.HasSuffix(name, ".") {
		return fmt.Sprintf("%q ends with a dot; leave it out", name)
	}
	if len(labels) < 2 {
		such := ""
		if dnsLabel.MatchString(name) { // else it may be anything
			such = ", such as " + name + ".infra.example.com"
		}
		return fmt.Sprintf("%q is not a full name; use the full DNS name", name) + such
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return fmt.Sprintf("%q is not a valid DNS name: each part is 1 to 63 letters, digits and hyphens, "+
				"and does not start or end with a hyphen", name)
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return fmt.Sprintf("%q ends in a number; use the machine's full DNS name", name)
	}
	return ""
}
