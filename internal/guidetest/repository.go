package guidetest

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Repository calls each with every text that git has of this repository, but for the licences and what others' generators
// write. A copy without git's files is taken as it is.
func Repository(t testing.TB, each func(name, text string)) {
	t.Helper()
	names, err := inGit()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, name := range names {
		switch base := filepath.Base(name); {
		case strings.Contains(base, "LICENSE"), strings.HasSuffix(base, "_grpc.pb.go"), strings.HasSuffix(base, ".woff2"):
			continue
		}
		b, err := os.ReadFile(filepath.Join("../..", name))
		switch {
		case errors.Is(err, fs.ErrNotExist): // deleted, and git does not know it yet
			continue
		case err != nil:
			t.Error(err)
			continue
		case !utf8.Valid(b):
			t.Errorf("%s is no text: name its kind here, or write it in UTF-8", name)
			continue
		}
		n++
		each(name, string(b))
	}
	if n < 250 {
		t.Errorf("looked at %d files only", n)
	}
}

func inGit() ([]string, error) {
	if _, err := os.Lstat("../../.git"); err == nil {
		out, err := exec.Command("git", "-C", "../..", "ls-files", "-z").Output()
		return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), err
	}
	var names []string
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		name := filepath.ToSlash(strings.TrimPrefix(path, "../../"))
		switch {
		case err != nil:
			return err
		case d.IsDir() && slices.Contains([]string{".cache", "bin", "test/results"}, name):
			return fs.SkipDir
		case d.Type().IsRegular():
			names = append(names, name)
		}
		return nil
	})
	return names, err
}

const mark = `(?:\\?'|’|&rsquo;|&#(?:39|x27|8217|x2019);|&apos;)`

var short = regexp.MustCompile(`(?i)\b(?:[a-z]+n` + mark + `t|(?:it|that|there|here|what|who|how|where|when|why|he|she|let)` + mark + `s|` +
	`(?:i|you|we|they|he|she|it|that|there|who|what)` + mark + `(?:m|re|ve|ll|d)|(?:should|could|would|might|must)` + mark + `ve)\b`)

// Contractions are the short forms in a text, such as that of "do not".
func Contractions(text string) []string { return short.FindAllString(text, -1) }
