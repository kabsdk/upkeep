package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/local"
	"github.com/kabsdk/upkeep/internal/server"
)

// onServer is a machine with a server whose socket is at the path that it gives. The user of the test stands in for root and for the
// server's user.
func onServer(t *testing.T) *[]*http.Request {
	t.Helper()
	oldSocket, oldRoot, oldUser, oldInstalled, oldTerminal, oldStarting := socket, isRoot, serversUser, isInstalled, isTerminal, starting
	t.Cleanup(func() {
		socket, isRoot, serversUser, isInstalled, isTerminal, starting = oldSocket, oldRoot, oldUser, oldInstalled, oldTerminal, oldStarting
	})
	starting = 0
	isInstalled = func() bool { return false }
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	unset(t, "UPKEEP_TOKEN_FILE")
	unset(t, "UPKEEP_SERVER")
	socket, isRoot = filepath.Join(dir, "server.sock"), func() bool { return true }
	serversUser = func() (string, error) { return strconv.Itoa(os.Getuid()), nil }
	l, err := local.Listen(socket, 0o600, -1)
	if err != nil {
		t.Fatal(err)
	}
	var got []*http.Request
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		io.WriteString(w, `{"agents":[{"name":"app01.infra.example.com","status":"online"}]}`)
	})}}
	srv.Start()
	t.Cleanup(srv.Close)
	return &got
}

func unset(t *testing.T, name string) {
	t.Setenv(name, "") // so that it is put back
	os.Unsetenv(name)
}

// upkeepServer is one with a key of its own, and line what ~/.config/upkeep/server has of it.
type upkeepServer struct {
	*httptest.Server
	key  *keys.Key
	line string
}

func known(t *testing.T, h http.Handler) *upkeepServer {
	t.Helper()
	key, err := keys.New(keys.Server, "upkeep01.infra.example.com")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := key.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	return &upkeepServer{srv, key, srv.URL + " " + key.Hash().String()}
}

func try(t *testing.T, want int, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runWith(args, strings.NewReader("7k2m-0qxr-v9td\n"), &stdout, &stderr); code != want {
		t.Errorf("%v: exit %d, want %d", args, code, want)
	}
	return stdout.String() + stderr.String()
}

// Root on the server's machine, who names no server, asks that one, and sends no token.
func TestRootAsksTheServerHere(t *testing.T) {
	got := onServer(t)
	keep := filepath.Join(os.Getenv("HOME"), ".config", "upkeep")
	os.MkdirAll(keep, 0o700)
	os.WriteFile(filepath.Join(keep, "token"), []byte("a-token\n"), 0o600)
	if out := try(t, 0, "agents"); !strings.HasPrefix(out, "app01.infra.example.com ") {
		t.Errorf("agents: %s", out)
	}
	login, _ := local.Login("self")
	if r := (*got)[0]; r.Header.Get("Authorization") != "" || r.Header.Get(server.LoginHeader) != login || r.URL.Path != "/api/v1/agents" {
		t.Errorf("asked for %s with %v", r.URL, r.Header)
	}
	if out := try(t, 2, "sign-in"); !strings.Contains(out, "root needs no sign-in for the Upkeep server on this machine: sudo upkeepctl agents") {
		t.Errorf("sign-in: %s", out)
	}
	n := len(*got)
	serversUser = func() (string, error) { return "4000000000", nil }
	if out := try(t, 1, "agents"); !strings.Contains(out, "answers, and not upkeep-server, the Upkeep server's: nothing was sent") {
		t.Errorf("another user's socket: %s", out)
	}
	serversUser = func() (string, error) { return "", errors.New("no such user") }
	if out := try(t, 1, "agents"); !strings.Contains(out, "cannot tell whether the Upkeep server answers at "+socket+": no such user") {
		t.Errorf("without the server's user: %s", out)
	}
	if len(*got) != n {
		t.Error("something was sent to another program")
	}
}

