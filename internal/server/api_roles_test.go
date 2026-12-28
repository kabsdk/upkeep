package server

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// endpoints are all of the API's, each with the least role that may use it. "code" is the one that anybody with a code uses.
var endpoints = map[string]string{
	"GET /api/v1/me":                                      "viewer",
	"POST /api/v1/sign-in":                                "code",
	"POST /api/v1/sign-in/code":                           "viewer",
	"POST /api/v1/sign-out":                               "viewer",
	"GET /api/v1/groups":                                  "viewer",
	"GET /api/v1/agents":                                  "viewer",
	"GET /api/v1/runs":                                    "viewer",
	"GET /api/v1/find":                                    "viewer",
	"GET /api/v1/facts":                                   "viewer",
	"GET /api/v1/agents/{agent}/facts":                    "viewer",
	"GET /api/v1/agents/{agent}/jobs/{job}/facts/{key}":   "viewer",
	"GET /api/v1/agents/{agent}/runs/{run}/facts":         "viewer",
	"GET /api/v1/agents/{agent}/runs/{run}/config":        "viewer",
	"GET /api/v1/activity":                                "viewer",
	"GET /api/v1/server":                                  "viewer",
	"GET /api/v1/time":                                    "viewer",
	"GET /api/v1/agents/{agent}/runs":                     "viewer",
	"GET /api/v1/agents/{agent}/runs/{run}":               "viewer",
	"POST /api/v1/agents/{agent}/jobs/{job}/run":          "operator",
	"POST /api/v1/agents/{agent}/runs/{run}/abort":        "operator",
	"GET /api/v1/agents/{agent}/runs/{run}/messages":      "viewer",
	"GET /api/v1/schedules":                               "viewer",
	"PUT /api/v1/schedules":                               "operator",
	"POST /api/v1/schedules/check":                        "viewer",
	"GET /api/v1/schedules/coming":                        "viewer",
	"GET /api/v1/schedules/changes":                       "viewer",
	"GET /api/v1/schedules/{name}/now":                    "viewer",
	"GET /api/v1/schedules/{name}/first":                  "viewer",
	"GET /api/v1/schedules/{name}/runs":                   "viewer",
	"GET /api/v1/schedules/{name}/runs/{n}":               "viewer",
	"POST /api/v1/schedules/{name}/run":                   "operator",
	"POST /api/v1/schedules/{name}/run/undo":              "operator",
	"POST /api/v1/schedules/{name}/skip":                  "operator",
	"POST /api/v1/schedules/{name}/skip/undo":             "operator",
	"POST /api/v1/schedules/{name}/runs/{n}/stop":         "operator",
	"POST /api/v1/schedules/{name}/runs/{n}/stop-waiting": "operator",
	"POST /api/v1/schedules/{name}/pause":                 "operator",
	"POST /api/v1/schedules/{name}/resume":                "operator",
	"POST /api/v1/schedules/{name}/resume-anyway":         "operator",
	"GET /api/v1/agents/{agent}/config":                   "viewer",
	"POST /api/v1/agents/{agent}/pause":                   "operator",
	"POST /api/v1/agents/{agent}/resume":                  "operator",
	"POST /api/v1/agents/{agent}/jobs/{job}/pause":        "operator",
	"POST /api/v1/agents/{agent}/jobs/{job}/resume":       "operator",
	"POST /api/v1/agents/{agent}/quarantine":              "admin",
	"POST /api/v1/agents/{agent}/quarantine/end":          "admin",
}

// rolesPeople is a server whose provider has a client for a second factor, with a token of each role, and an admins' group.
func rolesPeople(t *testing.T) *people {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	pp.srv.in.cfg.Roles.Admin = []string{"admins"}
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens,
		Token{Name: "chief", Role: "admin", SHA256: hexSum("admin-token-of-at-least-32-characters"), Expires: "2999-01-01"},
		Token{Name: "eye", Role: "viewer", SHA256: hexSum("viewer-token-of-at-least-32-characters"), Expires: "2999-01-01"},
		Token{Name: "old", Role: "admin", SHA256: hexSum("old-token-of-at-least-32-characters"), Expires: "2001-01-01"})
	pp.begins()
	return pp
}

// strong signs somebody of this group in, with a second factor, in a browser of their own.
func (pp *people) strong(group string) *http.Cookie {
	pp.t.Helper()
	resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{group}, "amr": []string{"pwd", "mfa"}}, nil, nil)
	s := cookie(resp, sessionCookie)
	if s == nil {
		pp.t.Fatalf("no session: %d %s", resp.StatusCode, body)
	}
	return s
}

// Every endpoint checks who asks and their role before anything else; and for a change by a session, that it comes from the
// page and that there was a second factor. An endpoint that is not in the table fails the test, so a new one is thought of.
func TestEveryEndpointsRole(t *testing.T) {
	route := regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+ /api/[^"]+)"`)
	found := map[string]bool{}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range route.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = true
			if endpoints[m[1]] == "" {
				t.Errorf("%s is not in the table", m[1])
			}
		}
	}
	if len(found) != len(endpoints) {
		t.Errorf("%d endpoints, and %d in the table", len(found), len(endpoints))
	}
	pp := rolesPeople(t)
	resp, _ := pp.signIn(map[string]any{"preferred_username": "weak", "sub": "u-9", "groups": []string{"admins"}}, nil, nil)
	weak, strong := cookie(resp, sessionCookie), pp.strong("admins")
	fill := strings.NewReplacer("{agent}", "a.example.com", "{job}", "patch", "{run}", "patch-1", "{name}", "nightly", "{n}", "1")
	tokens := map[string]string{"viewer": "viewer-token-of-at-least-32-characters", "operator": "op-token-of-at-least-32-characters", "admin": "admin-token-of-at-least-32-characters"}
	for e, needs := range endpoints {
		method, path, _ := strings.Cut(fill.Replace(e), " ")
		if needs == "code" {
			continue
		}
		expect := func(what string, want int, says string, head map[string]string, c ...*http.Cookie) {
			t.Helper()
			if status, body := pp.ask(method, path, "not JSON", head, c...); status != want || !strings.Contains(body, says) {
				t.Errorf("%s, %s: %d %s, not %d %s", e, what, status, body, want, says)
			}
		}
		expect("nobody", 401, "", nil)
		expect("a wrong token", 401, "", bearer("wrong"))
		expect("a token that has ended", 401, "", bearer("old-token-of-at-least-32-characters"))
		expect("a wrong cookie", 401, "", nil, &http.Cookie{Name: sessionCookie, Value: "wrong"})
		for role, token := range tokens {
			if roles[role] < roles[needs] {
				expect("a token of "+role, 403, "this needs", bearer(token))
			} else if status, _ := pp.ask(method, path, "not JSON", bearer(token)); status == 401 || status == 403 && path != "/api/v1/sign-in/code" {
				t.Errorf("%s, a token of %s: %d", e, role, status)
			}
		}
		if needs != "viewer" || path == "/api/v1/sign-in/code" {
			expect("before the second factor", 403, `"second_factor":true`, fromThePage, weak)
			expect("from another site", 403, "does not come from the web interface", map[string]string{"Origin": "https://other.example.net", "Sec-Fetch-Site": "cross-site"}, strong)
			expect("without an origin", 403, "does not come from the web interface", nil, strong)
		}
	}
}
