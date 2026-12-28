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
		{upkeep01, "sudo upkeep-server key", []string{"sudo upkeep-agent register --server ", "sudo upkeep-server check-config && "}},
		{app01, "sudo upkeep-agent register --server ", []string{"sudo upkeep-server add agent", "sudo upkeep-agent check-config && "}},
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
				t.Errorf("%s does not name %q", step.runs, c)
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

// The second machine of Getting started, which has the group in its config already: what register and add print, and that nobody is left to be told.
func TestGuideSecondMachine(t *testing.T) {
	files, _, _ := guidetest.Console(t, "first-server-config", "first-agent-config")
	_, printed, order := guidetest.Console(t, "first-group")
	group := regexp.MustCompile(`(?s)<pre><code>(group:.*?)</code></pre>`).FindStringSubmatch(guidetest.Section(t, "first-group"))
	if group == nil {
		t.Fatal("it has no block group")
	}
	config := files["/etc/upkeep/agent.yaml"].Text + guidetest.Shown(group[1]) + "\n"
	on := map[string]*machine{
		"upkeep01": newMachine(t, keys.Server, files["/etc/upkeep/server.yaml"].Text),
		"app01":    newMachine(t, keys.Agent, config),
		"app02":    newMachine(t, keys.Agent, strings.Replace(config, "agent_name: app01.", "agent_name: app02.", 1)),
	}
	guides := map[string]string{} // the hash of each in the guide
	for _, l := range regexp.MustCompile(`(?m)^(?:server|agent) ([a-z0-9]+)\.\S+ (sha256\S+)$`).FindAllStringSubmatch(guidetest.Shown(guidetest.Section(t, "machines")), -1) {
		guides[l[1]] = l[2]
	}
	// play runs a command as the guide has it, with the hashes of this run in place of the guide's, and gives what it prints with the guide's.
	play := func(name, command string) string {
		t.Helper()
		m := on[name]
		for n, h := range guides {
			command = strings.ReplaceAll(command, h, hash.FindString(on[n].line()))
		}
		var out bytes.Buffer
		if code, ok := m.Command(strings.Fields(command)[2:], strings.NewReader(""), &out, &out); code != 0 || !ok {
			t.Fatalf("%s: %d %v\n%s", command, code, ok, &out)
		}
		said := out.String()
		for n, h := range guides {
			if real := hash.FindString(on[n].line()); real != "" {
				said = strings.ReplaceAll(said, real, h)
			}
		}
		return said
	}
	play("upkeep01", "sudo upkeep-server key")
	play("app01", order[0]) // Getting started has done that by then
	play("upkeep01", "sudo upkeep-server add agent app01.infra.example.com "+guides["app01"])
	added := "  sudo upkeep-agent add agent app01.infra.example.com " + guides["app01"] + "\n"
	for i, name := range []string{"app02", "app01"} {
		want, _, short := strings.Cut(printed[order[i]], "…\n")
		if said := play(name, order[i]); !short || !strings.HasPrefix(said, want) {
			t.Errorf("%s prints\n%s\nand the guide has\n%s", order[i], said, want)
		}
	}
	for _, c := range []struct{ on, named string }{{"upkeep01", printed[order[0]]}, {"app02", printed[order[1]]}} {
		for _, l := range regexp.MustCompile(`(?m)^  (sudo upkeep-\S+ add .*)$`).FindAllStringSubmatch(c.named, -1) {
			if strings.HasPrefix(l[1], "sudo upkeep-server") == (c.on == "upkeep01") {
				play(c.on, l[1])
			}
		}
	}
	if !strings.Contains(printed[order[1]], added) {
		t.Errorf("add on app01 does not name %q", added)
	}
	for name, knows := range map[string][]string{"upkeep01": {"app01", "app02"}, "app01": {"upkeep01", "app02"}, "app02": {"upkeep01", "app01"}} {
		list := machinesIn(on[name])
		for _, n := range knows {
			if !strings.Contains(list, on[n].line()+"\n") {
				t.Errorf("%s does not know %s: %q", name, n, list)
			}
		}
	}
}

// The commands for many machines, with an ssh that plays them: only the hash is taken from what a machine prints, one that says nothing or
// more than one is named and left out, and all the others are given the whole list.
func TestGuideManyMachines(t *testing.T) {
	_, more, order := guidetest.Console(t, "three-steps")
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
		{"one does not answer", "", both, "not exactly one key from " + app02 + "\n"},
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
  "` + upkeep01 + ` sudo upkeep-server key" | app*" sudo upkeep-agent key") cat "$1";;
  "` + upkeep01 + ` sudo upkeep-server add" | app*" sudo upkeep-agent add") cat >"$1.got";;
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

