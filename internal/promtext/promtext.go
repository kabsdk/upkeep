// Package promtext writes metrics in the text format that node_exporter's textfile collector reads, for the agent and
// the Upkeep server alike (decisions 12, 41 and 45).
package promtext

import (
	"fmt"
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

// The metrics that the agent and the Upkeep server both write. On a machine that runs both, node_exporter reads the two
// files as one, and a name must have one help text there, or it keeps only one file's series.
const (
	CertificateExpiry     = "upkeep_certificate_expiry_timestamp_seconds"
	CertificateExpiryHelp = "When the certificate of this use, which the program read when it started, expires."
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
