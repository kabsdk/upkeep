package server

import (
	"bytes"
	"os"
	"testing"
)

// The demo is the page itself, on a made-up API (decision 64). A difference is one that somebody made by hand.
func TestDemoIsThePage(t *testing.T) {
	const demo = "../../website/demo/"
	for _, name := range []string{"index.html", "page.js", "page.css", "manrope.woff2", "manrope-LICENSE.txt"} {
		want, err := pageFiles.ReadFile("page/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "index.html" {
			script, mine := []byte(`<script src="page.js" defer></script>`), []byte("<script src=\"demo.js\" defer></script>\n")
			if bytes.Count(want, script) != 1 {
				t.Fatalf("page/index.html doesn't have %s once, before which demo.js goes", script)
			}
			want = bytes.Replace(want, script, append(mine, script...), 1)
		}
		if got, err := os.ReadFile(demo + name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("website/demo/%s isn't the server's page: change internal/server/page/, and run make demo (%v)", name, err)
		}
	}
}
