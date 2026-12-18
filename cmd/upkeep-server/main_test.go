package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/version"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	bad := filepath.Join(dir, "bad.yaml")
	os.WriteFile(good, []byte("version: 1\nname: upkeep.example.com\nagents: [a.example.com, b.example.com]\n"), 0o600)
	os.WriteFile(bad, []byte("version: 2\nname: upkeep\n"), 0o600)
	for _, c := range []struct {
		args           []string
		stdin          string
		code           int
		stdout, stderr string
	}{
		{nil, "", 2, "", "Usage:"},
		{[]string{"version"}, "", 0, "upkeep-server " + version.Version + "\n", ""},
		{[]string{"check-config", good}, "", 0, "good.yaml: ok\n  server  upkeep.example.com, on :8443\n  agents  2\n", ""},
		{[]string{"check-config", bad}, "", 1, "", "bad.yaml: the server can't use it\n  version: 2 isn't known; this server reads version 1\n  name: "},
		{[]string{"check-config", filepath.Join(dir, "none.yaml")}, "", 2, "", "no such file"},
		{[]string{"check-config", "-"}, "version: 1\nname: upkeep.example.com\n", 0, "stdin: ok\n", ""},
		{[]string{"check-config", "--file"}, "", 2, "", "Usage:"},
		{[]string{"check-config", good, bad}, "", 2, "", "Usage:"},
		{[]string{"daemon", "now"}, "", 2, "", "Usage:"},
		{[]string{"serve"}, "", 2, "", `unknown command "serve"`},
	} {
		var stdout, stderr bytes.Buffer
		code := run(c.args, strings.NewReader(c.stdin), &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.stdout) || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: %d\n%s\n%s", c.args, code, stdout.String(), stderr.String())
		}
	}
}

// The daemon doesn't start without a config, or without the files that it names.
func TestDaemonRefuses(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "server.yaml")
	log := slog.New(slog.DiscardHandler)
	if err := daemon(context.Background(), cfg, log); err == nil || !strings.Contains(err.Error(), "server.yaml: open") {
		t.Fatal(err)
	}
	os.WriteFile(cfg, []byte("version: 1\nname: upkeep.example.com\ntls:\n  ca: "+filepath.Join(dir, "ca.pem")+"\n"), 0o600)
	if err := daemon(context.Background(), cfg, log); err == nil || !strings.Contains(err.Error(), "ca.pem: no such file") {
		t.Fatal(err)
	}
}
