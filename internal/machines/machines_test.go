package machines

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/keys"
)

const (
	upkeep01 = "upkeep01.infra.example.com"
	upkeep02 = "upkeep02.infra.example.com"
	app01    = "app01.infra.example.com"
	app02    = "app02.infra.example.com"
	app03    = "app03.infra.example.com"
)

// hash is some key's.
func hash(of string) keys.Hash { return sha256.Sum256([]byte(of)) }

func line(kind keys.Kind, name, key string) string {
	if key == none {
		return Machine{Kind: kind, Name: name}.String()
	}
	h := hash(key)
	return Machine{Kind: kind, Name: name, Key: &h}.String()
}

func TestRead(t *testing.T) {
	type is struct { // who counts, as "agent NAME KEY"
		counts   []string
		bad, odd []string
	}
	all := []string{upkeep01, upkeep02, app01, app02, app03}
	ks := []string{"s1", "s2", "a1", "a2", "a3"}
	for name, c := range map[string]struct {
		file []string
		want is
	}{
		"nothing": {nil, is{}},
		"as it should be": {[]string{"# Upkeep", "", line("server", upkeep01, "s1"), "  agent\t" + strings.TrimPrefix(line("agent", app01, "a1"), "agent ") + "  \r", line("agent", app02, none), "  # the end"},
			is{counts: []string{"server " + upkeep01 + " s1", "agent " + app01 + " a1"}}},
		"from an editor that marks a text": {[]string{"\ufeff" + line("server", upkeep01, "s1")}, is{counts: []string{"server " + upkeep01 + " s1"}}},
		"a planned change, and a spare": {[]string{line("server", upkeep01, "s1"), line("server", upkeep01, "s2"), line("server", upkeep02, "a3")},
			is{counts: []string{"server " + upkeep01 + " s1", "server " + upkeep01 + " s2", "server " + upkeep02 + " a3"}}},
		"one machine is both": {[]string{line("server", upkeep01, "s1"), line("agent", upkeep01, "a1")}, is{counts: []string{"server " + upkeep01 + " s1", "agent " + upkeep01 + " a1"}}},
		"a name twice": {[]string{line("agent", app01, "a1"), line("agent", app02, "a2"), line("agent", app01, "a3")},
			is{counts: []string{"agent " + app02 + " a2"}, bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 3"}}},
		"a line twice": {[]string{line("agent", app01, "a1"), line("agent", app01, "a1")},
			is{bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 2"}}},
		"put out, and an old line is left": {[]string{line("agent", app01, none), line("agent", app01, "a1")},
			is{bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 2"}}},
		"put out with a line that nobody can read": {[]string{line("agent", app01, "a1"), line("agent", app01, none) + " # broken into, as " + app02, line("agent", app02, "a2")},
			is{counts: []string{"agent " + app02 + " a2"}, bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 2",
				"line 2: a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has 8. In the file, a remark goes on a line of its own, with # first"}}},
		"put out, and the first word is forgotten": {[]string{line("agent", app01, "a1"), app01 + " none"},
			is{bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 2", "line 2: a line begins with agent or server, and this one with " + app01}}},
		"put out under its name in capitals, in quotes or with a dot": {[]string{line("agent", app01, "a1"), line("agent", app02, "a2"), line("agent", app03, "a3"), "agent " + strings.ToUpper(app01) + " none", "agent " + app02 + ". none", `agent "` + app03 + `" none`},
			is{bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 4", "line 2: " + app02 + " has 2 lines, so none of them counts: lines 2 and 5",
				"line 3: " + app03 + " has 2 lines, so none of them counts: lines 3 and 6", "line 4: " + keys.NameProblem(strings.ToUpper(app01)), "line 5: " + keys.NameProblem(app02+"."), "line 6: " + keys.NameProblem(`"`+app03+`"`)}}},
		"one name many times": {strings.Split(strings.Repeat(line("agent", app01, "a1")+"\n", 12)+line("agent", app02, "a2"), "\n"),
			is{counts: []string{"agent " + app02 + " a2"}, bad: []string{"line 1: " + app01 + " has 12 lines, so none of them counts: lines 1, 2, 3, 4, 5, 6, 7, 8, 9, 10 and 2 more"}}},
		"a bad line of a server beside a good one": {[]string{line("server", upkeep01, "s1"), "server " + upkeep01 + " none", "server " + app01 + " x", line("agent", app01, "a1")},
			is{counts: []string{"server " + upkeep01 + " s1", "agent " + app01 + " a1"}, bad: []string{"line 2: an Upkeep server's line needs a key: leave the line out if there is none", "line 3: a key's hash begins with sha256//"}}},
		"a private key by mistake": {[]string{"-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "-----END PRIVATE KEY-----"},
			is{bad: []string{"line 1: a line begins with agent or server", "line 2: a line begins with agent or server", "line 3: a line begins with agent or server"}}},
		"a name that is no name": {[]string{"agent app01\x1b[2j none"}, is{bad: []string{`line 1: "app01\x1b[2j" is not a full name; use the full DNS name`}}},
		"a key twice": {[]string{line("agent", app01, "a1"), line("agent", app02, "a1")},
			is{counts: []string{"agent " + app01 + " a1", "agent " + app02 + " a1"}, odd: []string{"line 2: " + app02 + " has the same key as " + app01 + " in line 1. Each machine has one of its own: was one of them copied from the other?"}}},
		"an agent with the server's key, whose line comes later": {[]string{line("agent", app01, "s1"), line("agent", app02, "a2"), line("server", upkeep01, "s1")},
			is{counts: []string{"server " + upkeep01 + " s1", "agent " + app02 + " a2"}, bad: []string{"line 1: it gives " + app01 + " the key of the Upkeep server in line 3, which is no agent's"}}},
		"a server's line twice": {[]string{line("server", upkeep01, "s1"), line("server", upkeep01, "s1")},
			is{counts: []string{"server " + upkeep01 + " s1"}, odd: []string{"line 2: the same server and key as in line 1"}}},
		"lines that nobody can read": {[]string{"agent " + app01, "agent app01 " + hash("a1").String(), line("agent", app01, "a1") + " # mine", "machine " + app01 + " none", "server " + upkeep01 + " none", "\u202e" + strings.Repeat("x", 90),
			"agent " + app03 + " " + hash("a3").String()[:40], line("agent", app02, "a2")},
			is{counts: []string{"agent " + app02 + " a2"}, bad: []string{
				"line 1: a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has 2",
				"line 1: " + app01 + " has 3 lines, so none of them counts: lines 1, 3 and 4",
				`line 2: "app01" is not a full name; use the full DNS name, such as app01.infra.example.com`,
				"line 3: a line has 3 parts, which are agent or server, the name, and the key's hash, and this one has 5. In the file, a remark goes on a line of its own, with # first",
				"line 4: a line begins with agent or server",
				"line 5: an Upkeep server's line needs a key: leave the line out if there is none",
				"line 6: a line begins with agent or server",
				"line 7: the key's hash has 40 characters, and not 52: its end is missing"}}},
		"a line that nobody can read beside a good one of that name": {[]string{"agent " + app01 + " sha256//x", line("agent", app01, "a1")},
			is{bad: []string{"line 1: " + app01 + " has 2 lines, so none of them counts: lines 1 and 2", "line 1: the key's hash has 9 characters, and not 52: its end is missing"}}},
	} {
		l := Read([]byte(strings.Join(c.file, "\n")))
		var got is
		for _, kind := range []keys.Kind{keys.Server, keys.Agent} {
			for _, n := range all {
				for _, k := range ks {
					if l.Has(kind, n, hash(k)) {
						got.counts = append(got.counts, fmt.Sprintf("%s %s %s", kind, n, k))
					}
				}
			}
		}
		for _, p := range append(slices.Clone(l.Bad), l.Odd...) {
			if f := strings.Fields(strings.NewReplacer(`"`, "", ". ", " ").Replace(strings.ToLower(c.file[p.Line-1]))); p.Name != "" && !slices.Contains(f, p.Name) || p.Name == "" && len(f) > 1 && slices.Contains(all, f[1]) {
				t.Errorf("%s: %s is said to be of %q", name, p, p.Name)
			}
		}
		for _, p := range l.Bad {
			got.bad = append(got.bad, p.String())
		}
		for _, p := range l.Odd {
			got.odd = append(got.odd, p.String())
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		if l.Empty() != (len(l.Servers)+len(l.Agents) == 0) {
			t.Errorf("%s: empty: %v", name, l.Empty())
		}
	}
	// Somebody who was put out is known, and has no key that counts.
	l := Read([]byte(line("agent", app02, none)))
	if m, ok := l.Agents[app02]; !ok || m.Key != nil || l.Has(keys.Agent, app02, keys.Hash{}) || l.Empty() {
		t.Errorf("%v", l)
	}
}

// However often a name is there, the server can say what is wrong with its list in a few lines. And ten times as many lines take about ten
// times as long, not a hundred times: how long that is, depends on the computer.
func TestReadMany(t *testing.T) {
	took := func(n int) (d time.Duration) {
		same := strings.Repeat(line("agent", app01, "a1")+"\n", n)
		var each, few []Machine // with a key each, and with 12 keys for all
		for i := range n {
			each = append(each, machine(t, line("agent", fmt.Sprintf("a%d.example.com", i), fmt.Sprint(i))))
			few = append(few, machine(t, line("agent", fmt.Sprintf("a%04d.example.com", i), fmt.Sprint(i%12))))
		}
		begin := time.Now()
		l := Read([]byte(same))
		out, _, err := Add(nil, each, Here{}, false)
		again, done, err2 := Add(out, each, Here{}, false)
		_, _, err3 := Add(nil, few, Here{}, true)
		d = time.Since(begin)
		if len(l.Bad) != 1 || len(l.Bad[0].Msg) > 200 {
			t.Errorf("%d problems, the first %.300s", len(l.Bad), l.Bad[0])
		}
		if err != nil || err2 != nil || len(done) != n || len(again) != len(out) {
			t.Errorf("%v, %v", err, err2)
		}
		var no *RefusedError
		if !errors.As(err3, &no) || len(no.Why) != Most+1 || !strings.HasPrefix(no.Why[0], "a0000.example.com, a0012.example.com, ") ||
			!strings.Contains(no.Why[0], fmt.Sprintf(", a0108.example.com and %d more would have the same key here", n/12-Most)) || no.Why[Most] != "and 2 more keys that several machines would have" {
			t.Errorf("many with the same keys: %.2000v", err3)
		}
		return d
	}
	var ten time.Duration
	for range 10 {
		ten += took(900)
	}
	if all := took(9000); all > 4*ten+time.Second/10 {
		t.Errorf("9,000 lines took %s, and ten times 900 took %s", all, ten)
	}
}

// Whatever a file has, a machine counts only by a line that is there and says just that, and what else there is changes nothing about it
// but for a second line with its name, or the server's key.
func FuzzRead(f *testing.F) {
	f.Add(line("agent", app01, "a1")+"\n"+line("server", upkeep01, "s1")+"\nagent x", "agent "+app02+" none")
	f.Add("# x\r\n\r\n"+line("agent", app01, "a1"), line("agent", app01, "a1"))
	f.Fuzz(func(t *testing.T, file, more string) {
		has := func(file string, m Machine) bool {
			return slices.ContainsFunc(strings.Split(file, "\n"), func(l string) bool { p, err := ParseLine(l); return err == nil && p.same(m) })
		}
		l := Read([]byte(file))
		for _, m := range append(slices.Clone(l.Servers), values(l)...) {
			if !has(strings.TrimPrefix(file, "\ufeff"), m) {
				t.Errorf("%s counts, and has no such line", m)
			}
			if m.Key != nil && !l.Has(m.Kind, m.Name, *m.Key) {
				t.Errorf("%s does not count", m)
			}
			if again, err := ParseLine(m.String()); err != nil || !again.same(m) {
				t.Errorf("%s, written and read again: %v, %v", m, again, err)
			}
		}
		if strings.HasSuffix(file, "\n") {
			l2 := Read([]byte(file + more))
			for _, m := range l.Servers {
				if !l2.Has(m.Kind, m.Name, *m.Key) {
					t.Errorf("%s does not count any more after %q", m, more)
				}
			}
			for name, m := range l.Agents {
				if got, ok := l2.Agents[name]; ok && !got.same(m) {
					t.Errorf("%s is %s after %q", m, got, more)
				}
			}
		}
	})
}

func values(l *List) []Machine {
	var all []Machine
	for _, m := range l.Agents {
		all = append(all, m)
	}
	return all
}
