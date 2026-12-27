package agentconfig

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration is a length of time written as a number and a unit: 30s, 15m, 2h, or 30d for days.
type Duration struct {
	time.Duration
	set bool // written in the file, as opposed to a default
}

// UnmarshalYAML reads 30s, 15m, 2h, 1h30m or 30d.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return typeError(n, "a length of time is a single value, such as 30s, 15m, 2h or 30d")
	}
	v, err := parseDuration(n.Value)
	if err != nil {
		return typeError(n, err.Error())
	}
	d.Duration, d.set = v, true
	return nil
}

// IsSet says whether the file gave the value.
func (d Duration) IsSet() bool { return d.set }

func (d *Duration) orDefault(def time.Duration) {
	if !d.set {
		d.Duration = def
	}
}

// String writes the duration as it would be written in the config: 30d, 2h, 1h30m, 45s.
func (d Duration) String() string {
	v := d.Duration
	if v != 0 && v%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(v/(24*time.Hour)), 10) + "d"
	}
	s := v.String()
	s = strings.Replace(s, "m0s", "m", 1)
	s = strings.Replace(s, "h0m", "h", 1)
	return s
}

func parseDuration(s string) (time.Duration, error) {
	bad := fmt.Errorf("%q is not a length of time: use a number and a unit, such as 30s, 15m, 2h or 30d", s)
	if s == "" {
		return 0, bad
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil {
			return 0, bad
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil || v < 0 {
		return 0, bad
	}
	return v, nil
}

// Size is a number of bytes written with a unit: 512KB, 5MB or 1GB. A KB is 1024 bytes.
type Size struct {
	Bytes int64
	set   bool
}

// UnmarshalYAML reads 5MB, 512KB, 1GB or 100B.
func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return typeError(n, "a size is a single value, such as 512KB or 5MB")
	}
	v, err := parseSize(n.Value)
	if err != nil {
		return typeError(n, err.Error())
	}
	s.Bytes, s.set = v, true
	return nil
}

func (s Size) String() string {
	switch b := s.Bytes; {
	case b != 0 && b%(1<<30) == 0:
		return strconv.FormatInt(b>>30, 10) + "GB"
	case b != 0 && b%(1<<20) == 0:
		return strconv.FormatInt(b>>20, 10) + "MB"
	case b != 0 && b%(1<<10) == 0:
		return strconv.FormatInt(b>>10, 10) + "KB"
	default:
		return strconv.FormatInt(b, 10) + "B"
	}
}

// About is the size as a person reads it, such as 1.2GB.
func (s Size) About() string {
	for _, u := range []struct {
		name  string
		bytes int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}} {
		if s.Bytes >= u.bytes {
			return strings.TrimSuffix(strconv.FormatFloat(float64(s.Bytes)/float64(u.bytes), 'f', 1, 64), ".0") + u.name
		}
	}
	return s.String()
}

func parseSize(s string) (int64, error) {
	bad := fmt.Errorf("%q is not a size: use a number and a unit, such as 512KB, 5MB or 1GB", s)
	units := []struct {
		suffix string
		mult   int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			n, err := strconv.ParseInt(num, 10, 64)
			if err != nil || n < 0 || n > (1<<40)/u.mult {
				return 0, bad
			}
			return n * u.mult, nil
		}
	}
	return 0, bad
}
