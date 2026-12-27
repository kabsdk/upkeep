package jobs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/runner"
)

// What 0.1.0 knows in run.json. It takes a run with any other field for one that it cannot read, and blocks the machine over it, as when
// one goes back to it (decisions 76 and 84).
var in010 = map[string]string{
	"Run": "format run by started boot_id plan unblocks hand max_output cut ignore_reboot_limit pending phase step try passed next command running began quiet " +
		"step_since wait_until used away waited lost unwritten held guard confirm checking reboots reboot_by aborted_by early result why needs ended steps facts",
	"Plan":          "steps lease_from lease_to no_return closing",
	"Step":          "name run reboot undo timeout every for passes shared check_timeout",
	"StepRecord":    "started ended tries commands passed failed undo note warning",
	"PendingReboot": "run step since boot_id",
	"factsFile":     "before after dropped",
	"factInFile":    "value step at",
}

func TestAnOlderAgentReadsARun(t *testing.T) {
	here, seen := reflect.TypeFor[Run]().PkgPath(), map[string]bool{}
	var look func(reflect.Type)
	look = func(is reflect.Type) {
		switch is.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map:
			look(is.Elem())
			return
		case reflect.Struct:
		default:
			return
		}
		if is == reflect.TypeFor[Facts]() { // see MarshalJSON
			is = reflect.TypeFor[factsFile]()
		}
		if is.PkgPath() != here || seen[is.Name()] {
			return
		}
		seen[is.Name()] = true
		for f := range is.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if !slices.Contains(strings.Fields(in010[is.Name()]), name) {
				t.Errorf("0.1.0 does not know %s of %s, and blocks the machine", name, is.Name())
			}
			look(f.Type)
		}
	}
	look(reflect.TypeFor[Run]())
	if len(seen) != len(in010) {
		t.Errorf("only %v was looked at", seen)
	}
}

