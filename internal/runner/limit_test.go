package runner

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// wrote gives a runner with a run whose commands have written this.
func wrote(t *testing.T, texts ...string) (*Runner, RunID) {
	t.Helper()
	r, run := &Runner{spool: t.TempDir()}, RunID{"patch", 15}
	if err := os.Mkdir(r.Dir(run), 0o700); err != nil {
		t.Fatal(err)
	}
	for i, text := range texts {
		if err := os.WriteFile(r.base(run, i+1)+".out", []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r, run
}

func (r *Runner) out(t *testing.T, run RunID, n int) string {
	t.Helper()
	b, err := os.ReadFile(r.base(run, n) + ".out")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTrim(t *testing.T) {
	a, b, c := strings.Repeat("a", 1000), strings.Repeat("b", 1000), strings.Repeat("c", 1000)
	note := func(size string) string {
		return "\n[upkeep: " + size + " of output was cut here: see runs.max_output]\n"
	}
	for name, tc := range map[string]struct {
		limit int64
		wrote []string
		keeps []string // nil for all of it
		cut   int64
	}{
		"no limit":                {0, []string{a, b}, nil, 0},
		"just enough":             {2000, []string{a, b}, nil, 0},
		"too little over to tell": {2000 - minGap + 1, []string{a, b}, nil, 0},
		"one file":                {600, []string{a}, []string{a[:300] + note("400B") + a[:300]}, 400},
		"the end of one and the start of the next": {1000, []string{a, b}, []string{a[:500] + note("500B"), note("500B") + b[:500]}, 1000},
		"the one in the middle":                    {2000, []string{a, b, c}, []string{a, note("1000B"), c}, 1000},
		"short ones in the middle stay":            {2000, []string{a, "b", b, "b\n", c}, []string{a, "b", note("1000B"), "b\n", c}, 1000},
		"a command without output":                 {600, []string{"", a, ""}, []string{"", a[:300] + note("400B") + a[:300], ""}, 400},
	} {
		t.Run(name, func(t *testing.T) {
			r, run := wrote(t, tc.wrote...)
			if tc.keeps == nil {
				tc.keeps = tc.wrote
			}
			// The second time is after a crash: until Trimmed the old files are there, and it is safe to do again.
			for range 2 {
				if cut, err := r.Trim(run, tc.limit); err != nil || cut != tc.cut {
					t.Fatalf("cut %d, %v; want %d", cut, err, tc.cut)
				}
				for i, text := range tc.wrote {
					if got := r.out(t, run, i+1); got != text {
						t.Errorf("file %d has changed before Trimmed", i+1)
					}
				}
			}
			if n, err := r.Last(run); n != len(tc.wrote) || err != nil {
				t.Errorf("Last = %d, %v", n, err)
			}
			for range 2 {
				if err := r.Trimmed(run); err != nil {
					t.Fatal(err)
				}
				for i, want := range tc.keeps {
					if got := r.out(t, run, i+1); got != want {
						t.Errorf("file %d: got %q\nwant %q", i+1, got, want)
					}
				}
			}
			if left, _ := filepath.Glob(r.Dir(run) + "/*.cut"); len(left) > 0 {
				t.Errorf("left: %q", left)
			}
		})
	}
}

// A file that can't be written leaves everything as it was.
func TestTrimFails(t *testing.T) {
	a := strings.Repeat("a", 1000)
	r, run := wrote(t, a, a)
	if err := os.Mkdir(r.base(run, 2)+".cut", 0o700); err != nil {
		t.Fatal(err)
	}
	if cut, err := r.Trim(run, 1000); err == nil || cut != 0 {
		t.Errorf("cut %d, %v", cut, err)
	}
	if err := r.Trimmed(run); err != nil || r.out(t, run, 1) != a || r.out(t, run, 2) != a {
		t.Errorf("a file has changed, %v", err)
	}
}

// follows plays follow for the last file of a run: it looks after each piece that a command writes.
func follows(t *testing.T, r *Runner, run RunID, n int, limit, from int64, late bool) *tail {
	t.Helper()
	all, err := r.output(run, n, limit)
	if err != nil {
		t.Fatal(err)
	}
	tl := &tail{path: r.base(run, n) + ".out", next: from, late: late, all: all}
	t.Cleanup(tl.close)
	return tl
}

func freed(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte{0})
}

// While the command writes, the middle goes, also that of the commands before it. Whoever follows the command sees every
// line of it, and after a restart of the agent what is still there.
func TestLimitWhileItWrites(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	r, run := wrote(t, strings.Repeat(line, 100), "")
	path := r.base(run, 2) + ".out"
	o := outFile{t, path}
	tl := follows(t, r, run, 2, 10000, 0, false)
	for i := range 100 {
		o.write(fmt.Sprintf("%099d\n", i))
		if got := texts(read(t, tl, i == 99)); len(got) != 1 || got[0] != fmt.Sprintf("%099d", i) {
			t.Fatalf("line %d: %q", i, got)
		}
		if first, second := freed(t, r.base(run, 1)+".out"), freed(t, path); first != min(100*(i+1), 5000) && 100*(i+1) >= minGap ||
			second != max(0, 100*(i+1)-5000) && 100*(i+1) >= 5000+minGap {
			t.Fatalf("after line %d, %d bytes of the first file and %d of the second are freed", i, first, second)
		}
	}
	lines := read(t, follows(t, r, run, 2, 10000, 0, true), true)
	if len(lines) != 51 || lines[0].Text != "[upkeep: 4.9KB of output was cut here: see runs.max_output]" || lines[0].Next != 5000 || !lines[0].CaughtUp ||
		lines[1].Text != fmt.Sprintf("%099d", 50) {
		t.Errorf("%d lines, first %+v", len(lines), lines[0])
	}
	// From the middle of what was cut, as a server that had got that far.
	if again := read(t, follows(t, r, run, 2, 10000, 4000, true), true); !slices.Equal(texts(again[1:]), texts(lines[1:])) || !strings.Contains(again[0].Text, "1000B") {
		t.Errorf("%+v", again[0])
	}
	if cut, err := r.Trim(run, 10000); err != nil || cut != 10000 {
		t.Fatalf("cut %d, %v", cut, err)
	}
	if err := r.Trimmed(run); err != nil || freed(t, r.base(run, 1)+".out") != 0 || freed(t, path) != 0 {
		t.Errorf("zeros are left, %v", err)
	}
}

// A script that loops may write faster than the agent can read. What is in the middle by then isn't read any more.
func TestLimitBehind(t *testing.T) {
	r, run := wrote(t, "start of a li")
	o := outFile{t, r.base(run, 1) + ".out"}
	tl := follows(t, r, run, 1, 2000, 0, false)
	read(t, tl, false)
	o.write("ne\n" + strings.Repeat("y\n", 10000))
	got := texts(read(t, tl, false))
	if len(got) != 1+492+1+500 || got[0] != "start of a line" || got[493] != "[upkeep: 17.6KB of output was cut here: see runs.max_output]" || got[494] != "y" {
		t.Fatalf("%d lines: %.200q", len(got), got)
	}
	// Then it writes a lot again: from the middle of a line on, which it had begun.
	o.write("unfinished")
	read(t, tl, false)
	o.write(strings.Repeat("z\n", 10000))
	if got := texts(read(t, tl, true)); len(got) != 502 || got[0] != "unfinished" || !strings.Contains(got[1], " was cut here") || got[2] != "z" {
		t.Errorf("%d lines: %.200q", len(got), got)
	}
}

// A command may empty its own output, as with ">/dev/stdout". The disk isn't to fill up after that either.
func TestLimitOfAFileThatWasEmptied(t *testing.T) {
	r, run := wrote(t, strings.Repeat("x", 10000))
	path := r.base(run, 1) + ".out"
	o, all := outFile{t, path}, follows(t, r, run, 1, 2000, 0, false).all
	if g := all.grown(10000); g.from != 1000 || g.to != 9000 || freed(t, path) != 8000 {
		t.Errorf("%+v, %d bytes freed", g, freed(t, path))
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	all.grown(0)
	o.write(strings.Repeat("x", 9000))
	if g := all.grown(9000); g.from != 1000 || g.to != 8000 || freed(t, path) != 7000 {
		t.Errorf("%+v, %d bytes freed", g, freed(t, path))
	}
}

// Whatever the commands write, and whenever the agent looks: nothing of the first half of the limit is lost and nothing
// of the last, and every file says how much is missing from it.
func TestLimitOfRandomRuns(t *testing.T) {
	told := regexp.MustCompile(`\n\[upkeep: [0-9.]+[KB]+ of output was cut here: see runs\.max_output\]\n`)
	for seed := range uint64(300) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		limit := 2 * (500 + rnd.Int64N(3000))
		r, run := wrote(t)
		var wrote []string
		for n := 1; n <= 1+rnd.IntN(8); n++ {
			o := outFile{t, r.base(run, n) + ".out"}
			o.write("")
			tl := follows(t, r, run, n, limit, 0, false)
			text := ""
			for range rnd.IntN(6) {
				var b strings.Builder
				for range rnd.IntN(60) {
					fmt.Fprintf(&b, "%d:%d:%d ", seed, n, b.Len()+len(text))
				}
				o.write(b.String())
				text += b.String()
				if rnd.IntN(3) > 0 {
					read(t, tl, false)
				}
			}
			read(t, tl, true)
			wrote = append(wrote, text)
		}
		all, missing := strings.Join(wrote, ""), 0
		cut, err := r.Trim(run, limit)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Trimmed(run); err != nil {
			t.Fatal(err)
		}
		start := 0
		for i, text := range wrote {
			got := r.out(t, run, i+1)
			if strings.ContainsRune(got, 0) {
				t.Fatalf("seed %d: file %d has zeros", seed, i+1)
			}
			if parts := told.Split(got, -1); got != text {
				if len(parts) != 2 || !strings.HasPrefix(text, parts[0]) || !strings.HasSuffix(text, parts[1]) {
					t.Fatalf("seed %d: file %d: got %q\nof %q", seed, i+1, got, text)
				}
				from, to := start+len(parts[0]), start+len(text)-len(parts[1])
				if int64(from) < limit/2 || int64(to) > int64(len(all))-limit/2 {
					t.Fatalf("seed %d: %d to %d was cut of %d, with a limit of %d", seed, from, to, len(all), limit)
				}
				missing += to - from
			}
			start += len(text)
		}
		if over := int64(len(all)) - limit; int64(missing) != cut || cut > max(0, over) || cut < over-int64(len(wrote))*minGap {
			t.Fatalf("seed %d: %d is missing, Trim said %d, and it was %d over", seed, missing, cut, over)
		}
	}
}

// The blocks really go, and the file keeps its size.
func TestLimitFreesTheDisk(t *testing.T) {
	r, run := wrote(t, strings.Repeat("x", 4<<20))
	path := r.base(run, 1) + ".out"
	follows(t, r, run, 1, 128<<10, 0, false).all.grown(4 << 20)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if on := fi.Sys().(*syscall.Stat_t).Blocks * 512; fi.Size() != 4<<20 || on > 512<<10 {
		t.Errorf("%d bytes, %d on the disk", fi.Size(), on)
	}
}
