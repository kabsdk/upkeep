package setup

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
)

var hash = regexp.MustCompile(`sha256//[A-Za-z0-9+/]{43}=`)

// Getting started shows what key and add print, and the next command in it is the one that they name.
func TestGuideFirstKeys(t *testing.T) {
	files, printed, order := guidetest.Console(t, "first-server-config", "first-agent-config", "first-agent")
	upkeep01, app01 := newMachine(t, keys.Server, files["/etc/upkeep/server.yaml"].Text), newMachine(t, keys.Agent, files["/etc/upkeep/agent.yaml"].Text)
	line := map[*machine]string{}
	// play runs a command of the guide, with the hashes of this run in place of those in the guide.
	play := func(m *machine, command string) (said string) {
		t.Helper()
		want, ok := printed[command]
		if !ok {
			t.Fatalf("the guide has no command %q, only %q", command, order)
		}
		for guides, m := range line {
			command, want = strings.ReplaceAll(command, m, hash.FindString(guides.line())), strings.ReplaceAll(want, m, hash.FindString(guides.line()))
		}
		var out bytes.Buffer
		if code, ok := m.Command(strings.Fields(command)[2:], strings.NewReader(""), &out, &out); code != 0 || !ok {
			t.Fatalf("%s: %d %v\n%s", command, code, ok, &out)
		}
		if _, known := line[m]; !known { // its key is made by this command
			line[m] = hash.FindString(regexp.MustCompile(`(?m)` + regexp.QuoteMeta(strings.Fields(m.line())[1]) + ` (sha256\S+)`).FindString(want))
			want = strings.ReplaceAll(want, line[m], hash.FindString(m.line()))
		}
		if got := strings.ReplaceAll(out.String(), m.dir()+"/", "/etc/upkeep/"); got != want {
			t.Errorf("%s prints\n%s\nand the guide has\n%s", command, got, want)
		}
		return want
	}
	// next is the command in the guide that begins like this. Every one that key and add name has to be there.
	next := func(begins string) string {
		t.Helper()
		for _, c := range order {
			if strings.HasPrefix(c, begins) {
				return c
			}
		}
		t.Fatalf("the guide has no command that begins with %q", begins)
		return ""
	}
	for i, step := range []struct {
		on    *machine
		runs  string
		names []string
	}{
		{upkeep01, "sudo upkeep-server key", []string{"sudo upkeep add server", "sudo upkeep-server check-config && "}},
		{app01, "sudo upkeep add server", []string{"sudo upkeep-server add agent", "sudo upkeep check-config && "}},
		{upkeep01, "sudo upkeep-server add agent", nil},
	} {
		upkeep01.runs = i == 2 // the command before starts it
		said := play(step.on, next(step.runs))
		for _, n := range step.names {
			c := next(n)
			for m, l := range line {
				c = strings.ReplaceAll(c, l, hash.FindString(m.line()))
			}
			if !strings.Contains(said, "\n  "+c+"\n") {
				t.Errorf("%s doesn't name %q", step.runs, c)
			}
		}
	}
	if upkeep01.told != 1 {
		t.Errorf("the server was told %d times", upkeep01.told)
	}
	if list := machinesIn(upkeep01); list != app01.line()+"\n" {
		t.Errorf("the server's list has %q", list)
	}
	if list := machinesIn(app01); list != upkeep01.line()+"\n" {
		t.Errorf("the agent's list has %q", list)
	}
}

// The commands for many machines, with an ssh that plays them: only the hash is taken from what a machine prints, one that says nothing or
// more than one is named and left out, and all the others are given the whole list.
func TestGuideManyMachines(t *testing.T) {
	_, more, order := guidetest.Console(t, "keys")
	from := slices.IndexFunc(order, func(c string) bool { return strings.HasPrefix(c, "server=") })
	if from < 0 {
		t.Fatalf("the guide has no such commands, only %q", order)
	}
	script := ""
	for _, c := range order[from : from+6] {
		script += c + "\n" + more[c]
	}
	const upkeep01, app01, app02 = "upkeep01.infra.example.com", "app01.infra.example.com", "app02.infra.example.com"
	of := func(n byte) string { return keys.Hash{n}.String() }
	both := "server " + upkeep01 + " " + of(9) + "\nagent " + app01 + " " + of(1) + "\n"
	for _, c := range []struct{ name, app02, list, stderr string }{
		{"all", "agent " + app02 + " " + of(2) + "\n", both + "agent " + app02 + " " + of(2) + "\n", ""},
		{"one is another's", "agent " + app01 + " " + of(2) + "\n", both + "agent " + app02 + " " + of(2) + "\n", ""},
		{"one says it is the server", "server " + upkeep01 + " " + of(2) + "\n", both + "agent " + app02 + " " + of(2) + "\n", ""},
		{"one doesn't answer", "", both, "not exactly one key from " + app02 + "\n"},
		{"one has no key", "agent " + app02 + " none\n", both, "not exactly one key from " + app02 + "\n"},
		{"one prints two", "agent " + app02 + " " + of(2) + "\nagent " + app02 + " " + of(3) + "\n", both, "not exactly one key from " + app02 + "\n"},
		{"and two on a line", "agent " + app02 + " " + of(2) + " " + of(3) + "\n", both, "not exactly one key from " + app02 + "\n"},
	} {
		dir := t.TempDir()
		for name, text := range map[string]string{
			upkeep01: "server " + upkeep01 + " " + of(9) + "\n", app01: "agent " + app01 + " " + of(1) + "\n", app02: c.app02,
			"ssh": `#!/bin/bash
[ "$1" = -n ] && shift
case "$*" in
  "` + upkeep01 + ` sudo upkeep-server key" | app*" sudo upkeep key") cat "$1";;
  "` + upkeep01 + ` sudo upkeep-server add" | app*" sudo upkeep add") cat >"$1.got";;
  *) echo "nobody plays ssh $*" >&2;;
esac
`} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
		cmd.Dir, cmd.Env = dir, []string{"PATH=" + dir + ":/usr/bin:/bin"}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil || stderr.String() != c.stderr {
			t.Errorf("%s: %v, %s", c.name, err, &stderr)
		}
		for _, m := range []string{upkeep01, app01, app02} {
			if got, err := os.ReadFile(filepath.Join(dir, m+".got")); err != nil || string(got) != c.list {
				t.Errorf("%s: %s is given %q, %v", c.name, m, got, err)
			}
		}
	}
}

// machinesIn is the list without its remarks.
func machinesIn(m *machine) string {
	return regexp.MustCompile(`(?m)^(#.*)?\n`).ReplaceAllString(m.read(m.List), "")
}
