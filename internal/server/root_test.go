package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// roots is a server's socket for root, for whom the user of the test stands in.
type roots struct {
	*world
	path string
	c    *http.Client
	stop func()
}

func (w *world) roots() *roots {
	w.t.Helper()
	return w.rootsFor(uint32(os.Getuid()))
}

// rootsFor is a socket on which that user ID is root's.
func (w *world) rootsFor(uid uint32) *roots {
	w.t.Helper()
	r := &roots{world: w, path: filepath.Join(w.t.TempDir(), "server.sock")}
	w.srv.root = uid
	l, err := ListenRoot(r.path)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.srv.ServeRoot(ctx, l) }()
	r.stop = func() {
		cancel()
		if err := <-done; err != nil {
			w.t.Error(err)
		}
		done <- nil
	}
	w.t.Cleanup(r.stop)
	r.c = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.path)
	}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return r
}

func (r *roots) ask(method, path, login, body string) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequest(method, "http://upkeep-server"+path, strings.NewReader(body))
	req.Header.Set(LoginHeader, login)
	resp, err := r.c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// Root on the server's machine may do everything that the API has, also without people in the config, and the record says who it was.
func TestRootsSocket(t *testing.T) {
	const a = "a.example.com"
	w := newWorld(t, a)
	w.store = openStore(t)
	w.start()
	r := w.roots()
	if fi, err := os.Stat(r.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	for _, login := range []string{"ann\u202e", strings.Repeat("x", 200)} {
		if status, body := r.ask("GET", "/api/v1/me", login, ""); status != 400 || !strings.Contains(body, "say who logged in and is root, for the record, in the header Upkeep-Login") {
			t.Errorf("%q: %d %s", login, status, body)
		}
	}
	if resp, err := r.c.Get("http://upkeep-server/api/v1/me"); err != nil || resp.StatusCode != 400 {
		t.Errorf("without the header: %v, %v", resp, err)
	}
	for login, want := range map[string]string{"": "root on the server's machine", "ann": "ann as root on the server's machine", "uid 1000": "uid 1000 as root on the server's machine"} {
		_, body := r.ask("GET", "/api/v1/me", login, "")
		var me MeAnswer
		if err := json.Unmarshal([]byte(body), &me); err != nil || me != (MeAnswer{Name: want, Role: "admin", Via: "root", Changes: true}) {
			t.Errorf("%q: %s, %v", login, body, err)
		}
	}
	if _, err := w.srv.store.Add(a, "patch-1", 1, []*upkeepv1.RunMsg{startedBy(w.clock().UnixMilli(), "root")}, ""); err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("{agent}", a, "{job}", "patch", "{run}", "patch-1", "{name}", "nightly", "{n}", "1")
	for e := range endpoints {
		method, path, _ := strings.Cut(fill.Replace(e), " ")
		status, body := r.ask(method, path, "ann", "not JSON")
		switch signsIn := strings.HasPrefix(path, "/api/v1/sign-"); {
		case signsIn && (status != 404 || strings.HasPrefix(body, "{")): // the API itself says 404 without a provider
			t.Errorf("%s: %d %s, and nobody signs in there", e, status, body)
		case !signsIn && (status == 401 || status == 403 || status >= 500 || status == 404 && !strings.HasPrefix(body, "{")):
			t.Errorf("%s: %d %s", e, status, body)
		}
	}
	for _, path := range []string{"/", "/agents", "/sign-in", "/page.js"} {
		if status, _ := r.ask("GET", path, "ann", ""); status != 404 {
			t.Errorf("%s: %d, and the page is not there", path, status)
		}
	}
	if status, body := r.ask("POST", "/api/v1/agents/"+a+"/quarantine", "ann", `{"reason": ""}`); status != 400 || !strings.Contains(body, "every action needs a reason") {
		t.Errorf("without a reason: %d %s", status, body)
	}
	if status, body := r.ask("POST", "/api/v1/agents/"+a+"/quarantine", "ann", `{"reason": "its key is out"}`); status != 200 {
		t.Errorf("a quarantine: %d %s", status, body)
	}
	w.expectLog(`msg="ann as root on the server's machine asks for POST /api/v1/agents/a.example.com/quarantine" root="ann as root on the server's machine" from="root's socket"`)
	if _, body := r.ask("GET", "/api/v1/activity", "", ""); !strings.Contains(body, `"by":"ann as root on the server's machine","reason":"its key is out"`) {
		t.Errorf("Activity has %s", body)
	}
	if at := (caller{root: true}).at(); at != rootsSocket {
		t.Errorf("the log calls root's socket %q", at)
	}
	r.stop()
	if _, err := os.Lstat(r.path); err == nil {
		t.Error("the socket is still there after the server has stopped")
	}
}

// Without the directory that the package's unit makes, the log says what to do.
func TestRootsSocketWithoutItsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upkeep-server-root", "server.sock")
	if _, err := ListenRoot(path); err == nil || !strings.HasPrefix(err.Error(), "there is no directory "+filepath.Dir(path)+", which the Upkeep server's unit makes with RuntimeDirectory=upkeep-server upkeep-server-root.") {
		t.Error(err)
	}
	unit, err := os.ReadFile("../../dist/systemd/upkeep-server.service")
	if err != nil || !strings.Contains(string(unit), "\nRuntimeDirectory=upkeep-server upkeep-server-root\n") {
		t.Errorf("the unit has another directory: %v", err)
	}
}

// Whoever is not root is heard by nobody there, whatever they send.
func TestRootsSocketIsForRoot(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	r := w.rootsFor(uint32(os.Getuid()) + 1)
	conn, err := net.Dial("unix", r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "GET /api/v1/me HTTP/1.1\r\nHost: upkeep-server\r\nUpkeep-Login: ann\r\n\r\n")
	if b, err := io.ReadAll(conn); len(b) > 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("somebody who is not root was told %q, and then %v", b, err)
	}
	w.expectLog(`msg="root's socket refused a connection: only root may ask there" uid=`)
}

// Whoever the kernel does not name is not root.
func TestNobodyIsNotRoot(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	l, err := ListenRoot(filepath.Join(t.TempDir(), "server.sock"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	l.SetDeadline(time.Now().Add(100 * time.Millisecond))
	unknown := func(*net.UnixConn) (*syscall.Ucred, error) {
		return &syscall.Ucred{Uid: w.srv.root}, errors.New("no such option")
	}
	if c, err := (rootOnly{l, w.srv, unknown}).Accept(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("let in: %v, %v", c, err)
	}
	w.expectLog(`msg="root's socket refused a connection: cannot tell whose it is" error="no such option"`)
}

// The header that root's upkeepctl sends counts nowhere else.
func TestLoginOnThePeoplePort(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	head := map[string]string{LoginHeader: "ann"}
	if status, body := pp.ask("GET", "/api/v1/me", "", head); status != 401 {
		t.Errorf("without a token: %d %s", status, body)
	}
	head["Authorization"] = "Bearer viewer-token-of-at-least-32-characters"
	if _, body := pp.ask("GET", "/api/v1/me", "", head); !strings.Contains(body, `"name":"graphs","role":"viewer","via":"token"`) {
		t.Errorf("with a token: %s", body)
	}
}
