package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// No secret of a sign-in, of upkeepctl or of an API token is in the server's log or its feed, also when it is refused.
func TestNoSecretInTheLog(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor = &SecondFactor{}
	secrets := map[string]string{"the client's secret": "s3cret", "the API token": "op-token-of-at-least-32-characters", "a token that is not one": "wrong-token"}
	note := func(q url.Values, c *http.Cookie) {
		secrets["the provider's code"], secrets["the state"], secrets["the cookie of a sign-in on its way"] = q.Get("code"), q.Get("state"), c.Value
	}
	resp, body := pp.signIn(map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}, "amr": []string{"mfa"}}, nil, note)
	s := cookie(resp, sessionCookie)
	if s == nil {
		t.Fatalf("no session: %d %s", resp.StatusCode, body)
	}
	secrets["the session's cookie"] = s.Value
	secrets["upkeepctl's token"] = pp.cliSignIn(s)
	pp.get("GET", "/api/v1/me", "op-token-of-at-least-32-characters")
	pp.get("GET", "/api/v1/me", "wrong-token")
	pp.ask("POST", "/api/v1/sign-in", `{"code":"0000-1111-2222"}`, nil)
	secrets["a code that is not one"] = "0000-1111-2222"
	pp.change("https://upkeep.example.com", "same-origin", s)
	pp.change("https://other.example.com", "cross-site", s)
	// Refused ones: a code that the provider does not take, and a client whose secret is wrong.
	pp.signIn(map[string]any{"groups": []string{"ops"}}, nil, func(q url.Values, _ *http.Cookie) {
		q.Set("code", "a-code-that-is-refused")
	})
	secrets["a refused code"] = "a-code-that-is-refused"
	pp.srv.in.secret = "a-secret-that-is-refused"
	secrets["a refused secret"] = pp.srv.in.secret
	pp.signIn(map[string]any{"groups": []string{"ops"}}, nil, nil)
	log := pp.logs.String()
	if !strings.Contains(log, "kabs signed in to upkeepctl") || strings.Count(log, "refused a sign-in: ") != 2 {
		t.Fatalf("the test did not do what it is for:\n%s", log)
	}
	feed, _ := pp.srv.store.Entries(t.Context(), EntryQuery{Limit: 100})
	for _, e := range feed {
		log += e.Text + e.By + e.Reason
	}
	for what, secret := range secrets {
		if secret == "" || strings.Contains(log, secret) {
			t.Errorf("%s is in the log, or the test has none", what)
		}
	}
}
