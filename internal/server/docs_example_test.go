package server

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The example of server.yaml in docs/architecture.md is there to be copied, so the server mustn't take it with a token that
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

// Every user of a machine can read the arguments of its processes, so no example puts a token in one.
func TestGuideKeepsTokensOffTheCommandLine(t *testing.T) {
	inArgument := regexp.MustCompile(`(?m)^.*\bcurl\b.*Authorization: Bearer .*$`)
	for _, name := range []string{"website/index.html", "docs/architecture.md", "README.md"} {
		text, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range inArgument.FindAllString(strings.ReplaceAll(string(text), "\\\n", " "), -1) {
			t.Errorf("%s has the token in curl's arguments: %s", name, line)
		}
	}
}
