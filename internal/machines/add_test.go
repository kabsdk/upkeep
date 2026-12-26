package machines

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
)

func machine(t *testing.T, l string) Machine {
	t.Helper()
	m, err := ParseLine(l)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAdd(t *testing.T) {
	const remark = "# ours\n\n"
	s1, s2, other := line("server", upkeep01, "s1"), line("server", upkeep01, "s2"), line("server", upkeep02, "s2")
	a1, a2, a1new, a1none := line("agent", app01, "a1"), line("agent", app02, "a2"), line("agent", app01, "a3"), line("agent", app01, none)
	rest := line("server", upkeep02, "a3") + "\n# ours\n" + line("agent", upkeep01, "a1") + "\n" // another server, and the agent on the server's machine
	own := []Own{{Kind: keys.Agent, Name: app03, Key: hash("own")}}
	server := []Own{{Kind: keys.Server, Name: upkeep01, Key: hash("s1")}}
	short := func(key string) string { return hash(key).Short() }
	const rightOne = ". On that machine, sudo upkeep-agent key prints the right one"
	const isNone = " is here without a key (none), line 1: it is not set up yet, or somebody put it out"
	why := func(l string) string { _, err := ParseLine(l); return err.Error() }
	notKey, remarkHere := why("server "+upkeep01+" x"), why("agent "+app01+" none # out")
	const eachOwn = " would have the same key here, and each machine has one of its own. On each of them, sudo upkeep-agent key prints the right one: give all their lines to a single add --new"
	a3 := line("agent", app03, "a3")
	for name, c := range map[string]struct {
		file    string
		add     []string
		own     []Own
		both    bool
		replace bool
		want    string // the file, or what it says
		asks    bool   // it could be done with --new
	}{
		"to nothing":                                 {file: "", add: []string{s1, a1}, want: header + s1 + "\n" + a1 + "\n"},
		"to others":                                  {file: remark + s1 + "\n  " + a2 + " \n", add: []string{a1}, want: remark + s1 + "\n  " + a2 + " \n" + a1 + "\n"},
		"without a last line break":                  {file: s1, add: []string{a1}, want: s1 + "\n" + a1 + "\n"},
		"the same again":                             {file: s1 + "\n" + remark + a1, add: []string{a1, s1}, want: s1 + "\n" + remark + a1},
		"the same again, written loosely":            {file: "agent\t" + app01 + "   " + hash("a1").String() + "\r\n", add: []string{a1}, want: "agent\t" + app01 + "   " + hash("a1").String() + "\r\n"},
		"to a file from an editor that marks a text": {file: "\ufeff" + a1 + "\n", add: []string{a1new}, replace: true, want: a1new + "\n"},
		"the same again, after such a mark":          {file: "\ufeff" + a1 + "\n", add: []string{a1}, want: "\ufeff" + a1 + "\n"},
		"one that is there and one that is not":      {file: a1 + "\n", add: []string{a1, a2}, want: a1 + "\n" + a2 + "\n"},
		"a bad line of another's":                    {file: "agent app\n", add: []string{a1}, want: "agent app\n" + a1 + "\n"},
		"another key":                                {file: a1 + "\n", add: []string{a1new}, want: app01 + " has the key " + short("a1") + " here, and the new line has " + short("a3") + rightOne, asks: true},
		"another key, and another line":              {file: a1 + "\n", add: []string{a2, a1new}, want: app01 + " has the key " + short("a1") + " here, and the new line has " + short("a3") + rightOne, asks: true},
		"another key, meant":                         {file: remark + a1 + "\n" + a2 + "\n", add: []string{a1new}, replace: true, want: remark + a1new + "\n" + a2 + "\n"},
		"in place of none":                           {file: a1none + "\n", add: []string{a1}, want: app01 + isNone, asks: true},
		"in place of none, meant":                    {file: a1none + "\n", add: []string{a1}, replace: true, want: a1 + "\n"},
		"out":                                        {file: a1 + "\n", add: []string{a1none}, want: app01 + " has the key " + short("a1") + " here, and with none it would be out", asks: true},
		"out, meant":                                 {file: a1 + "\n", add: []string{a1none}, replace: true, want: a1none + "\n"},
		"in place of one that cannot be read":        {file: "\nagent " + app01 + " sha256//x\n", add: []string{a1}, want: app01 + " has a line here that cannot be read, line 2: the key's hash has 9 characters, and not 52: its end is missing", asks: true},
		"the same, meant":                            {file: "\nagent " + app01 + " sha256//x\n", add: []string{a1}, replace: true, want: "\n" + a1 + "\n"},
		"to two lines of one agent":                  {file: a1 + "\n" + a1new + "\n", add: []string{a1}, want: app01 + " has 2 lines here, lines 1 and 2, so none of them counts" + rightOne, asks: true},
		"to two lines of one agent, meant":           {file: a1 + "\n" + a2 + "\n" + a1new + "\n", add: []string{a1new}, replace: true, want: a2 + "\n" + a1new + "\n"},
		"another key than two lines of one agent":    {file: a1new + "\n" + a1 + "\n", add: []string{a1none}, want: app01 + " has 2 lines here, lines 1 and 2, so none of them counts", asks: true},
		"to an agent that a second line put out":     {file: a1none + "\n" + a1 + "\n", add: []string{a1}, want: app01 + " has 2 lines here, lines 1 and 2, so none of them counts\n" + app01 + isNone, asks: true},
		"to two lines of one server":                 {file: s1 + "\n" + s2 + "\n", add: []string{s2}, want: s1 + "\n" + s2 + "\n"},
		"to two lines of one server, meant":          {file: s1 + "\n" + a1 + "\n" + s2 + "\n", add: []string{s2}, replace: true, want: a1 + "\n" + s2 + "\n"},
		"to the same line of one server, twice":      {file: s1 + "\n" + s1 + "\n", add: []string{s1}, replace: true, want: s1 + "\n"},
		"to one of many, meant, between others":      {file: "# the usual one\n" + s1 + "\nserver " + upkeep01 + " x\n# the spare one\n" + s2 + "\n" + rest + line("server", upkeep01, "a2") + "\n", add: []string{s2}, replace: true, want: "# the usual one\n# the spare one\n" + s2 + "\n" + rest},
		"a third key, meant, between others":         {file: s1 + "\n" + rest + s2 + "\n", add: []string{line("server", upkeep01, "a2")}, replace: true, want: line("server", upkeep01, "a2") + "\n" + rest},
		"to one line of one server, meant":           {file: s1 + "\n", add: []string{s1}, replace: true, want: s1 + "\n"},
		"a third key of a server":                    {file: s1 + "\n" + s2 + "\n", add: []string{line("server", upkeep01, "a1")}, want: upkeep01 + " has the keys " + short("s1") + " and " + short("s2") + " here, and the new line has " + short("a1") + ". On that machine, sudo upkeep-server key prints the right one", asks: true},
		"a third key of a server, meant":             {file: s1 + "\n" + s2 + "\n", add: []string{line("server", upkeep01, "a1")}, replace: true, want: line("server", upkeep01, "a1") + "\n"},
		"beside a server's line that cannot be read": {file: s1 + "\nserver " + upkeep01 + " x\n", add: []string{s2}, want: upkeep01 + " has a line here that cannot be read, line 2: " + notKey + "\n" + upkeep01 + " has the key " + short("s1") + " here, and the new line has " + short("s2") + ". On that machine, sudo upkeep-server key prints the right one", asks: true},
		"to a server's line and one without a key":   {file: s1 + "\nserver " + upkeep01 + " x\n", add: []string{s1}, replace: true, want: s1 + "\n"},
		"the server's new key":                       {file: s1 + "\n", add: []string{s2}, want: upkeep01 + " has the key " + short("s1") + " here, and the new line has " + short("s2") + ". On that machine, sudo upkeep-server key prints the right one", asks: true},
		"the server's new key, meant":                {file: s1 + "\n", add: []string{s2}, replace: true, want: s2 + "\n"},
		"a second server":                            {file: s1 + "\n", add: []string{other, a1}, want: upkeep02 + " would be a second Upkeep server beside " + upkeep01 + ", and each may start every job that this machine allows", asks: true},
		"a second server, meant":                     {file: s1 + "\n", add: []string{other}, replace: true, want: s1 + "\n" + other + "\n"},
		"two servers at once":                        {file: "", add: []string{s1, other}, want: upkeep02 + " would be a second Upkeep server beside " + upkeep01 + ", and each may start every job that this machine allows", asks: true},
		"two servers at once, meant":                 {file: "", add: []string{s1, other}, replace: true, want: header + s1 + "\n" + other + "\n"},
		"to one without its first word":              {file: app01 + " none\n", add: []string{a1}, want: app01 + " has a line here that cannot be read, line 1: a line begins with agent or server, and this one with " + app01, asks: true},
		"to a good line and one that cannot be read": {file: a1 + "\nagent " + app01 + " none # out\n", add: []string{a1}, want: app01 + " has 2 lines here, lines 1 and 2, so none of them counts\n" + app01 + " has a line here that cannot be read, line 2: " + remarkHere, asks: true},
		"a remark with the name":                     {file: "# agent " + app01 + " was here\n", add: []string{a1}, want: "# agent " + app01 + " was here\n" + a1 + "\n"},
		"two keys of one":                            {file: "", add: []string{a1, a1new}, replace: true, want: app01 + " is given twice, with two keys"},
		"this machine's own line":                    {file: "", add: []string{line("agent", app03, "own")}, own: own, want: header + line("agent", app03, "own") + "\n"},
		"this machine's name, another key":           {file: "", add: []string{line("agent", app03, "a1")}, own: own, replace: true, want: app03 + " is this machine, and the line does not have this machine's own key, which begins with " + short("own") + ". Leave the line out here, and give the others what sudo upkeep-agent key prints"},
		"this machine with none, as everywhere":      {file: "", add: []string{line("agent", app03, none), a1}, own: own, want: header + line("agent", app03, none) + "\n" + a1 + "\n"},
		"this machine's good line, and none":         {file: line("agent", app03, "own") + "\n", add: []string{line("agent", app03, none)}, own: own, want: app03 + " has the key " + short("own") + " here, and with none it would be out", asks: true},
		"this machine's old line, and its new one":   {file: line("agent", app03, "a1") + "\n", add: []string{line("agent", app03, "own")}, own: own, want: app03 + " has the key " + short("a1") + " here, and the new line has " + short("own") + rightOne, asks: true},
		"this machine, once its key is known":        {file: line("agent", app03, none) + "\n", add: []string{line("agent", app03, "own")}, own: own, want: line("agent", app03, "own") + "\n"},
		"the same, where the server goes by it too":  {file: line("agent", app03, none) + "\n", add: []string{line("agent", app03, "own")}, own: own, both: true, want: app03 + isNone, asks: true},
		"in place of its name in capitals":           {file: "agent " + strings.ToUpper(app01) + ". none\n", add: []string{a1}, want: app01 + " has a line here that cannot be read, line 1: " + keys.NameProblem(strings.ToUpper(app01)+"."), asks: true},
		"this machine's key, another name":           {file: "", add: []string{line("agent", app01, "own")}, own: own, replace: true, want: "the line of agent " + app01 + " has this machine's own key, which is agent " + app03},
		"this machine's key as a server":             {file: "", add: []string{line("server", app03, "own")}, own: own, replace: true, want: "the line of server " + app03 + " has this machine's own key, which is agent " + app03},
		"the server's key as an agent, there":        {file: "", add: []string{line("agent", upkeep01, "s1")}, own: server, replace: true, want: "the line of agent " + upkeep01 + " has the key of the Upkeep server on this machine, which is server " + upkeep01},
		"the server's machine as an agent":           {file: "", add: []string{line("agent", upkeep01, "a1")}, own: server, want: header + line("agent", upkeep01, "a1") + "\n"},
		"a server's key as an agent":                 {file: s1 + "\n", add: []string{line("agent", app01, "s1")}, replace: true, want: app01 + "'s line has the key of the Upkeep server in it"},
		"an agent's key as a server":                 {file: a1 + "\n", add: []string{line("server", upkeep01, "a1")}, replace: true, want: "that is the key of " + app01 + ", which is an agent here"},
		"another agent's key":                        {file: a1 + "\n", add: []string{line("agent", app02, "a1")}, replace: true, want: app01 + " and " + app02 + eachOwn},
		"two agents with one key at once":            {file: "", add: []string{a1, line("agent", app02, "a1")}, want: app01 + " and " + app02 + eachOwn},
		"the key of one whose line is put right too": {file: line("agent", app02, "a1") + "\n", add: []string{a1, a2}, replace: true, want: a2 + "\n" + a1 + "\n"},
		"one of two lines that are swapped":          {file: line("agent", app01, "a2") + "\n" + line("agent", app02, "a1") + "\n", add: []string{a1}, replace: true, want: app01 + " and " + app02 + eachOwn},
		"both of them":                               {file: line("agent", app01, "a2") + "\n" + line("agent", app02, "a1") + "\n", add: []string{a1, a2}, replace: true, want: a1 + "\n" + a2 + "\n"},
		"one of two that have one key":               {file: a1 + "\n" + line("agent", app02, "a1") + "\n", add: []string{a2}, replace: true, want: a1 + "\n" + a2 + "\n"},
		"the same again, of two that have one key":   {file: a1 + "\n" + line("agent", app02, "a1") + "\n", add: []string{a1, a3}, want: a1 + "\n" + line("agent", app02, "a1") + "\n" + a3 + "\n"},
		"a third, beside two that have one key":      {file: a1 + "\n" + line("agent", app02, "a1") + "\n", add: []string{a3}, want: a1 + "\n" + line("agent", app02, "a1") + "\n" + a3 + "\n"},
		"a server and an agent with one key":         {file: "", add: []string{s1, line("agent", app01, "s1")}, replace: true, want: app01 + "'s line has the key of the Upkeep server in it"},
	} {
		var add []Machine
		for _, l := range c.add {
			add = append(add, machine(t, l))
		}
		out, done, err := Add([]byte(c.file), add, Here{Own: c.own, Both: c.both}, c.replace)
		got, no := string(out), (*RefusedError)(nil)
		if err != nil {
			got = err.Error()
			if !errors.As(err, &no) || out != nil || done != nil || no.New != c.asks {
				t.Errorf("%s: %+v, %q, %v", name, err, out, done)
			}
		} else if c.asks || len(done) != len(add) {
			t.Errorf("%s: it asks nothing, and did %v", name, done)
		}
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		if err == nil { // once more changes nothing
			if again, done, err := Add(out, add, Here{Own: c.own, Both: c.both}, false); err != nil || string(again) != got || !done[0].Same {
				t.Errorf("%s, again: %v, %q", name, err, again)
			}
		}
	}
	// What it says of each.
	_, done, err := Add([]byte(a1+"\n"+a2), []Machine{machine(t, a1new), machine(t, a2), machine(t, s1)}, Here{}, true)
	if err != nil || len(done) != 3 || !slices.Equal(done[0].Was, []string{short("a1")}) || done[0].Alone || !done[1].Same || done[1].Was != nil || done[2].Same || done[2].Was != nil {
		t.Errorf("%v, %+v", err, done)
	}
	for _, c := range []struct {
		file, add string
		replace   bool
		want      Change
	}{
		{s1 + "\n" + s2, s2, false, Change{Same: true, Also: []string{short("s1")}}},
		{s1 + "\n" + s1 + "\n" + s2, s2, true, Change{Alone: true, Was: []string{short("s1")}}},
		{a1 + "\n" + a1none, a1, true, Change{Alone: true, Was: []string{noKey}}},
		{"server " + upkeep01 + " x\nserver " + upkeep01 + " y", s1, true, Change{Was: []string{badLine}}},
		{a1 + "\nagent " + app01 + " none # out", a1new, true, Change{Was: []string{short("a1"), badLine}}},
	} {
		c.want.Machine = machine(t, c.add)
		if _, done, err := Add([]byte(c.file), []Machine{c.want.Machine}, Here{}, c.replace); err != nil || !reflect.DeepEqual(done, []Change{c.want}) {
			t.Errorf("%v, %+v, want %+v", err, done, c.want)
		}
	}
	// Another file was taken for the list.
	_, _, err = Add([]byte(strings.Repeat("server "+upkeep01+" x\n", 1000)), []Machine{machine(t, s1)}, Here{}, false)
	if no := (*RefusedError)(nil); !errors.As(err, &no) || len(no.Why) != Most+1 || no.Why[Most] != "and 990 more such lines of "+upkeep01 {
		t.Errorf("%v", err)
	}
	// Everything that is wrong is said at once, and --new alone does not help then.
	_, _, err = Add([]byte(a1), []Machine{machine(t, a1new), machine(t, line("agent", app03, "a1"))}, Here{Own: own}, false)
	if no := (*RefusedError)(nil); !errors.As(err, &no) || no.New || len(no.Why) != 2 {
		t.Errorf("%v", err)
	}
	if _, _, err := Add([]byte(strings.Repeat("#"+strings.Repeat("x", 1022)+"\n", MaxSize>>10)), []Machine{machine(t, a1)}, Here{}, false); err == nil || !strings.Contains(err.Error(), "longer than 1 MB") {
		t.Errorf("a list without an end: %v", err)
	}
}

func TestParseLines(t *testing.T) {
	a1, a2 := line("agent", app01, "a1"), line("agent", app02, none)
	for _, args := range [][]string{append(strings.Fields(a1), strings.Fields(a2)...), {a1, a2}, {a1 + "\n" + a2 + "\r\n"}, {a1, a1, a2}} {
		if got, err := ParseLines(args); err != nil || len(got) != 2 || got[0].String() != a1 || got[1].String() != a2 {
			t.Errorf("%q: %v, %v", args, got, err)
		}
	}
	for _, text := range []string{a1 + "\r\n\r\n" + a2 + "\r\n", "\ufeff# ours\n" + a1 + "\n" + a2, a1 + "\n" + a1 + "\n" + a2} {
		if got, err := ParseText(text); err != nil || len(got) != 2 || got[0].String() != a1 || got[1].String() != a2 {
			t.Errorf("%q: %v, %v", text, got, err)
		}
	}
	// Of what a machine printed, no part is passed over in silence.
	for _, args := range [][]string{{"#", "reboot", a1}, {"#"}, {a1, "# ours"}, {a1, "#", "agent"}} {
		if got, err := ParseLines(args); err == nil {
			t.Errorf("%q: %v", args, got)
		}
	}
	for _, args := range [][]string{{""}, {" ", "\n"}} {
		_, err1 := ParseLines(args)
		_, err2 := ParseText(strings.Join(args, " "))
		if err1 == nil || err1.Error() != "there is no line" || err2 == nil || err2.Error() != "there is no line" {
			t.Errorf("%q: %v, %v", args, err1, err2)
		}
	}
	if _, err := ParseText(strings.Repeat("x\n", 5000)); err == nil || !strings.HasSuffix(err.Error(), "\nand 4990 more lines that are not right") || len(err.Error()) > 1000 {
		t.Errorf("%.2000v", err)
	}
	for text, want := range map[string]string{
		"agent " + app01:     "a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has 2",
		app01 + " sha256//x": "a line begins with agent or server, and this one with " + app01,
	} {
		if _, err := ParseLines(strings.Fields(text)); err == nil || err.Error() != want {
			t.Errorf("%s: %v", text, err)
		}
		if _, err := ParseText(a1 + "\n" + text); err == nil || err.Error() != "line 2: "+want {
			t.Errorf("%s: %v", text, err)
		}
	}
}

// Whatever is there and whatever comes: it is all or none, no other line is touched, and what was added counts.
func FuzzAdd(f *testing.F) {
	f.Add(line("agent", app01, "a1")+"\n"+line("server", upkeep01, "s1")+"\nagent x", line("agent", app02, "s1")+"\n"+line("agent", app01, none), true)
	f.Add("", line("server", upkeep01, "s1")+"\n"+line("server", upkeep02, "s2"), false)
	f.Fuzz(func(t *testing.T, file, text string, replace bool) {
		add, err := ParseText(text)
		if err != nil || len(add) == 0 {
			return
		}
		own := []Own{{Kind: keys.Agent, Name: app03, Key: hash("own")}}
		out, done, err := Add([]byte(file), add, Here{Own: own}, replace)
		if err != nil {
			if out != nil || done != nil {
				t.Errorf("%v, and %q", err, out)
			}
			return
		}
		l, before := Read(out), Read([]byte(file))
		for _, m := range add {
			if m.Key != nil && !l.Has(m.Kind, m.Name, *m.Key) || m.Key == nil && l.Agents[m.Name].Key != nil {
				t.Errorf("%s was added to %q, and does not count in %q", m, file, out)
			}
		}
		mine := func(kind keys.Kind, name string) bool {
			return slices.ContainsFunc(add, func(m Machine) bool { return m.Kind == kind && m.Name == name })
		}
		for name, m := range before.Agents {
			if got, ok := l.Agents[name]; !mine(keys.Agent, name) && (!ok || !got.same(m)) {
				t.Errorf("%s, which was not in %q, is %s", m, text, got)
			}
		}
		for name := range l.Agents {
			if _, ok := before.Agents[name]; !ok && !mine(keys.Agent, name) {
				t.Errorf("%s counts since %q was added to %q", name, text, file)
			}
		}
		var others []string
		for l := range strings.Lines(file) {
			if kind, name := about(l); !mine(kind, name) || strings.HasPrefix(strings.TrimSpace(l), "#") {
				others = append(others, strings.TrimSuffix(l, "\n"))
			}
		}
		i := 0
		for l := range strings.Lines(string(out)) {
			if i < len(others) && strings.TrimSuffix(l, "\n") == others[i] {
				i++
			}
		}
		if i != len(others) {
			t.Errorf("%q lost %q when %q was added: %q", file, others[i], text, out)
		}
		if again, _, err := Add(out, add, Here{Own: own}, false); err != nil || string(again) != string(out) {
			t.Errorf("again: %v, %q instead of %q", err, again, out)
		}
	})
}

// What the guide says of another key: without --new it is refused, of an agent and of the server, and a second line of the server stays.
func TestGuideAnotherKey(t *testing.T) {
	s1, s2, s3, a1, a2 := line("server", upkeep01, "s1"), line("server", upkeep01, "s2"), line("server", upkeep01, "s3"), line("agent", app01, "a1"), line("agent", app01, "a2")
	text := guidetest.Shown(guidetest.Section(t, "keys") + guidetest.Section(t, "spare-key"))
	for _, c := range []struct{ says, file, add, without, with string }{
		{"Without --new, both commands refuse any other key for a name that is in the list already.", s1 + "\n" + a1 + "\n", a2, "", s1 + "\n" + a2 + "\n"},
		{"put the new line in the place of every line that the agent or the server had.", s1 + "\n" + s2 + "\n" + a1 + "\n", s3, "", s3 + "\n" + a1 + "\n"},
		{"giving one of them again leaves the other in place, and the command says so.", s1 + "\n" + s2 + "\n", s2, s1 + "\n" + s2 + "\n", s2 + "\n"},
	} {
		if !strings.Contains(text, c.says) {
			t.Errorf("the guide does not say %q", c.says)
		}
		lines, err := ParseText(c.add)
		if err != nil {
			t.Fatal(err)
		}
		for _, replace := range []bool{false, true} {
			got, changes, err := Add([]byte(c.file), lines, Here{}, replace)
			want := c.without
			if replace {
				want = c.with
			}
			if string(got) != want || (err != nil) != (want == "") || want == c.file && len(changes[0].Also) != 1 {
				t.Errorf("%q, replace %t: %q, %+v, %v", c.add, replace, got, changes, err)
			}
		}
	}
}
