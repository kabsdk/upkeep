package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/setup"
)

// key, add and register work on this machine's files.
func TestKeyAndAdd(t *testing.T) {
	dir, files := machine(t)
	os.Chmod(dir, 0o755)
	was := thisMachine
	defer func() { thisMachine = was }()
	real := thisMachine()
	if real.Program != "upkeep-agent" || real.Kind != "agent" || real.Config != "/etc/upkeep/agent.yaml" || real.AgentKey != "/etc/upkeep/agent.key" ||
		real.ServerKey != "/etc/upkeep/server.key" || real.List != "/etc/upkeep/machines" || real.Other != "/etc/upkeep/server.yaml" || real.Lock != "/run/upkeep-machines.lock" || real.Files.Owner != 0 || real.Files.Top != "/" {
		t.Errorf("this machine is %+v", real)
	}
	real.Files, real.Config = files, writeConfig(t, dir, config)
	real.AgentKey, real.ServerKey, real.List = filepath.Join(dir, "agent.key"), filepath.Join(dir, "server.key"), filepath.Join(dir, "machines")
	real.Lock, real.Runs = filepath.Join(dir, "lock"), func() (bool, error) { return false, nil }
	thisMachine = func() setup.Machine { return real }
	do := func(stdin string, args ...string) (code int, out, errs string) {
		var o, e bytes.Buffer
		code = run(args, strings.NewReader(stdin), &o, &e)
		return code, o.String(), e.String()
	}
	line := ""
	for range 2 {
		code, out, errs := do("", "key")
		if code != 0 || !strings.HasPrefix(out, "agent web01.infra.example.com sha256//") || line != "" && out != line {
			t.Errorf("key: %d, %s%s", code, out, errs)
		}
		line = out
	}
	if code, _, errs := do("agent web02.infra.example.com none\n", "add"); code != 0 {
		t.Errorf("add: %d, %s", code, errs)
	}
	hash := "sha256//" + strings.Repeat("A", 42) + "E="
	if code, out, errs := do("", "register", "--server", "upkeep01.infra.example.com", hash); code != 0 ||
		!strings.HasPrefix(out, "server upkeep01.infra.example.com is added.\n") || !strings.Contains(out, "sudo upkeep-server add "+line) {
		t.Errorf("register: %d, %s%s", code, out, errs)
	}
	for _, args := range []string{"add --help", "register --help", "key -h"} {
		if code, out, errs := do("", strings.Fields(args)...); code != 0 || out != usage {
			t.Errorf("%s: %d, %s", args, code, errs)
		}
	}
	for _, args := range []string{"key --pem", "key web01", "add --force"} {
		if code, out, errs := do("", strings.Fields(args)...); code != 2 || errs != usage || out != "" {
			t.Errorf("%s: %d, %s", args, code, errs)
		}
	}
	list, _ := os.ReadFile(real.List)
	for _, args := range [][]string{nil, {"upkeep02", hash}, {"--server", "upkeep02"}, {"--server", "--new", hash}, {"--server=upkeep02", hash}, {hash, "--server", "upkeep02"},
		{"--server", "upkeep02", hash, "more"}, {"--agent", "web03", hash}, {"--server", "upkeep02 " + hash + " agent web03", hash}, {"--server", "upkeep02", hash + "\nagent web03 " + hash}} {
		if code, out, errs := do("", append([]string{"register"}, args...)...); code != 2 || out != "" ||
			errs != "upkeep-agent: register takes --server NAME HASH. On the Upkeep server's machine, sudo upkeep-server key prints the whole command\n" {
			t.Errorf("register %q: %d, %s", args, code, errs)
		}
	}
	if now, _ := os.ReadFile(real.List); !bytes.Equal(now, list) {
		t.Errorf("a wrong call changed the list to\n%s", now)
	}
}

