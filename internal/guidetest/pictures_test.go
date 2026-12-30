package guidetest

import (
	"encoding/xml"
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
	root := regexp.MustCompile(`(?ms)^:root\{.*?\}$`).FindString(css)
	rules := regexp.MustCompile(`(?m)^\.seq.*$`).FindAllString(css, -1)
	if root == "" || len(rules) < 5 {
		t.Fatalf("guide.css has %d lines for the pictures, and the colours %q", len(rules), root)
	}
	for _, line := range strings.Split(css, "\n") {
		if strings.Contains(line, ".seq") && !strings.HasPrefix(line, ".seq") {
			t.Errorf("make pictures takes only lines that begin with .seq, and guide.css has %q", line)
		}
	}
	const font = `svg{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","Noto Sans",Helvetica,Arial,sans-serif}`
	either := regexp.MustCompile(`light-dark\((#\w+),(#\w+)\)`)
	names := map[string]string{"why": "one-after-the-other", "a-failure": "a-check-fails"}
	for id, name := range names {
		_, guide, _ := strings.Cut(Section(t, id), "<svg ")
		guide, _, ok := strings.Cut(guide, "</svg>")
		size, drawn, both := strings.Cut(guide, "\n")
		if !ok || !both {
			t.Fatalf("the guide has no picture under #%s", id)
		}
		for scheme, colour := range map[string]string{"light": "$1", "dark": "$2"} {
			file := "docs/pictures/" + name + "-" + scheme + ".svg"
			style := either.ReplaceAllString(strings.Replace(root, "color-scheme:light dark;", "", 1), colour)
			if strings.Contains(style, "light-dark(") || strings.Contains(style, "color-scheme") {
				t.Errorf("guide.css has a colour that is not light-dark(#light,#dark): %s", style)
			}
			got := read(file)
			if got != `<svg xmlns="http://www.w3.org/2000/svg" `+size+"\n<style>\n"+style+"\n"+strings.Join(rules, "\n")+"\n"+font+"\n</style>\n"+drawn+"</svg>\n" {
				t.Errorf("%s is not the picture under #%s of the guide: run make pictures", file, id)
			}
			if err := xml.Unmarshal([]byte(got), new(struct{})); err != nil { // the guide is HTML, which forgives more
				t.Errorf("%s cannot be shown as an image: %v", file, err)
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
