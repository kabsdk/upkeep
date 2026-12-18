package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// token writes the token to a file that only its owner can read, never prints it, and prints its SHA-256.
func TestToken(t *testing.T) {
	out := filepath.Join(t.TempDir(), "token")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"token", "kabs", "--role", "operator", "--expires", "2027-06-30", "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimSpace(string(data))
	sum := sha256.Sum256([]byte(secret))
	if strings.Contains(stdout.String(), secret) || !strings.Contains(stdout.String(), "sha256: "+hex.EncodeToString(sum[:])) {
		t.Errorf("printed:\n%s", stdout.String())
	}
	if fi, _ := os.Stat(out); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", fi.Mode().Perm())
	}
	if code := run([]string{"token", "kabs", "--expires", "2027-06-30", "--out", out}, &stdout, &stderr); code == 0 {
		t.Error("an existing token file was written over")
	}
	if code := run([]string{"token", "kabs", "--out", out + "2"}, &stdout, &stderr); code != 2 {
		t.Error("a token without an end was made")
	}
}

// run asks for the job, follows it to its end, and exits by its result. A token file that others can read is refused.
func TestRunFollows(t *testing.T) {
	var asked string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"an API token that the server doesn't have"}`)
			return
		}
		switch r.URL.Path {
		case "/api/v1/agents/a.example.com/jobs/patch/run":
			b, _ := io.ReadAll(r.Body)
			asked = string(b)
			w.WriteHeader(201)
			io.WriteString(w, `{"run":"patch-4"}`)
		case "/api/v1/agents/a.example.com/runs/patch-4/messages":
			io.WriteString(w, `{"n":1,"at":0,"text":"started"}`+"\n"+`{"n":2,"at":0,"command":1,"text":"Complete!"}`+"\n"+
				`{"n":3,"at":0,"text":"patch #4 failed","result":"failed"}`+"\n")
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o644)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "a.example.com", "patch", "--reason", "Tuesday"}, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "can be read by others than you") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	os.Chmod(tok, 0o600)
	stdout.Reset()
	if code := run([]string{"run", "a.example.com", "patch"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--reason is needed") {
		t.Fatalf("without a reason: exit %d: %s", code, stderr.String())
	}
	code := run([]string{"run", "a.example.com", "patch", "--reason", "Tuesday"}, &stdout, &stderr)
	if code != 1 || asked != `{"reason":"Tuesday"}` {
		t.Fatalf("exit %d, asked %q: %s", code, asked, stderr.String())
	}
	if !regexp.MustCompile(`(?s)a.example.com started patch-4\n.* == started\n.*   Complete!\n.* == patch #4 failed\n$`).MatchString(stdout.String()) {
		t.Errorf("printed:\n%s", stdout.String())
	}
}
