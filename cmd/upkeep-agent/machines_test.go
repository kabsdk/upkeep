package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/runner"
	"github.com/kabsdk/upkeep/internal/setup"
)

// key and add work on this machine's files, under both names of the program.
func TestKeyAndAdd(t *testing.T) {
	dir, files := machine(t)
	os.Chmod(dir, 0o755)
	was := thisMachine
	defer func() { thisMachine = was }()
	real := thisMachine()
	if real.Program != "upkeep" || real.Kind != "agent" || real.Config != "/etc/upkeep/agent.yaml" || real.AgentKey != "/etc/upkeep/agent.key" ||
		real.ServerKey != "/etc/upkeep/server.key" || real.List != "/etc/upkeep/machines" || real.Other != "/etc/upkeep/server.yaml" || real.Lock != "/run/upkeep-machines.lock" || real.Files.Owner != 0 || real.Files.Top != "/" {
		t.Errorf("this machine is %+v", real)
	}
	real.Files, real.Config = files, writeConfig(t, dir, config)
	real.AgentKey, real.ServerKey, real.List = filepath.Join(dir, "agent.key"), filepath.Join(dir, "server.key"), filepath.Join(dir, "machines")
	real.Lock, real.Runs = filepath.Join(dir, "lock"), func() (bool, error) { return false, nil }
	thisMachine = func() setup.Machine { return real }
	line := ""
	for _, name := range []string{"upkeep", "upkeep-agent"} {
		var out, errs bytes.Buffer
		if code := run(name, []string{"key"}, nil, &out, &errs); code != 0 || !strings.HasPrefix(out.String(), "agent web01.infra.example.com sha256//") ||
			line != "" && out.String() != line {
			t.Errorf("%s key: %d, %s%s", name, code, out.String(), errs.String())
		}
		line = out.String()
		out.Reset()
		if code := run(name, []string{"add"}, strings.NewReader("agent web02.infra.example.com none\n"), &out, &errs); code != 0 {
			t.Errorf("%s add: %d, %s", name, code, errs.String())
		}
		out.Reset()
		errs.Reset()
		if code := run(name, []string{"add", "--help"}, nil, &out, &errs); code != 0 || out.String() != usage {
			t.Errorf("%s add --help: %d, %s", name, code, errs.String())
		}
		out.Reset()
		for _, args := range [][]string{{"key", "--pem"}, {"key", "web01"}, {"add", "--force"}} {
			errs.Reset()
			if code := run(name, args, nil, &out, &errs); code != 2 || errs.String() != usage || out.Len() != 0 {
				t.Errorf("%s %q: %d, %s", name, args, code, errs.String())
			}
		}
	}
}

// A key can't be another one while the others wait for what this machine has to say, or this machine for them.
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
		{"its lease", "", state(lease.State{Mine: &l, Held: true}), "this machine has its group's lease, or asks for it. See sudo upkeep lease"},
		{"asks for it", "", state(lease.State{Mine: &l}), "this machine has its group's lease, or asks for it. See sudo upkeep lease"},
		{"another's lease", "", state(lease.State{Notes: map[string]lease.Lease{"web03.example.com": l, "web02.example.com": l}}),
			"web02.example.com, web03.example.com has the group's lease, or may have it. See sudo upkeep lease"},
		{"another version's run", `{"format":2}`, "", "whether a job is running can't be read: "},
		{"no JSON", `{`, "", "whether a job is running can't be read: "},
		{"no lease state", "", `{"format":1,"mine":{}}`, "whether the lease is in use can't be read: "},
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
