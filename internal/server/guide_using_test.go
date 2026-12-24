package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/guidetest"
)

// without is an answer without the guide's … and the commas that they leave behind.
func without(s string) string {
	var b strings.Builder
	in := false // a string
	for i, c := range s {
		switch {
		case c == '"' && (i == 0 || s[i-1] != '\\'):
			in = !in
		case c == '…' && !in:
			continue
		}
		b.WriteRune(c)
	}
	s = regexp.MustCompile(`,(\s*,)+`).ReplaceAllString(b.String(), ",")
	s = regexp.MustCompile(`([\[{]\s*),`).ReplaceAllString(s, "$1")
	return regexp.MustCompile(`,(\s*[\]}])`).ReplaceAllString(s, "$1")
}

// An agent of which every status of the guide's table is true has the first of them, and then each of the others in turn, once the one before it
// has ended.
func TestGuideStatuses(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	s, now, day := pp.srv, pp.clock().UnixMilli(), int64(24*60*60*1000)
	st := &agentStatus{blocked: []BlockInfo{{Run: "patch-1"}}, reboot: &RebootInfo{Run: "patch-1"}, rebooting: now, expires: &CertInfo{Until: now + day}}
	s.mu.Lock()
	s.configs["a.example.com"] = &AgentConfig{BootTimeout: Duration(time.Hour)}
	s.statuses["a.example.com"] = st
	s.held = map[string]Held{"a.example.com": {Paused: &Action{}, Quarantined: &Action{}}}
	s.mu.Unlock()
	info, differs := AgentInfo{Name: "a.example.com", Running: &RunInfo{}, RunsUnknown: "the disk"}, "lb"
	ends := []func(){
		func() { s.held["a.example.com"] = Held{Paused: &Action{}} },
		func() { st.rebooting = 0 },
		func() { info.Connected = true },
		func() { st.blocked = nil },
		func() { differs = "" },
		func() { info.Running = nil },
		func() { st.expires = nil },
		func() { delete(s.statuses, "a.example.com") }, // as only what an agent says of itself has a reboot
		func() { delete(s.held, "a.example.com") },
		func() { s.statuses["a.example.com"] = &agentStatus{} },
		func() { info.RunsUnknown = "" },
		func() {},
	}
	rows := guidetest.Table(t, "agent-status")[1:]
	if len(rows) != len(ends) {
		t.Fatalf("the guide has %d statuses, and not %d", len(rows), len(ends))
	}
	for i, end := range ends {
		is := AgentInfo{Name: info.Name, Connected: info.Connected, Running: info.Running, RunsUnknown: info.RunsUnknown}
		s.status(&is, differs)
		if !strings.EqualFold(is.Status, rows[i][0]) {
			t.Errorf("the guide's status %d is %s, and an agent's is %s", i+1, rows[i][0], is.Status)
		}
		s.mu.Lock()
		end()
		s.mu.Unlock()
	}
}

