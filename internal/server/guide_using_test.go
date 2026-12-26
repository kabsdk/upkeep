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
	s, now := pp.srv, pp.clock().UnixMilli()
	st := &agentStatus{blocked: []BlockInfo{{Run: "patch-1"}}, reboot: &RebootInfo{Run: "patch-1"}, rebooting: now}
	s.mu.Lock()
	s.configs["a.example.com"] = &AgentConfig{BootTimeout: Duration(time.Hour)}
	s.statuses["a.example.com"] = st
	s.held = map[string]Held{"a.example.com": {Paused: &Pause{}, Quarantined: &Action{}}}
	s.mu.Unlock()
	info, differs := AgentInfo{Name: "a.example.com", Running: &RunInfo{}, RunsUnknown: "the disk"}, "lb"
	ends := []func(){
		func() { s.held["a.example.com"] = Held{Paused: &Pause{}} },
		func() { st.rebooting = 0 },
		func() { info.Connected = true },
		func() { st.blocked = nil },
		func() { differs = "" },
		func() { info.Running = nil },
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
	templates := map[string]any{"POST /agents/{agent}/jobs/{job}/run": AskedAnswer{}}
	for path, of := range answers {
		method, path := methodOf(path)
		templates[method+" "+path] = of
	}
	asked, pp := 0, newPeople(t, "app01.infra.example.com", "app02.infra.example.com")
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
	if asked < 8 || len(refusals) != 3 {
		t.Fatalf("only %d requests are shown, and %d that are refused", asked, len(refusals))
	}
	if want := fmt.Sprintf("comes with a status of its own, here %d, %d and %d.", refusals[0], refusals[1], refusals[2]); !strings.Contains(guidetest.Shown(section), want) {
		t.Errorf("it does not say %q", want)
	}
	if want := "<b>A long list</b> comes " + strconv.Itoa(runsLimit) + " runs at a time."; !strings.Contains(section, want) {
		t.Errorf("it does not say %q", want)
	}
}