// check-key says whether a file that is not in place yet would be this machine's key, by the name in its config, and makes nothing.
func TestCheckKey(t *testing.T) {
	dir, files := machine(t)
	os.Chmod(dir, 0o755)
	was := thisMachine
	defer func() { thisMachine = was }()
	real := thisMachine()
	real.Files, real.Config = files, writeConfig(t, dir, config)
	real.AgentKey, real.ServerKey, real.List, real.Lock = filepath.Join(dir, "agent.key"), filepath.Join(dir, "server.key"), filepath.Join(dir, "machines"), filepath.Join(dir, "lock")
	thisMachine = func() setup.Machine { return real }
	k, err := keys.New(keys.Agent, "web01.infra.example.com")
	if err != nil {
		t.Fatal(err)
	}
	data, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	path, hash := filepath.Join(t.TempDir(), "new.key"), k.Hash().String()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	do := func(args ...string) (code int, out, errs string) {
		var o, e bytes.Buffer
		code = run(args, strings.NewReader(""), &o, &e)
		return code, o.String(), e.String()
	}
	if code, out, errs := do("check-key", path, hash); code != 0 || out != path+": ok, the key of the agent web01.infra.example.com with that hash\n" || errs != "" {
		t.Errorf("check-key: %d, %s%s", code, out, errs)
	}
	other := keys.Hash{1}.String()
	if code, out, errs := do("check-key", path, other); code != 1 || out != "" ||
		errs != "upkeep-agent: "+path+" is the key of the agent web01.infra.example.com, and its hash is "+hash+", not "+other+"\n" {
		t.Errorf("check-key with another hash: %d, %s%s", code, out, errs)
	}
	for _, args := range [][]string{{"check-key"}, {"check-key", path}, {"check-key", path, hash, "more"}, {"check-key", "--new", hash}} {
		if code, out, errs := do(args...); code != 2 || out != "" || errs != "upkeep-agent: check-key takes FILE and HASH, and HASH is the last word of the machine's line\n" {
			t.Errorf("%q: %d, %s%s", args, code, out, errs)
		}
	}
	if code, out, _ := do("check-key", "--help"); code != 0 || out != usage {
		t.Errorf("check-key --help: %d, %s", code, out)
	}
	for _, made := range []string{real.AgentKey, real.List, real.Lock} {
		if _, err := os.Lstat(made); err == nil {
			t.Errorf("check-key made %s", made)
		}
	}
}

// A key cannot be another one while the others wait for what this machine has to say, or this machine for them.
func TestInUse(t *testing.T) {
	_, files := machine(t)
	l := lease.Lease{ID: "abc", Run: runner.RunID{Job: "patch", Number: 3}, By: "root"}
	state := func(s lease.State) string {
		s.Format = lease.Format
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, c := range []struct{ name, agent, lease, want string }{
		{"new", "", "", ""},
		{"quiet", `{"format":1,"numbers":{"patch":3}}`, state(lease.State{Past: []string{"abc"}}), ""},
		{"a run", `{"format":1,"numbers":{"patch":3},"current":{"job":"patch","number":3}}`, "", "patch #3 is running. Wait for its end"},
		{"its lease", "", state(lease.State{Mine: &l, Held: true}), "this machine has its group's lease, or asks for it. See sudo upkeep-agent lease"},
		{"asks for it", "", state(lease.State{Mine: &l}), "this machine has its group's lease, or asks for it. See sudo upkeep-agent lease"},
		{"another's lease", "", state(lease.State{Notes: map[string]lease.Lease{"web03.example.com": l, "web02.example.com": l}}),
			"web02.example.com, web03.example.com has the group's lease, or may have it. See sudo upkeep-agent lease"},
		{"another version's run", `{"format":2}`, "", "whether a job is running cannot be read: "},
		{"no JSON", `{`, "", "whether a job is running cannot be read: "},
		{"no lease state", "", `{"format":1,"mine":{}}`, "whether the lease is in use cannot be read: "},
	} {
		dir := t.TempDir()
		files.Top = dir
		for name, data := range map[string]string{"agent.json": c.agent, "lease.json": c.lease} {
			if data != "" {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		err := inUse(files, dir)
		if got := ""; err != nil {
			if got = err.Error(); c.want == "" || !strings.HasPrefix(got, c.want) {
				t.Errorf("%s: %s, want %s", c.name, got, c.want)
			}
		} else if c.want != "" {
			t.Errorf("%s: it can, want %s", c.name, c.want)
		}
	}
}
