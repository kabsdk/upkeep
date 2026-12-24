// Package guidetest reads the guide, for the tests that play what it says.
package guidetest

import (
	"html"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Section is the HTML of one section of the guide.
func Section(t testing.TB, id string) string {
	t.Helper()
	b, err := os.ReadFile("../../website/index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, s, ok := strings.Cut(string(b), `<div class="sub" id="`+id+`">`)
	if !ok {
		t.Fatalf("the guide has no section %s", id)
	}
	s, _, _ = strings.Cut(s, `<div class="sub"`)
	s, _, _ = strings.Cut(s, "</section>")
	return s
}

var tag = regexp.MustCompile(`<[^>]*>`)

// Shown is HTML as a reader sees it.
func Shown(s string) string { return html.UnescapeString(tag.ReplaceAllString(s, "")) }

var drawn = regexp.MustCompile(`<rect class="(l|x)[^"]*" x="\d+" y="(\d+)" width="\d+" height="(\d+)"` +
	`|<path class="m( d)?" d="M(\d+) (\d+)H(\d+)"/>` +
	`|<text(?: class="b")? x="([\d.]+)" y="([\d.]+)"[^>]*>(.*?)</text>`)

// Picture is what the picture of a section says, from top to bottom: "ldap01: patch" for a box, and "ldap01 > ldap02: yes" for a line, with
// "directly" if it doesn't go through the server. What stands beside the yellow, or is in it, begins with "* ".
func Picture(t testing.TB, id string) []string {
	t.Helper()
	num := func(s string) float64 { n, _ := strconv.ParseFloat(s, 64); return n }
	type row struct {
		y         float64
		who, what string
	}
	var rows []row
	var yellow [][2]float64
	names, line, box := map[float64]string{}, false, false // whether the next text is of a line or of a box
	for _, m := range drawn.FindAllStringSubmatch(Section(t, id), -1) {
		switch {
		case m[1] == "l":
			yellow = append(yellow, [2]float64{num(m[2]), num(m[2]) + num(m[3])})
		case m[1] == "x":
			rows, line, box = append(rows, row{y: num(m[2])}), false, true
		case m[5] != "":
			to := names[num(m[7])+9] // the arrow's point is before the column
			if num(m[5]) > num(m[7]) {
				to = names[num(m[7])-9]
			}
			if m[4] != "" {
				to += " directly"
			}
			rows, line, box = append(rows, row{y: num(m[6]), who: names[num(m[5])] + " > " + to + ": "}), true, false
		case num(m[9]) < 38: // the names of the columns
			names[num(m[8])] = Shown(m[10])
		case box && names[num(m[8])] != "":
			r := &rows[len(rows)-1]
			r.who, r.what = names[num(m[8])]+": ", strings.TrimSpace(r.what+" "+Shown(m[10]))
		case line:
			rows[len(rows)-1].what, line = Shown(m[10]), false
		default:
			rows = append(rows, row{y: num(m[9]), what: Shown(m[10])})
		}
	}
	slices.SortStableFunc(rows, func(a, b row) int { return int(a.y - b.y) })
	var all []string
	for _, r := range rows {
		s := r.who + r.what
		if slices.ContainsFunc(yellow, func(b [2]float64) bool { return b[0] <= r.y && r.y <= b[1] }) {
			s = "* " + s
		}
		all = append(all, s)
	}
	if len(all) == 0 {
		t.Fatalf("section %s has no picture", id)
	}
	return all
}
