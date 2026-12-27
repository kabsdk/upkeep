package server

import (
	"bytes"
	"encoding"
	"encoding/json"
	"flag"
	"maps"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

var update = flag.Bool("update", false, "write test/page/api.json anew")

// answers are what the API's GETs answer with, each a line of Msg for a run's messages, and of the changes the one from which the page
// draws. The others answer with a word or a number.
var answers = map[string]any{
	"/me":                                    MeAnswer{},
	"/server":                                ServerAnswer{},
	"/agents":                                AgentsAnswer{},
	"/groups":                                GroupsAnswer{},
	"/runs":                                  RunsAnswer{},
	"/find":                                  Search{},
	"/facts":                                 FactsAnswer{},
	"/activity":                              ActivityAnswer{},
	"/agents/{agent}/config":                 AgentConfig{},
	"/agents/{agent}/facts":                  AgentFactsAnswer{},
	"/agents/{agent}/jobs/{job}/facts/{key}": FactRunsAnswer{},
	"/agents/{agent}/runs":                   RunsAnswer{},
	"/agents/{agent}/runs/{run}":             RunAnswer{},
	"/agents/{agent}/runs/{run}/facts":       RunFactsAnswer{},
	"/agents/{agent}/runs/{run}/config":      RunConfigAnswer{},
	"/agents/{agent}/runs/{run}/messages":    Msg{},
	"/schedules":                             SchedulesAnswer{},
	"/schedules/changes":                     ChangesAnswer{},
	"/schedules/coming":                      ComingAnswer{},
	"/schedules/{name}/now":                  NowAnswer{},
	"/schedules/{name}/first":                FirstAnswer{},
	"/time":                                  TimeAnswer{},
	"/schedules/{name}/runs":                 SchedRunsAnswer{},
	"/schedules/{name}/runs/{n}":             SchedRunAnswer{},
	"POST /schedules/check":                  Trial{},
}

// methodOf is the method and the path of one of answers.
func methodOf(path string) (string, string) {
	if method, rest, ok := strings.Cut(path, " "); ok {
		return method, rest
	}
	return "GET", path
}

// shape is a type as its JSON has it: an object's fields, with a ? after the name of one that may be left out, a list with what is
// in it, a map with "*" for its keys, and string, int or bool.
func shape(t *testing.T, of reflect.Type) any {
	if of.Kind() != reflect.Pointer && reflect.PointerTo(of).Implements(reflect.TypeFor[json.Marshaler]()) {
		b, err := json.Marshal(reflect.Zero(of).Interface())
		if err != nil || b[0] != '"' {
			t.Fatalf("%s is written as %s, and shape knows only strings: %v", of, b, err)
		}
		return "string"
	}
	if of.Kind() != reflect.Pointer && of.Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
		return "string"
	}
	switch of.Kind() {
	case reflect.Pointer:
		return shape(t, of.Elem())
	case reflect.Slice:
		return []any{shape(t, of.Elem())}
	case reflect.Map:
		return map[string]any{"*": shape(t, of.Elem())}
	case reflect.String, reflect.Bool:
		return of.Kind().String()
	case reflect.Int, reflect.Int32, reflect.Int64, reflect.Uint64:
		return "int"
	case reflect.Struct:
		fields := map[string]any{}
		for f := range of.Fields() {
			name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			switch {
			case name == "-" || !f.IsExported():
				continue
			case f.Anonymous && name == "": // its fields stand among the others
				maps.Copy(fields, shape(t, f.Type).(map[string]any))
				continue
			case name == "":
				t.Fatalf("%s.%s has no name for its JSON", of, f.Name)
			case strings.Contains(options, "omitempty") || strings.Contains(options, "omitzero"):
				name += "?"
			case f.Type.Kind() == reflect.Pointer && f.Type != reflect.TypeFor[*SchedRun]():
				t.Fatalf("%s.%s may be null, which the page does not expect: leave it out then", of, f.Name)
			}
			fields[name] = shape(t, f.Type)
		}
		return fields
	}
	t.Fatalf("shape does not know %s", of)
	return nil
}

