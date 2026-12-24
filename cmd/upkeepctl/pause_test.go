package main

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			io.WriteString(w, `{"error":"the body isn't {\"reason\": \"...\"}: json: unknown field \"until\""}`)
			return
		}
		asked = append(asked, strings.TrimPrefix(r.URL.Path, "/api/v1/")+" "+string(b))
		status = strings.Replace(status, `"next":946692000000`, `"next":946778400000`, 1) // the day after
		io.WriteString(w, `{"run":5}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	const next, skipped, once = `"next":946692000000`, `"skipped":{"at":1,"by":"ann","reason":"a release","start":946692000000}`, `"once":{"at":1,"by":"bob","reason":"new disks","start":946767600000}`
	for _, c := range []struct {
		args, status string
		code         int
		asked, says  string
	}{
		{"schedule pause n", next, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes\n"},
		{"schedule pause n --until 2000-01-01_09:00", next, 0, `schedules/n/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"paused schedule n until 2000-01-01 09:00, by the server's clock; a run that goes on finishes; by itself it starts next on Sun 2000-01-02 03:00\n"},
		{"schedule pause n", next + "," + once + `,"once_off":"paused"`, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes; the run on Sun 2000-01-02 00:00 that bob asked for isn't made\n"},
		{"schedule pause n --until 2000-01-02_09:00", next + "," + once + `,"once_off":"paused"`, 0, `schedules/n/pause {"reason":"x","until":"2000-01-02 09:00"}`,
			"a run that goes on finishes; the run on Sun 2000-01-02 00:00 that bob asked for isn't made; by itself it starts next on Sun 2000-01-02 03:00\n"},
		{"schedule pause n", next + "," + once, 0, `schedules/n/pause {"reason":"x"}`, "paused schedule n; a run that goes on finishes\n"},
		{"schedule pause n --until 2000-01-01_09:00", next + `,"blocked":{"at":1}`, 0, `schedules/n/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"paused schedule n until 2000-01-01 09:00, by the server's clock; a run that goes on finishes\n"},
		{"agent pause a.example.com --until 2000-01-01_09:00", next, 0, `agents/a.example.com/pause {"reason":"x","until":"2000-01-01 09:00"}`,
			"the schedules skip a.example.com until 2000-01-01 09:00 by the server's clock, or until somebody resumes it before; a run that goes on finishes\n"},
		{"schedule skip n", next, 0, `schedules/n/skip {"reason":"x","start":946692000000}`, "schedule n skips its start on Sat 2000-01-01 03:00, and starts next on Sun 2000-01-02 03:00\n"},
		{"schedule skip n --undo", skipped, 0, `schedules/n/skip/undo {"reason":"x","start":946692000000}`, "schedule n doesn't skip its start on Sat 2000-01-01 03:00 any more\n"},
		{"schedule skip n --undo", next, 1, "", "upkeepctl: schedule n skips no start\n"},
		{"schedule skip m", next, 1, "", "upkeepctl: there is no schedule m\n"},
		{"schedule run n", next, 0, `schedules/n/run {"reason":"x"}`, "schedule n #5 started; upkeepctl schedule runs n shows it\n"},
		{"schedule run n --at 2000-01-02_00:00", next, 0, `schedules/n/run {"at":"2000-01-02 00:00","reason":"x"}`,
			"schedule n starts once at 2000-01-02 00:00, by the server's clock, whatever its days and window are; --undo takes that back\n"},
		{"schedule run n --undo", once, 0, `schedules/n/run/undo {"reason":"x","start":946767600000}`, "schedule n doesn't make the run on Sun 2000-01-02 00:00 any more that bob had asked for\n"},
		{"schedule run n --undo", next, 1, "", "upkeepctl: nobody has asked for a run of schedule n at a time of their own\n"},
		{"schedule run n --at=", next, 2, "", "upkeepctl schedule run: --at is given, and empty\n"},
		{"schedule pause n --until=", next, 2, "", "upkeepctl schedule pause: --until is given, and empty\n"},
		{"schedule run n --at 2000-01-02_00:00 --undo", next, 2, "", "upkeepctl schedule run: --at asks for a run, and --undo takes that back: give one of them\n"},
		{"agent quarantine a.example.com --until 2000-01-01_09:00", next, 2, "", "upkeepctl agent quarantine: --until is for schedule pause and agent pause"},
		{"schedule resume n --undo", next, 2, "", "upkeepctl schedule resume: --until is for"},
		{"schedule pause n --at 2000-01-01_09:00", next, 2, "", "upkeepctl schedule pause: --until is for"},
		{"older: schedule pause n --until 2000-01-01_09:00", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and doesn't know --until: update the server\n"},
		{"older: agent pause a.example.com --until 2000-01-01_09:00", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and doesn't know --until: update the server\n"},
		{"older: schedule run n --at 2000-01-01_09:00", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and doesn't know --at: update the server\n"},
		{"older: schedule skip n", next, 1, "", "upkeepctl: the Upkeep server is older than this upkeepctl and doesn't know schedule skip: update the server\n"},
		{"schedules", next + "," + skipped + "," + once, 0, "", "Sat 2000-01-01 03:00 skipped, by ann: a release; runs once on Sun 2000-01-02 00:00, for bob: new disks; next Sat 2000-01-01 03:00\n"},
		{"schedules", next + `,"paused":{"at":1,"by":"ann","reason":"a release","until":946713600000}`, 0, "", "paused by ann until Sat 2000-01-01 09:00: a release; next Sat 2000-01-01 03:00\n"},
		{"schedules", once + `,"once_off":"blocked"`, 0, "", "doesn't make the run on Sun 2000-01-02 00:00 that bob asked for, as it was blocked after that\n"},
		{"schedules", next + `,"missed":{"start":946767600000,"why":"its run #4 still went on","by":"bob"}`, 0, "", "didn't make the run on Sun 2000-01-02 00:00 that bob had asked for: its run #4 still went on; next"},
		{"schedules", next + `,"missed":{"start":946767600000,"why":"it is blocked"}`, 0, "", "didn't start at Sun 2000-01-02 00:00: it is blocked; next"},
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret\n"), 0o600)
	t.Setenv("UPKEEP_SERVER", srv.URL)
	t.Setenv("UPKEEP_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("UPKEEP_TOKEN_FILE", filepath.Join(dir, "token"))
	at, end := time.UnixMilli(946692000000).Local().Format(time.DateTime), time.UnixMilli(946692000000).Local().Format("2006-01-02 15:04 MST")
	for _, c := range []struct{ args, answer, want string }{
		{"agents", `{"agents":[{"name":"a.example.com","status":"paused","connected":true,"paused":{"at":946692000000,"by":"ann","reason":"a disk","until":946692000000}}]}`,
			fmt.Sprintf("%-40s paused by ann since %s until %s: a disk\n", "a.example.com", at, end)},
		{"schedule runs n", `{"time_zone":"UTC","runs":[{"n":4,"started":946692000000,"asked":946688400000,"by":"ann","reason":"new disks","result":"succeeded"}]}`,
			"#4     2000-01-01 02:00:00  succeeded  by ann, asked for on 2000-01-01 01:00: new disks\n"},
		{"schedules coming", `{"time_zone":"UTC","days":7,"starts":[{"schedule":"n","job":"patch","at":946692000000,"agents":2,"off":"skipped"},` +
			`{"schedule":"n","job":"patch","at":946692000000,"agents":2,"by":"ann","overlaps":[{"schedule":"n","at":946688400000}]}]}`,
			"the next 7 days, times in UTC\nSat 2000-01-01 02:00  n                    patch          on 2 agents, how long it takes isn't known\n  starts nothing: somebody had the schedule skip it\n" +
				"Sat 2000-01-01 02:00  n                    patch          on 2 agents, how long it takes isn't known\n  ann asked for this one\n" +
				"  its run of Sat 2000-01-01 01:00 usually still goes on then, and this start is missed as long as it does\n"},
	} {
		answer = c.answer
		var stdout, stderr bytes.Buffer
		if code := run(strings.Fields(c.args), &stdout, &stderr); code != 0 || stdout.String() != c.want {
			t.Errorf("%s: exit %d\n%s%s\nnot\n%s", c.args, code, stdout.String(), stderr.String(), c.want)
		}
	}
}
