package server

import (
	"regexp"
	"testing"
)

// The page's script has none of the ways in which text becomes markup or a program.
func TestPageWritesText(t *testing.T) {
	js, err := pageFiles.ReadFile("page/page.js")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|setHTML|srcdoc|DOMParser|createContextualFragment|document\.write|\beval\(|new Function|javascript:`).Find(js); m != nil {
		t.Errorf("page.js has %s", m)
	}
}
