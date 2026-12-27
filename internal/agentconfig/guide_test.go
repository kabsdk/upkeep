package agentconfig

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// The defaults in the guide's table of the agent's config, and in the one of a step's keys, are those of the code.
func TestGuideDefaults(t *testing.T) {
	inWords := func(d time.Duration) string {
		for _, u := range []struct {
			of   time.Duration
			name string
		}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "m"}} {
			if d >= 2*u.of && d%u.of == 0 {
				return fmt.Sprintf("%d%s", d/u.of, u.name)
			}
		}
		return fmt.Sprintf("%ds", d/time.Second)
	}
	want := map[string]string{
		"upkeep_server.address":     "port " + defaultPort + " of that name",
		"check_timeout":             inWords(defaultCheckTimeout),
		"reboot_limit.min_uptime":   inWords(defaultMinUptime),
		"reboot_limit.boot_timeout": inWords(defaultBootTimeout),
		"runs.keep":                 inWords(defaultKeep),
		"runs.max_output":           fmt.Sprintf("%dMB", defaultMaxOutput>>20),
		"connection.keepalive":      inWords(defaultKeepalive),
		"connection.reconnect_min":  inWords(defaultReconnectMin),
		"connection.reconnect_max":  inWords(defaultReconnectMax),
	}
	for _, row := range guidetest.Table(t, "config") {
		if d, ok := want[row[0]]; ok && row[1] != d {
			t.Errorf("%s has the default %s in the guide, and is %s", row[0], row[1], d)
		} else if ok {
			delete(want, row[0])
		}
	}
	for key := range want {
		t.Errorf("the guide does not have %s", key)
	}
	steps := guidetest.Table(t, "step-keys")
	i := slices.IndexFunc(steps, func(row []string) bool { return row[0] == "timeout" })
	if defaultStepTimeout != time.Hour || i < 0 || !strings.Contains(steps[i][1], "Without it, an hour") {
		t.Errorf("a step's timeout is %s if it is not given", defaultStepTimeout)
	}
}

func TestGuideMaxOutput(t *testing.T) {
	guidetest.Says(t, "kept", fmt.Sprintf("at most %d MB of output each", defaultMaxOutput>>20), fmt.Sprintf("the first %d MB of", defaultMaxOutput>>20))
}
