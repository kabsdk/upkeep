package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

// token writes the token to a file that only its owner can read, never prints it, and prints its SHA-256.
func TestToken(t *testing.T) {
	out, soon := filepath.Join(t.TempDir(), "token"), time.Now().AddDate(0, 6, 0).Format(time.DateOnly)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"token", "kabs", "--role", "operator", "--expires", soon, "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimSpace(string(data))
	sum := sha256.Sum256([]byte(secret))
	if strings.Contains(stdout.String(), secret) || !strings.Contains(stdout.String(), "sha256: "+hex.EncodeToString(sum[:])) {
		t.Errorf("printed:\n%s", stdout.String())
	}
	if fi, _ := os.Stat(out); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", fi.Mode().Perm())
	}
	if code := run([]string{"token", "kabs", "--expires", soon, "--out", out}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "there already") {
		t.Errorf("an existing token file was written over, or it doesn't say so: %s", stderr.String())
	}
	if code := run([]string{"token", "kabs", "--expires", time.Now().UTC().Format(time.DateOnly), "--out", out + "2"}, &stdout, &stderr); code != 2 {
		t.Error("a token that has expired already was made")
	}
	if code := run([]string{"token", "kabs", "--out", out + "2"}, &stdout, &stderr); code != 2 {
		t.Error("a token without an end was made")
	}
}

// A server whose certificate isn't from the CA in ca.pem, as one with people.tls, is refused, with what to do.
func TestOtherCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"agents":[]}`) }))
	defer srv.Close()
	// Every httptest server has the same certificate, so the other CA is one of the test's own.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Other CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"agents"}, &stdout, &stderr); code == 0 ||
		!strings.Contains(stderr.String(), "the server's certificate isn't from the CA in "+ca+". If the server has people.tls") {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
}

// An address without a port leads to 443, where a server isn't by itself.
func TestNoPort(t *testing.T) {
	t.Setenv("UPKEEP_CA", "")
	t.Setenv("HOME", t.TempDir())
	const hint = "has no port, which means 443: the Upkeep server is on 9443 unless people.listen in server.yaml says otherwise"
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	for _, c := range []struct {
		base string
		err  error
		want bool
	}{
		{"https://upkeep.example.com", refused, true},
		{"https://upkeep.example.com:9443", refused, false},
		{"https://upkeep.example.com", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "upkeep.example.com"}}, false},
		{"https://upkeep.example.com", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, false},
	} {
		cl, err := connect(c.base)
		if err != nil {
			t.Fatal(err)
		}
		cl.http.Transport = failing{c.err}
		_, asked := cl.do("GET", "/api/v1/agents", nil)
		_, page := cl.page()
		for _, err := range []error{asked, page} {
			if err == nil || strings.Contains(err.Error(), c.base+" "+hint) != c.want {
				t.Errorf("%s, %v: %v", c.base, c.err, err)
			}
		}
	}
}

// An address has to be one, and a password in it isn't used and isn't shown.
func TestServersAddress(t *testing.T) {
	if _, err := connect("upkeep01.infra.example.com"); err == nil || !strings.Contains(err.Error(), "such as https://upkeep01.infra.example.com:9443") {
		t.Error(err)
	}
	if !strings.Contains(usage, "  UPKEEP_SERVER       https://upkeep01.infra.example.com:9443 ") {
		t.Error("the usage has another address")
	}
	for _, base := range []string{"https://ann:hunter2@upkeep.example.com", "https://ann@upkeep.example.com:9443"} {
		if _, err := connect(base); err == nil || !strings.Contains(err.Error(), "has a user in the server's address") || strings.Contains(err.Error(), "ann") {
			t.Errorf("%s: %v", base, err)
		}
	}
}

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// run asks for the job, follows it to its end, and exits by its result. A token file that others can read is refused.
func TestRunFollows(t *testing.T) {
	var asked string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"an API token that the server doesn't have"}`)
			return
		}
		switch r.URL.Path {
		case "/api/v1/agents/a.example.com/jobs/patch/run":
			b, _ := io.ReadAll(r.Body)
			asked = string(b)
			w.WriteHeader(201)
			io.WriteString(w, `{"run":"patch-4"}`)
		case "/api/v1/agents/a.example.com/runs/patch-4/messages":
			io.WriteString(w, `{"n":1,"at":0,"text":"started"}`+"\n"+`{"n":2,"at":0,"command":1,"text":"Complete!"}`+"\n"+
				`{"n":3,"at":0,"text":"patch #4 failed","result":"failed"}`+"\n")
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o644)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"run", "a.example.com", "patch", "--reason", "Tuesday"}, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "can be read by others than you") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	os.Chmod(tok, 0o600)
	stdout.Reset()
	if code := run([]string{"run", "a.example.com", "patch"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--reason is needed") {
		t.Fatalf("without a reason: exit %d: %s", code, stderr.String())
	}
	code := run([]string{"run", "a.example.com", "patch", "--reason", "Tuesday"}, &stdout, &stderr)
	if code != 1 || asked != `{"reason":"Tuesday"}` {
		t.Fatalf("exit %d, asked %q: %s", code, asked, stderr.String())
	}
	if !regexp.MustCompile(`(?s)a.example.com started patch-4\n.* == started\n.*   Complete!\n.* == patch #4 failed\n$`).MatchString(stdout.String()) {
		t.Errorf("printed:\n%s", stdout.String())
	}
}

