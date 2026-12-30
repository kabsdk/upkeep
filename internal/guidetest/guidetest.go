// Package guidetest reads the guide, for the tests that play what it says.
package guidetest

import (
	"html"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Page is one page of the guide.
type Page struct{ Name, Text string }

// Pages are the pages of the guide, in the order of its contents. all.html and 404.html have nothing of their own.
func Pages(t testing.TB) (all []Page) {
	t.Helper()
	const dir = "../../website/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	_, nav, _ := strings.Cut(read("all.html"), `<nav aria-label="Contents">`)
	nav, _, _ = strings.Cut(nav, "</nav>")
	for _, m := range regexp.MustCompile(`<a href="([^"#]+)"`).FindAllStringSubmatch(nav, -1) {
		all = append(all, Page{m[1], read(m[1])})
	}
	files, err := filepath.Glob(dir + "*.html")
	if err != nil || len(all) < 9 || len(files) != len(all)+2 {
		t.Fatalf("the contents have %d pages, and website/ has %d beside all.html and 404.html (%v)", len(all), len(files)-2, err)
	}
	return all
}

// All is what the pages of the guide say, without the header and the contents that each of them has.
func All(t testing.TB) string {
	t.Helper()
	var b strings.Builder
	for _, p := range Pages(t) {
		_, text, ok := strings.Cut(p.Text, "<main>\n")
		if !ok {
			t.Fatalf("%s has no <main>", p.Name)
		}
		b.WriteString(text)
	}
	return b.String()
}

// Section is the HTML of one section of the guide.
func Section(t testing.TB, id string) string {
	t.Helper()
	_, s, ok := strings.Cut(All(t), `<div class="sub" id="`+id+`"`)
	if !ok {
		t.Fatalf("the guide has no section %s", id)
	}
	_, s, _ = strings.Cut(s, ">") // after a data-find
	s, _, _ = strings.Cut(s, `<div class="sub"`)
	s, _, _ = strings.Cut(s, "</section>")
	return s
}

var tag = regexp.MustCompile(`<[^>]*>`)

// Shown is HTML as a reader sees it.
func Shown(s string) string { return html.UnescapeString(tag.ReplaceAllString(s, "")) }

// File is what the guide has a reader write into a file.
type File struct{ Mode, Text string }

var (
	block   = regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`)
	prompt  = regexp.MustCompile(`(?m)^[a-z0-9]*\$ `)
	written = regexp.MustCompile(`(?s)^sudo install (?:-D )?-m (0\d{3}) /dev/stdin (/\S+) <<'EOF'\n(.*?\n)EOF`)
)

// Console is what a reader does at a prompt in some sections of the guide: the files that are written, what each command prints, and the
// commands in their order.
func Console(t testing.TB, ids ...string) (files map[string]File, printed map[string]string, order []string) {
	t.Helper()
	files, printed = map[string]File{}, map[string]string{}
	for _, id := range ids {
		for _, b := range block.FindAllStringSubmatch(Section(t, id), -1) {
			for _, one := range prompt.Split(Shown(b[1])+"\n", -1)[1:] {
				if w := written.FindStringSubmatch(one); w != nil {
					files[w[2]] = File{w[1], w[3]}
				} else {
					command, out, _ := strings.Cut(one, "\n")
					printed[command], order = out, append(order, command)
				}
			}
		}
	}
	return files, printed, order
}

var (
	tableRow  = regexp.MustCompile(`(?s)<tr>(.*?)</tr>`)
	tableCell = regexp.MustCompile(`(?s)<t[hd]>(.*?)</t[hd]>`)
)

// Table is the first table of a section, or the one in the element with this id, with its first row, as a reader sees it.
func Table(t testing.TB, id string) (rows [][]string) {
	t.Helper()
	_, s, ok := strings.Cut(All(t), ` id="`+id+`"`)
	if s, _, _ = strings.Cut(s, "</table>"); !ok || strings.Contains(s, `<div class="sub"`) {
		t.Fatalf("%s has no table in the guide", id)
	}
	for _, r := range tableRow.FindAllStringSubmatch(s, -1) {
		var row []string
		for _, c := range tableCell.FindAllStringSubmatch(r[1], -1) {
			row = append(row, strings.Join(strings.Fields(Shown(strings.ReplaceAll(c[1], "<br>", " "))), " "))
		}
		rows = append(rows, row)
	}
	if len(rows) < 2 {
		t.Fatalf("the table in %s is empty", id)
	}
	return rows
}

var listed = regexp.MustCompile(`(?s)<li>(.*?)</li>`)

// List is what the lists of a section say, one point after the other, as a reader sees it.
func List(t testing.TB, id string) (points []string) {
	t.Helper()
	for _, m := range listed.FindAllStringSubmatch(Section(t, id), -1) {
		points = append(points, strings.Join(strings.Fields(Shown(m[1])), " "))
	}
	return points
}

var drawn = regexp.MustCompile(`<rect class="(l|x)[^"]*" x="(\d+)" y="(\d+)" width="(\d+)" height="(\d+)"` +
	`|<path class="m( d)?" d="M(\d+) (\d+)H(\d+)"/>` +
	`|<circle class="h" cx="(\d+)" cy="(\d+)"` +
	`|<text(?: class="b")? x="([\d.]+)" y="([\d.]+)"[^>]*>(.*?)</text>`)

