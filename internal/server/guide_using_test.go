package server

import (
	"encoding/json"
	"io"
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
	return regexp.MustCompile(`,(\s*[\]}])`).ReplaceAllString(s, "$1")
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
	asked := 0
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
	if asked < 9 {
		t.Errorf("only %d requests are shown", asked)
	}
	if want := "<b>A long list</b> comes " + strconv.Itoa(runsLimit) + " runs at a time."; !strings.Contains(section, want) {
		t.Errorf("it doesn't say %q", want)
	}
}

// The two nights of the guide's schedule go as its tables say.
func TestGuideNights(t *testing.T) {
	for _, id := range []string{"good-night", "bad-night"} {
		t.Run(id, func(t *testing.T) {
			rows := guidetest.Table(t, id)
			if want := []string{"Time", "ldap01", "ldap02", "The schedule"}; !slices.Equal(rows[0], want) {
				t.Fatalf("the table has the columns %q", rows[0])
			}
			synctest.Test(t, func(t *testing.T) {
				f := newFleet() // of its group lb, a is ldap01 and b is ldap02
				w := newSched(t, f, NewMemoryStore())
				w.put("kabs", Schedule{Name: "ldap-nightly", Job: "patch", Targets: []string{"group:lb"}, Window: "01:00-05:00", Wait: "10m"})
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
						case cell == "Waits for its turn", cell == "Waits for 10 minutes":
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
