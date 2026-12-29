package agentconfig

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	checkedRun = "run: [/usr/libexec/upkeep/jobs/dnf-check]"
	checkedJob = "/usr/libexec/upkeep/jobs/checked"
)

// expand writes out a tree's aliases and merges as YAML 1.1 says: a key given in the mapping itself wins, then the first of the
// merged ones.
func expand(n *yaml.Node) *yaml.Node {
	n = resolveAlias(n)
	out := &yaml.Node{Kind: n.Kind, Tag: n.Tag, Value: n.Value, Style: n.Style &^ yaml.TaggedStyle}
	if n.Kind != yaml.MappingNode {
		for _, e := range n.Content {
			out.Content = append(out.Content, expand(e))
		}
		return out
	}
	have := map[string]bool{}
	put := func(k, v *yaml.Node) {
		if !have[k.Value] {
			have[k.Value] = true
			out.Content = append(out.Content, k, v)
		}
	}
	var from []*yaml.Node
	for i := 0; i < len(n.Content); i += 2 {
		if k, v := n.Content[i], resolveAlias(n.Content[i+1]); k.Value != "<<" {
			put(expand(k), expand(v))
		} else if v.Kind == yaml.SequenceNode {
			from = append(from, v.Content...)
		} else {
			from = append(from, v)
		}
	}
	for _, f := range from {
		m := expand(f)
		for i := 0; i < len(m.Content); i += 2 {
			put(m.Content[i], m.Content[i+1])
		}
	}
	return out
}