// Picture is what the picture of a section says, from top to bottom: "app01: patch" for a box, and "app01 > app02: yes" for a line, with
// "directly" if it is dashed. One that is not, and is between two machines, has its dot at the server. What the yellow is behind begins with "* ".
func Picture(t testing.TB, id string) []string {
	t.Helper()
	num := func(s string) float64 { n, _ := strconv.ParseFloat(s, 64); return n }
	type row struct {
		y         float64
		at        []float64 // where it begins, and where a line ends
		who, what string
	}
	var rows []row
	var yellow [][4]float64
	names, dots, line, box := map[float64]string{}, map[[2]float64]bool{}, false, false // whether the next text is of a line or of a box
	for _, m := range drawn.FindAllStringSubmatch(Section(t, id), -1) {
		switch {
		case m[1] == "l":
			yellow = append(yellow, [4]float64{num(m[2]), num(m[2]) + num(m[4]), num(m[3]), num(m[3]) + num(m[5])})
		case m[1] == "x":
			rows, line, box = append(rows, row{y: num(m[3]), at: []float64{num(m[2]) + num(m[4])/2}}), false, true
		case m[7] != "":
			from, to := num(m[7]), num(m[9])+9 // the arrow's point is before the column
			if from > to {
				to -= 18
			}
			who := names[from] + " > " + names[to]
			if m[6] != "" {
				who += " directly"
			}
			rows, line, box = append(rows, row{y: num(m[8]), at: []float64{from, to}, who: who + ": "}), true, false
		case m[10] != "":
			dots[[2]float64{num(m[10]), num(m[11])}] = true
		case num(m[13]) < 38: // the names of the columns
			names[num(m[12])] = Shown(m[14])
		case box && names[num(m[12])] != "":
			r := &rows[len(rows)-1]
			r.who, r.what = names[num(m[12])]+": ", strings.TrimSpace(r.what+" "+Shown(m[14]))
		case line:
			rows[len(rows)-1].what, line = Shown(m[14]), false
		default:
			rows = append(rows, row{y: num(m[13]), at: []float64{num(m[12])}, what: Shown(m[14])})
		}
	}
	slices.SortStableFunc(rows, func(a, b row) int { return int(a.y - b.y) })
	var all []string
	for _, r := range rows {
		if len(r.at) == 2 {
			for x, name := range names {
				if name == "Upkeep server" && min(r.at[0], r.at[1]) < x && x < max(r.at[0], r.at[1]) {
					if dots[[2]float64{x, r.y}] == strings.Contains(r.who, "directly") {
						t.Errorf("section %s: %s%s: only a line with a dot goes through the server, and only one without is dashed", id, r.who, r.what)
					}
				}
			}
		}
		s := r.who + r.what
		if slices.ContainsFunc(yellow, func(b [4]float64) bool {
			return b[2] <= r.y && r.y <= b[3] && slices.ContainsFunc(r.at, func(x float64) bool { return b[0] <= x && x <= b[1] })
		}) {
			s = "* " + s
		}
		all = append(all, s)
	}
	if len(all) == 0 {
		t.Fatalf("section %s has no picture", id)
	}
	return all
}

// Desc is what the picture of a section says to somebody who cannot see it.
func Desc(t testing.TB, id string) string {
	t.Helper()
	_, s, _ := strings.Cut(Section(t, id), "<desc>")
	s, _, _ = strings.Cut(s, "</desc>")
	return Shown(s)
}

// Says is for a sentence that a test plays: section id has each of them, in these words.
func Says(t testing.TB, id string, sentences ...string) {
	t.Helper()
	text := strings.Join(strings.Fields(Shown(Section(t, id))), " ")
	for _, s := range sentences {
		if !strings.Contains(text, s) {
			t.Errorf("section %s of the guide does not say %q", id, s)
		}
	}
}

// Same says where what Upkeep did and what the guide says part.
func Same(t testing.TB, got, says []string) {
	t.Helper()
	for i := range max(len(got), len(says)) {
		if i >= len(got) || i >= len(says) || got[i] != says[i] {
			at := func(l []string) string {
				if i < len(l) {
					return strconv.Quote(l[i])
				}
				return "nothing more"
			}
			t.Errorf("line %d: Upkeep did %s, and the guide says %s. All that it did:\n%s", i+1, at(got), at(says), strings.Join(got, "\n"))
			return
		}
	}
}
