package server

import (
	"os"
	"regexp"
	"testing"
)

// The page's script has none of the ways in which text becomes markup or a program, and neither has the demo's. Nor any to
// reach another host that its content security policy lets through and the browser tests cannot see.
func TestPageWritesText(t *testing.T) {
	for _, file := range []string{"page/page.js", "../../website/demo/demo.js"} {
		js, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if m := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|setHTML|srcdoc|DOMParser|createContextualFragment|document\.write|\beval\(|new Function|javascript:|\bset(?:Timeout|Interval)\(\s*["'\x60]|dns-prefetch|preconnect|RTCPeerConnection`).Find(js); m != nil {
			t.Errorf("%s has %s", file, m)
		}
	}
}