// The schedule commands: what get writes, put sends back with the reason; a refused change says each problem on its own
// line; each action goes to its own path; a wrong command or count of arguments is refused before anything is sent.
func TestSchedules(t *testing.T) {
	var asked []string
	older := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		asked = append(asked, r.Method+" "+r.URL.Path+" "+string(b))
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/schedules":
			io.WriteString(w, `{"revision":3,"time_zone":"Europe/Copenhagen","schedules":[{"name":"lb","job":"patch",`+
				`"targets":["group:lb"],"days":["tue"],"at":"03:00","at_once":1,"stop_on_failure":true}],`+
				`"status":[{"name":"lb","blocked":{"at":1,"run":2,"failed":[{"agent":"lb1.example.com","run":"patch-4",`+
				`"why":"patch-4 failed"}]},"missed":{"start":946778400000,"why":"it is blocked"},"runs":2,"last_start":946692000000},`+
				`{"name":"old","removed":true,"going":7,"runs":7}],"warnings":["schedule lb: lb2.example.com has no job patch, and will refuse it"]}`)
		case "GET /api/v1/agents":
			io.WriteString(w, `{"agents":[{"name":"a.example.com","connected":true,"status":"running","running":{"run":"patch-4"}},`+
				`{"name":"b.example.com","connected":false,"status":"lost","lost_since":946692000000},`+
				`{"name":"c.example.com","connected":true,"status":"state unknown","state_unknown":"what it said can't be used"},`+
				`{"name":"e.example.com","connected":true,"status":"runs unknown","runs_unknown":"the disk"},`+
				`{"name":"old.example.com","connected":false},`+
				`{"name":"d.example.com","connected":false,"status":"down","down_since":946692000000,"said_at":946692000000,`+
				`"lease":{"run":"patch-7","held":true,"since":946692000000}},`+
				`{"name":"g2.example.com","connected":true,"status":"config differs","differs_in":"lb","outside":true},`+
				`{"name":"h.example.com","connected":true,"status":"config differs","differs_in":"lb","reboot":{"run":"patch-5","step":"reboot",`+
				`"since":0}},`+
				`{"name":"e.example.com","connected":true,"status":"blocked","blocked":[{"run":"patch-2","why":"step drain failed",`+
				`"since":946692000000},{"run":"patch-3","why":"x","since":946692000000}],"more_blocked":2},`+
				`{"name":"f.example.com","connected":true,"status":"reboot pending","reboot":{"run":"patch-5","step":"reboot",`+
				`"since":946692000000,"window":"02:00-05:00"},"lease":{"run":"patch-5","held":true,"since":946692000000},"expires":{"use":"lease","until":946692000000}},`+
				`{"name":"g.example.com","connected":true,"status":"certificate expires","expires":{"use":"ca","until":946692000000},`+
				`"lease":{"run":"patch-1","held":false,"since":946692000000,"waits":"f.example.com has it"}},`+
				`{"name":"i.example.com","connected":false,"status":"quarantined","quarantined":{"at":946692000000,"by":"eve","reason":"its key"},`+
				`"paused":{"at":946692000000,"by":"bob","reason":"a new disk"},"said_at":946692000000,"reboot":{"run":"patch-5","step":"reboot","since":0}},`+
				`{"name":"j.example.com","connected":true,"status":"paused","paused":{"at":946692000000,"by":"bob","reason":"a new disk"},"state_unknown":"it is older","runs_unknown":"the disk"}]}`)
		case "PUT /api/v1/schedules":
			if strings.Contains(string(b), `"wednesday"`) {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"the schedules weren't changed: a; b","problems":["schedule 1 (lb): a","schedule 1 (lb): b"]}`)
				return
			}
			io.WriteString(w, `{"revision":4,"what":["changed lb: days tue → tue,thu"],"warnings":["schedule lb: w"]}`)
		case "GET /api/v1/agents/lb1.example.com/config":
			io.WriteString(w, `{"group":"lb","members":["lb1.example.com","lb2.example.com"],"boot_timeout":"10m0s",`+
				`"time_zone":"Etc/UTC","version":"v1","jobs":[{"name":"patch","remote":true,"lease":true,"reboot":true,`+
				`"remote_window":"01:00-05:00","remote_min_interval":"24h0m0s"}]}`)
		case "GET /api/v1/agents/lb1.example.com/runs/patch-4/config":
			io.WriteString(w, `{"sha256":"ab","file":"jobs:\n\n  patch:\n    steps: []","now":{"why":"x"}}`)
		case "GET /api/v1/agents/lb1.example.com/runs/patch-1/config":
			io.WriteString(w, `{"sha256":"ab","why":"it is too long","now":{"file":"jobs: now"}}`)
		case "GET /api/v1/agents/lb1.example.com/runs/patch-9/config":
			http.NotFound(w, r)
		case "GET /api/v1/agents/lb1.example.com/facts":
			io.WriteString(w, `{"facts":[{"job":"patch","key":"kernel.running","value":"5.14.0 \u001b[31mx","run":"patch-4","step":"check","at":1000,"old":true},{"job":"find-updates","key":"updates.pending","value":"3","run":"find-updates-92","step":"list","at":2000}]}`)
		case "GET /api/v1/facts":
			if older {
				io.WriteString(w, `{"agents":{"b.example.com":{"patch":{"a":"1"}}}}`)
				break
			}
			io.WriteString(w, `{"agents":{"lb2.example.com":{"patch":{"os":"AlmaLinux 10"}},"b.example.com":{"patch":{"os":"Debian 13","a":"1"}}},`+
				`"from":{"lb2.example.com":{"patch":{"os":{"run":"patch-1","at":1000}}},"b.example.com":{"patch":{"os":{"run":"patch-15","at":2000,"old":true},"a":{"run":"patch-15","at":2000}}}}}`)
		case "GET /api/v1/schedules/lb/runs":
			io.WriteString(w, `{"time_zone":"Europe/Copenhagen","runs":[{"schedule":"lb","n":2,"started":1,"ended":2,"result":"failed","notes":["stopped: lb1 failed"],`+
				`"agents":[{"agent":"lb1.example.com","state":"failed","run":"patch-4"},{"agent":"lb2.example.com","state":"skipped",`+
				`"note":"the run stopped"}]}]}`)
		case "POST /api/v1/schedules/lb/run":
			w.WriteHeader(201)
			io.WriteString(w, `{"run":3}`)
		case "POST /api/v1/schedules/lb/runs/3/stop":
			w.WriteHeader(202)
			io.WriteString(w, `{"stopped":"the agents that run finish, and no other starts"}`)
		case "POST /api/v1/schedules/lb/runs/3/stop-waiting":
			w.WriteHeader(202)
			io.WriteString(w, `{"stopped":"the server no longer waits for lb1.example.com"}`)
		case "POST /api/v1/schedules/check":
			if strings.Contains(asked[len(asked)-1], "nope") {
				io.WriteString(w, `{"what":[],"problems":["schedule 1 (nope): days has \"x\""],"warnings":[]}`)
				return
			}
			io.WriteString(w, `{"what":["changed lb: days tue → tue,thu"],"warnings":[]}`)
		case "POST /api/v1/schedules/lb/resume-anyway", "POST /api/v1/agents/a.example.com/pause", "POST /api/v1/agents/a.example.com/resume",
			"POST /api/v1/agents/a.example.com/quarantine", "POST /api/v1/agents/a.example.com/quarantine/end":
			io.WriteString(w, `{}`)
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"no such thing"}`)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	do := func(want int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != want {
			t.Fatalf("%v: exit %d, not %d: %s%s", args, code, want, stdout.String(), stderr.String())
		}
		return stdout.String() + stderr.String()
	}

	// The agents, as the page has them, and why; from a server from before the page, by whether they are connected.
	at := time.UnixMilli(946692000000).Local().Format(time.DateTime)
	if out := do(0, "agents"); out != "a.example.com                            running patch-4\n"+
		"b.example.com                            lost since "+time.UnixMilli(946692000000).Local().Format(time.DateTime)+"\n"+
		"c.example.com                            state unknown (what it said can't be used)\n"+
		"e.example.com                            runs unknown (the disk)\n"+
		"old.example.com                          lost\n"+
		"d.example.com                            down, rebooting since "+at+"; as it said at "+at+": has the group's lease for patch-7 since "+at+"\n"+
		"g2.example.com                           config differs: it says that it is in group lb, and none of that group's members names it\n"+
		"h.example.com                            config differs: group lb's members have different group configs; see upkeepctl config "+
		"on each; reboot pending for step reboot of patch-5\n"+
		"e.example.com                            blocked by patch-2 since "+at+": step drain failed (and by 3 more)\n"+
		"f.example.com                            reboot pending for step reboot of patch-5 since "+at+", may reboot 02:00-05:00"+
		"; its certificate for lease messages expires on "+at+"; has the group's lease for patch-5 since "+at+"\n"+
		"g.example.com                            certificate expires: the CA's certificate on "+at+
		"; asks for the group's lease for patch-1: f.example.com has it\n"+
		"i.example.com                            quarantined by eve since "+at+": its key; paused by bob since "+at+": a new disk; as it said at "+
		at+": reboot pending for step reboot of patch-5\n"+
		"j.example.com                            paused by bob since "+at+": a new disk; its own state unknown (it is older); its runs unknown (the disk)\n" {
		t.Errorf("agents:\n%s", out)
	}
	if out := do(0, "schedules"); !strings.Contains(out, "times in Europe/Copenhagen") ||
		!strings.Contains(out, "blocked since schedule lb #2 (lb1.example.com: patch-4 failed), until patch succeeds on lb1.example.com, "+
			"or resume --anyway") || !strings.Contains(out, "on group:lb") ||
		!strings.Contains(out, "didn't start at Sun 2000-01-02 03:00: it is blocked") ||
		!strings.Contains(out, "old                  removed; schedule old #7 goes on") ||
		!strings.Contains(out, "warnings:\n  schedule lb: lb2.example.com has no job patch") {
		t.Errorf("schedules printed:\n%s", out)
	}
	doc := do(0, "schedules", "get")
	if strings.Contains(doc, "status") || strings.Contains(doc, "time_zone") || strings.Contains(doc, "warnings") ||
		!strings.Contains(doc, `"revision": 3`) {
		t.Errorf("get wrote more or less than the document:\n%s", doc)
	}
	file := filepath.Join(dir, "schedules.json")
	os.WriteFile(file, []byte(strings.Replace(doc, `"tue"`, `"tue", "thu"`, 1)), 0o644)
	asked = nil
	if out := do(0, "schedules", "put", file, "--reason", "Thursdays too"); !strings.Contains(out, "revision 4:\n  changed lb: days tue → tue,thu\nwarnings:\n  schedule lb: w\n") {
		t.Errorf("put printed:\n%s", out)
	}
	if len(asked) != 1 || !strings.Contains(asked[0], `"revision":3`) || !strings.Contains(asked[0], `"reason":"Thursdays too"`) ||
		!strings.Contains(asked[0], `"thu"`) {
		t.Errorf("put sent %q", asked)
	}
	os.WriteFile(file, []byte(strings.Replace(doc, `"tue"`, `"wednesday"`, 1)), 0o644)
	if out := do(1, "schedules", "put", file, "--reason", "x"); !strings.Contains(out, "weren't changed:\n  schedule 1 (lb): a\n  schedule 1 (lb): b") {
		t.Errorf("a refused put printed:\n%s", out)
	}
	os.WriteFile(file, []byte(`{"schedules":[]}`), 0o644)
	asked = nil
	if out := do(1, "schedules", "put", file, "--reason", "x"); len(asked) != 0 || !strings.Contains(out, "no revision") {
		t.Errorf("a file without a revision was sent: %q %s", asked, out)
	}
	if out := do(1, "schedules", "put", file); !strings.Contains(out, "--reason is needed") {
		t.Errorf("a put without a reason: %s", out)
	}

	if out := do(0, "config", "lb1.example.com"); !strings.Contains(out, "boot_timeout 10m0s") ||
		!strings.Contains(out, "group lb: lb1.example.com, lb2.example.com") ||
		!strings.Contains(out, "needs the lease; reboots; the server may start it in 01:00-05:00; at most once in 24h0m0s") {
		t.Errorf("config printed:\n%s", out)
	}
	if out := do(0, "config", "lb1.example.com", "patch-4"); out != "jobs:\n\n  patch:\n    steps: []\n" {
		t.Errorf("a run's config:\n%s", out)
	}
	if out := do(1, "config", "lb1.example.com", "patch-1"); out != "upkeepctl: the config that patch-1 on lb1.example.com began with can't be shown: it is too long; its SHA-256 is ab\n" {
		t.Errorf("a run whose config isn't known: %s", out)
	}
	for _, x := range []struct{ args, want string }{
		{"facts lb1.example.com", "find-updates  updates.pending  find-updates-92 at " + stamp(2000) + "              3\npatch         kernel.running   patch-4 at " + stamp(1000) + ", not reported since  5.14.0 x\n"},
		{"facts lb1.example.com --job find-updates", "find-updates  updates.pending  find-updates-92 at " + stamp(2000) + "  3\n"},
		{"facts", "b.example.com    patch  a   patch-15 at " + stamp(2000) + "                      1\nb.example.com    patch  os  patch-15 at " + stamp(2000) + ", not reported since  Debian 13\nlb2.example.com  patch  os  patch-1 at " + stamp(1000) + "                       AlmaLinux 10\n"},
		{"facts --job wipe", "no fact was reported by the job wipe\n"},
	} {
		if out := do(0, strings.Fields(x.args)...); out != x.want {
			t.Errorf("%s:\n%s\nand not\n%s", x.args, out, x.want)
		}
	}
	older = true
	if out := do(1, "facts"); out != "upkeepctl: the Upkeep server is older than this upkeepctl and can't say which run reported a fact: update the server\n" {
		t.Errorf("facts of an older server: %s", out)
	}
	older = false
	if out := do(2, "facts", "a.example.com", "b.example.com"); !strings.HasPrefix(out, "upkeepctl facts: takes one AGENT, or none for all\n") {
		t.Errorf("facts of two: %s", out)
	}
	if out := do(1, "config", "lb1.example.com", "patch-9"); out != "upkeepctl: the Upkeep server is older than this upkeepctl and can't say which config a run began with: update the server\n" {
		t.Errorf("a server that doesn't know it: %s", out)
	}
	if out := do(1, "config", "lb1.example.com", "patch-8"); out != "upkeepctl: no such thing\n" {
		t.Errorf("a run that isn't there: %s", out)
	}
	if out := do(0, "schedule", "runs", "lb"); strings.Contains(out, "can't load") || !strings.Contains(out, "failed     at its time") ||
		!regexp.MustCompile(`lb1.example.com +failed +patch-4\n`).MatchString(out) ||
		!regexp.MustCompile(`lb2.example.com +skipped +the run stopped\n`).MatchString(out) {
		t.Errorf("runs printed:\n%s", out)
	}

	asked = nil
	do(0, "schedule", "run", "lb", "--reason", "now")
	if out := do(0, "schedule", "stop", "lb", "#3", "--reason", "enough"); out != "schedule lb #3: the agents that run finish, "+
		"and no other starts\n" {
		t.Errorf("stop printed %q", out)
	}
	if out := do(0, "schedule", "stop-waiting", "lb", "3", "--reason", "lb1 hangs"); out != "schedule lb #3: the server no longer waits for lb1.example.com\n" {
		t.Errorf("stop-waiting printed %q", out)
	}
	do(0, "schedule", "resume", "lb", "--anyway", "--reason", "fixed by hand")
	want := []string{`POST /api/v1/schedules/lb/run {"reason":"now"}`, `POST /api/v1/schedules/lb/runs/3/stop {"reason":"enough"}`,
		`POST /api/v1/schedules/lb/runs/3/stop-waiting {"reason":"lb1 hangs"}`,
		`POST /api/v1/schedules/lb/resume-anyway {"reason":"fixed by hand"}`}
	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Errorf("asked\n%s\nnot\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
	if out := do(1, "schedule", "pause", "nope", "--reason", "x"); !strings.Contains(out, "no such thing") {
		t.Errorf("a 404 printed %s", out)
	}

	asked = nil
	do(0, "agent", "pause", "a.example.com", "--reason", "a new disk")
	do(0, "agent", "resume", "a.example.com", "--reason", "it is in")
	if out := do(0, "agent", "quarantine", "a.example.com", "--reason", "its key"); !strings.Contains(out, "the server refuses a.example.com until an admin") {
		t.Errorf("quarantine printed %q", out)
	}
	do(0, "agent", "quarantine", "a.example.com", "--end", "--reason", "it was not")
	want = []string{`POST /api/v1/agents/a.example.com/pause {"reason":"a new disk"}`, `POST /api/v1/agents/a.example.com/resume {"reason":"it is in"}`,
		`POST /api/v1/agents/a.example.com/quarantine {"reason":"its key"}`, `POST /api/v1/agents/a.example.com/quarantine/end {"reason":"it was not"}`}
	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Errorf("asked\n%s\nnot\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}

	asked = nil
	doc = filepath.Join(dir, "doc.json")
	os.WriteFile(doc, []byte(`{"revision":3,"schedules":[{"name":"lb"}]}`), 0o600)
	if out := do(0, "schedules", "check", doc); out != "  changed lb: days tue → tue,thu\n" {
		t.Errorf("check printed %q", out)
	}
	os.WriteFile(doc, []byte(`{"revision":3,"schedules":[{"name":"nope"}]}`), 0o600)
	if out := do(1, "schedules", "check", doc); !strings.Contains(out, "it would be refused:\n  schedule 1 (nope): days has") {
		t.Errorf("check printed %q", out)
	}
	if want := `POST /api/v1/schedules/check {"schedules":[{"name":"lb"}]}`; asked[1] != want {
		t.Errorf("asked %s, not %s", asked[1], want)
	}
	os.WriteFile(doc, []byte(`{"revision":2,"schedules":[{"name":"lb"}]}`), 0o600)
	if out := do(1, "schedules", "check", doc); !strings.Contains(out, "is from revision 2, and the schedules are at 3 now") {
		t.Errorf("check of an old file printed %q", out)
	}

	asked = nil
	do(2, "agent", "pause", "a.example.com", "--end", "--reason", "x")
	do(2, "schedule", "pause", "lb", "--anyway", "--reason", "x")
	do(2, "agent", "stop", "a.example.com")
	do(2, "schedule", "start", "lb")
	do(2, "schedule", "stop", "lb", "--reason", "x")
	do(2, "schedules", "put")
	if out := do(2, "config"); !strings.HasPrefix(out, "upkeepctl config: takes AGENT, or AGENT and RUN\n") {
		t.Errorf("config without an agent: %s", out)
	}
	do(2, "config", "a.example.com", "patch-1", "patch-2")
	if len(asked) != 0 {
		t.Errorf("a wrong command was sent: %q", asked)
	}
}

// Times are shown in the server's zone; one that this machine can't load, such as an abbreviation, is said.
func TestZoneOf(t *testing.T) {
	var out bytes.Buffer
	if loc := zoneOf("Europe/Copenhagen", &out); loc.String() != "Europe/Copenhagen" || out.Len() != 0 {
		t.Errorf("%s, %q", loc, out.String())
	}
	if loc := zoneOf("CEST", &out); loc != time.Local || !strings.Contains(out.String(), `the server's time zone is "CEST", which this `+
		"machine can't load: times are shown in its own") {
		t.Errorf("%s, %q", loc, out.String())
	}
}

// With the CA's CRL beside its certificate, upkeepctl sends nothing to a server whose certificate is revoked, or when it can't tell.
func TestRevokedServer(t *testing.T) {
	ca, other, key := identitytest.New("Upkeep CA"), identitytest.New("Upkeep CA 2"), identitytest.Key()
	cert := ca.Issue("localhost", &key.PublicKey, identitytest.ForServer, func(c *x509.Certificate) {
		c.NotBefore, c.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	})
	var asked atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Store(true)
		io.WriteString(w, `{"agents":[]}`)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	dir := t.TempDir()
	crl := filepath.Join(dir, "crl.pem")
	os.WriteFile(filepath.Join(dir, "token"), []byte("made-for-this-test\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", "https://localhost:"+port)
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	for _, x := range []struct {
		name string
		cas  []*x509.Certificate
		crl  []byte
		want string // or "" if it is taken
	}{
		{"no CRL", []*x509.Certificate{ca.Cert}, nil, ""},
		{"it isn't revoked", []*x509.Certificate{ca.Cert}, ca.Revoke(), ""},
		{"it is revoked", []*x509.Certificate{ca.Cert}, ca.Revoke(cert), "the server's certificate is revoked, by " + crl},
		{"a CRL that can't be used", []*x509.Certificate{ca.Cert}, []byte("damaged\n"), crl + ", which says what the CA beside it has revoked, can't be used: "},
		{"only another CA's CRL", []*x509.Certificate{ca.Cert, other.Cert}, other.Revoke(), "nobody can say whether the server's certificate was revoked"},
	} {
		t.Run(x.name, func(t *testing.T) {
			asked.Store(false)
			os.WriteFile(filepath.Join(dir, "ca.pem"), identitytest.PEM(x.cas...), 0o644)
			os.Remove(crl)
			if x.crl != nil {
				os.WriteFile(crl, x.crl, 0o644)
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"agents"}, &stdout, &stderr)
			if (code == 0) != (x.want == "") || asked.Load() != (x.want == "") || !strings.Contains(stderr.String(), x.want) {
				t.Errorf("exit %d, asked %v: %s", code, asked.Load(), stderr.String())
			}
		})
	}
}

// The lists of runs and changes take the choices that the API has, and say how to go on. What reads them on stdout gets no more than the list.
func TestOlder(t *testing.T) {
	var asked, runs, changes string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/server" {
			fmt.Fprint(w, `{"time_zone":"Pacific/Kiritimati"}`)
			return
		}
		asked = r.URL.RequestURI()
		more := `,"more":"77.1.a.example.com/patch-3\u001b[1m"`
		if r.URL.Query().Has("before") {
			more = ""
		}
		fmt.Fprintf(w, `{"time_zone":"UTC","runs":[%s],"changes":[%s]%s}`, runs, changes, more)
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca, tok := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", ca)
	t.Setenv("UPKEEP_TOKEN_FILE", tok)
	day := fmt.Sprint(time.Date(2026, 12, 17, 0, 0, 0, 0, time.Local).UnixMilli())
	there := fmt.Sprint(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixMilli()) // the same day begins 14 hours before UTC's in Kiritimati
	for _, c := range []struct {
		args, want string
		code       int
		none       string
	}{
		{"runs a.example.com", "/api/v1/agents/a.example.com/runs?", 0, ""},
		{"runs a.example.com --job patch --result failed,blocked --before 2026-12-17", "/api/v1/agents/a.example.com/runs?before=" + day + "&job=patch&result=failed%2Cblocked", 0, `a.example.com has no runs with --job "patch" --result "failed,blocked" --before "2026-12-17"`},
		{"runs --before 77.1.a.example.com/patch-3 a.example.com", "/api/v1/agents/a.example.com/runs?before=77.1.a.example.com%2Fpatch-3", 0, `a.example.com has no runs with --before "77.1.a.example.com/patch-3"`},
		{"schedule runs lb --before #55", "/api/v1/schedules/lb/runs?before=55", 0, `lb has no runs with --before "55"`},
		{"schedules changes --before 2026-12-17", "/api/v1/schedules/changes?before=" + there, 0, `there are no changes with --before "2026-12-17"`},
		{"schedules changes --before 1797465600000.2.5", "/api/v1/schedules/changes?before=1797465600000.2.5", 0, `there are no changes with --before "1797465600000.2.5"`},
		{"schedule runs lb", "/api/v1/schedules/lb/runs?", 0, ""},
		{"schedules changes", "/api/v1/schedules/changes?", 0, ""},
		{"runs a.example.com --before 55", "", 2, ""},
		{"runs a.example.com --before #55", "", 2, ""},
		{"runs a.example.com --before 2026-1-1", "", 2, ""},
		{"schedules changes --before 55", "", 2, ""},
		{"schedules changes --before 17.02.2026", "", 2, ""},
		{"schedules changes --before 1.2.2026", "", 2, ""},
		{"runs a.example.com --before 1.1.2026", "", 2, ""},
		{"runs a.example.com --before last.week", "", 2, ""},
		{"runs a.example.com --before=", "", 2, ""},
		{"runs a.example.com --job=", "", 2, ""},
		{"runs a.example.com --result=", "", 2, ""},
		{"schedule runs lb --before 2026-12-17", "", 2, ""},
		{"schedule runs lb --before 0", "", 2, ""},
		{"schedule runs lb --result failed", "", 2, ""},
		{"agents --before 2026-12-17", "", 2, ""},
	} {
		asked = ""
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(c.args), &stdout, &stderr); code != c.code || asked != c.want {
			t.Errorf("%s: exit %d, asked %q: %s", c.args, code, asked, stderr.String())
		}
		says := c.none + "\n"
		if !strings.Contains(c.args, "--") {
			says = "there are older ones: --before 77.1.a.example.com/patch-3\n"
		}
		if stdout.Len() > 0 || c.code == 0 && stderr.String() != says {
			t.Errorf("%s: it says %q, and on stdout %q", c.args, stderr.String(), stdout.String())
		}
	}
	// A server from before 0.2.0 knows none of these questions, and gives the latest of all.
	runs = `{"run":"patch-3","n":3,"started":1797465600000,"result":"succeeded"}`
	changes = `{"revision":3,"at":1797465600000}`
	for args, ok := range map[string]bool{
		"runs a.example.com --result failed": false, "runs a.example.com --result failed,succeeded": true, "runs a.example.com --result failed,unknown": false, "runs a.example.com --result unknown,succeeded": true,
		"runs a.example.com --before 2026-01-01": false, "runs a.example.com --before 1797465600000.1.a.example.com/patch-4": true, "runs a.example.com": true,
		"schedule runs lb --before 3": false, "schedule runs lb --before 4": true, "schedules changes --before 2026-01-01": false, "schedules changes --before 1797465600000.2.4": true,
	} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), &stdout, &stderr); (code == 0) != ok || (stdout.Len() > 0) != ok || strings.Contains(stderr.String(), "is older than this upkeepctl") == ok {
			t.Errorf("%s: exit %d, on stdout %q: %s", args, code, stdout.String(), stderr.String())
		}
	}
	// A result that this upkeepctl doesn't know may be one that a newer server doesn't either.
	for result, ok := range map[string]bool{"": false, "succeeded": false, "nothing to do": false, "reboot pending": false, "failed": false, "blocked": false, "deferred": true, "aborted": false, "skipped": true} {
		if ended(result, url.Values{"result": {"deferred,unknown"}}) != ok {
			t.Errorf("a run that says %q: %v for --result deferred,unknown", result, !ok)
		}
	}
}

