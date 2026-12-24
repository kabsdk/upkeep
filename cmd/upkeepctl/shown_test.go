package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

// What scripts, agents and people said is shown as text: no character of it controls the terminal, and none of it begins a
// line of its own.
func TestShownAsText(t *testing.T) {
	const esc = "\x1b[1mX\r"
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	answers := map[string]string{
		"/api/v1/agents/a.example.com/config": line(map[string]any{"version": "1" + esc, "group": "app\nb.example.com", "members": []string{"a" + esc}}),
		"/api/v1/agents": line(map[string]any{"agents": []any{map[string]any{"name": "a.example.com", "status": "paused", "connected": true,
			"paused": map[string]any{"at": 1, "by": "kabs", "reason": "a disk" + esc + "\nb.example.com online"}}}}),
		"/api/v1/agents/a.example.com/runs/patch-4/config": line(map[string]any{"file": "jobs:\n  patch:" + esc + "\n"}),
		"/api/v1/agents/a.example.com/runs/patch-4/messages": line(map[string]any{"n": 1, "command": 1, "text": "Complete!" + esc}) +
			line(map[string]any{"n": 2, "text": "failed\nsucceeded", "result": "failed"}),
		"/api/v1/schedules/changes": line(map[string]any{"time_zone": "UTC", "changes": []any{map[string]any{"revision": 2, "by": "kabs",
			"reason": "a window\nrevision 3 by alice" + esc, "what": []string{"changed w: at 02:00"}}}}),
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(answers[r.URL.Path])) }))
	defer srv.Close()
	dir := t.TempDir()
	ca, tok := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	for _, c := range []struct {
		name  string
		args  []string
		lines int
	}{
		{"config, with an agent's group", []string{"config", "a.example.com"}, 2},
		{"config of a run", []string{"config", "a.example.com", "patch-4"}, 2},
		{"agents, with a person's reason", []string{"agents"}, 1},
		{"watch, with a script's output", []string{"watch", "a.example.com", "patch-4"}, 2},
		{"schedules changes, with a person's reason", []string{"schedules", "changes"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			run(c.args, &stdout, &stderr)
			out := stdout.String()
			if n := strings.Count(out, "\n"); n != c.lines {
				t.Errorf("%d lines, not %d: %q", n, c.lines, out)
			}
			if strings.ContainsFunc(out, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
				t.Errorf("a control character: %q", out)
			}
		})
	}
}

// The server's errors are text too, and so is what a server says of itself that isn't the right one. The lines of a list of problems
// stay lines.
func TestErrorsAreText(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		if r.URL.Path == "/problems" {
			w.Write([]byte(`{"problems": ["one\nand more", "two\u001b[2J"]}`))
			return
		}
		w.Write([]byte(`{"error": "no\u202e\nsuch agent\u009b2J"}`))
	}))
	defer srv.Close()
	c := &client{base: srv.URL, http: srv.Client()}
	for path, want := range map[string]string{"/error": "no such agent2J", "/problems": "the schedules weren't changed:\n  one and more\n  two"} {
		if err := c.get(path, nil); err == nil || err.Error() != want {
			t.Errorf("%s: got %q, not %q", path, err, want)
		}
	}
	inner := x509.UnknownAuthorityError{}
	err := c.unknownCA(fmt.Errorf("a certificate for x\x1b[2J\ny: %w", inner))
	if err.Error() != "a certificate for x y: "+inner.Error() || !errors.As(err, &inner) {
		t.Errorf("got %q", err)
	}
}
