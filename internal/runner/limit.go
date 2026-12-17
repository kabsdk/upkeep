package runner

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
)

// output is all that a run's commands have written: their files, one after the other, as if they were one. Of that the run
// keeps the first and the last half of its limit, and the middle is cut. What that is follows from the files' sizes alone,
// so nothing has to be remembered.
//
// While a command writes, the agent only gives the disk back the blocks of the middle. The file keeps its size, with a
// hole that reads as zeros, so the command can write on at its end. Once the run has ended, Trim writes the files anew.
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

// minGap is the smallest. A smaller one isn't cut: the line that tells of it would be as long.
const minGap = 128

// note is the line where something was cut.
func (g gap) note() string {
	return "[upkeep: " + agentconfig.Size{Bytes: g.to - g.from}.About() + " of output was cut here: see runs.max_output]"
}

// output looks at the files of a run's commands, up to the one with the number last.
func (r *Runner) output(run RunID, last int, limit int64) (*output, error) {
	o := &output{limit: limit}
	for n := 1; n <= last; n++ {
		f := outputFile{path: r.base(run, n) + ".out"}
		fi, err := os.Stat(f.path)
		if err == nil {
			f.size = fi.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		o.files = append(o.files, f)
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
		if g := (gap{i, max(0, first-start), min(f.size, last-start)}); g.to-g.from >= minGap {
			all = append(all, g)
		}
		start += f.size
	}
	return all
}

// grown takes in how large the last file is now, and gives the disk back what is to be cut. It says what that is of the
// last file.
func (o *output) grown(size int64) (g gap) {
	if o == nil || len(o.files) == 0 {
		return g
	}
	f := &o.files[len(o.files)-1]
	if size < f.size { // the command has emptied it
		f.freed = 0
	}
	f.size = size
	for _, now := range o.gaps() {
		// If it can't be freed, as on a file system that has no holes, it is cut when the run has ended.
		_ = o.files[now.file].free(now)
		if now.file == len(o.files)-1 {
			g = now
		}
	}
	return g
}

func (f *outputFile) free(g gap) error {
	from := max(g.from, f.freed)
	if from >= g.to {
		return nil
	}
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
		if err := os.Rename(path, strings.TrimSuffix(path, cutExt)+"out"); err != nil {
			return err
		}
	}
	return durable.Sync(r.Dir(run))
}
