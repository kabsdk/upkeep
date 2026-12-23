package server

import (
	"os"
	"regexp"
	"testing"
)

// The page's script has none of the ways in which text becomes markup or a program, and neither has the demo's.
func TestPageWritesText(t *testing.T) {
	for _, file := range []string{"page/page.js", "../../website/demo/demo.js"} {
		js, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if m := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|setHTML|srcdoc|DOMParser|createContextualFragment|document\.write|\beval\(|new Function|javascript:`).Find(js); m != nil {
			t.Errorf("%s has %s", file, m)
		}
	}
}
