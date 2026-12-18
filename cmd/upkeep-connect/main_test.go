package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/version"
)

func TestRun(t *testing.T) {
	for _, c := range []struct {
		args           []string
		code           int
		stdout, stderr string
	}{
		{nil, 2, "", "Usage:"},
		{[]string{"version"}, 0, "upkeep-connect " + version.Version + "\n", ""},
		{[]string{"help"}, 0, "Usage:", ""},
		{[]string{"daemon", "now"}, 2, "", "Usage:"},
		{[]string{"connect"}, 2, "", `unknown command "connect"`},
	} {
		var stdout, stderr bytes.Buffer
		code := run(c.args, &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.stdout) || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: %d\n%s\n%s", c.args, code, stdout.String(), stderr.String())
		}
	}
}