// test/page/api.json is what the API answers, who may ask, and its limits, for make page-test to hold the UI demo to.
func TestAPIJSON(t *testing.T) {
	const file = "../../test/page/api.json"
	gets, may := map[string]any{}, map[string]string{}
	for path, answer := range answers {
		gets[path] = shape(t, reflect.TypeOf(answer))
	}
	for e, role := range endpoints { // TestEveryEndpointsRole holds these to the server's routes
		may[strings.Replace(e, "/api/v1", "", 1)] = role
		if path, ok := strings.CutPrefix(e, "GET /api/v1"); ok && gets[path] == nil {
			t.Errorf("%s is not in answers", e)
		}
	}
	for path := range answers {
		if method, rest := methodOf(path); endpoints[method+" /api/v1"+rest] == "" {
			t.Errorf("%s is in answers, and the API has no such endpoint", path)
		}
	}
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(map[string]any{
		"made by": "go test ./internal/server -run TestAPIJSON -update",
		"answers": gets,
		"roles":   may,
		"limits": map[string]int{"runsLimit": runsLimit, "allRunsLimit": allRunsLimit, "feedLimit": feedLimit, "feedOfOne": feedOfOne, "keptOfAgent": keptOfAgent,
			"schedRuns": schedRuns, "changesLimit": changesLimit, "foundLimit": foundLimit, "foundOfOne": foundOfOne, "factRunsLimit": factRunsLimit},
	}); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(file, want.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(file); err != nil {
		t.Error(err)
	} else if !bytes.Equal(got, want.Bytes()) {
		t.Error("test/page/api.json is not what the API answers. Run: go test ./internal/server -run TestAPIJSON -update, and make page-test, " +
			"which says what the demo has to answer")
	}
}

// Each of answers is what the API sends, and nothing else: also of a server that has seen nothing yet, whose lists are [] and not null,
// or the page's script throws.
func TestAnswersAreOfTheirTypes(t *testing.T) {
	const a = "a.example.com"
	pp, empty := rolesPeople(t), rolesPeople(t)
	for _, s := range []*scheduler{pp.srv.sched, empty.srv.sched} { // as when they are started
		s.ctx, s.doc.Schedules = t.Context(), []Schedule{}
	}
	pp.srv.sched.doc.Schedules = []Schedule{{Name: "nightly", Job: "patch", Targets: []string{a}, At: "02:00"}}
	pp.srv.store.Add(a, "patch-1", 1, []*upkeepv1.RunMsg{reported(11, "pre-check", "<pending=9"), reported(20, "patch", "pending=0")}, "")
	pp.srv.store.SaveRun(&SchedRun{Schedule: "nightly", N: 1, Started: 10, Ended: 30, Result: "succeeded", Settings: Schedule{Targets: []string{a}}, Agents: []Turn{{Agent: a, State: "succeeded", Run: "patch-1"}}})
	pp.srv.store.SaveDocument(Document{Revision: 1}, Change{Revision: 1, At: 5, By: "kabs", What: []string{"added nightly"}}, nil)
	pp.srv.configs[a] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Steps: []JobStep{{Name: "patch", Lease: true}}}}, BootTimeout: Duration(time.Minute)}
	fill := strings.NewReplacer("{agent}", a, "{run}", "patch-1", "{name}", "nightly", "{n}", "1", "{job}", "patch", "{key}", "pending", "/find", "/find?q=pending", "/first", "/first?from=2026-12-30+08:00", "/time", "/time?at=2026-12-30+08:00")
	for path, of := range answers {
		method, rest := methodOf(path)
		for what, srv := range map[string]*people{"": pp, "of a new server": empty} {
			status, body := srv.ask(method, "/api/v1"+fill.Replace(rest), `{"name": "nightly", "schedules": [{"name": "nightly", "job": "patch", "targets": ["`+a+`"], "at": "02:00"}]}`,
				map[string]string{"Authorization": "Bearer viewer-token-of-at-least-32-characters"})
			if status == http.StatusNotFound && srv == empty && (strings.Contains(path, "{run}") || strings.Contains(path, "{name}") || path == "/agents/{agent}/config") {
				continue // it has none
			}
			if status != http.StatusOK {
				t.Errorf("%s %s: %d %s", path, what, status, body)
				continue
			}
			body, _, _ = strings.Cut(body, "\n")
			answer := reflect.New(reflect.TypeOf(of))
			dec := json.NewDecoder(strings.NewReader(body))
			dec.DisallowUnknownFields()
			err := dec.Decode(answer.Interface())
			if again, _ := json.Marshal(answer.Interface()); err != nil || string(again) != body {
				t.Errorf("%s %s is not a %T: %v\n%s\n%s", path, what, of, err, body, again)
			}
			if strings.Contains(body, ":null") || strings.Contains(body, "[null") {
				t.Errorf("%s %s has null, for which the page's script is not made: %s", path, what, body)
			}
		}
	}
}