// The two nights of the guide's schedule go as its tables say.
func TestGuideNights(t *testing.T) {
	says := regexp.MustCompile(`runs patch on the group app, in the window (\S+), and waits (\d+) minutes between two agents:`).
		FindStringSubmatch(guidetest.Shown(guidetest.Section(t, "schedules")))
	if says == nil {
		t.Fatal("the text above the table does not say what the schedule is")
	}
	bad := guidetest.Table(t, "bad-night")
	for name, rows := range map[string][][]string{"bad": bad, "good": {bad[0], // which the guide has in words
		{"01:00", "patch starts", "Waits for its turn", "Running"},
		{"01:08", "Succeeded", "Waits for 10 minutes", "Running"},
		{"01:18", "", "patch starts", "Running"},
		{"01:26", "", "Succeeded", "Succeeded, next tomorrow at 01:00"},
	}} {
		t.Run(name, func(t *testing.T) {
			if want := []string{"Time", "app01", "app02", "The schedule"}; !slices.Equal(rows[0], want) {
				t.Fatalf("the table has the columns %q", rows[0])
			}
			synctest.Test(t, func(t *testing.T) {
				f := newFleet() // of its group lb, a is app01 and b is app02
				w := newSched(t, f, NewMemoryStore())
				w.put("kabs", Schedule{Name: "app-nightly", Job: "patch", Targets: []string{"group:lb"}, Window: says[1], Wait: says[2] + "m"})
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
						case cell == "Succeeded" && w.status("app-nightly").Blocked != nil: // by upkeep-agent resume
							w.s.succeeded(agent, "patch", "patch-99")
						case strings.HasPrefix(cell, "patch starts"):
							turns[agent] = turnRunning
						case cell == "Succeeded", cell == "patch has nothing to do", strings.HasPrefix(cell, "Blocked: "):
							turns[agent] = strings.ToLower(regexp.MustCompile(`^[^:]+`).FindString(strings.TrimPrefix(cell, "patch has ")))
							f.end(t, agent, "patch-"+strconv.Itoa(f.began(agent)), turns[agent])
						case cell == "Waits for its turn", cell == "Waits for "+says[2]+" minutes":
							turns[agent] = turnWaiting
						case cell == "Skipped":
							turns[agent] = turnSkipped
						default:
							t.Errorf("%s: nobody knows what %q means", row[0], cell)
						}
					}
					st := w.status("app-nightly")
					run := w.run("app-nightly", st.Runs)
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
		t.Errorf("it does not show %q", want)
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
		t.Error("it does not say after how long the alert fires, or the alert does not")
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
	for _, want := range []string{ // in this order
		"[Socket]\nListenStream=\nListenStream=" + agent + "\nIPAddressDeny=any\nIPAddressAllow=localhost " + prometheus + "\n",
		"The server's is upkeep-server-metrics.socket, with " + server + ".",
		"Open the ports to your Prometheus alone, " + agent + " on each agent's machine and " + server + " on the server's",
		"- job_name: upkeep-agent\n    static_configs:\n      - targets: ['app01.infra.example.com:" + agent + "']",
		"- job_name: upkeep-server\n    static_configs:\n      - targets: ['upkeep01.infra.example.com:" + server + "']",
		"see from a third machine that curl gets no answer", // after Prometheus got one, or a port that is closed to everybody passes
		"sudo systemctl revert upkeep-metrics.socket",
	} {
		i := strings.Index(shown[at:], want)
		if i < 0 {
			t.Errorf("it does not have this, or not in its place:\n%s", want)
			continue
		}
		at += i
	}
	for _, m := range regexp.MustCompile(`[{,]job=~?"([^"]+)"`).FindAllStringSubmatch(file("monitoring/alerts.yml"), -1) {
		for _, job := range strings.Split(m[1], "|") {
			if !strings.Contains(shown, "job_name: "+job+"\n") {
				t.Errorf("the alerts look for the job %s, which the example does not have", job)
			}
		}
	}
}

// What the guide has a reader put into server.yaml is a config that the server takes, a piece at a time.
func TestGuideServerConfigs(t *testing.T) {
	piece := func(id string) string {
		for _, m := range regexp.MustCompile(`(?s)<pre><code>(people:\n.*?)</code></pre>`).FindAllStringSubmatch(guidetest.Section(t, id), -1) {
			return guidetest.Shown(m[1]) + "\n"
		}
		t.Fatalf("section %s has no lines for server.yaml", id)
		return ""
	}
	parse := func(what, people string) *Config {
		c, err := ParseConfig([]byte("version: 1\nname: upkeep01.infra.example.com\n" + people))
		if err != nil {
			t.Fatalf("%s: %v\n%s", what, err, people)
		}
		return c
	}
	signIn := piece("sign-in")
	c := parse("the sign-in", signIn).People
	if r := c.SignIn.Roles; len(r.Viewer) != 1 || len(r.Operator) != 1 || len(r.Admin) != 1 || c.TLS == nil {
		t.Errorf("the sign-in is %+v, with tls %+v", c.SignIn, c.TLS)
	}
	_, second, ok := strings.Cut(piece("second-factor"), "and:\n")
	if !ok {
		t.Fatal("the second factor does not go on from the sign-in")
	}
	for what, lines := range map[string]string{"a client": second, "everything": strings.ReplaceAll(second, "# ", "")} {
		if parse(what, signIn+lines).People.SignIn.SecondFactor == nil {
			t.Errorf("%s: there is no second factor", what)
		}
	}
	token := strings.Replace(piece("token"), "0f3b9c… (64 characters)", strings.Repeat("0f", 32), 1)
	if all := parse("a token", token).People.Tokens; len(all) != 1 {
		t.Errorf("there are %d tokens", len(all))
	}
}

// Getting started puts a schedule by a command, and shows what that prints.
func TestGuideFirstSchedule(t *testing.T) {
	_, printed, order := guidetest.Console(t, "first-schedule")
	var into Document
	doc, said, ok := strings.Cut(printed[order[0]], "\nEOF\n")
	if err := oneObject(strings.NewReader(doc), 1<<20, &into); err != nil || !ok || into.Revision != 0 || len(into.Schedules) != 1 {
		t.Fatalf("%v: %+v\n%s", err, into, doc)
	}
	if want := "revision 1:\n  " + strings.Join(changes(nil, into.Schedules), "\n  ") + "\n"; said != want {
		t.Errorf("it prints\n%s\nand the guide has\n%s", want, said)
	}
	synctest.Test(t, func(t *testing.T) {
		f := newFleet() // of its group lb, a is app01 and b is app02
		w := newSched(t, f, NewMemoryStore())
		into.Schedules[0].Targets = []string{"group:lb"}
		w.put("ann", into.Schedules...)
		if _, err := w.s.runNow("app-nightly", "ann", "to see it once"); err != nil { // outside the window
			t.Fatal(err)
		}
		w.expect("app-nightly", 1, "a running, b waiting")
		f.end(t, "a.example.com", "patch-1", "nothing to do")
		w.expect("app-nightly", 1, "a nothing to do, b waiting")
		time.Sleep(10 * time.Minute)
		w.expect("app-nightly", 1, "a nothing to do, b running")
	})
}

// The document of the schedules is one that the server takes, also with the freeze beside it.
func TestGuideScheduleDocument(t *testing.T) {
	block := regexp.MustCompile(`(?s)<pre><code>([{ ][^$]*?)</code></pre>`)
	shown := func(id string) string {
		for _, m := range block.FindAllStringSubmatch(guidetest.Section(t, id), -1) {
			if s := guidetest.Shown(m[1]); strings.HasPrefix(s, "{") || strings.Contains(s, "freezes") {
				return strings.TrimSpace(s)
			}
		}
		t.Fatalf("section %s has no document", id)
		return ""
	}
	doc := strings.TrimSuffix(shown("schedule-file"), "\n}") + ",\n" + shown("pause-until") + "\n}"
	var into struct {
		Revision  int64        `json:"revision"`
		Schedules scheduleList `json:"schedules"`
		Freezes   freezeList   `json:"freezes"`
	}
	if err := oneObject(strings.NewReader(doc), 1<<20, &into); err != nil || len(into.Schedules) != 1 || len(into.Freezes) != 1 {
		t.Fatalf("%v, with %d schedules and %d freezes\n%s", err, len(into.Schedules), len(into.Freezes), doc)
	}
	keys, _ := json.Marshal(Schedule{Name: "a", Job: "b", Targets: []string{"c"}, Days: []string{"mon"}, At: "02:00", Window: "01:00-02:00", AtOnce: 1, Wait: "1m", StopOnFailure: new(bool)})
	for _, row := range guidetest.Table(t, "schedule-file") {
		for _, key := range strings.Split(row[0], " or ") {
			if !strings.Contains(string(keys), `"`+key+`":`) {
				t.Errorf("a schedule has no %s", key)
			}
		}
	}
}

// The numbers in the guide's sentences are those that the server goes by.
func TestGuideServerNumbers(t *testing.T) {
	for _, n := range []struct{ section, says string }{
		{"api", fmt.Sprintf("One token may ask for %.0f changes at once, and then %.0f a minute", anyChange.atOnce, anyChange.aMinute)},
		{"api", fmt.Sprintf("On one agent it is %.0f runs and aborts at once, and then %.0f a minute", ofOneRun.atOnce, ofOneRun.aMinute)},
		{"api", fmt.Sprintf("/activity %d runs and %d connections", feedOfOne, feedOfOne)},
		{"api", fmt.Sprintf("/runs has at most %d runs in 24 hours", allRunsLimit/2)},
		{"token", fmt.Sprintf("no token shorter than %d characters", shortToken)},
		{"kept", fmt.Sprintf("at most %d MiB a day", dayBytes>>20)},
		{"kept", fmt.Sprintf("at most %d of each agent", keptConfigs)},
		{"kept", fmt.Sprintf("at most the last %d,%03d connections", keptOfAgent/1000, keptOfAgent%1000)},
		{"facts", fmt.Sprintf("at most %d facts of an agent", maxAgentFacts)},
		{"audit-log", map[int]string{10: "ten a minute are written"}[perMinute]},
	} {
		text := strings.Join(strings.Fields(guidetest.Shown(guidetest.Section(t, n.section))), " ")
		if n.says == "" || !strings.Contains(text, n.says) {
			t.Errorf("section %s does not say %q", n.section, n.says)
		}
	}
}

// The guide's table of the alerts has each of them, and the times after which they come.
func TestGuideAlertTimes(t *testing.T) {
	rules, err := os.ReadFile("../../monitoring/alerts.yml")
	if err != nil {
		t.Fatal(err)
	}
	when := map[string]string{}
	for _, row := range guidetest.Table(t, "alerts")[1:] {
		when[row[0]] = row[1]
	}
	each := strings.Split(string(rules), "      - alert: ")[1:]
	if len(each) != len(when) {
		t.Errorf("there are %d alerts, and the table has %d", len(each), len(when))
	}
	for _, r := range each {
		name, rule, _ := strings.Cut(r, "\n")
		says, ok := when[name]
		if !ok {
			t.Errorf("the table does not have %s", name)
		}
		for _, x := range []struct{ in, says string }{{`> (\d+) \* 3600`, "%s hours"}, {`[<>] (\d+) \* 86400`, "%s days"}, {`\[(\d+)d:10m\]`, "%s days"}} {
			if m := regexp.MustCompile(x.in).FindStringSubmatch(rule); m != nil && !strings.Contains(says, fmt.Sprintf(x.says, m[1])) {
				t.Errorf("%s: %q is not after %s", name, says, fmt.Sprintf(x.says, m[1]))
			}
		}
		if m := regexp.MustCompile(`(?m)^        for: (\d{2}|5)m$`).FindStringSubmatch(rule); m != nil && !strings.Contains(rule, "86400") && !strings.Contains(rule, "10m])") && !strings.Contains(says, m[1]+" minutes") {
			t.Errorf("%s: %q is not after %s minutes", name, says, m[1])
		}
	}
}

// The guide's tables of the API have each of its requests, and no others.
func TestGuideAPIRequests(t *testing.T) {
	is := map[string]bool{}
	for _, file := range []string{"api.go", "api_schedules.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+) /api/v1(/[^"]*)", s\.allow`).FindAllStringSubmatch(string(src), -1) {
			is[m[1]+" "+strings.NewReplacer("{agent}", "A", "{name}", "S", "{job}", "JOB", "{run}", "RUN", "{key}", "KEY", "{n}", "N").Replace(m[2])] = true
		}
	}
	section := guidetest.Section(t, "api")
	for _, row := range regexp.MustCompile(`<tr><td>(<code>[A-Z]+ /.*?)</td>`).FindAllStringSubmatch(section, -1) {
		var method, first string
		for _, m := range regexp.MustCompile(`<code>(?:([A-Z]+) )?(/[^?<]*)[^<]*</code>`).FindAllStringSubmatch(row[1], -1) {
			path := m[2]
			if m[1] != "" {
				method, first = m[1], path
			}
			at := method + " " + path
			for up := first; !is[at] && strings.Contains(up, "/") && m[1] == ""; { // it takes the place of the end of the first
				up = up[:strings.LastIndex(up, "/")]
				at = method + " " + up + path
			}
			if _, ok := is[at]; !ok {
				t.Errorf("the API has no %s %s, as in %s", method, path, row[1])
			}
			is[at] = false
		}
	}
	for r, missing := range is {
		if missing && !strings.HasPrefix(r, "POST /sign-") { // those are for the page and upkeepctl
			t.Errorf("the guide does not have %s", r)
		}
	}
}