// What Parse gives for merges is what the same config says when it is written out without them.
func TestMergesWrittenOut(t *testing.T) {
	const run = checkedRun
	for name, jobs := range map[string]string{
		"two sources with parts of one key": "  a: &a\n    remote_limit: {min_interval: 16h}\n    steps: &s [{name: a, lease: false, " + run + ", retry: {every: 5s}}]\n" +
			"  b: &b\n    remote_limit: {window: \"22:00-06:00\"}\n    steps: *s\n  c:\n    <<: [*a, *b]\n",
		"own key and a merged part": "  a: &a\n    remote_limit: {min_interval: 16h}\n    steps: [{name: a, lease: false, " + run + "}]\n" +
			"  c:\n    <<: *a\n    remote_limit: {window: \"22:00-06:00\"}\n",
		"a merge in a merge": "  a: &a\n    remote: false\n    steps: [{name: a, lease: false, " + run + "}]\n" +
			"  b: &b\n    <<: *a\n    remote: true\n  c:\n    <<: [*b, *a]\n  d:\n    <<: *b\n    remote_limit: {min_interval: 16h}\n",
		"steps": "  a:\n    steps:\n      - &one {name: a, lease: false, " + run + ", timeout: 5m, retry: {every: 5s, for: 10s}}\n" +
			"      - {<<: *one, name: b, lease: false, retry: {every: 7s}}\n      - {name: c, lease: false, <<: [{retry: {for: 20s}}, *one]}\n",
		"the merge key first and last": "  a: &a\n    remote: false\n    steps: [{name: a, lease: false, " + run + "}]\n  b: {<<: *a, remote: true}\n  c: {remote: true, <<: *a}\n",
	} {
		t.Run(name, func(t *testing.T) {
			text := base[:strings.Index(base, "jobs:")] + "jobs:\n" + jobs
			got, err := Parse([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			var root yaml.Node
			if err := yaml.Unmarshal([]byte(text), &root); err != nil {
				t.Fatal(err)
			}
			plain, err := yaml.Marshal(expand(root.Content[0]))
			if err != nil {
				t.Fatal(err)
			}
			want, err := Parse(plain)
			if err != nil {
				t.Fatalf("%v\n%s", err, plain)
			}
			got.Text, want.Text = "", ""
			if !reflect.DeepEqual(got, want) {
				t.Errorf("another config than when it is written out:\n%s", plain)
			}
		})
	}
}

// The largest configs that are read, in shapes that are deep or long, are refused or read within a few seconds.
func TestLargeShapes(t *testing.T) {
	fill := func(s string) string { return strings.Repeat(s, (MaxSize-len(base)-200)/len(s)) }
	var jobs strings.Builder
	for i := 0; jobs.Len() < MaxSize-len(base)-200; i++ {
		fmt.Fprintf(&jobs, "  j%d: {steps: []}\n", i)
	}
	for name, text := range map[string]string{
		"brackets":      "checks: " + fill("["),
		"braces":        "checks: " + fill("{"),
		"dashes":        "checks:\n  " + fill("- "),
		"question":      "checks:\n  " + fill("? "),
		"comments":      base + fill("# x\n"),
		"long comment":  base + "#" + fill("x"),
		"anchors":       "checks:\n" + fill("  - &a [/x]\n"),
		"unknown keys":  fill("abcdefgh: 1\n"),
		"a long key":    fill("k") + ": 1\n",
		"jobs":          base + jobs.String(),
		"a long scalar": "agent_name: \"" + fill("\\x41") + "\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Now()
			_, err := Parse([]byte(text))
			took := time.Since(began)
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			t.Logf("%v, %d bytes of message", took.Round(time.Millisecond), len(msg))
			if took > 5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// withRun is base with another command in the job check.
func withRun(t *testing.T, run string) *Config {
	t.Helper()
	if !strings.Contains(base, checkedRun) {
		t.Fatal("base has changed")
	}
	c, err := Parse([]byte(strings.Replace(base, checkedRun, "run: "+run, 1)))
	if err != nil {
		t.Fatalf("%s: %v", run, err)
	}
	return c
}

// A small config takes little work to refuse, whatever is in it: here, many keys where one value belongs. The same key many
// times over once took memory by the square of their number, and different ones the time.
func TestRefusingTakesLittle(t *testing.T) {
	const n = 2000
	text := "version: 1\nagent_name: {" + strings.Repeat("a, ", n) + "a: 1}\n"
	allocs := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, err := Parse([]byte(text)); err == nil {
				b.Fatal("accepted")
			}
		}
	})
	if got := allocs.AllocedBytesPerOp(); got > 50<<20 {
		t.Errorf("a config of %d KB takes %d MB to refuse", len(text)>>10, got>>20)
	}
	var b strings.Builder
	b.WriteString("version: 1\nagent_name: {")
	for i := range 40_000 {
		fmt.Fprintf(&b, "k%d, ", i)
	}
	b.WriteString("a: 1}\n")
	began := time.Now()
	_, err := Parse([]byte(b.String()))
	if err == nil || !strings.Contains(err.Error(), "agent_name: expected a single value, got keys and their values (line 2)") {
		t.Errorf("got %.200v", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("a config of %d KB takes %v to refuse", b.Len()>>10, took)
	}
}

// A tag says that the value stands for something else than its text, and the agent goes by the text. So a config with one is
// refused, wherever it is. !!str says what the agent does anyway, and some programs write !!merge in front of <<.
func TestTags(t *testing.T) {
	for _, run := range []string{
		"[/usr/libexec/upkeep/jobs/dnf-check, !secret name]",
		"[/usr/libexec/upkeep/jobs/dnf-check, !!binary aGVsbG8=]",
		"!reference [/usr/libexec/upkeep/jobs/dnf-check]",
		"[/usr/libexec/upkeep/jobs/dnf-check, !<x:%0ay> name]",
		"[/usr/libexec/upkeep/jobs/dnf-check]\n        !secret timeout: 5m",
	} {
		_, err := Parse([]byte(strings.Replace(base, checkedRun, "run: "+run, 1)))
		if err == nil || !strings.Contains(err.Error(), "has a tag, which begins with !, and the agent acts on no tags") {
			t.Errorf("%s: got %v", run, err)
		}
	}
	if _, err := Parse([]byte("checks:\n  - [/x, !secret name]\n" + base)); err == nil || !strings.Contains(err.Error(), "line 2 has a tag") {
		t.Errorf("in a part that no job uses: got %v", err)
	}
	c := withRun(t, "[/usr/libexec/upkeep/jobs/dnf-check, !!str 8443]")
	if got := c.Jobs["check"].Steps[0].Run[0][1]; got != "8443" {
		t.Errorf("!!str: got %q", got)
	}
	if _, err := Parse([]byte(strings.Replace(mergeConfig, "<<: *check", "!!merge <<: *check", 1))); err != nil {
		t.Errorf("!!merge: %v", err)
	}
}

// A key or a part of a list with no value is refused, also when it has that through an alias of an empty value.
func TestNoValueThroughAlias(t *testing.T) {
	for _, key := range []string{"remote", "remote_limit"} {
		given := map[string]string{"remote": "false", "remote_limit": "{min_interval: 16h}"}[key]
		text := base + "  one:\n    <<: {" + key + ": &nothing ~}\n    " + key + ": " + given + "\n    steps: [{name: a, lease: false, " + checkedRun + "}]\n" +
			"  two:\n    " + key + ": *nothing\n    steps: [{name: a, lease: false, " + checkedRun + "}]\n"
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "jobs.two."+key+": has no value") {
			t.Errorf("%s: got %v", key, err)
		}
	}
	text := base + "  one:\n    <<: {remote: &nothing ~}\n    remote: false\n    steps: [{name: a, lease: false, " + checkedRun + "}, *nothing]\n"
	if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "jobs.one.steps[1]: has no value") {
		t.Errorf("a step: got %v", err)
	}
}
