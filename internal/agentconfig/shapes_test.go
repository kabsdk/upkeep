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
		"two sources with parts of one key": "  a: &a\n    remote_limit: {min_interval: 16h}\n    steps: &s [{name: a, " + run + ", retry: {every: 5s}}]\n" +
			"  b: &b\n    remote_limit: {window: \"22:00-06:00\"}\n    steps: *s\n  c:\n    <<: [*a, *b]\n",
		"own key and a merged part": "  a: &a\n    remote_limit: {min_interval: 16h}\n    steps: [{name: a, " + run + "}]\n" +
			"  c:\n    <<: *a\n    remote_limit: {window: \"22:00-06:00\"}\n",
		"a merge in a merge": "  a: &a\n    remote: false\n    steps: [{name: a, " + run + "}]\n" +
			"  b: &b\n    <<: *a\n    remote: true\n  c:\n    <<: [*b, *a]\n  d:\n    <<: *b\n    remote_limit: {min_interval: 16h}\n",
		"steps": "  a:\n    steps:\n      - &one {name: a, " + run + ", timeout: 5m, retry: {every: 5s, for: 10s}}\n" +
			"      - {<<: *one, name: b, retry: {every: 7s}}\n      - {name: c, <<: [{retry: {for: 20s}}, *one]}\n",
		"the merge key first and last": "  a: &a\n    remote: false\n    steps: [{name: a, " + run + "}]\n  b: {<<: *a, remote: true}\n  c: {remote: true, <<: *a}\n",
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
