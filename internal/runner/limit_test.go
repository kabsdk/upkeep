package runner

import (
	"bytes"
	"errors"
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
	a, b, c := strings.Repeat("a", 10000), strings.Repeat("b", 10000), strings.Repeat("c", 10000)
	const end = keptEnd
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
		"just enough":             {20000, []string{a, b}, nil, 0},
		"too little over to tell": {20000 - minGap + 1, []string{a, b}, nil, 0},
		"one file":                {6000, []string{a}, []string{a[:3000] + note("3.9KB") + a[:3000]}, 4000},
		"the one in the middle":   {20000, []string{a, b, c}, []string{a, note("5.8KB") + b[:end], c}, 10000 - end},
		"short ones in the middle stay": {20000, []string{a, "b", b, "b\n", c}, []string{a, "b", note("5.8KB") + b[:end], "b\n", c},
			10000 - end},
		"a command without output": {9000, []string{"", a, ""}, []string{"", a[:4500] + note("1000B") + a[:4500], ""}, 1000},
		"the end of one and the start of the next": {10000, []string{a, b}, []string{a[:5000] + note("904B") + a[:end], note("4.9KB") + b[:5000]},
			10000 - end},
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

// Somebody may have deleted the run's folder.
func TestTrimNothing(t *testing.T) {
	r, run := wrote(t)
	if err := os.Remove(r.Dir(run)); err != nil {
		t.Fatal(err)
	}
	if cut, err := r.Trim(run, 1000); err != nil || cut != 0 {
		t.Errorf("cut %d, %v", cut, err)
	}
}

// A file that cannot be written leaves everything as it was.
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
	all, err := r.following(run, n, limit)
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

// While the command writes, its middle goes. Of the command before it goes what is cut even if this one writes nothing.
// Whoever follows the command sees every line of it, and after a restart of the agent what is still there.
func TestLimitWhileItWrites(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	r, run := wrote(t, strings.Repeat(line, 140), "")
	path := r.base(run, 2) + ".out"
	o := outFile{t, path}
	tl := follows(t, r, run, 2, 10000, 0, false)
	for i := range 100 {
		o.write(fmt.Sprintf("%099d\n", i))
		if got := texts(read(t, tl, i == 99)); len(got) != 1 || got[0] != fmt.Sprintf("%099d", i) {
			t.Fatalf("line %d: %q", i, got)
		}
		if first, second := freed(t, r.base(run, 1)+".out"), freed(t, path); first != 4000 ||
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
	if cut, err := r.Trim(run, 10000); err != nil || cut != 14000-keptEnd {
		t.Fatalf("cut %d, %v", cut, err)
	}
	if err := r.Trimmed(run); err != nil || freed(t, r.base(run, 1)+".out") != 0 || freed(t, path) != 0 {
		t.Errorf("zeros are left, %v", err)
	}
}

// A script that loops may write faster than the agent can read. What is in the middle by then is not read any more.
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

// A command may empty its own output, as with ">/dev/stdout". The disk is not to fill up after that either.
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

// Then less of the commands before it is cut than it looked like for a while, and all the rest of them must be there.
func TestLimitAfterAFileWasEmptied(t *testing.T) {
	first := strings.Repeat("a", 18000)
	r, run := wrote(t, first, "")
	o, tl := outFile{t, r.base(run, 2) + ".out"}, follows(t, r, run, 2, 20000, 0, false)
	o.write(strings.Repeat("b", 100000))
	read(t, tl, false)
	read(t, follows(t, r, run, 2, 20000, 0, true), false) // the agent has restarted
	if err := os.Truncate(o.path, 0); err != nil {
		t.Fatal(err)
	}
	o.write("it failed\n")
	if cut, err := r.Trim(run, 20000); err != nil || cut != 0 || r.out(t, run, 1) != first {
		t.Errorf("%d cut, %v; of the first file %d bytes are zeros", cut, err, freed(t, r.base(run, 1)+".out"))
	}
}

// A script may leave files of its own in the folder. None of them is to count as output, or as a thousand commands.
func TestLimitWithOtherFiles(t *testing.T) {
	r, run := wrote(t, "a", "b")
	for _, name := range []string{"20261217.log", "2.out", "0x1.out", "run.json", "200000000.out"} {
		if err := os.WriteFile(filepath.Join(r.Dir(run), name), []byte("not output"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(syscall.Mkfifo(r.base(run, 3)+".out", 0o600), os.Mkdir(r.base(run, 4)+".out", 0o700)); err != nil {
		t.Fatal(err)
	}
	o, err := r.output(run, 5, 1000)
	if err != nil || len(o.files) != 3 || o.files[0].size+o.files[1].size != 2 || o.files[2] != (outputFile{path: r.base(run, 5) + ".out"}) {
		t.Errorf("%+v, %v", o, err)
	}
	if o, err := r.output(run, 200000000, 1000); err != nil || len(o.files) != 3 {
		t.Errorf("%+v, %v", o, err)
	}
}

// Whatever the commands write, and whenever the agent looks: nothing of the first half of the limit is lost, nothing of the
// last, and nothing of any command's end, and every file says how much is missing from it.
func TestLimitOfRandomRuns(t *testing.T) {
	told := regexp.MustCompile(`\n\[upkeep: [0-9.]+[KB]+ of output was cut here: see runs\.max_output\]\n`)
	for seed := range uint64(300) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		limit := 2 * (keptEnd + rnd.Int64N(9000))
		r, run := wrote(t)
		var wrote []string
		for n := 1; n <= 1+rnd.IntN(8); n++ {
			o := outFile{t, r.base(run, n) + ".out"}
			o.write("")
			tl := follows(t, r, run, n, limit, 0, false)
			text, empties := "", rnd.IntN(3) == 0
			for range rnd.IntN(6) {
				if empties && rnd.IntN(3) == 0 {
					if err := os.Truncate(o.path, 0); err != nil {
						t.Fatal(err)
					}
					text = ""
					tl.all.grown(0)
				}
				var b strings.Builder
				for range rnd.IntN(300) {
					fmt.Fprintf(&b, "%d:%d:%d ", seed, n, b.Len()+len(text))
				}
				o.write(b.String())
				text += b.String()
				if rnd.IntN(3) == 0 {
					continue
				}
				if empties { // then reading it fails
					tl.all.grown(int64(len(text)))
				} else {
					read(t, tl, false)
				}
			}
			if !empties {
				read(t, tl, true)
			}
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
			if end := text[max(0, len(text)-keptEnd):]; i < len(wrote)-1 && !strings.HasSuffix(got, end) {
				t.Fatalf("seed %d: file %d: the end of %q is missing:\n%q", seed, i+1, text, got)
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
		if over := int64(len(all)) - limit; int64(missing) != cut || cut > max(0, over) || cut < over-int64(len(wrote))*(minGap+keptEnd) {
			t.Fatalf("seed %d: %d is missing, Trim said %d, and it was %d over", seed, missing, cut, over)
		}
	}
}

// The blocks really go, and the file keeps its size. A file system frees only whole ones, and a script that loops slowly
// never writes one between two looks.
func TestLimitFreesTheDisk(t *testing.T) {
	for _, piece := range []int{4 << 20, 20000, 6000, 500} {
		r, run := wrote(t, "")
		path := r.base(run, 1) + ".out"
		o, all := outFile{t, path}, follows(t, r, run, 1, 128<<10, 0, false).all
		size := int64(0)
		for size < 4<<20 {
			o.write(strings.Repeat("x", piece))
			size += int64(piece)
			all.grown(size)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if on := fi.Sys().(*syscall.Stat_t).Blocks * 512; fi.Size() != size || on > 256<<10 {
			t.Errorf("in pieces of %d: %d bytes, %d on the disk", piece, fi.Size(), on)
		}
	}
}

// A script may leave files of its own in the run's folder, also with these names.
func TestTrimmedLeavesOtherFiles(t *testing.T) {
	r, run := wrote(t, "output")
	files := map[string]string{"report.cut": "the script's", "report.out": "the script's other one"}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(r.Dir(run), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Trimmed(run); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if b, err := os.ReadFile(filepath.Join(r.Dir(run), name)); err != nil || string(b) != text {
			t.Errorf("%s: %q, %v; want it as the script left it", name, b, err)
		}
	}
}
