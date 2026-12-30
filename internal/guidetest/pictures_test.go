package guidetest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The README's pictures are the guide's (make pictures). GitHub shows them as images, which can load nothing, so each has its colours in it.
func TestReadmePictures(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("../..", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	readme, css := read("README.md"), read("website/guide.css")
	root := regexp.MustCompile(`(?s):root\{.*?\}`).FindString(css)
	colours := regexp.MustCompile(`(--\w+):light-dark\((#\w+),(#\w+)\)`).FindAllStringSubmatch(root, -1)
	rules := regexp.MustCompile(`(?m)^\.seq.*$`).FindAllString(css, -1)
	if len(colours) < 8 || len(rules) < 5 {
		t.Fatalf("guide.css has %d colours and %d lines for the pictures", len(colours), len(rules))
	}
	names := map[string]string{"why": "one-after-the-other", "a-failure": "a-check-fails"}
	for id, name := range names {
		_, guide, _ := strings.Cut(Section(t, id), "<svg ")
		guide, _, ok := strings.Cut(guide, "</svg>")
		size, drawn, both := strings.Cut(guide, "\n")
		if !ok || !both {
			t.Fatalf("the guide has no picture under #%s", id)
		}
		for i, scheme := range []string{"light", "dark"} {
			file := "docs/pictures/" + name + "-" + scheme + ".svg"
			got := read(file)
			if !strings.HasPrefix(got, `<svg xmlns="http://www.w3.org/2000/svg" `+size+"\n<style>\n") || !strings.HasSuffix(got, "\n</style>\n"+drawn+"</svg>\n") {
				t.Errorf("%s is not the picture under #%s of the guide: run make pictures", file, id)
			}
			for _, c := range colours {
				if want := c[1] + ":" + c[2+i] + ";"; !strings.Contains(got, want) {
					t.Errorf("%s does not have the guide's %s: run make pictures", file, want)
				}
			}
			for _, rule := range rules {
				if !strings.Contains(got, rule+"\n") {
					t.Errorf("%s does not have the guide's %s: run make pictures", file, rule)
				}
			}
			if strings.Contains(got, "light-dark(") || strings.Contains(got, "url(") || strings.Contains(got, "href") {
				t.Errorf("%s has something that an image on GitHub does not show", file)
			}
			if strings.Count(readme, `"`+file+`"`) != 1 {
				t.Errorf("the README does not show %s once", file)
			}
		}
	}
	if files, err := filepath.Glob("../../docs/pictures/*"); err != nil || len(files) != 2*len(names) {
		t.Errorf("docs/pictures/ has %d files, and the README shows %d (%v)", len(files), 2*len(names), err)
	}
}