// What says who asks, or whom, is never passed over for root's way in.
func TestRootIsntTheTokensStandIn(t *testing.T) {
	got := onServer(t)
	for file, want := range map[string]string{"/none": "UPKEEP_TOKEN_FILE names a token, and nothing says for which server", "": "UPKEEP_TOKEN_FILE is set, and empty"} {
		t.Setenv("UPKEEP_TOKEN_FILE", file)
		if out := try(t, 2, "agent", "pause", "app01.infra.example.com", "--reason", "a new disk"); !strings.Contains(out, want) {
			t.Errorf("a token in %q: %s", file, out)
		}
	}
	unset(t, "UPKEEP_TOKEN_FILE")
	// A service of systemd's has no HOME, and the account's address file counts there too.
	dir, old := t.TempDir(), account
	t.Cleanup(func() { account = old })
	os.MkdirAll(filepath.Join(dir, ".config", "upkeep"), 0o700)
	os.WriteFile(filepath.Join(dir, ".config", "upkeep", "server"), []byte("https://127.0.0.1:1\n"), 0o600)
	for _, set := range []bool{true, false} {
		if t.Setenv("HOME", ""); !set {
			os.Unsetenv("HOME")
		}
		account = func() (*user.User, error) { return &user.User{HomeDir: dir}, nil }
		if out := try(t, 2, "agents"); !strings.Contains(out, filepath.Join(dir, ".config", "upkeep", "token")) {
			t.Errorf("without HOME: %s", out)
		}
		account = func() (*user.User, error) { return nil, errors.New("no such user") }
		if out := try(t, 2, "agents"); !strings.Contains(out, "HOME is not set, and this account has no directory in /etc/passwd: say in HOME where") {
			t.Errorf("without HOME and without an account: %s", out)
		}
	}
	t.Setenv("UPKEEP_SERVER", "https://127.0.0.1:1")
	if out := try(t, 2, "agents"); !strings.Contains(out, "no directory in /etc/passwd: name the file with the API token in UPKEEP_TOKEN_FILE") {
		t.Errorf("with an address alone: %s", out)
	}
	unset(t, "UPKEEP_SERVER")
	if len(*got) > 0 {
		t.Error("the socket was asked")
	}
	// Whoever signed in to a server, and names none now, is told whom they ask.
	t.Setenv("HOME", dir)
	os.Remove(filepath.Join(dir, ".config", "upkeep", "server"))
	if err := keep(home("session"), session{Server: "https://upkeep01.infra.example.com:9443", Token: "x"}); err != nil {
		t.Fatal(err)
	}
	const says = "upkeepctl: this asks the Upkeep server on this machine, as root. Your sign-in to https://upkeep01.infra.example.com:9443 is not used\n"
	if out := try(t, 0, "agents"); strings.Contains(out, says) {
		t.Errorf("in a script: %s", out)
	}
	isTerminal = func(io.Writer) bool { return true }
	if out := try(t, 0, "agents"); !strings.Contains(out, says) {
		t.Errorf("signed in: %s", out)
	}
}

// sudo knows the name of somebody who is not in /etc/passwd. What it says counts only for the user who logged in.
func TestSudosName(t *testing.T) {
	for _, c := range []struct{ login, id, name, want string }{
		{"uid 4711", "4711", "ann@example.com", "ann@example.com"},
		{"uid 4711", "4712", "mallory", "uid 4711"},
		{"uid 4711", "4711", "ann\nas root", "uid 4711"},
		{"uid 4711", "4711", "", "uid 4711"},
		{"ann", "4711", "mallory", "ann"},
		{"", "", "mallory", ""},
	} {
		t.Setenv("SUDO_UID", c.id)
		t.Setenv("SUDO_USER", c.name)
		if got := bySudo(c.login); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

// Whoever has the server's process cannot use up this machine's memory.
func TestAnswerTooLong(t *testing.T) {
	r := &atMost{io.NopCloser(strings.NewReader("12345")), 5}
	if b, err := io.ReadAll(r); string(b) != "12345" || err != nil {
		t.Errorf("as long as it may be: %q, %v", b, err)
	}
	if b, err := io.ReadAll(&atMost{io.NopCloser(strings.NewReader("123456")), 5}); err == nil || len(b) > 5 || !strings.Contains(err.Error(), "is longer than 64 MB") {
		t.Errorf("too long: %q, %v", b, err)
	}
	onServer(t)
	os.Remove(socket)
	l, err := local.Listen(socket, 0o600, -1)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"agents":[{"name":"`)
		w.Write(bytes.Repeat([]byte("a"), maxAnswer))
	})}}
	srv.Start()
	defer srv.Close()
	for _, args := range [][]string{{"agents"}, {"config", "app01.infra.example.com", "patch-1"}} {
		if out := try(t, 1, args...); !strings.Contains(out, "is longer than 64 MB") {
			t.Errorf("%v: %.200s", args, out)
		}
	}
}

