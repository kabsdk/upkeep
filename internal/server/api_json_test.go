package server

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

var update = flag.Bool("update", false, "write test/page/api.json anew")

// answers are what the API's GETs answer with, each a line of Msg for a run's messages.
var answers = map[string]any{
	"/me":                                 MeAnswer{},
	"/server":                             ServerAnswer{},
	"/agents":                             AgentsAnswer{},
	"/groups":                             GroupsAnswer{},
	"/runs":                               RunsAnswer{},
	"/find":                               Search{},
	"/facts":                              FactsAnswer{},
	"/activity":                           ActivityAnswer{},
	"/agents/{agent}/config":              AgentConfig{},
	"/agents/{agent}/facts":               AgentFactsAnswer{},
	"/agents/{agent}/runs":                RunsAnswer{},
	"/agents/{agent}/runs/{run}/facts":    RunFactsAnswer{},
	"/agents/{agent}/runs/{run}/messages": Msg{},
	"/schedules":                          SchedulesAnswer{},
	"/schedules/changes":                  ChangesAnswer{},
	"/schedules/{name}/runs":              SchedRunsAnswer{},
	"/schedules/{name}/runs/{n}":          SchedRunAnswer{},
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
			case name == "":
				t.Fatalf("%s.%s has no name for its JSON", of, f.Name)
			case strings.Contains(options, "omitempty") || strings.Contains(options, "omitzero"):
				name += "?"
			case f.Type.Kind() == reflect.Pointer && f.Type != reflect.TypeFor[*SchedRun]():
				t.Fatalf("%s.%s may be null, which the page doesn't expect: leave it out then", of, f.Name)
			}
			fields[name] = shape(t, f.Type)
		}
		return fields
	}
	t.Fatalf("shape doesn't know %s", of)
	return nil
}

// test/page/api.json is what the API answers and its limits, for make page-test to hold the UI demo to.
func TestAPIJSON(t *testing.T) {
	const file = "../../test/page/api.json"
	gets := map[string]any{}
	for path, answer := range answers {
		gets[path] = shape(t, reflect.TypeOf(answer))
	}
	for e := range endpoints { // TestEveryEndpointsRole holds these to the server's routes
		if path, ok := strings.CutPrefix(e, "GET /api/v1"); ok && gets[path] == nil {
			t.Errorf("%s isn't in answers", e)
		}
	}
	for path := range answers {
		if endpoints["GET /api/v1"+path] == "" {
			t.Errorf("%s is in answers, and the API has no such GET", path)
		}
	}
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(map[string]any{
		"made by": "go test ./internal/server -run TestAPIJSON -update",
		"answers": gets,
		"limits": map[string]int{"runsLimit": runsLimit, "allRunsLimit": allRunsLimit, "feedLimit": feedLimit, "feedOfOne": feedOfOne,
			"schedRuns": schedRuns, "changesLimit": changesLimit, "foundLimit": foundLimit, "foundOfOne": foundOfOne},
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
		t.Error("test/page/api.json isn't what the API answers. Run: go test ./internal/server -run TestAPIJSON -update, and make page-test, " +
			"which says what the demo has to answer")
	}
}

// Each GET answers with its type in answers, and nothing else.
func TestAnswersAreOfTheirTypes(t *testing.T) {
	const a = "a.example.com"
	pp := rolesPeople(t)
	pp.srv.store.Add(a, "patch-1", 1, []*upkeepv1.RunMsg{reported(11, "pre-check", "<pending=9"), reported(20, "patch", "pending=0")})
	pp.srv.store.SaveRun(&SchedRun{Schedule: "nightly", N: 1, Started: 10, Ended: 30, Result: "succeeded", Agents: []Turn{{Agent: a, State: "succeeded", Run: "patch-1"}}})
	pp.srv.store.SaveDocument(Document{Revision: 1}, Change{Revision: 1, At: 5, By: "kabs", What: []string{"added nightly"}})
	pp.srv.configs[a] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Steps: []JobStep{{Name: "patch", Lease: true}}}}, BootTimeout: Duration(time.Minute)}
	fill := strings.NewReplacer("{agent}", a, "{run}", "patch-1", "{name}", "nightly", "{n}", "1", "/find", "/find?q=pending")
	for path, of := range answers {
		resp, body := pp.get("GET", "/api/v1"+fill.Replace(path), "viewer-token-of-at-least-32-characters")
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
			continue
		}
		body, _, _ = strings.Cut(body, "\n")
		answer := reflect.New(reflect.TypeOf(of))
		dec := json.NewDecoder(strings.NewReader(body))
		dec.DisallowUnknownFields()
		err := dec.Decode(answer.Interface())
		if again, _ := json.Marshal(answer.Interface()); err != nil || string(again) != body {
			t.Errorf("%s isn't a %T: %v\n%s\n%s", path, of, err, body, again)
		}
	}
}
