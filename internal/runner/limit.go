package runner

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
)

// output is all that a run's commands have written: their files, one after the other, as if they were one. Of that the run
// keeps the first and the last half of its limit, and the middle is cut, but for the end of each command's output: one that
// failed says why there. What is cut follows from the files' sizes alone, so nothing has to be remembered.
//
// While a command writes, the agent only gives the disk back the blocks of the middle. The file keeps its size, with a
// hole that reads as zeros, so the command can write on at its end. Once the run has ended, Trim writes the files anew, so
// nothing may be freed that is not cut in the end.
type output struct {
	limit int64 // 0 for none
	files []outputFile
}

type outputFile struct {
	path  string
	size  int64
	freed int64 // up to where its blocks were given back
}

// gap is what is cut of a file: from a byte on, up to another.
type gap struct {
	file     int
	from, to int64
}

const (
	// minGap is the smallest. A smaller one is not cut: the line that tells of it would be as long.
	minGap = 128
	// keptEnd is how much of the end of each command's output stays. Half the limit is never less, or what was freed while
	// the command was the last one could be too much.
	keptEnd = 4 << 10
	// freedBy is what is freed at once, at least. A file system only frees whole blocks, and a script may write less than
	// one between two looks.
	freedBy = 1 << 20
)

// note is the line where something was cut.
func (g gap) note() string {
	return "[upkeep: " + agentconfig.Size{Bytes: g.to - g.from}.About() + " of output was cut here: see runs.max_output]"
}

// output looks at the files of a run's commands, up to the one with the number last.
func (r *Runner) output(run RunID, last int, limit int64) (*output, error) {
	entries, err := os.ReadDir(r.Dir(run))
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // without a folder there is no output
		return nil, err
	}
	sizes := map[int]int64{last: 0}
	for _, e := range entries {
		number, isOut := strings.CutSuffix(e.Name(), ".out")
		n, err := strconv.Atoi(number)
		if !isOut || err != nil || n < 1 || n > last || r.base(run, n) != filepath.Join(r.Dir(run), number) || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		sizes[n] = fi.Size()
	}
	o := &output{limit: limit}
	for _, n := range slices.Sorted(maps.Keys(sizes)) {
		o.files = append(o.files, outputFile{path: r.base(run, n) + ".out", size: sizes[n]})
	}
	return o, nil
}

// following is the output while its last command may still write. Of the others it frees what is cut even if that one
// writes nothing. The rest waits until that one has ended: a command may empty its own file again.
func (r *Runner) following(run RunID, last int, limit int64) (*output, error) {
	o, err := r.output(run, last, limit)
	if err != nil {
		return nil, err
	}
	o.files[len(o.files)-1].size = 0
	for _, g := range o.gaps() {
		_ = o.files[g.file].free(g)
	}
	return o, nil
}

// gaps are what is to be cut. As the last file grows, they do too, but none ever starts elsewhere.
func (o *output) gaps() (all []gap) {
	total := int64(0)
	for _, f := range o.files {
		total += f.size
	}
	if o.limit <= 0 || total <= o.limit {
		return nil
	}
	first, last, start := o.limit/2, total-o.limit/2, int64(0)
	for i, f := range o.files {
		g := gap{i, max(0, first-start), last - start}
		if i < len(o.files)-1 {
			g.to = min(g.to, f.size-keptEnd)
		}
		if g.to-g.from >= minGap {
			all = append(all, g)
		}
		start += f.size
	}
	return all
}

// grown takes in how large the last file is now, and gives the disk back what is to be cut of it. It says what that is.
func (o *output) grown(size int64) (g gap) {
	if o == nil {
		return g
	}
	f := &o.files[len(o.files)-1]
	if size < f.size { // the command has emptied it
		f.freed = 0
	}
	f.size = size
	if all := o.gaps(); len(all) > 0 && all[len(all)-1].file == len(o.files)-1 {
		g = all[len(all)-1]
		_ = f.free(g)
	}
	return g
}

// free gives the disk back a gap. If that cannot be done, as on a file system that has no holes, it is cut when the run has
// ended.
func (f *outputFile) free(g gap) error {
	if f.freed >= g.to {
		return nil
	}
	from := max(g.from, f.freed/freedBy*freedBy) // the last piece again, now that it is whole
	file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	const keepSize, punchHole = 1, 2 // FALLOC_FL_
	if err := syscall.Fallocate(int(file.Fd()), keepSize|punchHole, from, g.to-from); err != nil {
		return err
	}
	f.freed = g.to
	return nil
}

// A new output file waits under this name until Trimmed puts it in place.
const cutExt = "cut"

// Trim writes the output files of a run that has ended anew, without the middle of what is over the limit, and says how
// much that is. The new files only take the old ones' place with Trimmed, and until then Trim can be called again. An
// error means that the files stay as they are.
func (r *Runner) Trim(run RunID, limit int64) (cut int64, err error) {
	last, err := r.Last(run)
	if err != nil {
		return 0, err
	}
	o, err := r.output(run, last, limit)
	if err != nil {
		return 0, err
	}
	var made []string
	for _, g := range o.gaps() {
		f := o.files[g.file]
		to := strings.TrimSuffix(f.path, "out") + cutExt
		made = append(made, to)
		if err := g.cut(f, to); err != nil {
			for _, path := range made {
				_ = os.Remove(path)
			}
			return 0, err
		}
		cut += g.to - g.from
	}
	if cut > 0 {
		err = durable.Sync(r.Dir(run))
	}
	return cut, err
}

func (g gap) cut(f outputFile, path string) error {
	old, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer old.Close()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, io.MultiReader(io.NewSectionReader(old, 0, g.from), strings.NewReader("\n"+g.note()+"\n"),
		io.NewSectionReader(old, g.to, f.size-g.to)))
	return errors.Join(err, file.Sync(), file.Close())
}

// Trimmed puts the files that Trim made in place. After a crash it can be called again.
func (r *Runner) Trimmed(run RunID) error {
	made, err := filepath.Glob(filepath.Join(r.Dir(run), "*."+cutExt))
	if err != nil {
		return err
	}
	for _, path := range made {
		if !fileName.MatchString(filepath.Base(path)) { // a script's own
			continue
		}
		if err := os.Rename(path, strings.TrimSuffix(path, cutExt)+"out"); err != nil {
			return err
		}
	}
	return durable.Sync(r.Dir(run))
}