// Three bytes of an answer can stand for hundreds here.
func TestAnswerOfManyValues(t *testing.T) {
	list := func(entry string, n int) string { return `{"agents":[` + strings.Repeat(entry+",", n-1) + entry + `]}` }
	for name, c := range map[string]struct {
		answer string
		much   bool
	}{
		"a long list":                           {list(`{}`, maxEntries), false},
		"a longer one":                          {list(`{}`, maxEntries+1), true},
		"one deeper down":                       {`{"agents":[{"name":"x"},{"jobs":` + strings.Repeat("[", 5) + strings.Repeat(`"",`, maxEntries) + `""`, true},
		"many short ones":                       {list(`{"jobs":[]}`, maxTokens/5), true},
		"an object of many":                     {`{"agents":[],"x":{` + strings.Repeat(`"a":0,`, maxEntries) + `"b":0}}`, false},
		"an object of far more":                 {`{"x":{` + strings.Repeat(`"a":0,`, maxTokens/2), true},
		"brackets without an end":               {strings.Repeat("[", maxTokens+1), true},
		"after a number that no float64 can be": {`{"x":1e999,` + list(`{}`, maxEntries+1)[1:], true},
	} {
		err := count([]byte(c.answer))
		deep := name == "brackets without an end" && err != nil && strings.Contains(err.Error(), "max depth") // Go's own limit comes first
		if (err != nil) != c.much || c.much && !deep && !strings.Contains(err.Error(), "more in it than an Upkeep server says") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, answer := range map[string]string{"no JSON": `{"agents":[}]}`, "half of it": `{"agents":[{}`, "no text": "{\"agents\":[{\"name\":\"\xff\"}]}"} {
		if err := decode(strings.NewReader(answer), &server.AgentsAnswer{}); err == nil {
			t.Errorf("%s is read", name)
		}
	}
	if count([]byte(`{"agents":[}]}`)) == nil {
		t.Error("what cannot be counted to its end is read")
	}
	var n struct{ N int64 }
	if err := decode(strings.NewReader(`{"n":9007199254740993}`), &n); err != nil || n.N != 9007199254740993 {
		t.Errorf("%v, %d", err, n.N)
	}
	// A character that HTML has another use for takes no more memory than any other.
	took := func(char string) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := decode(strings.NewReader(`{"agents":[{"name":"`+strings.Repeat(char, 4<<20)+`"}]}`), &server.AgentsAnswer{}); err != nil {
			t.Error(err)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	if x, lt := took("x"), took("<"); lt > x+x/4 {
		t.Errorf("4 MB of x take %d MB, and of < %d MB", x>>20, lt>>20)
	}
	// What it reads is as it was, but for the lines.
	var a server.AgentsAnswer
	if err := decode(strings.NewReader(`{"agents":[{"name":"<a> & \"b\" \u001b[2J é"}]}`), &a); err != nil || len(a.Agents) != 1 || strings.ContainsRune(a.Agents[0].Name, 0x1b) || !strings.HasPrefix(a.Agents[0].Name, `<a> & "b" `) || !strings.HasSuffix(a.Agents[0].Name, "é") {
		t.Errorf("%v, %+v", err, a)
	}
	if err := decode(strings.NewReader(list(`{}`, maxEntries+1)), &server.AgentsAnswer{}); err == nil || !strings.Contains(err.Error(), "more in it than an Upkeep server says") {
		t.Error(err)
	}
}

// A run's output may be longer than any answer that is read whole, and a connection may break in the middle of a line.
func TestFollowIsNotCut(t *testing.T) {
	onServer(t)
	os.Remove(socket)
	l, err := local.Listen(socket, 0o600, -1)
	if err != nil {
		t.Fatal(err)
	}
	const all = 90
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.FormValue("from"))
		for first := n == 1; n <= all; n++ {
			if first && n == 5 {
				io.WriteString(w, `{"n":5,"at":0,"comm`)
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			fmt.Fprintf(w, `{"n":%d,"at":0,"command":1,"text":"line %d %s"}`+"\n", n, n, strings.Repeat("x", 800<<10))
		}
		io.WriteString(w, `{"n":91,"at":0,"text":"patch-4 succeeded","result":"succeeded"}`+"\n")
	})}
	go srv.Serve(l)
	defer srv.Close()
	out := try(t, 0, "watch", "app01.infra.example.com", "patch-4")
	if n := strings.Count(out, " line "); n != all || !strings.Contains(out, " line 5 ") || len(out) <= maxAnswer {
		t.Errorf("%d of %d lines, %d bytes: %.200s", n, all, len(out), out)
	}
}

