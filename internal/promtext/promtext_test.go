package promtext

import (
	"slices"
	"testing"
	"time"
)

func TestBuilder(t *testing.T) {
	var b Builder
	b.Gauge("a_seconds", "What a is.", Labels("x", `q"uote\back`+"\nline", "y", "2")+" 1.5")
	b.Gauge("b_seconds", "Left out, without series.")
	b.Metric("counter", "c_total", "How many.", " 3", Labels("z", "1")+" 4")
	want := `# HELP a_seconds What a is.
# TYPE a_seconds gauge
a_seconds{x="q\"uote\\back\nline",y="2"} 1.5
# HELP c_total How many.
# TYPE c_total counter
c_total 3
c_total{z="1"} 4
`
	if got := string(b.Bytes()); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestSeconds(t *testing.T) {
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{time.UnixMilli(1797588000500), "1797588000.5"},
		{time.UnixMilli(1797588000000), "1797588000"},
		{time.UnixMilli(1797588000001), "1797588000.001"},
	} {
		if got := Seconds(c.t); got != c.want {
			t.Errorf("Seconds(%d ms) = %s, want %s", c.t.UnixMilli(), got, c.want)
		}
	}
}

func TestGone(t *testing.T) {
	var g Gone
	at := time.UnixMilli(1797588000000)
	for _, c := range []struct {
		after     time.Duration
		say, want []string
	}{
		{0, []string{`x{a="1"} 5`, `x{a="2"} 0`, `x{a="3 0"} 7`}, []string{`x{a="1"} 5`, `x{a="2"} 0`, `x{a="3 0"} 7`}},
		{2 * time.Hour, []string{`x{a="1"} 5`, `x{a="3 0"} 0`}, []string{`x{a="1"} 5`, `x{a="3 0"} 0`}}, // it was there: 2 never blocked
		{2*time.Hour + time.Minute, nil, []string{`x{a="1"} 0`}},
		{3 * time.Hour, nil, []string{`x{a="1"} 0`}},
		{3*time.Hour + time.Second, nil, nil},
	} {
		if got := g.Add(c.say, at.Add(c.after)); !slices.Equal(got, c.want) {
			t.Errorf("after %s: %q", c.after, got)
		}
	}
}
