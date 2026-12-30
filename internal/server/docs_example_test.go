package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// The example of server.yaml in docs/architecture.md is there to be copied, so the server must not take it with a token that
// everybody knows.
func TestExampleConfigHasNoKnownToken(t *testing.T) {
	doc, err := os.ReadFile("../../docs/architecture.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```yaml\n(version: 1\nname: .*?)```").FindSubmatch(doc)
	if m == nil {
		t.Fatal("no example of server.yaml")
	}
	c, err := ParseConfig(m[1])
	if err != nil {
		if lines := strings.Split(err.Error(), "\n"); len(lines) > 1 || !strings.Contains(lines[0], "sha256") {
			t.Errorf("the example has something else wrong than its token: %v", err)
		}
		return
	}
	for _, tok := range c.People.Tokens {
		for _, word := range []string{"test", "token", "secret", "password", "example", "changeme", ""} {
			if sum := sha256.Sum256([]byte(word)); tok.SHA256 == hex.EncodeToString(sum[:]) {
				t.Errorf("the server takes the example, and its token %s, %s, is the word %q", tok.Name, tok.Role, word)
			}
		}
	}
}

// Every user of a machine can read the arguments of its processes, so no example puts a token in one. And none gives it to whoever answers.
func TestGuideKeepsTokensToItself(t *testing.T) {
	anyServer := regexp.MustCompile(`(?m)^.*\bcurl\b.*\s(-[A-Za-z]*k[A-Za-z]*\b|--insecure).*$`)
	inArgument := regexp.MustCompile(`(?m)^.*\bcurl\b.*Authorization: Bearer .*$`)
	texts := guidetest.Pages(t)
	for _, name := range []string{"docs/architecture.md", "README.md"} {
		text, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, guidetest.Page{Name: name, Text: string(text)})
	}
	n := 0
	for _, p := range texts {
		n += strings.Count(p.Text, "curl ")
		for _, line := range inArgument.FindAllString(strings.ReplaceAll(p.Text, "\\\n", " "), -1) {
			t.Errorf("%s has the token in curl's arguments: %s", p.Name, line)
		}
		for _, line := range anyServer.FindAllString(p.Text, -1) {
			t.Errorf("%s has curl take any certificate: %s", p.Name, line)
		}
	}
	if n < 5 {
		t.Errorf("found curl %d times only", n)
	}
}

// The guide's addresses are in bookmarks and in what people send each other. A section may move to another page or get another name, but
// its address leads to it as long as there is a guide: guide.js knows which page has it.
func TestGuideKeepsItsAddresses(t *testing.T) {
	ids := strings.Fields(`
		a-failure a-group a-job a-schedule abort after-a-boot after-a-quarantine after-the-lease failed-unblocked agent agent-status agent-trouble alerts api api-examples apply apply-server around
		audit-log backup bad-night begin blocked-otherwise browser-certificate by-hand by-program certificates check-config closing-check
		coming-up commands concepts config contract copied deferred early ends-a-block example example-check example-job example-patch example-plan example-run
		exit-codes facts failed-night failures find-by-fact first-agent first-agent-config first-ca first-need first-next first-packages first-run
		first-script first-server first-server-config first-token first-upkeepctl fit freezes from-0-1-0 getting-started gone-for-good good-night
		group-changes group-config group-work groups hold-back how install introduction jobs journal keep-journal kept keys last-change lease-rules leaves machine
		machine-broken-into machine-exit-codes machine-keys machines meanwhile metrics metrics-missing move-server need new-schedule no-lease no-success normal-night not-connected older one-at-a-time
		one-key-twice other-system packages page page-agents page-others page-runs parts patching pause-until pem port-443 reboot-trouble reboots
		rebuilt recover reference refused remote-limit removing rename replace-ca restore restored results retire retry revoke roles
		root-on-the-server running safe schedule-commands schedule-file schedule-results schedules second-factor security server server-agent server-broken-into server-config
		server-crl server-down server-zone setup sign-in spare-key stable states status step-keys steps three-steps token top units upgrades
		upkeepctl using waysin what who why wont words
		access back-to-0-1-0 break-in by-alert first-group first-lease first-schedule going-on lost not-working out-of-service pair second-machine server-commands three-windows
		settings the-api unknown-lease upgrade using-commands using-schedules versions watching
		abort-refused both-down changing-keys from-here history less-often more-jobs not-started stuck the-lease token-stolen whole-backup
		keys-from-a-store despite add-up start-a-job without-key bad-update keys-by-tool members-differ more-access replace-in-store start-once stop-waiting without-the-others`)
	script, err := os.ReadFile("../../website/guide.js")
	if err != nil {
		t.Fatal(err)
	}
	in, listed := map[string]string{}, map[string]string{}
	for _, p := range guidetest.Pages(t) {
		_, text, _ := strings.Cut(p.Text, "<main>")
		for _, m := range regexp.MustCompile(` id="([^"]+)"`).FindAllStringSubmatch(text, -1) {
			if in[m[1]] != "" {
				t.Errorf("%s and %s have a place called %s: an old address, and all.html, can lead to one only", in[m[1]], p.Name, m[1])
			}
			if in[m[1]] = p.Name; !slices.Contains(ids, m[1]) {
				t.Errorf("%s has a new place, %s: put it into this test's list, so that it stays", p.Name, m[1])
			}
		}
	}
	for _, m := range regexp.MustCompile(`(?s)  "([^"]+\.html)": (.*?"),\n`).FindAllStringSubmatch(string(script), -1) {
		for _, id := range strings.Fields(regexp.MustCompile(`"( \+\s*")?`).ReplaceAllString(m[2], "")) {
			listed[id] = m[1]
		}
	}
	for _, id := range ids {
		if id == "top" { // each page has it
			continue
		}
		if in[id] == "" {
			t.Errorf("the guide has no place called %s any more: give the id to where its text is now", id)
		} else if in[id] != "index.html" && listed[id] != in[id] {
			t.Errorf("%s is in %s, and guide.js leads to %q", id, in[id], listed[id])
		}
		delete(listed, id)
	}
	if len(listed) > 0 {
		t.Errorf("guide.js has places that are not there: %v", listed)
	}
}

