package server

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func someClaims(more map[string]any) map[string]any {
	c := map[string]any{"preferred_username": "kabs", "groups": []string{"ops"}}
	for k, v := range more {
		c[k] = v
	}
	return c
}

// What the user info says of a second factor does not count: only the ID token is signed for this sign-in.
func TestSecondFactorNotFromUserInfo(t *testing.T) {
	for name, two := range map[string]*SecondFactor{"amr": {}, "acr": {ACR: "gold"}} {
		t.Run(name, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			pp.srv.in.cfg.SecondFactor = two
			info := someClaims(map[string]any{"sub": "u-1", "amr": []string{"mfa"}, "acr": "gold"})
			resp, _ := pp.signIn(nil, info, nil)
			if _, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie)); !strings.Contains(body, `"changes":false`) {
				t.Errorf("me: %s", body)
			}
		})
	}
}

// Claims of another type, or nearly right, give no role and no second factor.
func TestOddClaims(t *testing.T) {
	for name, groups := range map[string]any{"null": nil, "a number in the list": []any{"ops", 1}, "a list in the list": []any{[]string{"ops"}},
		"an object": map[string]any{"ops": true}, "true": true, "other letters": "OPS", "two in one string": "ops,staff", "a space": " ops",
		"none": []string{}, "very long": strings.Repeat("ops", 100000)} {
		t.Run("groups/"+name, func(t *testing.T) {
			pp := newPeople(t, "a.example.com")
			id := someClaims(nil)
			id["groups"] = groups
			if resp, body := pp.signIn(id, map[string]any{"sub": "u-1"}, nil); resp.StatusCode != http.StatusForbidden || cookie(resp, sessionCookie) != nil || len(body) > 4000 {
				t.Errorf("%d, %d bytes", resp.StatusCode, len(body))
			}
		})
	}
	in := newSignIn(&SignIn{SecondFactor: &SecondFactor{}}, "", "", nil, nil)
	for name, amr := range map[string]any{"none": nil, "true": true, "MFA": "MFA", "a part": "mfa pwd", "otp alone": []any{"otp"}, "a number too": []any{"mfa", 1.0}} {
		if ok, _ := in.twoFactors(map[string]any{"amr": amr}); ok {
			t.Errorf("amr %s: a second factor", name)
		}
	}
	in.cfg.SecondFactor.ACR = "gold"
	for name, acr := range map[string]any{"none": nil, "a list": []any{"gold"}, "GOLD": "GOLD", "empty": ""} {
		if ok, _ := in.twoFactors(map[string]any{"acr": acr, "amr": []any{"mfa"}}); ok {
			t.Errorf("acr %s: a second factor", name)
		}
	}
}

// Both cookies have the prefix that keeps them to this host, and no Domain; signing in twice gives two values.
func TestCookies(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	seen := map[string]bool{}
	for range 2 {
		resp, _ := pp.signIn(someClaims(nil), nil, func(_ url.Values, c *http.Cookie) {
			if !strings.HasPrefix(c.Name, "__Host-") || c.Domain != "" || seen[c.Value] {
				t.Errorf("the cookie of a sign-in on its way: %s", c.Name)
			}
			seen[c.Value] = true
		})
		s := cookie(resp, sessionCookie)
		if !strings.HasPrefix(s.Name, "__Host-") || s.Domain != "" || seen[s.Value] {
			t.Errorf("the session's cookie: %s", s.Name)
		}
		seen[s.Value] = true
		if p := cookie(resp, pendingCookie); p == nil || p.MaxAge >= 0 {
			t.Error("the cookie of the sign-in stays after it")
		}
	}
}

// The cookie of a sign-in on its way counts only as the server made it: with any one part changed, and all of them there,
// it does not. (TestSignInRefused leaves the last part out, so its cookie is refused for its form.)
func TestPendingCookieIsTheServers(t *testing.T) {
	in := newSignIn(&SignIn{}, "", "", nil, time.Now)
	v := in.cookie(onTheWay{state: "abc", until: time.Unix(2000000000, 0), to: "/agents"})
	if o, ok := in.fromCookie(v); !ok || o.state != "abc" || o.to != "/agents" || o.second {
		t.Fatalf("its own: %+v %v", o, ok)
	}
	for i, other := range []string{"abd", "2000000001", base64.RawURLEncoding.EncodeToString([]byte("/groups")), "2", "x"} {
		parts := strings.Split(v, ".")
		parts[i] = other
		if _, ok := in.fromCookie(strings.Join(parts, ".")); ok {
			t.Errorf("part %d changed, and taken", i)
		}
	}
	if _, ok := newSignIn(&SignIn{}, "", "", nil, time.Now).fromCookie(v); ok {
		t.Error("a cookie from before the server's last start is taken")
	}
}

// Of several groups the highest role counts, and the ID token's groups come before the user info's.
func TestWhichRole(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.Roles.Admin = []string{"boss"}
	for name, c := range map[string]struct {
		id, info map[string]any
		role     string
	}{
		"all three":       {someClaims(map[string]any{"groups": []string{"staff", "boss", "ops"}}), nil, "admin"},
		"two":             {someClaims(map[string]any{"groups": []string{"staff", "ops"}}), nil, "operator"},
		"the ID token's":  {map[string]any{"groups": []string{"staff"}}, map[string]any{"sub": "u-1", "preferred_username": "kabs", "groups": []string{"boss"}}, "viewer"},
		"the user info's": {nil, map[string]any{"sub": "u-1", "preferred_username": "kabs", "groups": []string{"ops"}}, "operator"},
	} {
		resp, body := pp.signIn(c.id, c.info, nil)
		s := cookie(resp, sessionCookie)
		if s == nil {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
			continue
		}
		if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"role":"`+c.role+`"`) {
			t.Errorf("%s: %s", name, body)
		}
	}
}

// A subject that is not printable text, or is very long, is not somebody.
func TestOddSubject(t *testing.T) {
	for name, sub := range map[string]any{"none": nil, "empty": "", "two lines": "a\nb", "long": strings.Repeat("a", 256), "a number": 7} {
		pp := newPeople(t, "a.example.com")
		if resp, _ := pp.signIn(someClaims(map[string]any{"sub": sub}), nil, nil); resp.StatusCode != http.StatusForbidden || cookie(resp, sessionCookie) != nil {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
}

// The provider decides how long a second factor counts, by the length of its own session (decision 51, as the owner has it):
// one that it remembers from a month ago lets a session change things, and the server does not ask when it was.
func TestSecondFactorThatTheProviderRemembers(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.in.cfg.SecondFactor, pp.srv.in.second = &SecondFactor{ClientID: "upkeep-changes"}, "s3cret-too"
	resp, _ := pp.signIn(someClaims(map[string]any{"amr": []string{"pwd"}}), nil, nil)
	s := cookie(resp, sessionCookie)
	old := pp.clock().Add(-30 * 24 * time.Hour).Unix()
	resp, _ = pp.signInAs("upkeep-changes", "&second=1", someClaims(map[string]any{"aud": "upkeep-changes", "amr": []string{"pwd", "mfa"}, "auth_time": old}), nil, nil, s)
	if c := cookie(resp, sessionCookie); c != nil {
		s = c
	}
	if _, body := pp.get("GET", "/api/v1/me", "", s); !strings.Contains(body, `"changes":true`) {
		t.Errorf("a second factor that the provider remembers does not count: %s", body)
	}
}
