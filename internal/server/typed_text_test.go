package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// A reason is one line of text, wherever it is shown later: a change with any other is refused, and says what is wrong with it.
func TestReasonIsText(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	ask := func(method, path string, body map[string]any) (int, string) {
		data, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, pp.base+path, strings.NewReader(string(data)))
		req.Header.Set("Authorization", "Bearer op-token-of-at-least-32-characters")
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var said struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&said)
		return resp.StatusCode, said.Error
	}
	for why, want := range map[string]string{
		"a disk\nof two lines": `this one has a line break after "a disk"`,
		"a disk\r\nof two":     `this one has a line break after "a disk"`,
		"a disk\x1b[1m":        "has a character that cannot be shown, U+001B, after \"a disk\"",
		"é disk\u202e":         "has a character that cannot be shown, U+202E, after \"é disk\"",
		"  \n ":                "every action needs a reason",
	} {
		if status, said := ask("POST", "/api/v1/agents/a.example.com/pause", map[string]any{"reason": why}); status != http.StatusBadRequest || !strings.Contains(said, want) {
			t.Errorf("a pause for %q: %d %s, not %q", why, status, said, want)
		}
		if status, said := ask("PUT", "/api/v1/schedules", map[string]any{"revision": 0, "schedules": []any{}, "reason": why}); status != http.StatusBadRequest || !strings.Contains(said, want) {
			t.Errorf("schedules for %q: %d %s, not %q", why, status, said, want)
		}
	}
	for _, why := range []string{"a disk\n", "a disk:\tnew\u00a0one, 日本 👍"} {
		if got := noReason(strings.TrimSpace(why)); got != "" {
			t.Errorf("%q: %s", why, got)
		}
	}
}

// What a request says is no line of its own in the log's message, whether it is done or refused.
func TestRequestStaysOnItsLine(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	for token, says := range map[string]string{"op-token-of-at-least-32-characters": "ci asks for POST", "viewer-token-of-at-least-32-characters": "may not POST"} {
		pp.get("POST", "/api/v1/agents/a.example.com%0Aline/pause", token)
		pp.expectLog(says)
		m := regexp.MustCompile(`msg="[^"]*` + says + `[^"]*"`).FindString(pp.logs.String())
		if strings.Contains(m, `\n`) || !strings.Contains(m, "%0Aline") {
			t.Errorf("%s: %s", token, m)
		}
	}
}
