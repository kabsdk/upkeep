// Package promtext writes metrics in Prometheus's text format, for the agent and the Upkeep server alike (decisions 41, 45
// and 62).
package promtext

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Builder collects a file's metrics, each with its help and type.
type Builder struct{ b strings.Builder }

// Metric adds a metric of a kind, such as gauge or counter, with its series: each the labels and the value, such as
// {upkeep_job="patch"} 1797584400.5. A metric without series is left out.
func (b *Builder) Metric(kind, name, help string, series ...string) {
	if len(series) == 0 {
		return
	}
	fmt.Fprintf(&b.b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	for _, s := range series {
		b.b.WriteString(name + s + "\n")
	}
}

// Gauge adds a gauge.
func (b *Builder) Gauge(name, help string, series ...string) {
	b.Metric("gauge", name, help, series...)
}

// Bytes is the file's content.
func (b *Builder) Bytes() []byte { return []byte(b.b.String()) }

// The metric that the agent and the Upkeep server both write.
const (
	CertificateExpiry     = "upkeep_certificate_expiry_timestamp_seconds"
	CertificateExpiryHelp = "When the certificate of this use, as the program has it now, expires."
)

// Labels writes pairs of names and values as Prometheus does: {name="value",...}.
func Labels(pairs ...string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pairs[i] + `="` + labelEscaper.Replace(pairs[i+1]) + `"`)
	}
	b.WriteByte('}')
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// Seconds is a time as Prometheus has it: Unix seconds, to the millisecond.
func Seconds(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

// Gone has the series that said that something is blocked go on at 0 for goneFor after that, also when what they are of is
// gone, such as a job that was taken out of the config. Without that, a block is the last that Prometheus hears of it, and an
// alert that holds on to a machine's last word rings when the machine goes silent.
type Gone struct{ blocked map[string]time.Time } // the labels, and when they were last said to be blocked

const goneFor = time.Hour

// Add gives the series, each its labels and a value, with those that are missing.
func (g *Gone) Add(series []string, now time.Time) []string {
	if g.blocked == nil {
		g.blocked = map[string]time.Time{}
	}
	there := map[string]bool{}
	for _, s := range series {
		i := strings.LastIndexByte(s, ' ')
		there[s[:i]] = true
		if s[i:] != " 0" {
			g.blocked[s[:i]] = now
		}
	}
	for _, l := range slices.Sorted(maps.Keys(g.blocked)) {
		switch {
		case now.Sub(g.blocked[l]) > goneFor:
			delete(g.blocked, l)
		case !there[l]:
			series = append(series, l+" 0")
		}
	}
	return series
}
