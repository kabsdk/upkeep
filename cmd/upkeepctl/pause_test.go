package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Pauses with an end, a start that is skipped, and a run at a chosen time: what is asked of the server, what is said, and what is refused here, as
// a script may have an empty variable.
func TestPauseSkipAndRunAt(t *testing.T) {
	var asked []string
	status, older := "", false
	srv := known(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "GET":
			fmt.Fprintf(w, `{"revision":3,"time_zone":"Europe/Copenhagen","schedules":[{"name":"n","job":"patch","targets":["group:lb"],"window":"02:00-05:00"}],"status":[{"name":"n","runs":4,"last_start":1,%s}]}`, status)
			return
		case older && strings.Contains(r.URL.Path, "skip"):
			http.NotFound(w, r)
			return
		case older:
			w.WriteHeader(http.StatusBadRequest)
			field := "until"
			if strings.Contains(string(b), `"at":`) {
				field = "at"
			} else if strings.Contains(string(b), "same_key") {
				field = "same_key"
			}
			fmt.Fprintf(w, `{"error":"the body is not {\"reason\": \"...\"}: json: unknown field \"%s\""}`, field)
			return
		}
		asked = append(asked, strings.TrimPrefix(r.URL.Path, "/api/v1/")+" "+string(b))
		status = strings.Replace(status, `"next":946692000000`, `"next":946778400000`, 1) // the day after
		io.WriteString(w, `{"run":5}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.line)
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	const next, skipped, once = `"next":946692000000`, `"skipped":{"at":1,"by":"ann","reason":"a release","start":946692000000}`, `"once":{"at":1,"by":"bob","reason":"new disks","start":946767600000}`
	for _, c := range []struct {
		args, status string
		code         int
		asked, says  string
	}{
		{"schedule pause n", next, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes\n"},
		{"schedule pause n --until 2000-01-01_09:00", next, 0, `schedules/n/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"paused schedule n until 2000-01-01 09:00, by the Upkeep server's clock; a run that goes on finishes; by itself it starts next on Sun 2000-01-02 03:00\n"},
		{"schedule pause n", next + "," + once + `,"once_off":"paused"`, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes; the run on Sun 2000-01-02 00:00 that bob asked for is not made\n"},
		{"schedule pause n --until 2000-01-02_09:00", next + "," + once + `,"once_off":"paused"`, 0, `schedules/n/pause {"reason":"x","until":"2000-01-02 09:00"}`,
			"a run that goes on finishes; the run on Sun 2000-01-02 00:00 that bob asked for is not made; by itself it starts next on Sun 2000-01-02 03:00\n"},
		{"schedule pause n", next + "," + once, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes\n"},
		{"schedule pause n --until 2000-01-01_09:00", next + `,"blocked":{"at":1}`, 0, `schedules/n/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"paused schedule n until 2000-01-01 09:00, by the Upkeep server's clock; a run that goes on finishes\n"},
		{"agent pause a.example.com --until 2000-01-01_09:00", next, 0, `agents/a.example.com/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"the schedules skip a.example.com until 2000-01-01 09:00 by the Upkeep server's clock, or until somebody resumes it before; a run that goes on finishes\n"},
		{"schedule skip n", next, 0, `schedules/n/skip {"reason":"x","start":946692000000}`, "schedule n skips its start on Sat 2000-01-01 03:00, and starts next on Sun 2000-01-02 03:00\n"},
		{"schedule skip n --undo", skipped, 0, `schedules/n/skip/undo {"reason":"x","start":946692000000}`, "schedule n does not skip its start on Sat 2000-01-01 03:00 any more\n"},
		{"schedule skip n --undo", next, 1, "", "upkeepctl: schedule n skips no start\n"},
		{"schedule skip m", next, 1, "", "upkeepctl: there is no schedule m\n"},
		{"schedule run n", next, 0, `schedules/n/run {"reason":"x"}`, "schedule n #5 started; upkeepctl schedule runs n shows it\n"},
		{"schedule run n --at 2000-01-02_00:00", next, 0, `schedules/n/run {"at":"2000-01-02 00:00","reason":"x"}`,
			"schedule n starts once at 2000-01-02 00:00, by the Upkeep server's clock, whatever its days and window are; --undo takes that back\n"},
		{"schedule run n --undo", once, 0, `schedules/n/run/undo {"reason":"x","start":946767600000}`, "schedule n does not make the run on Sun 2000-01-02 00:00 any more that bob had asked for\n"},
		{"schedule run n --undo", next, 1, "", "upkeepctl: nobody has asked for a run of schedule n at a time of their own\n"},
		{"schedule run n --at=", next, 2, "", "upkeepctl schedule run: --at is given, and empty\n"},
		{"schedule pause n --until=", next, 2, "", "upkeepctl schedule pause: --until is given, and empty\n"},
		{"schedule run n --at 2000-01-02_00:00 --undo", next, 2, "", "upkeepctl schedule run: --at asks for a run, and --undo takes that back: give one of them\n"},
		{"agent quarantine a.example.com --until 2000-01-01_09:00", next, 2, "", "upkeepctl agent quarantine: --until is for schedule pause and agent pause"},
		{"agent quarantine a.example.com --same-key", next, 2, "", "upkeepctl agent quarantine: --same-key is for agent quarantine with --end\n"},
		{"older: agent quarantine a.example.com --end --same-key", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and does not know --same-key: update the server\n"},
		{"schedule resume n --undo", next, 2, "", "upkeepctl schedule resume: --until is for"},
		{"schedule pause n --at 2000-01-01_09:00", next, 2, "", "upkeepctl schedule pause: --until is for"},
		{"older: schedule pause n --until 2000-01-01_09:00", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and does not know --until: update the server\n"},
		{"older: agent pause a.example.com --until 2000-01-01_09:00", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and does not know --until: update the server\n"},
		{"older: schedule run n --at 2000-01-01_09:00", next, 1, "", "upkeepctl: schedule n does not start at 2000-01-01 09:00: the Upkeep server is older than this upkeepctl and does not know --at: update the server\n"},
		{"older: schedule skip n", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and does not know schedule skip: update the server\n"},
		{"schedules", next + "," + skipped + "," + once, 0, "", "Sat 2000-01-01 03:00 skipped, by ann: a release; runs once on Sun 2000-01-02 00:00, for bob: new disks; next Sat 2000-01-01 03:00\n"},
		{"schedules", next + `,"paused":{"at":1,"by":"ann","reason":"a release","until":946713600000}`, 0, "", "paused by ann until Sat 2000-01-01 09:00: a release; next Sat 2000-01-01 03:00\n"},
		{"schedules", once + `,"once_off":"blocked"`, 0, "", "does not make the run on Sun 2000-01-02 00:00 that bob asked for, as it was blocked after that\n"},
		{"schedules", once + `,"once_off":"frozen"`, 0, "", "does not make the run on Sun 2000-01-02 00:00 that bob asked for, as that day was frozen after that\n"},
		{"schedules", next + `,"frozen":{"from":"1999-12-31","to":"1999-12-31","reason":"x"}`, 0, "", "next Sat 2000-01-01 03:00, after a freeze\n"},
		{"schedules", next + `,"missed":{"start":946767600000,"why":"schedule nightly #4 still went on","by":"bob"}`, 0, "", "did not make the run on Sun 2000-01-02 00:00 that bob had asked for: schedule nightly #4 still went on; next"},
		{"schedules", next + `,"missed":{"start":946767600000,"why":"it is blocked"}`, 0, "", "did not start at Sun 2000-01-02 00:00: it is blocked; next"},
		{"schedules", next + `,"paused":{"at":1,"by":"ann","reason":"a release"}`, 0, "", "paused by ann: a release\n"},
	} {
		args := strings.Fields(c.args)
		if older = args[0] == "older:"; older {
			args = args[1:]
		}
		for i := range args {
			args[i] = strings.ReplaceAll(args[i], "_", " ")
		}
		if args[0] != "schedules" {
			args = append(args, "--reason", "x")
		}
		asked, status = nil, c.status
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != c.code || strings.Join(asked, "\n") != c.asked || !strings.Contains(stdout.String()+stderr.String(), c.says) {
			t.Errorf("%s: exit %d, asked %q, says %q", c.args, code, asked, stdout.String()+stderr.String())
		}
	}
	status, older = next, false
	if code := run([]string{"schedule", "skip", "n"}, io.Discard, io.Discard); code != 1 || len(asked) != 0 {
		t.Errorf("without a reason: exit %d, asked %v", code, asked)
	}
}

// The lists say who asked for what, and until when.
func TestShowsPauseSkipAndRunAt(t *testing.T) {
	answer := ""
	srv := known(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.line)
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	at, end := time.UnixMilli(946692000000).Local().Format(time.DateTime), time.UnixMilli(946692000000).Local().Format("2006-01-02 15:04 MST")
	for _, c := range []struct{ args, answer, want string }{
		{"agents", `{"agents":[{"name":"a.example.com","status":"paused","connected":true,"paused":{"at":946692000000,"by":"ann","reason":"a disk","until":946692000000}}]}`,
			fmt.Sprintf("%-40s paused by ann since %s until %s: a disk\n", "a.example.com", at, end)},
		{"schedule runs n", `{"time_zone":"UTC","runs":[{"n":4,"started":946692000000,"asked":946688400000,"frozen":true,"by":"ann","reason":"new disks","result":"succeeded"}]}`,
			"#4     2000-01-01 02:00:00  succeeded  by ann, asked for on 2000-01-01 01:00, also in a freeze: new disks\n"},
		{"schedules coming", `{"time_zone":"UTC","days":7,"starts":[{"schedule":"n","job":"patch","at":946692000000,"agents":2,"off":"skipped"},` +
			`{"schedule":"n","job":"patch","at":946692000000,"agents":2,"by":"ann","overlaps":[{"schedule":"n","at":946688400000}]}]}`,
			"the next 7 days, times in UTC\nSat 2000-01-01 02:00  n                    patch          on 2 agents, how long it takes is not known\n  starts nothing: somebody had the schedule skip it\n" +
				"Sat 2000-01-01 02:00  n                    patch          on 2 agents, how long it takes is not known\n  ann asked for this one\n" +
				"  its run of Sat 2000-01-01 01:00 usually still goes on then, and this start is missed as long as it does\n"},
	} {
		answer = c.answer
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(c.args), &stdout, &stderr); code != 0 || stdout.String() != c.want {
			t.Errorf("%s: exit %d\n%s%s\nnot\n%s", c.args, code, stdout.String(), stderr.String(), c.want)
		}
	}
}

// Freezes are shown, are in the file that get writes, and go with it to the server. A file without them says nothing of them, so that the server can
// refuse it, or be an older one.
func TestFreezes(t *testing.T) {
	freezes, sent, refuse, off := "", "", "", ""
	srv := known(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/now"):
			fmt.Fprintf(w, `{"time_zone":"UTC","job":"patch","at_once":1,"agents":[],"off":"%s","frozen":{"from":"2026-12-23","to":"2027-01-03","reason":"Christmas"}}`, off)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/coming"):
			io.WriteString(w, `{"time_zone":"UTC","days":7,"starts":[{"schedule":"n","job":"patch","at":946692000000,"agents":2,"off":"frozen"},
				{"schedule":"m","job":"patch","at":946692000000,"agents":2,"until":946695600000,"freeze":true},{"schedule":"l","job":"patch","at":946692000000,"agents":2,"until":946695600000,"freeze":true,"late":true,"most":60000}]}`)
		case r.Method == "GET":
			fmt.Fprintf(w, `{"revision":3,"time_zone":"UTC","schedules":[]%s,"status":[],"warnings":[]}`, freezes)
		case refuse != "":
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, refuse)
		case strings.HasSuffix(r.URL.Path, "/jobs/patch/run"):
			sent = string(b)
			io.WriteString(w, `{"run":"patch-5","frozen":{"from":"2026-12-24","to":"2026-12-24","reason":"the move"}}`)
		default:
			sent = string(b)
			io.WriteString(w, `{"run":5,"revision":4,"what":["x"],"frozen":{"from":"2026-12-24","to":"2026-12-24","reason":"the move"}}`)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.line)
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	file := filepath.Join(dir, "schedules.json")
	do := func(code int, says string, args ...string) (stdout string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if got := run(args, &out, &stderr); got != code || !strings.Contains(out.String()+stderr.String(), says) {
			t.Errorf("%v: exit %d, %s%s", args, got, out.String(), stderr.String())
		}
		return out.String()
	}
	for _, x := range []struct{ server, file, sent string }{
		{"", "", ""}, // an older server
		{`,"freezes":[]`, `"freezes": []`, `"freezes":[],`},
		{`,"freezes":[{"from":"2026-12-23","to":"2027-01-03","reason":"Christmas"}]`, `"reason": "Christmas"`, `"freezes":[{"from":"2026-12-23","to":"2027-01-03","reason":"Christmas"}],`},
	} {
		freezes = x.server
		got := do(0, x.file, "schedules", "get")
		if x.file == "" && strings.Contains(got, "freezes") {
			t.Errorf("an older server: %s", got)
		}
		os.WriteFile(file, []byte(got), 0o600)
		do(0, "revision 4:", "schedules", "put", file, "--reason", "y")
		if want := "{" + x.sent + `"reason":"y","revision":3,"schedules":[]}`; sent != want {
			t.Errorf("sent %s, not %s", sent, want)
		}
		do(0, "x\n", "schedules", "check", file)
		if want := "{" + x.sent + `"schedules":[]}`; sent != want {
			t.Errorf("checked %s, not %s", sent, want)
		}
	}
	do(0, "revision 3, times in UTC\na freeze from 2026-12-23 to 2027-01-03, on which no schedule starts anything by itself: Christmas\n", "schedules")
	do(0, "there is a freeze from 2026-12-23 to 2027-01-03 (Christmas): a run that a person starts needs --despite-freeze\n", "schedule", "now", "n")
	off = "blocked" // no name passes that
	if said := do(0, "the schedule is blocked, so nobody starts a run of it", "schedule", "now", "n"); strings.Contains(said, "--despite") {
		t.Errorf("a blocked schedule in a freeze: %s", said)
	}
	do(0, "  starts nothing: it is in a freeze\n", "schedules", "coming")
	do(0, "  a freeze begins Sat 2000-01-01 03:00: agents that wait then are skipped\nSat 2000-01-01 02:00  l ", "schedules", "coming")
	do(0, "  it has taken up to 1m0s, so the last agents may not get their turn before a freeze begins, Sat 2000-01-01 03:00\n", "schedules", "coming")
	did := func(want string) {
		t.Helper()
		if sent != want {
			t.Errorf("sent %s, not %s", sent, want)
		}
	}
	do(0, "a.example.com started patch-5\nit runs despite the freeze on 2026-12-24: the move\n", "run", "a.example.com", "patch", "--detach", "--reason", "x", "--despite-freeze")
	did(`{"despite":["freeze"],"reason":"x"}`)
	do(0, "schedule n #5 started; upkeepctl schedule runs n shows it\nit runs despite the freeze on 2026-12-24: the move\n", "schedule", "run", "n", "--reason", "x", "--despite-freeze", "--despite-pause")
	did(`{"despite":["pause","freeze"],"reason":"x"}`)
	do(0, "it runs despite the freeze on 2026-12-24: the move\n", "schedule", "run", "n", "--at", "2026-12-24 12:00", "--reason", "x", "--despite-pause")
	did(`{"at":"2026-12-24 12:00","despite":["pause"],"reason":"x"}`)
	do(2, "--despite-pause and --despite-freeze are for run, and for schedule run without --undo", "schedule", "run", "n", "--undo", "--reason", "x", "--despite-pause")
	do(2, "--despite-pause and --despite-freeze are for run, and for schedule run without --undo", "schedule", "resume", "n", "--reason", "x", "--despite-freeze")
	refuse = `{"error":"it is paused, by ann on Mon: a disk; there is a freeze on 2026-12-24: the move","despite":["pause","freeze"]}`
	do(1, "schedule n did not start: it is paused, by ann on Mon: a disk; there is a freeze on 2026-12-24: the move. To start it all the same: --despite-pause --despite-freeze\n", "schedule", "run", "n", "--reason", "x")
	do(1, "a.example.com did not start patch: it is paused, by ann on Mon: a disk; there is a freeze on 2026-12-24: the move. To start it all the same: --despite-pause --despite-freeze\n",
		"run", "a.example.com", "patch", "--reason", "x")
	refuse = `{"error":"the body is not {...}: json: unknown field \"despite\""}`
	do(1, "the Upkeep server is older than this upkeepctl and does not know --despite-pause and --despite-freeze: update the server", "schedule", "run", "n", "--reason", "x", "--despite-pause")
	do(1, "does not know --despite-pause and --despite-freeze: update the server", "run", "a.example.com", "patch", "--reason", "x", "--despite-freeze")
	refuse = `{"error":"the body is not {...}: json: unknown field \"freezes\""}`
	do(1, "the Upkeep server is older than this upkeepctl and does not know freezes: update the server", "schedules", "put", file, "--reason", "y")
	do(1, "the Upkeep server is older than this upkeepctl and does not know freezes: update the server", "schedules", "check", file)
	refuse = `{"error":"the body is not {...}: json: unknown field \"windw\""}` // a mistake in the file, which only the server's own words name
	do(1, `json: unknown field "windw"`, "schedules", "put", file, "--reason", "y")
	do(1, `json: unknown field "windw"`, "schedules", "check", file)
}

// One job on one agent is paused and resumed as the agent is. Whoever resumes the agent hears whose pauses of its jobs that has ended.
func TestPauseOneJob(t *testing.T) {
	var asked, answer string
	srv := known(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); answer != "" {
			asked = strings.TrimPrefix(r.URL.Path, "/api/v1/agents/a.example.com/") + " " + string(b)
			io.WriteString(w, answer)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.line)
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	const both = `"jobs":{"restic":{"at":0,"by":"bob","reason":"a move"},"patch":{"at":0,"by":"ann","reason":"a kernel","until":946692000000}}}`
	until := time.UnixMilli(946692000000).Local().Format("2006-01-02 15:04 MST")
	for _, c := range []struct {
		args, answer string
		code         int
		asked, says  string
	}{
		{"agent pause a.example.com --job patch", `{"paused":true}`, 0, `jobs/patch/pause {"reason":"x"}`, "the schedules skip patch on a.example.com until somebody resumes it; a run that goes on finishes\n"},
		{"agent pause a.example.com --job patch --until 2000-01-01_09:00", `{"paused":true}`, 0, `jobs/patch/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"the schedules skip patch on a.example.com until 2000-01-01 09:00 by the Upkeep server's clock, or until somebody resumes it before; a run that goes on finishes\n"},
		{"agent resume a.example.com --job patch", `{"paused":false}`, 0, `jobs/patch/resume {"reason":"x"}`, "the schedules include patch on a.example.com again\n"},
		{"agent resume a.example.com --job patch", `{"paused":false,"agent":{"at":0,"by":"bob","reason":"a move"}}`, 0, `jobs/patch/resume {"reason":"x"}`,
			"the pause of patch on a.example.com has ended\na.example.com itself is paused too, by bob: a move\n"},
		{"agent pause a.example.com", `{"paused":true,` + both, 0, `pause {"reason":"x"}`, "the schedules skip a.example.com until somebody resumes it; a run that goes on finishes\n" +
			"patch is already paused on its own, by ann until " + until + ": a kernel. Resuming a.example.com ends that too\n" +
			"restic is already paused on its own, by bob: a move. Resuming a.example.com ends that too\n"},
		{"agent resume a.example.com", `{"paused":false,` + both, 0, `resume {"reason":"x"}`, "the schedules include a.example.com again\n" +
			"patch was also paused on its own, by ann until " + until + ": a kernel. That has ended too. If it should stay paused: upkeepctl agent pause a.example.com --job patch --reason TEXT\n" +
			"restic was also paused on its own, by bob: a move. That has ended too. If it should stay paused: upkeepctl agent pause a.example.com --job restic --reason TEXT\n"},
		{"agent pause a.example.com --job patch", "", 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and does not know --job: update the server\n"},
		{"agent pause a.example.com --job=", "", 2, "", "upkeepctl agent pause: --job is given, and empty\n"},
		{"agent quarantine a.example.com --job patch", "", 2, "", "upkeepctl agent quarantine: --job is for runs, agents, facts, agent pause and agent resume"},
	} {
		asked, answer = "", c.answer
		args := strings.Fields(c.args)
		for i := range args {
			args[i] = strings.ReplaceAll(args[i], "_", " ")
		}
		var out bytes.Buffer
		if code := run(append(args, "--reason", "x"), &out, &out); code != c.code || asked != c.asked || !strings.HasPrefix(out.String(), c.says) {
			t.Errorf("%s: exit %d, asked %q, says %q", c.args, code, asked, out.String())
		}
	}
}
