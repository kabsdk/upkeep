package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

// check-key says whether a file that is not in place yet would be this server's key, by the name in its config. It needs neither the
// server's user nor the server, and makes nothing.
func TestCheckKey(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Dir(dir), 0o755)
	mine(t, dir)
	account0, installed0 := serverAccount, installed
	defer func() { serverAccount, installed = account0, installed0 }()
	serverAccount = func() (account, bool) { return account{}, false }
	installed = filepath.Join(dir, "server.yaml")
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	made := func(kind keys.Kind, name string) (path, hash string) {
		k, err := keys.New(kind, name)
		if err != nil {
			t.Fatal(err)
		}
		data, err := k.File()
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(t.TempDir(), "new.key")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path, k.Hash().String()
	}
	do := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := run(args, strings.NewReader(""), &out, &errs)
		return code, out.String(), errs.String()
	}
	path, hash := made(keys.Server, "upkeep.example.com")
	if code, out, errs := do("check-key", path, hash); code != 0 || out != path+": ok, the key of the Upkeep server upkeep.example.com with that hash\n" || errs != "" {
		t.Errorf("check-key: %d, %s%s", code, out, errs)
	}
	agents, agentsHash := made(keys.Agent, "upkeep.example.com")
	if code, out, errs := do("check-key", agents, agentsHash); code != 1 || out != "" ||
		errs != "upkeep-server: "+agents+" is the key of the agent upkeep.example.com, which upkeep-agent check-key checks: this is upkeep-server\n" {
		t.Errorf("check-key of an agent's key: %d, %s%s", code, out, errs)
	}
	for _, args := range [][]string{{"check-key"}, {"check-key", path}, {"check-key", path, hash, "more"}, {"check-key", "--pem", hash}} {
		if code, out, errs := do(args...); code != 2 || out != "" || errs != "upkeep-server: check-key takes FILE and HASH, and HASH is the last word of the machine's line\n" {
			t.Errorf("%q: %d, %s%s", args, code, out, errs)
		}
	}
	if code, out, _ := do("check-key", "-h"); code != 0 || out != usage {
		t.Errorf("check-key -h: %d, %s", code, out)
	}
	if all, err := os.ReadDir(dir); err != nil || len(all) != 1 {
		t.Errorf("check-key made a file: %v, %v", all, err)
	}
}