// What Getting started calls step 5 is a link to the section with that number. Without a link, a step is one of the section's own.
func TestGuideCountsItsSteps(t *testing.T) {
	links := regexp.MustCompile(`<a href="[a-z.-]*#([^"]+)">step (\d+)</a>`)
	for _, m := range links.FindAllStringSubmatch(guidetest.All(t), -1) {
		if h := regexp.MustCompile(`<h3[^>]*>`).Split(guidetest.Section(t, m[1]), 2); len(h) < 2 || !strings.HasPrefix(h[1], m[2]+". ") {
			t.Errorf("step %s is not %s", m[2], m[1])
		}
	}
	for _, m := range regexp.MustCompile(`<div class="sub" id="([^"]+)"[^>]*>`).FindAllStringSubmatch(guidetest.All(t), -1) {
		s := guidetest.Section(t, m[1])
		if named := regexp.MustCompile(`\bsteps? \d`).FindString(links.ReplaceAllString(s, "")); named != "" && !strings.Contains(s, "<ol>") && !strings.Contains(s, "<b>1. ") {
			t.Errorf("%s: it has no %s, and there is no link to it", m[1], named)
		}
	}
}

// A file with a secret can be read by its owner alone from the moment on that it is made.
func TestGuideHidesSecrets(t *testing.T) {
	made := regexp.MustCompile(`install -m (\d+)[^\n]*\S*/([a-z-]+\.(?:key|secret))\b`).FindAllStringSubmatch(guidetest.Shown(guidetest.All(t)), -1)
	for _, m := range made {
		if m[1] != "0600" {
			t.Errorf("%s gets the mode %s", m[2], m[1])
		}
	}
	if len(made) < 3 {
		t.Errorf("found only %q", made)
	}
}

// A second example is a second thing to learn, and so is a second distribution. A link into the demo may name any of the demo's machines.
func TestGuideHasOneExample(t *testing.T) {
	text := regexp.MustCompile(` href="[^"]*"`).ReplaceAllString(guidetest.All(t), "")
	names := regexp.MustCompile(`\b[a-z]+0\d\b`).FindAllString(text, -1)
	for _, m := range regexp.MustCompile(`([a-z][a-z0-9-]*)\.infra\.example\.com|(?m:^(?:<pre><code>)?([a-z][a-z0-9-]*)\$ )`).FindAllStringSubmatch(text, -1) {
		names = append(names, m[1]+m[2])
	}
	for _, name := range names {
		if !slices.Contains([]string{"upkeep01", "app01", "app02", "app", "prometheus"}, name) {
			t.Errorf("the guide has another machine, %s", name)
		}
	}
	for _, m := range regexp.MustCompile(`/usr/libexec/upkeep/(?:jobs|checks)/([a-z0-9-]+)`).FindAllStringSubmatch(text, -1) {
		if !slices.Contains([]string{"dnf-download", "dnf-patch", "web-answers", "facts"}, m[1]) && !strings.HasPrefix(m[1], "lb-") {
			t.Errorf("the guide has another script, %s", m[1])
		}
	}
	shown := regexp.MustCompile(`(?s)<code>.*?</code>`).FindAllString(strings.ReplaceAll(text, "<code>apt purge</code>", ""), -1)
	if len(names) == 0 || len(shown) == 0 {
		t.Fatalf("found %d names of machines, and %d places with commands", len(names), len(shown))
	}
	for _, s := range shown {
		if m := regexp.MustCompile(`(?m)^.*\b(apt|apt-get|dpkg|zypper|firewall-cmd|ufw|nft|iptables)\b.*$`).FindString(s); m != "" {
			t.Errorf("the guide has a command of another distribution or of a firewall: %s", m)
		}
	}
}

