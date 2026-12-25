package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/setup"
)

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
	if err != nil || m.ServerUser != 4711 || m.Files.KeyOwner != nil || m.Program != "upkeep-server" || m.Kind != "server" || m.Config != "/etc/upkeep/server.yaml" ||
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
	if code, out, errs := do("add", "agent", "a.example.com", "none"); code != 0 || !strings.HasPrefix(out, "a.example.com is here without a key") {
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

	// check-config says what is wrong with them, and that the server's user can't read them, and the config is good all the same.
	uid := uint32(os.Geteuid())
	serverAccount = func() (account, bool) { return account{uid: uid + 1}, true }
	os.Chmod(m.List, 0o640)
	_, _, errs := do("check-config", installed)
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\ncolour: red\n"), 0o644) // also with a config that is wrong
	if code, _, all := do("check-config", installed); code != 1 || strings.Count(all, m.List) != strings.Count(errs, m.List) {
		t.Errorf("check-config of a config that can't be used: %d, %s", code, all)
	}
	os.WriteFile(installed, []byte("version: 1\nname: upkeep.example.com\n"), 0o644)
	for _, want := range []string{"warning: " + m.List + " has no key (none) for a.example.com: who has none can't connect\n", "warning: " + m.List + ": user upkeep-server can't read " + m.List,
		"warning: " + m.ServerKey + ": user upkeep-server can't read " + m.ServerKey} {
		if !strings.Contains(errs, want) {
			t.Errorf("check-config says\n%swant %s", errs, want)
		}
	}
	serverAccount = func() (account, bool) { return account{uid: uid}, true }
	if code, out, errs := do("check-config", installed); code != 0 || strings.Contains(errs, "can't read") {
		t.Errorf("check-config: %d, %s%s", code, out, errs)
	}
}