// Another name for a machine, with the guide's command for it and with what that prints: the server's list has the new name with a new key.
func TestGuideRename(t *testing.T) {
	s, _, _ := strings.Cut(guidetest.Section(t, "rename"), "</ol>")
	command := regexp.MustCompile(`<code>sudo upkeep-agent (key[^<]*)</code>`).FindStringSubmatch(s)
	if command == nil {
		t.Fatal("the steps for another name have no command for the key")
	}
	const config = "version: 1\nagent_name: %s\nupkeep_server: {name: upkeep01.infra.example.com}\njobs: {}\n"
	upkeep01 := newMachine(t, keys.Server, "version: 1\nname: upkeep01.infra.example.com\n")
	m := newMachine(t, keys.Agent, strings.ReplaceAll(config, "%s", "app01.infra.example.com"))
	run := func(m *machine, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if code, ok := m.Command(args, strings.NewReader(""), &out, &out); code != 0 || !ok {
			t.Fatalf("%s %q: %d %v\n%s", m.Program, args, code, ok, &out)
		}
		return out.String()
	}
	run(m, "key")
	was := m.line()
	m.write(m.Config, strings.ReplaceAll(config, "%s", "app09.infra.example.com"), 0o644)
	said := run(m, strings.Fields(command[1])...)
	add := regexp.MustCompile(`(?m)^  sudo upkeep-server (add agent .*)$`).FindStringSubmatch(said)
	if add == nil {
		t.Fatalf("%s does not say what to run on the server:\n%s", command[1], said)
	}
	run(upkeep01, strings.Fields(add[1])...)
	now := machinesIn(upkeep01)
	if want := "agent app09.infra.example.com " + hash.FindString(m.line()) + "\n"; now != want || hash.FindString(was) == hash.FindString(now) {
		t.Errorf("the server's list has %q, want %q; the line was %q", now, want, was)
	}
}