// The documents name the two ports that the server takes when server.yaml says nothing.
func TestDocsNameThePorts(t *testing.T) {
	c, err := ParseConfig([]byte("version: 1\nname: upkeep01.infra.example.com\npeople: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	agents, people := strings.TrimPrefix(c.Listen, ":"), strings.TrimPrefix(c.People.Listen, ":")
	for file, says := range map[string][]string{
		"README.md":            {"listens, on " + agents + " for the agents and on " + people + " for people"},
		"docs/architecture.md": {"listens, on " + agents + " and " + people, `  listen: ":` + people + `"`, "    url: https://upkeep.example.com:" + people + " "},
		"docs/decisions.md":    {"| Agent port, " + agents + " |", "| People port, " + people + " |"},
		"the guide": {"the agent port, " + agents + ", for agents alone, and the people port, " + people + ",",
			"  server  upkeep01.infra.example.com, on :" + agents + "\n", "<code>https://upkeep01.infra.example.com:" + people + " sha256//",
			// Without one of these, nginx does not reach the server, takes any certificate, or holds back the output.
			"    proxy_pass https://127.0.0.1:" + people + ";\n    proxy_ssl_protocols TLSv1.3;\n    proxy_ssl_verify on;\n", "    proxy_ssl_trusted_certificate /etc/upkeep/server.pem;\n", "    proxy_buffering off;\n",
			"<code>listen</code></td><td>:" + agents + "</td>", "<code>people.listen</code></td><td>:" + people + "</td>", "    url: https://upkeep.example.com:" + people + "\n"},
	} {
		var text string
		if file == "the guide" {
			text = guidetest.All(t)
		} else {
			b, err := os.ReadFile("../../" + file)
			if err != nil {
				t.Fatal(err)
			}
			text = string(b)
		}
		for _, s := range says {
			if !strings.Contains(text, s) {
				t.Errorf("%s does not say %q", file, s)
			}
		}
		if file == "the guide" {
			before, section, _ := strings.Cut(text, `<div class="sub" id="port-443"`)
			_, after, _ := strings.Cut(section, "\n  </div>\n")
			for _, l := range regexp.MustCompile(`<(?:p|li|tr|pre)[ >]`).Split(before+after, -1) {
				if regexp.MustCompile(`\b443\b`).MatchString(l) && !strings.Contains(l, "#port-443") {
					t.Errorf("%s has port 443 outside of the section on it: %s", file, l)
				}
			}
		}
	}
}

func TestGuideContents(t *testing.T) {
	pages := guidetest.Pages(t)
	list := regexp.MustCompile(`(?s)<nav aria-label="Contents">(.*?)</nav>\n  </details>\n</aside>`)
	own := regexp.MustCompile(`(?s)\n      <ol>.*?</ol>`)
	alike := func(p guidetest.Page) (header, contents string) { // what each page has as the others have it
		header, _, _ = strings.Cut(p.Text, "</header>")
		_, header, _ = strings.Cut(header, "<header")
		return header, strings.Replace(own.ReplaceAllString(list.FindString(p.Text), ""), ` aria-current="page"`, "", 1)
	}
	b, err := os.ReadFile("../../website/all.html")
	if err != nil {
		t.Fatal(err)
	}
	header, contents := alike(guidetest.Page{Name: "all.html", Text: string(b)})
	if b, err = os.ReadFile("../../website/404.html"); err != nil {
		t.Fatal(err)
	}
	if h, c := alike(guidetest.Page{Name: "404.html", Text: string(b)}); h != header || c != contents {
		t.Error("404.html has another header or another list of pages than all.html")
	}
	headings, n := map[string]string{}, 0
	for _, p := range pages {
		h, c := alike(p)
		if h != header || c != contents || header == "" || contents == "" {
			t.Errorf("%s has another header or another list of pages than all.html", p.Name)
		}
		if !strings.Contains(p.Text, `<li><a href="`+p.Name+`" aria-current="page">`) {
			t.Errorf("the contents of %s do not mark the page itself", p.Name)
		}
		nav, text, _ := strings.Cut(p.Text, "</nav>\n  </details>\n</aside>")
		_, nav, _ = strings.Cut(nav, `<nav aria-label="Contents">`)
		var listed, has []string
		for _, m := range regexp.MustCompile(`<a href="#([^"]+)">(.*?)</a>`).FindAllStringSubmatch(nav, -1) {
			listed = append(listed, m[1]+": "+guidetest.Shown(m[2]))
		}
		for _, m := range regexp.MustCompile(`<(?:section class="chapter"|div class="sub") id="([^"]+)"[^>]*>\s*<h[23][^>]*>(.*?)</h[23]>`).FindAllStringSubmatch(text, -1) {
			has = append(has, m[1]+": "+guidetest.Shown(m[2]))
			headings[m[1]] = guidetest.Shown(m[2])
		}
		if n += len(has); len(has) == 0 || !slices.Equal(listed, has) {
			t.Errorf("the contents of %s have\n%s\nand its headings are\n%s", p.Name, strings.Join(listed, "\n"), strings.Join(has, "\n"))
		}
		if one := strings.Count(text, "<h1"); one != 1 {
			t.Errorf("%s has %d headings of the first rank", p.Name, one)
		}
	}
	if n < 100 {
		t.Errorf("found %d headings only", n)
	}
	// A sentence that says "see The API" says the heading as it is.
	for _, m := range regexp.MustCompile(`(?s)\b(?:under|see|in)\s+<a href="[a-z0-9.-]*#([^"]+)">([A-Z].*?)</a>`).FindAllStringSubmatch(guidetest.All(t), -1) {
		if h := headings[m[1]]; h != "" && h != guidetest.Shown(m[2]) {
			t.Errorf("a sentence calls the section %q %s", h, guidetest.Shown(m[2]))
		}
	}
}

// The site is published as it is, under a path of its own, for people who should not be told on to a third party. So it loads
// nothing from elsewhere, has every file and place that it links to, and links to none from the root of its host.
func TestSiteStandsAlone(t *testing.T) {
	const dir = "../../website/"
	ids, names := map[string]map[string]bool{}, []string{"all.html", "404.html"}
	for _, p := range guidetest.Pages(t) {
		names, ids[p.Name] = append(names, p.Name), map[string]bool{}
		for _, m := range regexp.MustCompile(`\bid="([^"]*)"`).FindAllStringSubmatch(p.Text, -1) {
			if ids[p.Name][m[1]] {
				t.Errorf("%s has two places called %s", p.Name, m[1])
			}
			ids[p.Name][m[1]] = true
		}
	}
	for _, page := range append(names, "guide.css", "guide.js", "demo/index.html", "demo/page.css", "demo/page.js", "demo/demo.js") {
		b, err := os.ReadFile(dir + page)
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		for _, m := range regexp.MustCompile(`<(?:link|script|img|iframe|source)\b[^>]*\b(?:href|src)="([^"]*)"|\burl\(([^)]*)\)|@import[^;]*`).FindAllStringSubmatch(text, -1) {
			from := strings.Trim(m[1]+m[2], `"'`)
			if strings.HasPrefix(from, "data:") {
				continue
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir+page), from)); err != nil || from == "" || strings.HasPrefix(from, "/") {
				t.Errorf("%s loads what is not in website/: %s", page, m[0])
			}
		}
		if !slices.Contains(names, page) {
			continue // the demo makes its links as it goes
		}
		for _, m := range regexp.MustCompile(`<a\b[^>]*\bhref="([^"]*)"`).FindAllStringSubmatch(text, -1) {
			to := m[1]
			if strings.HasPrefix(to, "https://") {
				continue
			}
			file, id, _ := strings.Cut(to, "#")
			if file == "" {
				file = page
			}
			if has := ids[file]; has != nil {
				if id != "" && !has[id] {
					t.Errorf("%s links to %s, which is not there", page, to)
				}
			} else if _, err := os.Stat(dir + file); err != nil || strings.HasPrefix(to, "/") { // the demo: test/page/ui_test.js opens the place in it
				t.Errorf("%s links to %s, which is not in website/", page, to)
			}
		}
	}
	here, err := os.ReadFile(dir + "manrope.woff2")
	if err != nil {
		t.Fatal(err)
	}
	if page, err := os.ReadFile("page/manrope.woff2"); err != nil || !bytes.Equal(here, page) {
		t.Errorf("the site's font is not the page's: %v", err)
	}
}