// key and add work on the server's files, and the key is the user's that the server runs as.
func TestKeyAndAdd(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Dir(dir), 0o755) // the way to it is looked at too
	files := mine(t, dir)
	account0, machine0, installed0 := serverAccount, thisMachine, installed
	defer func() { serverAccount, thisMachine, installed = account0, machine0, installed0 }()
	do := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := run(args, strings.NewReader(""), &out, &errs)
		return code, out.String(), errs.String()
	}
	serverAccount = func() (account, bool) { return account{}, false }
	if code, _, errs := do("key"); code != 1 || !strings.Contains(errs, "there is no user upkeep-server, which the service runs as and whose the key is") {
		t.Errorf("without the user: %d, %s", code, errs)
	}
	serverAccount = func() (account, bool) { return account{uid: 4711}, true }
	m, err := thisMachine()
	if err != nil || m.ServerUser != 4711 || m.Files.KeyOwner == nil || m.Reread == nil || m.Program != "upkeep-server" || m.Kind != "server" || m.Config != "/etc/upkeep/server.yaml" ||
		m.AgentKey != "/etc/upkeep/agent.key" || m.ServerKey != "/etc/upkeep/server.key" || m.List != "/etc/upkeep/machines" || m.Other != "/etc/upkeep/agent.yaml" || setup.ServerConfig != "/etc/upkeep/server.yaml" || m.Lock != "/run/upkeep-machines.lock" || m.InUse() != nil {
		t.Errorf("this machine is %+v, %v", m, err)
	}
	installed = filepath.Join(dir, "server.yaml")
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	m.Files, m.Config, m.ServerUser = files, installed, uint32(os.Geteuid())
	m.AgentKey, m.ServerKey, m.List = filepath.Join(dir, "agent.key"), filepath.Join(dir, "server.key"), filepath.Join(dir, "machines")
	m.Lock, m.Runs = filepath.Join(dir, "lock"), func() (bool, error) { return false, nil }
	thisMachine = func() (setup.Machine, error) { return m, nil }
	if code, out, errs := do("key"); code != 0 || !strings.HasPrefix(out, "server upkeep.example.com sha256//") {
		t.Errorf("key: %d, %s%s", code, out, errs)
	}
	if code, out, errs := do("key", "--pem"); code != 0 || strings.Count(out, "BEGIN CERTIFICATE") != 2 {
		t.Errorf("key --pem: %d, %s%s", code, out, errs)
	}
	if code, out, errs := do("add", "agent", "a.example.com", "none"); code != 0 || !strings.HasPrefix(out, "agent a.example.com is here without a key") {
		t.Errorf("add: %d, %s%s", code, out, errs)
	}
	if code, out, _ := do("key", "-h"); code != 0 || out != usage {
		t.Errorf("key -h: %d, %s", code, out)
	}
	for _, args := range [][]string{{"key", "--new", "--pem"}, {"add", "--pem"}, {"key", "a"}} {
		if code, out, errs := do(args...); code != 2 || errs != usage || out != "" {
			t.Errorf("%q: %d, %s%s", args, code, out, errs)
		}
	}

	// check-config says what is wrong with them. A server whose user cannot read them would not start, or would let nobody in.
	uid := uint32(os.Geteuid())
	serverAccount = func() (account, bool) { return account{uid: uid + 1}, true }
	os.Chmod(m.List, 0o640)
	code, _, errs := do("check-config", installed)
	if code != 1 {
		t.Errorf("check-config: %d", code)
	}
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\ncolour: red\n"), 0o644) // also with a config that is wrong
	if code, _, all := do("check-config", installed); code != 1 || strings.Count(all, m.List) != strings.Count(errs, m.List) {
		t.Errorf("check-config of a config that cannot be used: %d, %s", code, all)
	}
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	for _, want := range []string{"warning: " + m.List + " has no key (none) for a.example.com: who has none cannot connect\n", "the Upkeep server could not start again, or would let nobody in:\n  user upkeep-server cannot read " + m.List + ", which has mode 0640",
		"\n  user upkeep-server cannot read " + m.ServerKey} {
		if !strings.Contains(errs, want) {
			t.Errorf("check-config says\n%swant %s", errs, want)
		}
	}
	serverAccount = func() (account, bool) { return account{uid: uid}, true }
	if code, out, errs := do("check-config", installed); code != 0 || strings.Contains(errs, "cannot read") {
		t.Errorf("check-config: %d, %s%s", code, out, errs)
	}
	os.Remove(m.ServerKey)
	if code, out, errs := do("check-config", installed); code != 1 || !strings.HasPrefix(out, installed+": ok\n") ||
		!strings.HasPrefix(errs, "the Upkeep server could not start again, or would let nobody in:\n  there is no "+m.ServerKey+", and agents may know ") {
		t.Errorf("check-config without the key: %d, %s%s", code, out, errs)
	}
	// The key has one line, whatever is wrong with it: here it is another user's, who alone can read it.
	os.WriteFile(m.ServerKey, []byte("x"), 0o600)
	os.Chmod(m.ServerKey, 0o600)
	os.Chmod(m.List, 0o644)
	m.ServerUser = uid + 1
	serverAccount = func() (account, bool) { return account{uid: uid + 1}, true }
	if code, _, errs := do("check-config", installed); code != 1 || strings.Count(errs, "\n  ") != 1 || !strings.Contains(errs, "\n  "+m.ServerKey+" cannot be used: ") {
		t.Errorf("check-config with a key of another user: %d, %s", code, errs)
	}
}

