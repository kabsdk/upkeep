package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A sign-in is kept where only its owner can read it, is used before the API token, and says so when it has ended.
func TestSignIn(t *testing.T) {
	good, page := true, "https://sso.example.com/auth?client_id=upkeep" // to the provider: the page has the server's own name
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := r.Header.Get("Authorization")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/sign-in":
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			if who != "" || b["code"] != "7k2m-0qxr-v9td" {
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"the code isn't good"}`))
				return
			}
			w.Write([]byte(`{"token":"mine","name":"kabs","role":"operator","until":1798000000000}`))
		case "GET /sign-in":
			if page == "none" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Location", page)
			w.WriteHeader(http.StatusFound)
		case "POST /api/v1/sign-out":
			if who == "Bearer mine" && good {
				good = false
				w.Write([]byte(`{}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "GET /api/v1/agents":
			if who == "Bearer mine" && !good {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"agents":[{"name":"` + strings.TrimPrefix(who, "Bearer ") + `","status":"online"}]}`))
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("UPKEEP_SERVER", srv.URL+"/")
	unset(t, "UPKEEP_TOKEN_FILE")
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	do := func(want int, stdin string, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runWith(args, strings.NewReader(stdin), &stdout, &stderr); code != want {
			t.Errorf("%v: exit %d, want %d: %s%s", args, code, want, &stdout, &stderr)
		}
		return stdout.String() + stderr.String()
	}
	if out := do(2, "", "agents"); !strings.Contains(out, "sign in with upkeepctl sign-in") {
		t.Errorf("without a token or a sign-in: %s", out)
	}
	if out := do(1, "wrong\n", "sign-in"); !strings.Contains(out, "the code isn't good") {
		t.Errorf("a wrong code: %s", out)
	}
	if out := do(1, "\n", "sign-in"); !strings.Contains(out, "On "+srv.URL+" choose Command line") {
		t.Errorf("where to get a code: %s", out)
	}
	page = "https://upkeep.example.com/sign-in?moved=1&to=%2F"
	if out := do(1, "\n", "sign-in"); !strings.Contains(out, "On https://upkeep.example.com choose Command line") {
		t.Errorf("where to get a code, with the page at another address: %s", out)
	}
	for _, other := range []string{"https://sso.example.com/sign-in?client_id=upkeep", "http://upkeep.example.com/sign-in?moved=1", "https://x%C2%9B31m/sign-in?moved=1"} {
		page = other
		if out := do(1, "\n", "sign-in"); !strings.Contains(out, "On "+srv.URL+" choose Command line") {
			t.Errorf("%s isn't the page: %s", other, out)
		}
	}
	page = "none"
	if out := do(1, "", "sign-in"); !strings.Contains(out, "nobody can sign in to this server") || strings.Contains(out, "choose") {
		t.Errorf("a server without a sign-in: %s", out)
	}
	page = ""
	do(1, "", "sign-in")
	file := filepath.Join(dir, ".config", "upkeep", "session")
	if _, err := os.Stat(file); err == nil {
		t.Error("a sign-in that failed is kept")
	}
	if out := do(0, "7k2m-0qxr-v9td\n", "sign-in"); !strings.Contains(out, "On "+srv.URL+" choose Command line") || !strings.Contains(out, "Signed in as kabs, operator, until ") || strings.Contains(out, "mine") {
		t.Errorf("sign-in says %q", out)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the sign-in's file: %v, %v", fi, err)
	}
	os.WriteFile(filepath.Join(dir, ".config", "upkeep", "token"), []byte("a-token\n"), 0o600)
	os.WriteFile(filepath.Join(dir, ".config", "upkeep", "server"), []byte(srv.URL+"/\n"), 0o600)
	if out := do(0, "", "agents"); !strings.Contains(out, "mine") {
		t.Errorf("signed in: %s", out)
	}
	if out := do(0, "7k2m-0qxr-v9td\n", "sign-in"); !strings.Contains(out, "and not the API token in "+filepath.Join(dir, ".config", "upkeep", "token")) {
		t.Errorf("sign-in with an API token there: %s", out)
	}
	t.Setenv("UPKEEP_TOKEN_FILE", "/x")
	if out := do(0, "7k2m-0qxr-v9td\n", "sign-in"); !strings.Contains(out, "But UPKEEP_TOKEN_FILE is set here") {
		t.Errorf("sign-in with UPKEEP_TOKEN_FILE: %s", out)
	}
	unset(t, "UPKEEP_TOKEN_FILE")
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, ".config", "upkeep", "token"))
	if out := do(0, "", "agents"); !strings.Contains(out, "a-token") {
		t.Errorf("with UPKEEP_TOKEN_FILE: %s", out)
	}
	unset(t, "UPKEEP_TOKEN_FILE")
	// It is never sent to another server.
	t.Setenv("UPKEEP_SERVER", "https://127.0.0.1:1")
	if out := do(2, "", "agents"); !strings.Contains(out, "you are signed in to "+srv.URL+", and this is for https://127.0.0.1:1: sign in there") {
		t.Errorf("for another server: %s", out)
	}
	t.Setenv("UPKEEP_SERVER", srv.URL)
	good = false
	if out := do(1, "", "agents"); !strings.Contains(out, "you aren't signed in any more: run upkeepctl sign-in again") {
		t.Errorf("after it ended: %s", out)
	}
	good = true
	t.Setenv("UPKEEP_SERVER", "https://127.0.0.1:1") // it is told to the server that it is from
	if out := do(0, "", "sign-out"); out != "Signed out.\n" || good {
		t.Errorf("sign-out says %q", out)
	}
	t.Setenv("UPKEEP_SERVER", srv.URL)
	if out := do(0, "", "agents"); !strings.Contains(out, "a-token") {
		t.Errorf("signed out: %s", out)
	}
	os.WriteFile(file, []byte("half"), 0o600)
	if out := do(2, "", "agents"); !strings.Contains(out, file+" isn't what upkeepctl sign-in wrote") {
		t.Errorf("a broken file: %s", out)
	}
	os.Remove(file)
	do(0, "", "sign-out")
}

// A token and a code are for the one server: upkeepctl follows no redirect, and says where it would have gone.
func TestNoRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		t.Errorf("another server got %s %s, %q, %q", r.Method, r.URL.Path, r.Header.Get("Authorization"), b)
	}))
	defer other.Close()
	status, to := 0, other.URL
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sign-in" {
			http.Redirect(w, r, to+"/x?secret=1", status)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	os.WriteFile(filepath.Join(dir, "token"), []byte("a-token\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	for _, status = range []int{301, 302, 303, 307, 308} {
		for _, args := range [][]string{{"agents"}, {"sign-in"}} {
			var out bytes.Buffer
			if code := runWith(args, strings.NewReader("7k2m-0qxr-v9td\n"), &out, &out); code == 0 || !strings.Contains(out.String(), srv.URL+` sends upkeepctl on to "`+other.URL+`/x", and it doesn't go there`) || !strings.Contains(out.String(), "Set UPKEEP_SERVER") {
				t.Errorf("%d, %v: exit %d: %s", status, args, code, &out)
			}
		}
	}
	to = "" // on the same server
	var out bytes.Buffer
	if code := runWith([]string{"agents"}, nil, &out, &out); code == 0 || !strings.Contains(out.String(), `"`+srv.URL+`/x"`) || !strings.Contains(out.String(), "Is a name in the command empty") {
		t.Errorf("to another path: exit %d: %s", code, &out)
	}
}