// A key from a secret store: check-key says of a key that was made for app01 what the guide shows, for the hash that the guide's upkeepctl key printed.
func TestGuideKeysFromAStore(t *testing.T) {
	files, _, _ := guidetest.Console(t, "first-agent-config")
	_, printed, order := guidetest.Console(t, "keys-from-a-store")
	if len(order) != 2 {
		t.Fatalf("the guide's commands are %q", order)
	}
	command := order[1]
	args := strings.Fields(command)
	if len(args) != 5 || strings.Join(args[:3], " ") != "sudo upkeep-agent check-key" || !strings.HasSuffix(strings.TrimSpace(printed[order[0]]), " "+args[4]) {
		t.Fatalf("the guide checks with %q, after\n%s", command, printed[order[0]])
	}
	app01 := newMachine(t, keys.Agent, files["/etc/upkeep/agent.yaml"].Text)
	k, err := keys.New(keys.Agent, "app01.infra.example.com")
	if err != nil {
		t.Fatal(err)
	}
	data, err := k.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile(args[3], data, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := app01.CheckKey([]string{args[3], k.Hash().String()}, &out, &out); code != 0 || out.String() != printed[command] {
		t.Errorf("%s: %d, and it prints\n%s\nand the guide shows\n%s", command, code, &out, printed[command])
	}
}

// The spare key goes back with the owner and the mode that a copy of the server's key gets, as key says it when the file is gone.
func TestGuideSpareKey(t *testing.T) {
	m := newMachine(t, keys.Server, "version: 1\nname: upkeep01.infra.example.com\n")
	m.goesBy = []string{"app01.infra.example.com"} // so it had a key
	why := strings.ReplaceAll(m.Identity("upkeep01.infra.example.com").KeyWhy.Error(), m.dir()+"/", "/etc/upkeep/")
	says := regexp.MustCompile(`sudo install .*? COPY /etc/upkeep/server\.key`).FindString(why)
	_, _, order := guidetest.Console(t, "spare-key")
	if want := strings.Replace(says, "COPY", "spare.key", 1); says == "" || !slices.Contains(order, want) {
		t.Errorf("the guide does not have %q, only %q; %s", want, order, why)
	}
}

// After a break-in, the commands of the guide put a new line in the place of the old one, on every machine that has it.
func TestGuideBreakIns(t *testing.T) {
	const app01, app02, server = "app01.infra.example.com", "app02.infra.example.com", "upkeep01.infra.example.com"
	config := func(name string) string {
		return "version: 1\nagent_name: " + name + "\nupkeep_server: {name: " + server + "}\ngroup:\n  name: app\n  members: [" + app01 + ", " + app02 + "]\njobs: {}\n"
	}
	machine := map[string]*machine{"upkeep01": newMachine(t, keys.Server, "version: 1\nname: "+server+"\n"), "app01": newMachine(t, keys.Agent, config(app01)), "app02": newMachine(t, keys.Agent, config(app02))}
	run := func(on, args string) string {
		t.Helper()
		m := machine[on]
		var out bytes.Buffer
		if code, ok := m.Command(strings.Fields(args), strings.NewReader(""), &out, &out); code != 0 || !ok {
			t.Fatalf("%s %s: %d %v\n%s", m.Program, args, code, ok, &out)
		}
		return hash.FindString(m.line())
	}
	// at is the commands of a section at the prompts of the machines, with a hash in the place of HASH.
	at := regexp.MustCompile(`(?m)^(\w+)\$ sudo upkeep-(?:agent|server) ((?:add|register|key)\b.*)$`)
	play := func(section, hash string, want int) {
		t.Helper()
		all := at.FindAllStringSubmatch(guidetest.Shown(guidetest.Section(t, section)), -1)
		if len(all) != want {
			t.Fatalf("%s has the commands %q, want %d", section, all, want)
		}
		for _, c := range all {
			run(c[1], strings.ReplaceAll(c[2], "HASH", hash))
		}
	}
	old, one, two := run("upkeep01", "key"), run("app01", "key"), run("app02", "key")
	for _, m := range []string{"app01", "app02"} {
		run(m, "register --server "+server+" "+old)
	}
	run("app01", "add agent "+app02+" "+two)
	run("app02", "add agent "+app01+" "+one)
	run("upkeep01", "add agent "+app01+" "+one)
	run("upkeep01", "add agent "+app02+" "+two)

	machine["app01"] = newMachine(t, keys.Agent, config(app01)) // rebuilt
	rebuilt := run("app01", "register --server "+server+" "+old)
	play("machine-broken-into", rebuilt, 2)
	for _, m := range []string{"upkeep01", "app02"} {
		if list := machinesIn(machine[m]); strings.Contains(list, one) || strings.Count(list, "agent "+app01+" "+rebuilt+"\n") != 1 {
			t.Errorf("after the break-in on app01, %s has the list %q", m, list)
		}
	}

	list := machine["upkeep01"].read(machine["upkeep01"].List)
	machine["upkeep01"] = newMachine(t, keys.Server, "version: 1\nname: "+server+"\n")
	replaced := run("upkeep01", "key")
	spare := "server " + server + " " + hashOf(four).String() + "\n"
	machine["upkeep01"].write(machine["upkeep01"].List, "server "+server+" "+old+"\n"+spare+"agent "+server+" "+hashOf(three).String()+"\n"+list, 0o644)
	play("server-broken-into", replaced, 4) // key once more, register on app01, and two lines of the server's list
	if got, want := machinesIn(machine["upkeep01"]), "server "+server+" "+replaced+"\nagent "+server+" none\n"; !strings.HasPrefix(got, want) || strings.Contains(got, old) || strings.Count(got, server) != 2 {
		t.Errorf("after the break-in on the server, it has the list %q", got)
	}
	if list := machinesIn(machine["app01"]); strings.Contains(list, old) || strings.Count(list, "server "+server+" "+replaced+"\n") != 1 {
		t.Errorf("after the break-in on the server, app01 has the list %q", list)
	}
	// With a spare key, whose line app01 has beside the stolen one's.
	m := machine["app01"]
	m.write(m.List, "server "+server+" "+old+"\n"+machinesIn(m), 0o644)
	both := m.read(m.List)
	for section, commands := range map[string]int{"server-broken-into": 4, "spare-key": 1} {
		m.write(m.List, both, 0o644)
		play(section, replaced, commands)
		if list := machinesIn(m); strings.Contains(list, old) || strings.Count(list, "server "+server+" "+replaced+"\n") != 1 {
			t.Errorf("after %s, app01 has the list %q", section, list)
		}
	}

	// For all agents at once, with an ssh that only says what it is asked for.
	dir, script := t.TempDir(), ""
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/bash\necho \"$*\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, order := guidetest.Console(t, "replace-ca")
	for _, c := range order {
		script += strings.ReplaceAll(c, "HASH", replaced) + "\n"
	}
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	did, err := cmd.CombinedOutput()
	add, restart := " sudo upkeep-agent register --new --server "+server+" "+replaced+"\n", " sudo systemctl restart upkeep-agent\n"
	if want := "-n " + app01 + add + "-n " + app02 + add + "-n " + app01 + restart + "-n " + app02 + restart; err != nil || string(did) != want {
		t.Errorf("the commands for many agents: %v, %s", err, did)
	}
}

// machinesIn is the list without its remarks.
func machinesIn(m *machine) string {
	return regexp.MustCompile(`(?m)^(#.*)?\n`).ReplaceAllString(m.read(m.List), "")
}