// The server cannot see who logged in, so upkeepctl tells it.
func TestRootSaysWhoLoggedIn(t *testing.T) {
	got := onServer(t)
	c, err := newRootClient()
	if err != nil {
		t.Fatal(err)
	}
	c.login = "ann"
	if err := c.get("/api/v1/agents", &server.AgentsAnswer{}); err != nil {
		t.Fatal(err)
	}
	if login := (*got)[0].Header.Get(server.LoginHeader); login != "ann" {
		t.Errorf("the server is told %q", login)
	}
}

// Whoever has just restarted the server and asks it gets their answer: the socket is not there yet, or is the old one and nobody listens.
func TestServerIsJustStarting(t *testing.T) {
	for _, old := range []bool{false, true} {
		onServer(t)
		isInstalled = func() bool { return true }
		starting = 10 * time.Second
		os.Remove(socket)
		if old {
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			l.SetUnlinkOnClose(false)
			l.Close()
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"agents":[{"name":"app01.infra.example.com"}]}`)
		})}
		defer srv.Close()
		up := time.AfterFunc(200*time.Millisecond, func() {
			if l, err := local.Listen(socket, 0o600, -1); err == nil {
				srv.Serve(l)
			}
		})
		defer up.Stop()
		if out := try(t, 0, "agents"); !strings.HasPrefix(out, "app01.infra.example.com ") {
			t.Errorf("an old socket there: %v: %s", old, out)
		}
	}
	isInstalled = func() bool { return false }
	os.Remove(socket)
	start := time.Now()
	if out := try(t, 2, "agents"); !strings.Contains(out, "there is no Upkeep server on this machine") || time.Since(start) > 5*time.Second {
		t.Errorf("without a server, after %v: %s", time.Since(start), out)
	}
}

func TestIsTerminal(t *testing.T) {
	for path, want := range map[string]bool{"/dev/ptmx": true, "/dev/null": false, "/proc/self/status": false} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if isTerminal(f) != want {
			t.Errorf("%s: %v", path, !want)
		}
	}
	if isTerminal(new(strings.Builder)) {
		t.Error("what is not a file is a terminal")
	}
}

// A server that ends in the middle may have done it.
func TestServerEndsMeanwhile(t *testing.T) {
	onServer(t)
	os.Remove(socket)
	l, err := local.Listen(socket, 0o600, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Read(make([]byte, 1))
			conn.Close()
		}
	}()
	if out := try(t, 1, "agent", "pause", "app01.infra.example.com", "--reason", "a new disk"); !strings.Contains(out, "ended before it answered. It may have done what you asked: look before you ask again") {
		t.Errorf("a pause: %s", out)
	}
}

// An address that is given counts before the socket, and whoever types it is told.
func TestAddressBeforeSocket(t *testing.T) {
	got := onServer(t)
	keep := filepath.Join(os.Getenv("HOME"), ".config", "upkeep")
	os.MkdirAll(keep, 0o700)
	os.WriteFile(filepath.Join(keep, "token"), []byte("a-token\n"), 0o600)
	os.WriteFile(filepath.Join(keep, "server"), []byte("https://127.0.0.1:1/\n"), 0o600)
	if out := try(t, 1, "agents"); strings.Contains(out, "this asks") {
		t.Errorf("in a script: %s", out)
	}
	isTerminal = func(io.Writer) bool { return true }
	if out := try(t, 1, "agents"); !strings.HasPrefix(out, "upkeepctl: this asks https://127.0.0.1:1, as "+keep+"/server says. Without that address, root asks the Upkeep server on this machine, and needs no token\n") {
		t.Errorf("the file: %s", out)
	}
	t.Setenv("UPKEEP_SERVER", "https://127.0.0.1:1")
	if out := try(t, 1, "agents"); !strings.HasPrefix(out, "upkeepctl: this asks https://127.0.0.1:1, as UPKEEP_SERVER says. Without that address, root asks the Upkeep server on this machine, and needs no token\n") {
		t.Errorf("the environment: %s", out)
	}
	isRoot = func() bool { return false }
	if out := try(t, 1, "agents"); strings.Contains(out, "this asks") {
		t.Errorf("not root: %s", out)
	}
	if len(*got) > 0 {
		t.Error("the socket was asked")
	}
}

// Without an address, everybody else is told what to do, and nothing is asked.
func TestWithoutAnAddress(t *testing.T) {
	got := onServer(t)
	isRoot = func() bool { return false }
	const name = "upkeepctl: which server? Name it in UPKEEP_SERVER, or in ~/.config/upkeep/server, such as https://upkeep01.infra.example.com:9443, and behind it, " +
		"after a space, the hash that sudo upkeep-server key prints there, unless the web interface has a certificate that the system's CAs answer for"
	for _, cmd := range []string{"agents", "sign-in"} {
		if out := try(t, 2, cmd); out != name+". Root needs neither for the one on this machine: sudo upkeepctl\n" {
			t.Errorf("%s, not root: %s", cmd, out)
		}
	}
	t.Setenv("UPKEEP_SERVER", " ")
	if out := try(t, 2, "agents"); out != "upkeepctl: UPKEEP_SERVER is set, and empty: give it the Upkeep server's address, or unset it\n" {
		t.Errorf("an empty variable: %s", out)
	}
	unset(t, "UPKEEP_SERVER")
	here := socket
	socket += ".none"
	if out := try(t, 2, "agents"); out != name+"\n" {
		t.Errorf("not root, without a server: %s", out)
	}
	isRoot = func() bool { return true }
	if out := try(t, 2, "agents"); !strings.Contains(out, "there is no Upkeep server on this machine. For another one, name it in UPKEEP_SERVER") {
		t.Errorf("without a server: %s", out)
	}
	isInstalled = func() bool { return true }
	if out := try(t, 1, "agents"); !strings.Contains(out, "has no socket for root, "+socket+". The end of its log says why: sudo journalctl -eu upkeep-server. If it is up there, "+
		"without a word of sudo upkeepctl, it is older than this upkeepctl: upgrade it, or restart it if that is done.") {
		t.Errorf("without a socket: %s", out)
	}
	os.WriteFile(socket, nil, 0o600)
	if out := try(t, 1, "agents"); !strings.Contains(out, socket+" is not the Upkeep server's socket, and is in its place: look what it is, remove it") {
		t.Errorf("a file in its place: %s", out)
	}
	if len(*got) > 0 {
		t.Error("the socket was asked")
	}
	// A socket that a server left behind when it was killed.
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: here + ".old", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	old.Close()
	socket = here + ".old"
	if out := try(t, 1, "agents"); out != "upkeepctl: the Upkeep server on this machine does not run, or is just starting. See sudo systemctl status upkeep-server\n" {
		t.Errorf("a server that has stopped: %s", out)
	}
}

// The usual API token is for the usual server, and is not sent to another one that UPKEEP_SERVER names.
func TestTokenIsForItsServer(t *testing.T) {
	var sent []string
	srv := known(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		io.WriteString(w, `{"agents":[]}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	unset(t, "UPKEEP_TOKEN_FILE")
	keep := filepath.Join(dir, ".config", "upkeep")
	os.MkdirAll(keep, 0o700)
	os.WriteFile(filepath.Join(keep, "token"), []byte("production\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.line)
	other, _ := keys.New(keys.Server, srv.key.Name)
	for _, usual := range []string{"", "https://upkeep01.infra.example.com:9443", srv.URL, srv.URL + " " + other.Hash().String()} {
		if usual != "" {
			os.WriteFile(filepath.Join(keep, "server"), []byte(usual+"\n"), 0o600)
		}
		want := "is sent only to the Upkeep server that " + keep + "/server names, and there is no address in that. If the token is for " + srv.line + ", write that there"
		if usual != "" {
			want = "is for " + usual + ", which " + keep + "/server names, and UPKEEP_SERVER names " + srv.line
		}
		if out := try(t, 2, "agents"); !strings.Contains(out, want) || len(sent) > 0 {
			t.Errorf("with %q: %s, and sent %q", usual, out, sent)
		}
	}
	tok := filepath.Join(dir, "test-token")
	os.WriteFile(tok, []byte("test\n"), 0o600)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	try(t, 0, "agents")
	unset(t, "UPKEEP_TOKEN_FILE")
	os.WriteFile(filepath.Join(keep, "server"), []byte(srv.line+"\n"), 0o600)
	try(t, 0, "agents")
	unset(t, "UPKEEP_SERVER")
	try(t, 0, "agents")
	if want := "Bearer test,Bearer production,Bearer production"; strings.Join(sent, ",") != want {
		t.Errorf("sent %q, want %s", sent, want)
	}
}

// Whoever gives upkeepctl what upkeep-agent takes is told so, with the command to use.
func TestForUpkeep(t *testing.T) {
	for args, want := range map[string]string{
		"status":       "upkeepctl status: upkeepctl agents has the status of each machine. On the machine itself, root asks the agent: sudo upkeep-agent status\n",
		"status app01": "upkeepctl status: upkeepctl agents has the status of each machine. On the machine itself, root asks the agent: sudo upkeep-agent status\n",
		"resume app01": "upkeepctl resume: the Upkeep server cannot resume a job that blocked its agent. On the machine itself, root asks the agent: sudo upkeep-agent resume. " +
			"For a schedule that is paused: upkeepctl schedule resume NAME --reason TEXT. For one that is blocked, with --anyway too\n",
		"lease take":                                       "upkeepctl lease: the Upkeep server cannot do this. On the machine itself, root asks the agent: sudo upkeep-agent lease take\n",
		"run patch --ignore-reboot-limit":                  "upkeepctl run: the Upkeep server cannot go over a machine's reboot limit. On the machine itself, root asks the agent: sudo upkeep-agent run patch --ignore-reboot-limit\n",
		"run --ignore-reboot-limit app01 patch --reason x": "upkeepctl run: the Upkeep server cannot go over a machine's reboot limit. On the machine itself, root asks the agent: sudo upkeep-agent run patch --ignore-reboot-limit\n",
		"run patch":                                        "upkeepctl run: takes AGENT and JOB. On the machine itself, root asks the agent: sudo upkeep-agent run patch\n",
		"check-config /etc/upkeep/agent.yaml":              "upkeepctl check-config: each machine does this for itself. On an agent's machine: sudo upkeep-agent check-config. On the Upkeep server's: sudo upkeep-server check-config\n",
		"register --server upkeep01 none":                  "upkeepctl register: an agent registers. On the agent's machine: sudo upkeep-agent register --server NAME HASH. On the Upkeep server's, sudo upkeep-server key prints that command\n",
		"add --new agent app01 none":                       "upkeepctl add: each machine does this for itself. On an agent's machine: sudo upkeep-agent add. On the Upkeep server's: sudo upkeep-server add\n",
		"key --new":                                        "upkeepctl key: takes agent or server, then NAME and --out FILE, and makes a key for that machine, for whoever keeps the keys. The line of the key that a machine has: sudo upkeep-agent key there, or sudo upkeep-server key on the Upkeep server's\n",
		"key":                                              "upkeepctl key: takes agent or server, then NAME and --out FILE, and makes a key for that machine, for whoever keeps the keys. The line of the key that a machine has: sudo upkeep-agent key there, or sudo upkeep-server key on the Upkeep server's\n",
		"check-key agent.key none":                         "upkeepctl check-key: each machine does this for itself. On an agent's machine: sudo upkeep-agent check-key. On the Upkeep server's: sudo upkeep-server check-key\n",
		"abort":                                            "upkeepctl abort: takes AGENT and RUN. On the machine itself, root asks the agent: sudo upkeep-agent abort\n",
	} {
		if out := try(t, 2, strings.Fields(args)...); out != want {
			t.Errorf("upkeepctl %s: %q", args, out)
		}
	}
	for _, args := range []string{"run", "watch app01", "frobnicate", "run a b c"} {
		if out := try(t, 2, strings.Fields(args)...); strings.Contains(out, "sudo upkeep-agent ") || !strings.Contains(out, "Usage:") {
			t.Errorf("upkeepctl %s: %q", args, out)
		}
	}
}