func TestReread(t *testing.T) {
	old := socket
	t.Cleanup(func() { socket = old })
	socket = filepath.Join(t.TempDir(), "server.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	asked, wants := 0, "POST "+server.ListPath
	code, body := 200, `{"agents":2}`
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if _, named := r.Header[server.LoginHeader]; r.Method+" "+r.URL.Path != wants || !named {
			t.Errorf("%s %s, %v", r.Method, r.URL, r.Header)
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	})}
	go s.Serve(l)
	defer s.Close()
	me := uint32(os.Geteuid())
	account0, dir0 := serverAccount, dataDir
	t.Cleanup(func() { serverAccount, dataDir = account0, dir0 })
	serverAccount, dataDir = func() (account, bool) { return account{uid: me}, true }, filepath.Join(t.TempDir(), "data")
	m, err := thisMachine()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Reread(); err != nil {
		t.Error(err)
	}
	for _, c := range []struct {
		code       int
		body, says string
	}{
		{409, `{"error":"/etc/upkeep/machines is gone\u001b[2J"}`, "/etc/upkeep/machines is gone?[2J"},
		{503, "busy", "503 Service Unavailable"},
	} {
		code, body = c.code, c.body
		if err := m.Reread(); err == nil || err.Error() != c.says {
			t.Errorf("%d: %v", c.code, err)
		}
	}
	asked = 0
	if err := askServer(me+1, "POST", server.ListPath, nil); err == nil || err.Error() != "at "+socket+" another program answers" || asked != 0 {
		t.Errorf("another user's: %v, asked %d times", err, asked)
	}

	wants, code, body = "GET "+server.KnowsPath, 200, `{"agents":["a.example.com","b\u001b[2J"],"now":true,"out":[{"agent":"a.example.com","key":"`+(keys.Hash{}).String()+`","at":5},{"agent":"c\u001b[2J","key":"`+(keys.Hash{}).String()+`","at":5,"of":"d\u001b[2J"}]}`
	if is, err := m.Knows(); err != nil || !is.Now || !slices.Equal(is.Agents, []string{"a.example.com", "b?[2J"}) || !slices.Equal(is.Out, []setup.PutOut{{Agent: "a.example.com", At: 5}, {Agent: "c?[2J", At: 5, Of: "d?[2J"}}) {
		t.Errorf("what it knows: %+v, %v", is, err)
	}
	// If it does not say, its database does: also while systemd has it as running, as it begins again and again without its key.
	os.Mkdir(dataDir, 0o700)
	st, err := server.OpenStore(filepath.Join(dataDir, server.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveKeys(server.KeyNotes{Pairs: map[string][]server.Pair{"c.example.com": {{Since: 1}}}}); err != nil {
		t.Fatal(err)
	}
	database := func(what string) {
		if is, err := m.Knows(); err != nil || is.Now || !slices.Equal(is.Agents, []string{"c.example.com"}) {
			t.Errorf("%s: %+v, %v", what, is, err)
		}
	}
	code, body = 404, "404 page not found"
	database("an older server")
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	s.Close()
	if err := m.Reread(); err != errSilent {
		t.Errorf("a server that has stopped: %v", err)
	}
	database("a server that has stopped")
	os.Remove(socket)
	if err := m.Reread(); err != errSilent {
		t.Errorf("no socket: %v", err)
	}
	database("no socket")
	os.Remove(filepath.Join(dataDir, server.DBFile))
	os.Mkdir(filepath.Join(dataDir, server.DBFile), 0o700)
	if is, err := m.Knows(); err == nil || len(is.Agents) > 0 || !strings.Contains(err.Error(), "The Upkeep server cannot be asked either: it does not answer") {
		t.Errorf("when nobody can tell: %+v, %v", is, err)
	}
}

// While the server does not run, its database says who was in the last list that it could use.
func TestLastKnown(t *testing.T) {
	old := dataDir
	t.Cleanup(func() { dataDir = old })
	dataDir = filepath.Join(t.TempDir(), "data")
	names := func() ([]string, error) { is, err := lastKnown(); return is.Agents, err }
	if names, err := names(); len(names) != 0 || err != nil {
		t.Errorf("a server that never ran: %q, %v", names, err)
	}
	os.Mkdir(dataDir, 0o700)
	if names, err := names(); len(names) != 0 || err != nil {
		t.Errorf("without a database: %q, %v", names, err)
	}
	db := filepath.Join(dataDir, server.DBFile)
	st, err := server.OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKeys(server.KeyNotes{Pairs: map[string][]server.Pair{"b.example.com": {{Since: 1, Gone: 2}, {Key: [32]byte{1}, Since: 2}}, "a\x1b[2J": {{Since: 1}}, "c.example.com": {{Since: 1, Gone: 2}}}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"a\x1b[2J", "b.example.com"}
	if names, err := names(); err != nil || !slices.Equal(names, want) { // a server may be starting
		t.Errorf("while something has the database open: %q, %v", names, err)
	}
	// Keys that are out are for whoever looks at the file, and whether the quarantine goes on: then the server refuses that agent anyway.
	q := server.Held{Quarantined: &server.Action{At: 5, By: "x", Reason: "y"}}
	if err := errors.Join(st.SaveHeld("b.example.com", server.Held{Paused: &server.Pause{Action: *q.Quarantined}}, server.Pair{Key: [32]byte{2}, Since: 1, Gone: 2, Out: 5}),
		st.SaveHeld("c.example.com", q, server.Pair{Key: [32]byte{2}, Since: 1, Out: 5})); err != nil {
		t.Fatal(err)
	}
	st.Close()
	want = append(want, "c.example.com")
	if names, err := names(); err != nil || !slices.Equal(names, want) {
		t.Errorf("it gives %q, %v", names, err)
	}
	if is, _ := lastKnown(); is.Now || len(is.Out) != 2 || is.Out[0].Goes || !is.Out[1].Goes || is.Out[1].Agent != "c.example.com" || is.Out[0].Agent != "b.example.com" || is.Out[0].Key != [32]byte{2} || is.Out[0].At != 5 || *is.Out[0].Newer != (setup.Newer{Key: [32]byte{1}}) {
		t.Errorf("the keys that are out: %+v", is)
	}
	if files, _ := os.ReadDir(dataDir); len(files) != 1 {
		t.Errorf("it left %v", files)
	}
	os.WriteFile(db, []byte("no database at all, but long enough to be read as the header of one, which it has to have to be one........................"), 0o600)
	if names, err := names(); names != nil || err == nil {
		t.Errorf("a broken database: %q, %v", names, err)
	}
	os.Remove(db)
	os.Mkdir(db, 0o700)
	if names, err := names(); names != nil || err == nil {
		t.Errorf("something else in its place: %q, %v", names, err)
	}
	if _, err := io.WriteString(new(short), strings.Repeat("x", 16<<20+1)); err == nil {
		t.Error("it takes whatever that user says, however much")
	}
}

func TestGuideReadsTheListAgain(t *testing.T) {
	guidetest.Says(t, "machines", fmt.Sprintf("It reads the file every %.0f seconds", rereadWithin.Seconds()))
}
