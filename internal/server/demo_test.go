package server

import (
	"bytes"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The demo is the page itself, on a made-up API (decision 64). A difference is one that somebody made by hand.
func TestDemoIsThePage(t *testing.T) {
	const demo = "../../website/demo/"
	// The server's policy, but nothing goes out. A <meta> cannot have frame-ancestors.
	rec := httptest.NewRecorder()
	pageHeaders(rec)
	policy := strings.NewReplacer("connect-src 'self'", "connect-src 'none'", "form-action 'self'", "form-action 'none'", "; frame-ancestors 'none'", "").
		Replace(rec.Header().Get("Content-Security-Policy"))
	files, err := os.ReadDir("page")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := f.Name()
		if name == "said.html" { // the answer to a sign-in, which the demo has none of
			continue
		}
		want, err := pageFiles.ReadFile("page/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "index.html" {
			charset, script := `<meta charset="utf-8">`+"\n", `<script src="page.js" defer></script>`+"\n"
			for _, line := range []string{charset, script} {
				if strings.Count(string(want), line) != 1 {
					t.Fatalf("page/index.html does not have the line %s once, to which make demo adds one", strings.TrimSpace(line))
				}
			}
			want = []byte(strings.NewReplacer(charset, charset+`<meta http-equiv="Content-Security-Policy" content="`+policy+`">`+"\n",
				script, `<script src="demo.js" defer></script>`+"\n"+script).Replace(string(want)))
		}
		if got, err := os.ReadFile(demo + name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("website/demo/%s is not the server's page: change internal/server/page/, and run make demo (%v)", name, err)
		}
	}
	copies, err := os.ReadDir(demo)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range copies {
		if _, err := pageFiles.ReadFile("page/" + f.Name()); err != nil && f.Name() != "demo.js" {
			t.Errorf("website/demo/%s is not in internal/server/page/ any more: remove it", f.Name())
		}
	}
}