// Each request in "The API by example" is one that the server has, and what it answers there has only fields that it may have.
func TestGuideAPIExamples(t *testing.T) {
	templates := map[string]any{"POST /agents/{agent}/jobs/{job}/run": struct {
		Run string `json:"run"`
	}{}}
	for path, of := range answers {
		method, path := methodOf(path)
		templates[method+" "+path] = of
	}
	asked, pp := 0, newPeople(t, "app01.infra.example.com")
	var refusals []int
	section := guidetest.Section(t, "api-examples")
	for _, pre := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(section, -1) {
		for _, part := range strings.Split("\n"+guidetest.Shown(pre[1]), "\n$ ")[1:] {
			command, answer, _ := strings.Cut(part, "\n")
			m := regexp.MustCompile(`^api "?(/[^" ?]*)(\?[^" ]*)?"?(.*)$`).FindStringSubmatch(command)
			if m == nil {
				continue // it makes a variable or a function
			}
			asked++
			method := "GET"
			if strings.Contains(m[3], " -d ") {
				method = "POST"
			}
			var of any
			for t := range templates {
				if regexp.MustCompile("^" + regexp.MustCompile(`\{\w+\}`).ReplaceAllString(t, "[^/]+") + "$").MatchString(method + " " + m[1]) {
					of = templates[t]
				}
			}
			if of == nil {
				t.Errorf("%s: the API has no such request", command)
				continue
			}
			if strings.HasPrefix(answer, `{"error"`) {
				of = struct {
					Error string `json:"error"`
				}{}
				_, body, _ := strings.Cut(m[3], "-d '")
				status, says := pp.ask(method, "/api/v1"+m[1]+m[2], strings.TrimSuffix(body, "'"), bearer("op-token-of-at-least-32-characters"))
				if strings.Contains(m[1], "/jobs/nope/") {
					status = http.StatusConflict // the agent says it, and internal/jobs has what
				} else if strings.Replace(strings.TrimSpace(says), ":", ": ", 1) != answer {
					t.Errorf("%s: the server says %s", command, says)
				}
				refusals = append(refusals, status)
			}
			d := json.NewDecoder(strings.NewReader(without(answer)))
			d.DisallowUnknownFields()
			n := 0
			for ; ; n++ {
				if err := d.Decode(reflect.New(reflect.TypeOf(of)).Interface()); err == io.EOF {
					break
				} else if err != nil {
					t.Errorf("%s: %v", command, err)
					break
				}
			}
			if n == 0 {
				t.Errorf("%s: no answer is shown", command)
			}
		}
	}
	if asked < 9 || len(refusals) != 3 {
		t.Fatalf("only %d requests are shown, and %d that are refused", asked, len(refusals))
	}
	if want := fmt.Sprintf("comes with a status of its own, here %d, %d and %d.", refusals[0], refusals[1], refusals[2]); !strings.Contains(guidetest.Shown(section), want) {
		t.Errorf("it doesn't say %q", want)
	}
	if want := "<b>A long list</b> comes " + strconv.Itoa(runsLimit) + " runs at a time."; !strings.Contains(section, want) {
		t.Errorf("it doesn't say %q", want)
	}
}