// schedule now says each agent's turn, and schedules coming what starts, with what is in its way.
func TestAhead(t *testing.T) {
	asked, answer := "", ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String()
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	for _, c := range []struct{ args, path, answer, want string }{
		{"schedule now apps", "/api/v1/schedules/apps/now", `{"time_zone":"UTC","at":1,"job":"patch","at_once":2,"runs":2,"off":"paused","outside":"window","days":["mon"],"window":"02:00-05:00","notes":["group:x: nobody is in it"],"agents":[` +
			`{"agent":"a.example.com","turn":"runs"},{"agent":"b.example.com","turn":"refused","why":"too soon","text":"too soon after patch #4","from":946692000000},{"agent":"c.example.com","turn":"runs"},` +
			`{"agent":"d.example.com","turn":"no lease","why":"member","text":"no lease while b.example.com is quarantined"}]}`,
			"as it is now, schedule apps runs patch on 2 of 4 agents, 2 at a time; each decides at its turn\n" +
				"now is outside its window, 02:00-05:00: a run that a person starts runs all the same\nthe schedule is paused, and stays so\nit leaves out a group: group:x: nobody is in it\n" +
				"a run that gets no lease does its first steps, up to the one that needs it, and goes on if it comes within a minute\n" +
				fmt.Sprintf("%-40s no lease  no lease while b.example.com is quarantined\n%-40s refused   too soon after patch #4, until Sat 2000-01-01 02:00\n%-40s runs\n%-40s runs\n", "d.example.com", "b.example.com", "a.example.com", "c.example.com")},
		{"schedule now apps", "/api/v1/schedules/apps/now", `{"time_zone":"UTC","at":1,"job":"patch","at_once":1,"runs":1,"outside":"days","days":["mon","tue"],"window":"02:00-05:00","agents":[{"agent":"a.example.com","turn":"runs"}]}`,
			"as it is now, schedule apps runs patch on 1 of 1 agents, 1 at a time; each decides at its turn\nnow is outside its days, mon,tue 02:00-05:00: a run that a person starts runs all the same\n" + fmt.Sprintf("%-40s runs\n", "a.example.com")},
		{"schedule now apps", "/api/v1/schedules/apps/now", `{"time_zone":"UTC","at":1,"job":"patch","at_once":2,"runs":1,"going":7,"outside":"window","window":"02:00-05:00","agents":[{"agent":"a.example.com","turn":"runs"}]}`,
			"schedule apps #7 goes on: a start is refused until that has ended\n"},
		{"schedules coming", "/api/v1/schedules/coming", `{"time_zone":"Europe/Copenhagen","days":7,"starts":[{"schedule":"db","job":"patch","at":946692000000,"agents":2,"off":"paused"},` +
			`{"schedule":"apps","job":"patch","at":946692000000,"until":946695600000,"agents":5,"usually":61400,"late":true,"most":125000,"overlaps":[{"schedule":"db","at":946692000000,"agents":["a","b"],"groups":["db"]},` +
			`{"schedule":"lb","at":946690000000,"groups":["x","y"],"more_groups":3},{"schedule":"apps","at":946690000000,"run":7},{"schedule":"web","at":946690000000,"run":3,"agents":["c"],"more_agents":9}],"more_overlaps":2}]}`,
			"the next 7 days, times in Europe/Copenhagen\n" +
				"Sat 2000-01-01 03:00  db                   patch          on 2 agents, how long it takes isn't known\n  starts nothing: the schedule is paused\n" +
				"Sat 2000-01-01 03:00  apps                 patch          on 5 agents, usually takes 1m1s\n" +
				"  it has taken up to 2m5s, so the last agents may not get their turn before its window closes, Sat 2000-01-01 04:00\n" +
				"  schedule db starts at the same time, also on a, b, which refuses it while that runs there; and on others of group db: deferred while one of them has the lease\n  schedule lb usually still goes on then, on others of group x, y, 3 more: deferred while one of them has the lease\n" +
				"  schedule apps #7 usually still goes on then, and this start is missed as long as it does\n  schedule web #3 goes on now, and usually still does then, also on c, 9 more, which refuses it while that runs there\n  and 2 more overlaps\n"},
		{"schedules coming", "/api/v1/schedules/coming", `{"time_zone":"UTC","days":7,"starts":[]}`, "the next 7 days, times in UTC\nno schedule starts anything\n"},
	} {
		answer = c.answer
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(c.args), &stdout, &stderr); code != 0 || asked != c.path || stdout.String() != c.want {
			t.Errorf("%s: exit %d, asked %s:\n%s%s\nnot\n%s", c.args, code, asked, stdout.String(), stderr.String(), c.want)
		}
	}
	// A server of 0.1.0 has neither path. One that has them says which schedule isn't there.
	srv.Config.Handler = http.NotFoundHandler()
	for _, args := range []string{"schedule now apps", "schedules coming"} {
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(args), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "is older than this upkeepctl") {
			t.Errorf("%s with an older server: exit %d, %s", args, code, stderr.String())
		}
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"there is no schedule apps"}`)
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"schedule", "now", "apps"}, &stdout, &stderr); code != 1 || stderr.String() != "upkeepctl: there is no schedule apps\n" {
		t.Errorf("no such schedule: exit %d, %s", code, stderr.String())
	}
}

// agents --job says of each agent that has the job when it last ran, last succeeded and runs next, and on stderr who doesn't have it.
func TestAgentsOfJob(t *testing.T) {
	asked, answer := "", ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String()
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	do := func(args ...string) (int, string, string) {
		asked = ""
		var stdout, stderr bytes.Buffer
		code := run(args, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	at := time.UnixMilli(946692000000).Local().Format(time.DateTime)
	last := `"last":{"run":"patch-4","job":"patch","started":1,"ended":946692000000,"result":"failed"}`
	for _, c := range []struct{ agent, want string }{
		{`"status":"online",` + last + `,"last_success":{"run":"patch-3","ended":946692000000,"result":"nothing to do"},"next":[{"schedule":"p","job":"patch","at":946692000000}]`,
			"online; last run patch-4 failed at " + at + "; last success patch-3 at " + at + "; next at " + at},
		{`"status":"online"`, "online; never ran; never succeeded; not scheduled"},
		{`"status":"online",` + last + `,"next":[{"schedule":"p","job":"patch","waits":7}]`, "online; last run patch-4 failed at " + at + "; never succeeded; next now: waiting in schedule p #7"},
		{`"status":"blocked","blocked":[{"run":"patch-4","why":"x"}],` + last + `,"next":[{"schedule":"p","job":"patch","lease":true,"at":946692000000}]`,
			"blocked by patch-4: x; last run patch-4 failed at " + at + "; never succeeded; next: none while the agent is blocked"},
		{`"status":"blocked","blocked":[{"run":"patch-4","why":"x"}],"next":[{"schedule":"p","job":"patch","at":946692000000}]`, "blocked by patch-4: x; never ran; never succeeded; next at " + at},
		{`"status":"online","next":[{"schedule":"p","job":"patch","at":946692000000},{"schedule":"q","job":"patch","at":946692099000}]`, "online; never ran; never succeeded; next at " + at},
		{`"status":"online","last_reboot":"done",` + strings.Replace(last, "failed", "reboot pending", 1), "online; last run patch-4 reboot pending at " + at + ", rebooted since; never succeeded; not scheduled"},
		{`"status":"lost","never_connected":true,` + strings.Replace(last, "failed", "reboot pending", 1), "lost, never connected; last run patch-4 reboot pending at " + at + "; never succeeded; not scheduled"}, // so nobody knows
		{`"status":"reboot pending","last_reboot":"waits","reboot":{"run":"patch-4","step":"patch"},` + strings.Replace(last, "failed", "reboot pending", 1), "reboot pending for step patch of patch-4; last run patch-4 reboot pending at " + at + "; never succeeded; not scheduled"},
		{`"status":"state unknown","state_unknown":"older",` + strings.Replace(last, "failed", "reboot pending", 1), "state unknown (older); last run patch-4 reboot pending at " + at + "; never succeeded; not scheduled"},
		{`"status":"online","next":[{"schedule":"p","job":"patch","off":"paused"}]`, "online; never ran; never succeeded; next: none while schedule p is paused"},
		{`"status":"online","next":[{"schedule":"p","job":"patch","off":"agent quarantined"}]`, "online; never ran; never succeeded; next: none while the agent is quarantined"},
		{`"status":"runs unknown","runs_unknown":"the disk"`, "runs unknown (the disk); not scheduled"},
	} {
		answer = `{"job":"patch","agents":[{"name":"a.example.com",` + c.agent + `}]}`
		if code, out, more := do("agents", "--job", "patch"); code != 0 || asked != "/api/v1/agents?job=patch" || out != fmt.Sprintf("%-40s %s\n", "a.example.com", c.want) || more != "" {
			t.Errorf("exit %d, asked %q:\n%s%swant %s", code, asked, out, more, c.want)
		}
	}
	answer = `{"job":"nope","agents":[],"without":["a.example.com","b.example.com"],"unknown":["c.example.com"]}`
	if code, out, more := do("agents", "--job", "nope"); code != 0 || asked != "/api/v1/agents?job=nope" || out != "" || more != "no agent is known to have the job nope\n"+
		"2 don't have the job: a.example.com, b.example.com\n1 may have it, as the server doesn't know their configs: c.example.com\n" {
		t.Errorf("exit %d, asked %q: %s%s", code, asked, out, more)
	}
	answer = `{"agents":[{"name":"a.example.com","status":"online",` + last + `}]}` // an older server gives all agents, each with its last run of any job
	if code, out, more := do("agents", "--job", "patch"); code != 1 || out != "" || !strings.Contains(more, "is older than this upkeepctl") || !strings.Contains(more, "leave --job out") {
		t.Errorf("exit %d: %s%s", code, out, more)
	}
	for _, args := range [][]string{{"agents", "--job="}, {"agents", "--result", "failed"}, {"watch", "a", "b", "--job", "patch"}} {
		if code, _, _ := do(args...); code != 2 || asked != "" {
			t.Errorf("%v: exit %d, asked %q", args, code, asked)
		}
	}
}