// What 0.1.0 was doing that this version has no more, when the package was upgraded: it put back what a run had changed, or was at a job's
// closing check, also of a run that only unblocked the agent. Nothing of that goes on, and a person looks at the machine.
func TestLeftBy010(t *testing.T) {
	b, err := os.ReadFile("testdata/run-putting-back.json")
	if err != nil {
		t.Fatal(err)
	}
	const why, gone = "the agent restarted and cannot carry on with it: ", "agent.json is gone, and this run cannot be read: "
	const back, check = `version 0.1.0 of the agent was at step uncordon, in the phase "putting back", which this version does not know`,
		`version 0.1.0 of the agent was at step post-check, in the phase "closing check", which this version does not know`
	const abort = "version 0.1.0 of the agent was aborting it at step drain, which has the lease, and this version does not abort a run there"
	closing, two := "post-check", runner.RunID{Job: "k3s", Number: 2}
	old := &Block{Run: two, Why: "step patch: command 03, /patch: exit code 1", Since: time.Date(1999, 12, 31, 1, 0, 0, 0, time.UTC), Closing: &closing}
	// A run of 0.1.0 that was to unblock the agent.
	unblocks := func(r map[string]any) {
		r["unblocks"], r["phase"], r["step"], r["early"] = map[string]any{"job": "k3s", "number": 2}, "closing check", 5, "succeeded"
		delete(r, "aborted_by")
		delete(r, "why")
	}
	// An abort that waits for the end of the command of a step with an undo.
	aborted := func(r map[string]any) {
		r["phase"], r["step"], r["running"], r["command"] = "steps", 1, true, 2
		delete(r, "early")
		delete(r, "why")
	}
	// One that the agent had written down, and did not begin any more. The job had no closing check.
	never := func(r map[string]any) {
		unblocks(r)
		r["phase"], r["held"], r["result"], r["why"], r["ended"] = "steps", false, "aborted", "it never began", "2000-01-01T00:00:00Z"
		r["steps"] = make([]struct{}, 6)
	}
	ended := func(r map[string]any, as Result, why string) {
		unblocks(r)
		r["result"], r["why"], r["ended"] = as, why, "2000-01-01T00:00:00Z"
	}
	for name, tc := range map[string]struct {
		run     func(map[string]any)
		blocked *Block // in agent.json, which is not there without going and this
		going   bool
		by, why string // what blocks the agent afterwards
	}{
		"putting back":                {func(map[string]any) {}, nil, true, "k3s-3", why + back},
		"putting back, no agent.json": {func(map[string]any) {}, nil, false, "k3s-3", gone + back},
		"putting back a failure":      {func(r map[string]any) { delete(r, "aborted_by") }, nil, true, "k3s-3", why + back},
		"at the closing check":        {func(r map[string]any) { r["phase"], r["step"] = "closing check", 5 }, nil, true, "k3s-3", why + check},
		"aborting":                    {aborted, nil, true, "k3s-3", why + abort},
		"aborting, no agent.json":     {aborted, nil, false, "k3s-3", gone + abort},
		"never began to unblock":      {never, old, true, "k3s-2", old.Why},
		"unblocking":                  {unblocks, old, true, "k3s-2", old.Why},
		"unblocking, no agent.json":   {unblocks, nil, false, "k3s-3", gone + check},
		"did not unblock":             {func(r map[string]any) { ended(r, Blocked, "it failed") }, old, false, "k3s-2", old.Why},
		"not either, no agent.json":   {func(r map[string]any) { ended(r, Blocked, "it failed") }, nil, false, "k3s-2", "agent.json is gone, and k3s #3 did not unblock it: it failed"},
		"unblocked, no agent.json":    {func(r map[string]any) { ended(r, Succeeded, "") }, nil, false, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMachine(t)
				var r map[string]any
				if err := json.Unmarshal(b, &r); err != nil {
					t.Fatal(err)
				}
				tc.run(r)
				id := runner.RunID{Job: "k3s", Number: 3}
				if err := errors.Join(os.MkdirAll(m.cmds.Dir(id), 0o700), durable.WriteJSON(filepath.Join(m.cmds.Dir(id), "run.json"), r)); err != nil {
					t.Fatal(err)
				}
				if tc.blocked != nil || tc.going {
					a := agentState{Format: 1, Numbers: map[string]uint64{"k3s": 3}}
					if tc.going {
						a.Current = &current{RunID: id, Closing: &closing}
					}
					if tc.blocked != nil {
						a.Blocked = []Block{*tc.blocked}
					}
					if err := durable.WriteJSON(filepath.Join(m.dir, "agent.json"), a); err != nil {
						t.Fatal(err)
					}
				}
				m.up()
				defer m.down()
				m.Wait()
				if ran := m.cmds.steps(); ran != "" {
					t.Errorf("it ran %s", ran)
				}
				s, err := m.Status()
				if err != nil {
					t.Fatal(err)
				}
				k3s := s.Jobs[slices.IndexFunc(s.Jobs, func(l LastRun) bool { return l.Job == "k3s" })]
				if r["result"] != nil && k3s.Run != nil {
					t.Errorf("what only unblocked the agent is the job's last run: %+v", k3s)
				}
				if d := m.Gauges(); !d.Jobs["k3s"].Succeeded.IsZero() {
					t.Errorf("a success: %+v", d.Jobs["k3s"])
				}
				is := m.agent.blocked()
				if tc.by == "" {
					if is != nil {
						t.Errorf("blocked: %+v", is)
					}
					m.start("k3s")
					m.Wait()
					return
				}
				if is == nil || is.Run.String() != tc.by || is.Why != tc.why || len(m.agent.Blocked) != 1 {
					t.Fatalf("blocked: %+v", m.agent.Blocked)
				}
				_, err = m.Resume("root", "", false, here)
				refuses(t, err, is.Run.Title()+" blocked it, and the agent does not know from which step it can go on: ")
				m.goOn("uncordon")
				m.Wait()
				if is := m.agent.blocked(); is != nil || m.cmds.steps() != "uncordon post-check" {
					t.Errorf("ran %s; blocked: %+v", m.cmds.steps(), is)
				}
			})
		})
	}
}