// The two nights of the guide's schedule go as its tables say.
func TestGuideNights(t *testing.T) {
	says := regexp.MustCompile(`runs patch on the group ldap, in the window (\S+), and waits (\d+) minutes between two agents:`).
		FindStringSubmatch(guidetest.Shown(guidetest.Section(t, "schedules")))
	if says == nil {
		t.Fatal("the text above the tables doesn't say what the schedule is")
	}
	for _, id := range []string{"good-night", "bad-night"} {
		t.Run(id, func(t *testing.T) {
			rows := guidetest.Table(t, id)
			if want := []string{"Time", "ldap01", "ldap02", "The schedule"}; !slices.Equal(rows[0], want) {
				t.Fatalf("the table has the columns %q", rows[0])
			}
			synctest.Test(t, func(t *testing.T) {
				f := newFleet() // of its group lb, a is ldap01 and b is ldap02
				w := newSched(t, f, NewMemoryStore())
				w.put("kabs", Schedule{Name: "ldap-nightly", Job: "patch", Targets: []string{"group:lb"}, Window: says[1], Wait: says[2] + "m"})
				clock := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04") }
				for _, row := range rows[1:] {
					at, err := time.Parse("15:04", row[0][:5])
					if err != nil {
						t.Fatal(err)
					}
					now := time.Now().UTC()
					next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
					if !next.After(now) {
						next = next.AddDate(0, 0, 1)
					}
					if tomorrow := next.Day() != now.Day(); tomorrow != strings.HasSuffix(row[0], " the next night") {
						t.Errorf("%s is on the same day: %t", row[0], !tomorrow)
					}
					time.Sleep(time.Until(next))
					synctest.Wait()
					turns := map[string]string{} // what a member's cell says of its turn
					for i, agent := range []string{"a.example.com", "b.example.com"} {
						cell := row[i+1]
						switch {
						case cell == "" || strings.HasPrefix(cell, "You repair"):
						case strings.HasPrefix(cell, "You run patch there: Succeeded"):
							w.s.succeeded(agent, "patch", "patch-99", true)
						case strings.HasPrefix(cell, "patch starts"):
							turns[agent] = turnRunning
						case strings.HasPrefix(cell, "Succeeded"), strings.HasPrefix(cell, "Blocked"):
							turns[agent] = strings.ToLower(regexp.MustCompile(`^\w+`).FindString(cell))
							f.end(t, agent, "patch-"+strconv.Itoa(f.n[agent]), turns[agent])
						case cell == "Waits for its turn", cell == "Waits for "+says[2]+" minutes":
							turns[agent] = turnWaiting
						case cell == "Skipped":
							turns[agent] = turnSkipped
						default:
							t.Errorf("%s: nobody knows what %q means", row[0], cell)
						}
					}
					st := w.status("ldap-nightly")
					run := w.run("ldap-nightly", st.Runs)
					for _, turn := range run.Agents {
						want := turns[turn.Agent]
						if want != "" && turn.State != want {
							t.Errorf("%s: %s is %s, and the table says %q", row[0], turn.Agent, turn.State, row)
						}
						if want == turnRunning && clock(turn.Started) != row[0][:5] {
							t.Errorf("%s: %s started at %s", row[0], turn.Agent, clock(turn.Started))
						}
					}
					is := "Running"
					switch tomorrow := st.Next == time.Date(next.Year(), next.Month(), next.Day()+1, 1, 0, 0, 0, time.UTC).UnixMilli(); {
					case run.Ended == 0:
					case st.Blocked != nil && turns["a.example.com"] == "blocked":
						is = "Failed, and blocked"
					case st.Blocked != nil:
						is = "Still blocked"
					case turns["b.example.com"] != "" && tomorrow:
						is = "Succeeded, next tomorrow at 01:00"
					case tomorrow:
						is = "Next tomorrow at 01:00"
					}
					if is != row[3] || (is == "Failed, and blocked") != (run.Ended > 0 && run.Result == "failed" && len(turns) > 0) {
						t.Errorf("%s: the schedule is %q, its run %q, and the table says %q", row[0], is, run.Result, row[3])
					}
				}
			})
		})
	}
}

// Who may do what is as the API has it.
func TestGuideRoles(t *testing.T) {
	needs := map[string]string{ // by the row of the table
		"See everything, with every config and all output":           "viewer",
		"Run and abort jobs, pause agents, change and run schedules": "operator",
		"Quarantine an agent": "admin",
	}
	change := map[string]string{} // by request
	for e, role := range endpoints {
		if role != "viewer" && role != "code" {
			change[e] = role
		}
	}
	rows := guidetest.Table(t, "roles")
	for _, row := range rows[1:] {
		least := needs[row[0]]
		for i, who := range rows[0][1:] {
			if want := map[bool]string{true: "yes", false: "no"}[roles[strings.ToLower(who)] >= roles[least]]; least == "" || row[i+1] != want {
				t.Errorf("%s, a %s: %s, not %s", row[0], who, row[i+1], want)
			}
		}
		for e, role := range change {
			if (least == "admin") == strings.Contains(e, "/quarantine") && least != "viewer" {
				if role != least {
					t.Errorf("%s needs the role %s, and the guide says %s", e, role, least)
				}
				delete(change, e)
			}
		}
	}
	if len(rows) != 1+len(needs) || len(change) > 0 {
		t.Errorf("%d rows, and none for %v", len(rows), change)
	}
}

// What the example of monitoring shows of the alerts is in their file.
func TestGuideAlertsExample(t *testing.T) {
	b, err := os.ReadFile("../../monitoring/alerts.yml")
	if err != nil {
		t.Fatal(err)
	}
	shown := guidetest.Shown(guidetest.Section(t, "metrics"))
	if want := fmt.Sprintf("SUCCESS: %d rules found", len(regexp.MustCompile(`(?m)^ *- (alert|record): `).FindAll(b, -1))); !strings.Contains(shown, want) {
		t.Errorf("it doesn't show %q", want)
	}
	named := regexp.MustCompile(`alertname="(\w+)"`).FindAllStringSubmatch(shown, -1)
	for _, m := range named {
		if !strings.Contains(string(b), "- alert: "+m[1]+"\n") {
			t.Errorf("there is no alert %s", m[1])
		}
	}
	if len(named) == 0 {
		t.Fatal("it shows no alert that fires")
	}
	// An agent's metrics count as old after 90 seconds, and then the alert waits.
	waits := regexp.MustCompile(`- alert: ` + named[0][1] + `\n.*\n +for: (\d+)m\n`).FindSubmatch(b)
	if says := regexp.MustCompile(`After about (\d+) minutes`).FindStringSubmatch(shown); waits == nil || says == nil {
		t.Error("it doesn't say after how long the alert fires, or the alert doesn't")
	} else if at, _ := strconv.Atoi(string(waits[1])); says[1] != strconv.Itoa(at+2) {
		t.Errorf("it says that %s fires after about %s minutes, and the alert waits for %d", named[0][1], says[1], at)
	}
}

// Whoever copies the steps of "Metrics and alerts" lets in Prometheus and nobody else, and the alerts find what it scrapes.
func TestGuideMetrics(t *testing.T) {
	shown := guidetest.Shown(guidetest.Section(t, "metrics"))
	one := func(of, re string) string {
		t.Helper()
		found := regexp.MustCompile(re).FindAllStringSubmatch(of, -1)
		if len(found) != 1 {
			t.Fatalf("%d of %s, not one", len(found), re)
		}
		return found[0][1]
	}
	file := func(name string) string {
		t.Helper()
		b, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	prometheus := one(shown, `a Prometheus on another machine have them, here at ([\d.]+),`)
	agent := one(file("dist/systemd/upkeep-metrics.socket"), `(?m)^ListenStream=127\.0\.0\.1:(\d+)$`)
	server := one(file("dist/systemd/upkeep-server-metrics.socket"), `(?m)^ListenStream=127\.0\.0\.1:(\d+)$`)
	at := 0
	for _, want := range []string{ // in this order: the port is open to everybody if the firewall comes after it
		"app01$ sudo firewall-cmd --permanent --add-rich-rule=\\\n'rule family=ipv4 source address=" + prometheus + " port port=" + agent + " protocol=tcp accept'\n",
		"upkeep01$ sudo firewall-cmd --permanent --add-rich-rule=\\\n'rule family=ipv4 source address=" + prometheus + " port port=" + server + " protocol=tcp accept'\n",
		"[Socket]\nListenStream=\nListenStream=" + agent + "\nIPAddressDeny=any\nIPAddressAllow=localhost " + prometheus + "\n",
		"The server's is upkeep-server-metrics.socket, with " + server + ".",
		"See from a third machine that curl gets no answer",
		"sudo systemctl revert upkeep-metrics.socket",
		"- job_name: upkeep-agent\n    static_configs:\n      - targets: ['app01.infra.example.com:" + agent + "']",
		"- job_name: upkeep-server\n    static_configs:\n      - targets: ['upkeep01.infra.example.com:" + server + "']",
	} {
		i := strings.Index(shown[at:], want)
		if i < 0 {
			t.Errorf("it doesn't have this, or not in its place:\n%s", want)
			continue
		}
		at += i
	}
	if n := strings.Count(shown, "--add-rich-rule="); n != 2 {
		t.Errorf("%d rules of the firewall, not 2", n)
	}
	for _, m := range regexp.MustCompile(`[{,]job=~?"([^"]+)"`).FindAllStringSubmatch(file("monitoring/alerts.yml"), -1) {
		for _, job := range strings.Split(m[1], "|") {
			if !strings.Contains(shown, "job_name: "+job+"\n") {
				t.Errorf("the alerts look for the job %s, which the example doesn't have", job)
			}
		}
	}
}
