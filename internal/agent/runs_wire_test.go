package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
	upkeepserver "github.com/kabsdk/upkeep/internal/server"
)

// fakeJobs answers requests as the engine does, and starts nothing.
type fakeJobs struct {
	mu      sync.Mutex
	slow    time.Duration // before it answers
	last    uint64
	answers map[uint64]jobs.Answer
	started []string
}

func (f *fakeJobs) Requested(seq uint64, _, job, _ string) jobs.Answer {
	f.mu.Lock()
	defer f.mu.Unlock()
	time.Sleep(f.slow)
	if a, ok := f.answers[seq]; ok && seq == f.last {
		return a
	}
	if seq != f.last+1 {
		return jobs.Answer{Job: job, Refused: fmt.Sprintf("request %d is not the next one", seq), Last: f.last}
	}
	f.last = seq
	f.started = append(f.started, job)
	a := jobs.Answer{Job: job, Run: runner.RunID{Job: job, Number: uint64(len(f.started))}, Last: seq}
	f.answers[seq] = a
	return a
}

func (f *fakeJobs) lastSeq() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

// The Upkeep server asks for a job by name through upkeep-connect, the agent answers, and the run's events and output
// reach the server, also those that happened while upkeep-connect was cut off.
func TestRunsOnTheWire(t *testing.T) {
	k := newKnown(t)
	m := newMember(t, k, "a.example.com")
	store := upkeepserver.NewMemoryStore()
	addr, s, _ := upkeepServerToo(t, k, store, nil)
	w := newWired(t, m, addr)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs, hash := t.TempDir(), fileHash(m.config(addr))
	o := newOutbox(runs, m.config(addr), slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, o.acknowledged, o.again, f.lastSeq)

	o2 := &onTheWire{wired: w}
	o2.start(t)
	eventually(t, "connected", func() bool { return w.Down() == "" })

	ask := func(job, want string) {
		t.Helper()
		got, err := s.Ask(ctx, m.name, job, "kabs", "a test")
		if err != nil || got != want {
			t.Fatalf("Ask(%s) = %q, %v; want %s", job, got, err, want)
		}
	}
	ask("patch", "patch-1")
	ask("reboot", "reboot-2")

	// What the engine tells about patch-1, as it happens.
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(runs, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_797_000_000, 0) // before the server's clock, which it would keep a later one to
	o.Event(jobs.Event{Run: id, At: at, Begins: true, Text: "started, asked for by the Upkeep server, for kabs", By: "the Upkeep server, for kabs"})
	o.Output(id, 1, runner.Line{Text: "Installing 3 packages", Next: 22, At: at})
	o.Output(id, 1, runner.Line{Text: "Installing 3 packages", Next: 22, At: at}) // again, after a restart
	o.Output(id, 1, runner.Line{Text: "Complete!", Next: 32, At: at})
	has := func(n int) func() bool {
		return func() bool { got, _ := store.Messages(m.name, id.String(), 1, 100); return len(got) == n }
	}
	eventually(t, "the server has 3 of patch-1's messages", has(3))
	eventually(t, "the server knows its config", func() bool { is, _ := store.VersionOf(m.name, id.String()); return is == hash })
	if file, _, err := store.Version(m.name, hash); file != m.config(addr).Text || err != nil {
		t.Errorf("the config that it began with is %q, %v", file, err)
	}

	// upkeep-connect is cut off: the agent keeps what happens, and sends it when it is back.
	o2.stop()
	eventually(t, "cut off", func() bool { return w.Down() != "" })
	o.Event(jobs.Event{Run: id, At: at, Step: "patch", Text: "step patch reported pending=0", Facts: []jobs.Fact{{Key: "pending", Value: "0"}, {Key: "was", Value: "3"}}})
	o.Event(jobs.Event{Run: id, At: at, Text: "patch #1 succeeded after 2m", Result: jobs.Succeeded})
	time.Sleep(100 * time.Millisecond)
	if has(5)() {
		t.Fatal("sent while cut off")
	}
	o2.start(t)
	eventually(t, "the server has all 5 of patch-1's messages", has(5))
	eventually(t, "the outbox is done with patch-1", func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.boxes[id.String()] == nil
	})
	got, _ := store.Messages(m.name, id.String(), 1, 100)
	if l := got[1].Msg.GetLine(); l.GetCommand() != 1 || l.GetText() != "Installing 3 packages" {
		t.Errorf("message 2 = %v", got[1])
	}
	if e := got[4].Msg.GetEvent(); e.GetResult() != "succeeded" {
		t.Errorf("message 5 = %v", got[4])
	}
	facts, err := store.Facts(m.name, id.String())
	if err != nil || fmt.Sprint(facts) != "[{patch pending 0} {patch was 3}]" {
		t.Errorf("the facts are %+v, %v", facts, err)
	}
	if data, err := os.ReadFile(filepath.Join(runs, id.String(), ackedFile)); err != nil || string(data) != "5\n" {
		t.Errorf("%s: %q, %v", ackedFile, data, err)
	}

	// The Hello said the last request's number: the next one goes on from there.
	ask("patch", "patch-3")

	// The agent answered request 4, for reboot, and the server never heard: request 4 for patch gets reboot's answer,
	// and the server asks again with 5.
	f.mu.Lock()
	f.last, f.started = 4, append(f.started, "reboot")
	f.answers[4] = jobs.Answer{Job: "reboot", Run: runner.RunID{Job: "reboot", Number: 4}, Last: 4}
	f.mu.Unlock()
	ask("patch", "patch-5")

	// The server does not get the answer in time. Asked for the same job again, it asks with the same number, and gets
	// the run that the first request started.
	f.mu.Lock()
	f.slow = 300 * time.Millisecond
	f.mu.Unlock()
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	if _, err := s.Ask(short, m.name, "reboot", "kabs", "a test"); err == nil {
		t.Fatal("answered in time")
	}
	stop()
	eventually(t, "the agent answered request 6", func() bool { return f.lastSeq() == 6 })
	f.mu.Lock()
	f.slow = 0
	f.mu.Unlock()
	ask("reboot", "reboot-6")
	ask("patch", "patch-7")
	if f.mu.Lock(); len(f.started) != 7 {
		t.Errorf("started %v", f.started)
	}
	f.mu.Unlock()
	if _, err := s.Ask(ctx, m.name, "patch", "kabs", string(make([]byte, link.MaxReason+1))); err == nil {
		t.Error("a reason that is too long was asked for")
	}
}

// A restarted agent finds what the server does not have yet of a run, and sends it; half a line at the end is cut off.
func TestOutboxLoad(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "patch-7")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"at":1,"text":"started"}` + "\n" + `{"at":2,"command":1,"text":"a","next":2}` + "\n" + `{"at":3,"te`
	if err := os.WriteFile(filepath.Join(run, outboxFile), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, ackedFile), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []link.Msg
	o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, m); return true })
	o.load()
	o.Output(runner.RunID{Job: "patch", Number: 7}, 1, runner.Line{Text: "a", Next: 2}) // given again after the restart
	o.Output(runner.RunID{Job: "patch", Number: 7}, 1, runner.Line{Text: "b", Next: 4})
	o.flush()
	if len(sent) != 1 || sent[0].Runs.First != 2 || len(sent[0].Runs.Msgs) != 2 || sent[0].Runs.Msgs[1].Text != "b" {
		t.Fatalf("sent %+v", sent)
	}
	o.acknowledged(&link.Ack{Run: "patch-7", Upto: 3})
	if b := o.boxes["patch-7"]; b == nil || b.acked != 3 {
		t.Fatalf("box %+v", b)
	}

	// The server lost what it acknowledged, and says it has only the first: the rest goes again.
	sent = nil
	o.acknowledged(&link.Ack{Run: "patch-7", Upto: 1})
	o.flush()
	if len(sent) != 1 || sent[0].Runs.First != 2 || len(sent[0].Runs.Msgs) != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if data, err := os.ReadFile(filepath.Join(run, ackedFile)); err != nil || string(data) != "1\n" {
		t.Errorf("%s: %q, %v", ackedFile, data, err)
	}
}

// The server acknowledges all that it has. After the agent sent batches again, as their acknowledgements were late, the
// copies' acknowledgements say no less, and change nothing; one beyond what was sent takes it up to the last batch's end.
func TestOutboxDuplicateAck(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	sends := 0
	o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(link.Msg) bool { sends++; return true })
	for range 600 {
		o.Event(jobs.Event{Run: id, Text: "x"})
	}
	o.flush()
	o.again()
	o.flush()
	for _, upto := range []uint64{256, 512, 600, 600, 600} { // the first copies', then the second copies'
		o.acknowledged(&link.Ack{Run: "patch-1", Upto: upto})
	}
	if b := o.boxes["patch-1"]; b.acked != 600 || b.sent != 600 {
		t.Fatalf("acked %d, sent %d", b.acked, b.sent)
	}
	sends = 0
	o.flush()
	if sends != 0 {
		t.Errorf("%d batches sent again", sends)
	}
}

// A message that cannot be written is lost, and the next one that can says how many were.
func TestOutboxLost(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	file := filepath.Join(dir, id.String(), outboxFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	var sent []link.RunMsg
	o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, m.Runs.Msgs...); return true })
	o.Output(id, 1, runner.Line{Text: "a", Next: 2})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Rename(file, file+".away")) // a folder in its place, so that writes fail
	must(os.Mkdir(file, 0o700))
	o.Output(id, 1, runner.Line{Text: "b", Next: 4})
	o.Output(id, 1, runner.Line{Text: "c", Next: 6})
	must(os.Remove(file))
	must(os.Rename(file+".away", file))
	o.Output(id, 1, runner.Line{Text: "d", Next: 8})
	o.flush()
	if len(sent) != 3 || sent[0].Text != "a" || sent[1].Text != "2 of the run's messages for the Upkeep server were lost, "+
		"as the agent could not keep them; the agent's journal says why" || !sent[1].Bad || sent[2].Text != "d" {
		t.Fatalf("sent %+v", sent)
	}

	// The run's end cannot be written: it is not lost, and goes once it can be.
	must(os.Rename(file, file+".away"))
	must(os.Mkdir(file, 0o700))
	o.Event(jobs.Event{Run: id, Text: "patch #1 succeeded", Result: jobs.Succeeded})
	if b := o.boxes[id.String()]; b.ended || b.end == nil || b.lost != 0 {
		t.Fatalf("box %+v", b)
	}
	o.ending()
	must(os.Remove(file))
	must(os.Rename(file+".away", file))
	o.ending()
	sent = nil
	o.flush()
	if b := o.boxes[id.String()]; !b.ended || b.end != nil || len(sent) != 1 || sent[0].Result != "succeeded" {
		t.Fatalf("box %+v, sent %+v", b, sent)
	}
}

// Output over runs.max_output is not sent, and the run's end says how much.
func TestOutboxLimit(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	size := func(text string, next int64) int64 { // as the file has it
		b, _ := json.Marshal(entry{RunMsg: link.RunMsg{At: time.Time{}.UnixMilli(), Command: 1, Text: text}, Next: next})
		return int64(len(b)) + 1
	}
	var sent []link.RunMsg
	o := newOutbox(dir, withLimit(size("12345", 10)+size("67890", 20)), slog.New(slog.DiscardHandler),
		func(m link.Msg) bool { sent = append(sent, m.Runs.Msgs...); return true })
	out := func(from int, texts ...string) {
		for i, text := range texts {
			o.Output(id, 1, runner.Line{Text: text, Next: int64(from+i+1) * 10})
		}
	}
	lines := func(command int, texts ...string) {
		for i, text := range texts {
			o.Output(id, command, runner.Line{Text: text, Next: int64(i+1) * 10})
		}
	}
	out(0, "12345", "67890")
	o.Event(jobs.Event{Run: id, Step: "patch", Text: "step patch: command 01, /patch"})
	out(2, "x", "y")
	o.flush()
	// It is told where the first line of a step is missing, and once, also if the agent restarts there.
	says := overLimit + filepath.Join(dir, "patch-1")
	if len(sent) != 4 || sent[3].Text != says || sent[3].Step != "patch" {
		t.Fatalf("sent %+v", sent)
	}
	o = newOutbox(dir, withLimit(o.limit), o.log, o.send)
	out(3, "y", "z")
	if b := o.boxes[id.String()]; b.step != "patch" {
		t.Errorf("after a restart the output is of step %q", b.step)
	}
	o.Event(jobs.Event{Run: id, Step: "post-check", Text: "step post-check: command 02, /check"})
	o = newOutbox(dir, withLimit(o.limit), o.log, o.send)
	lines(2, "p", "q")
	// The sentence cannot be written, as on a full disk: it comes with the next line that is missing, and is not counted as lost.
	o.Event(jobs.Event{Run: id, Step: "last", Text: "step last: command 03, /last"})
	file := o.file("patch-1")
	for _, err := range []error{os.Rename(file, file+".away"), os.Mkdir(file, 0o700)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	lines(3, "r")
	for _, err := range []error{os.Remove(file), os.Rename(file+".away", file)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	lines(4, "s", "t")
	o.Event(jobs.Event{Run: id, Text: "patch #1 failed", Result: jobs.Failed})
	sent = nil
	o.flush()
	var got []string
	for _, m := range sent[3:] {
		got = append(got, m.Step+": "+m.Text)
	}
	over := "8 lines of output were not sent to the Upkeep server, as they were over runs.max_output; the run's folder on the machine keeps what it can of them"
	if want := []string{"patch: " + says, "post-check: step post-check: command 02, /check", "post-check: " + says, "last: step last: command 03, /last",
		"last: " + says, ": " + over, ": patch #1 failed"}; !slices.Equal(got, want) {
		t.Fatalf("sent %q, not %q", got, want)
	}
	// The page folds no tries after either of the two sentences, or the one of what was lost, which it knows by their words.
	page, err := os.ReadFile("../server/page/page.js")
	if err != nil {
		t.Fatal(err)
	}
	misses := regexp.MustCompile(`const missesIn = \(text\) => /(.*)/\.test\(text\);`).FindSubmatch(page)
	if misses == nil {
		t.Fatal("page.js has no missesIn")
	}
	for _, text := range []string{says, over, "8 lines of output weren't sent to the Upkeep server, as they were over runs.max_output", // 0.1.0
		"2 of the run's messages for the Upkeep server were lost, as the agent could not keep them"} {
		if ok, err := regexp.MatchString(string(misses[1]), text); !ok {
			t.Errorf("the page does not know %q: %v", text, err)
		}
	}
}

// A person's program asks for a job through the people port with an API token, and follows its output while the run
// goes on. A viewer's token can look, and cannot ask; a token that the server does not have, or that has expired, cannot
// do either.
func TestPeopleOnTheWire(t *testing.T) {
	k := newKnown(t)
	m := newMember(t, k, "a.example.com")
	sum := func(secret string) string { h := sha256.Sum256([]byte(secret)); return hex.EncodeToString(h[:]) }
	people := &upkeepserver.People{Tokens: []upkeepserver.Token{
		{Name: "kabs", Role: "operator", SHA256: sum("op-secret-of-at-least-32-characters"), Expires: "2999-01-01"},
		{Name: "grafana", Role: "viewer", SHA256: sum("view-secret-of-at-least-32-characters"), Expires: "2999-01-01"},
		{Name: "old", Role: "admin", SHA256: sum("old-secret-of-at-least-32-characters"), Expires: "2000-01-01"},
	}}
	store, err := upkeepserver.OpenStore(filepath.Join(t.TempDir(), upkeepserver.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	addr, _, api := upkeepServerToo(t, k, store, people)
	w := newWired(t, m, addr)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs := t.TempDir()
	o := newOutbox(runs, withLimit(1<<20), slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, o.acknowledged, o.again, f.lastSeq)
	(&onTheWire{wired: w}).start(t)
	eventually(t, "connected", func() bool { return w.Down() == "" })

	client := peopleOf(k)
	call := func(secret, method, path, body string, want int) []byte {
		t.Helper()
		req, _ := http.NewRequest(method, "https://"+api+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, resp.StatusCode, got, want)
		}
		return got
	}
	if got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents", "", 200); !strings.Contains(string(got), `{"name":"a.example.com","connected":true,"connected_since":`) ||
		!strings.Contains(string(got), `,"status":"state unknown",`) {
		t.Errorf("agents: %s", got)
	}
	call("view-secret-of-at-least-32-characters", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{"reason":"look"}`, 403)
	call("wrong-secret-of-at-least-32-characters", "GET", "/api/v1/agents", "", 401)
	call("old-secret-of-at-least-32-characters", "GET", "/api/v1/agents", "", 401)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{}`, 400) // no reason
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/agents/b.example.com/jobs/patch/run", `{"reason":"x"}`, 404)
	if got := call("op-secret-of-at-least-32-characters", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{"reason":"Tuesday's patch"}`, 201); string(got) != `{"run":"patch-1"}`+"\n" {
		t.Fatalf("run: %s", got)
	}

	// The engine tells of patch-1 while somebody follows it.
	id := runner.RunID{Job: "patch", Number: 1}
	if err := os.MkdirAll(filepath.Join(runs, id.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_797_000_000, 0) // before the server's clock, which it would keep a later one to
	o.Event(jobs.Event{Run: id, At: at, Text: "started, asked for by the Upkeep server, for kabs"})
	followed := make(chan []byte)
	go func() {
		followed <- call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/runs/patch-1/messages?follow=1", "", 200)
	}()
	time.Sleep(200 * time.Millisecond)
	o.Output(id, 1, runner.Line{Text: "Complete!", Next: 10, At: at})
	o.Event(jobs.Event{Run: id, At: at, Text: "patch #1 succeeded", Result: jobs.Succeeded})
	var got []byte
	select {
	case got = <-followed:
	case <-time.After(10 * time.Second):
		t.Fatal("the follow never ended")
	}
	want := `{"n":1,"at":1797000000000,"text":"started, asked for by the Upkeep server, for kabs"}` + "\n" +
		`{"n":2,"at":1797000000000,"command":1,"text":"Complete!"}` + "\n" +
		`{"n":3,"at":1797000000000,"text":"patch #1 succeeded","result":"succeeded"}` + "\n"
	if string(got) != want {
		t.Errorf("followed:\n%s\nwant:\n%s", got, want)
	}
	if got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/runs", "", 200); !strings.Contains(string(got), `"run":"patch-1"`) ||
		!strings.Contains(string(got), `"result":"succeeded"`) {
		t.Errorf("runs: %s", got)
	}
	// From the middle; a run that the server does not have; a name that is not a run's.
	if got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/runs/patch-1/messages?from=3&follow=1", "", 200); string(got) !=
		`{"n":3,"at":1797000000000,"text":"patch #1 succeeded","result":"succeeded"}`+"\n" {
		t.Errorf("from 3: %s", got)
	}
	call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/runs/patch-9/messages", "", 404)
	call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/runs/..%2Fx-1/messages", "", 404)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/agents/a.example.com/runs/patch/abort", `{"reason":"x"}`, 404)
}

// Schedules over the people port, run against an agent on the wire: what the agent's Hello said of its config, a change
// with its revision, a run now, a failure that blocks the schedule, and the success of the job once
// somebody has resumed it, which ends that.
func TestSchedulesOnTheWire(t *testing.T) {
	k := newKnown(t)
	m := newMember(t, k, "a.example.com")
	sum := func(secret string) string { h := sha256.Sum256([]byte(secret)); return hex.EncodeToString(h[:]) }
	people := &upkeepserver.People{Tokens: []upkeepserver.Token{
		{Name: "kabs", Role: "operator", SHA256: sum("op-secret-of-at-least-32-characters"), Expires: "2999-01-01"},
		{Name: "grafana", Role: "viewer", SHA256: sum("view-secret-of-at-least-32-characters"), Expires: "2999-01-01"},
	}}
	store, err := upkeepserver.OpenStore(filepath.Join(t.TempDir(), upkeepserver.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	addr, _, api := upkeepServerToo(t, k, store, people)
	w := newWired(t, m, addr)
	w.settings.Config = &link.AgentConfig{Jobs: []link.JobInfo{{Name: "patch", Remote: true, Lease: true, Reboot: true}},
		BootTimeout: 15 * time.Minute, TimeZone: "Europe/Copenhagen"}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs := t.TempDir()
	o := newOutbox(runs, withLimit(1<<20), slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, o.acknowledged, o.again, f.lastSeq)
	(&onTheWire{wired: w}).start(t)
	eventually(t, "connected", func() bool { return w.Down() == "" })

	client := peopleOf(k)
	call := func(secret, method, path, body string, want int) string {
		t.Helper()
		req, _ := http.NewRequest(method, "https://"+api+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, resp.StatusCode, got, want)
		}
		return string(got)
	}
	if got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/agents/a.example.com/config", "", 200); !strings.Contains(got,
		`"jobs":[{"name":"patch","remote":true,"lease":true,"reboot":true}],"boot_timeout":"15m0s","time_zone":"Europe/Copenhagen"`) {
		t.Errorf("config: %s", got)
	}

	doc := `{"revision":0,"schedules":[{"name":"nightly","job":"patch","targets":["a.example.com"],"at":"02:00"}],"reason":"the first"}`
	call("view-secret-of-at-least-32-characters", "PUT", "/api/v1/schedules", doc, 403)
	call("op-secret-of-at-least-32-characters", "PUT", "/api/v1/schedules", `{"revision":0,"schedules":[]}`, 400) // no reason
	if got := call("op-secret-of-at-least-32-characters", "PUT", "/api/v1/schedules", strings.Replace(doc, "a.example.com", "b.example.com", 1), 400); !strings.Contains(got,
		"b.example.com, which is not in the Upkeep server's list of machines") {
		t.Errorf("an unknown agent: %s", got)
	}
	if got := call("op-secret-of-at-least-32-characters", "PUT", "/api/v1/schedules", doc, 200); got != `{"revision":1,"warnings":[],"what":["added nightly: patch on a.example.com, every day at 02:00"]}`+"\n" {
		t.Errorf("put: %s", got)
	}
	if got := call("op-secret-of-at-least-32-characters", "PUT", "/api/v1/schedules", doc, 409); !strings.Contains(got, `"revision":1`) {
		t.Errorf("a change from an old revision: %s", got)
	}
	got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/schedules", "", 200)
	if !strings.Contains(got, `"at_once":1,"stop_on_failure":true`) || !strings.Contains(got, `"runs":0`) {
		t.Errorf("schedules: %s", got)
	}
	if got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/schedules/changes", "", 200); !strings.Contains(got, `"by":"kabs","reason":"the first"`) {
		t.Errorf("changes: %s", got)
	}

	// Run now, and the run fails: the schedule is blocked.
	if got := call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/run", `{"reason":"try it"}`, 201); got != `{"run":1}`+"\n" {
		t.Fatalf("run now: %s", got)
	}
	eventually(t, "the agent was asked for patch", func() bool { return f.lastSeq() == 1 })
	at := time.Unix(1_797_000_000, 0) // before the server's clock, which it would keep a later one to
	tell := func(id runner.RunID, result jobs.Result, changed bool) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(runs, id.String()), 0o700); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
		o.Event(jobs.Event{Run: id, At: at, Text: "started"})
		o.Event(jobs.Event{Run: id, At: at, Text: "ended", Result: result, Changed: &changed})
	}
	status := func() string {
		return call("view-secret-of-at-least-32-characters", "GET", "/api/v1/schedules", "", 200)
	}
	tell(runner.RunID{Job: "patch", Number: 1}, jobs.Failed, true)
	eventually(t, "the schedule is blocked", func() bool { return strings.Contains(status(), `"blocked":{`) })
	eventually(t, "the schedule's run has failed", func() bool { // a moment after the block
		got := call("view-secret-of-at-least-32-characters", "GET", "/api/v1/schedules/nightly/runs", "", 200)
		return strings.Contains(got, `"result":"failed"`) && strings.Contains(got, `"agent":"a.example.com","state":"failed","run":"patch-1"`)
	})
	// What 0.1.0 had not handed in before the update: root had unblocked the agent, which says nothing of the job.
	var lines string
	for _, l := range []string{`"text":"started, to unblock the agent, which patch #1 blocked"`, `"text":"succeeded after 1s","result":"succeeded"`} {
		lines += fmt.Sprintf(`{"at":%d,%s,"unblocks":"patch-1"}`, at.UnixMilli(), l) + "\n"
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(runs, "patch-2"), 0o700), os.WriteFile(filepath.Join(runs, "patch-2", outboxFile), []byte(lines), 0o600)); err != nil {
		t.Fatal(err)
	}
	o.load()
	has := func(run string) {
		t.Helper()
		eventually(t, "the server has "+run, func() bool {
			info, ok, _ := store.Run(m.name, run)
			return ok && info.Result != ""
		})
	}
	has("patch-2")
	tell(runner.RunID{Job: "backup", Number: 1}, jobs.Succeeded, false)
	has("backup-1") // so the server is done with the one before it
	if !strings.Contains(status(), `"blocked":{`) {
		t.Fatal("an unblock ended the schedule's block")
	}
	// Somebody resumes the job on the machine. While it fails again the schedule stays blocked, and once it succeeds, it starts as before.
	tell(runner.RunID{Job: "patch", Number: 3}, jobs.Blocked, true)
	has("patch-3")
	if !strings.Contains(status(), `"blocked":{`) {
		t.Fatal("a resumed run that failed ended the schedule's block")
	}
	tell(runner.RunID{Job: "patch", Number: 4}, jobs.Succeeded, false)
	eventually(t, "the block is over", func() bool { return !strings.Contains(status(), `"blocked":{`) })
	if change, idle, err := store.LastChange(m.name, []string{"patch"}); err != nil || change == nil || change.Run != "patch-3" || idle == nil || idle.Run != "patch-4" {
		t.Errorf("the last change and the last run that had nothing to do: %+v, %+v, %v", change, idle, err)
	}

	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/pause", `{"reason":"the network is down"}`, 200)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/pause", `{"reason":"again"}`, 409)
	if !strings.Contains(status(), `"paused":{"at":`) {
		t.Error("not paused")
	}
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/resume", `{"reason":"it is back"}`, 200)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/resume-anyway", `{"reason":"x"}`, 409)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nightly/runs/9/stop", `{"reason":"x"}`, 409)
	call("op-secret-of-at-least-32-characters", "POST", "/api/v1/schedules/nope/run", `{"reason":"x"}`, 404)
}

// The server was put back from a copy that was made while runs went on. When the agent connects, it sends the one again that it
// had handed in since, and says of one that it has nothing of it any more. Neither is waited for for ever. The machine was rebuilt
// too, and has a patch-5 and a patch-6 of its own, with as many messages as the server has of the older ones: those get none of
// the new ones, and above all not their success.
func TestRestoredServer(t *testing.T) {
	k := newKnown(t)
	m := newMember(t, k, "a.example.com")
	store, err := upkeepserver.OpenStore(filepath.Join(t.TempDir(), "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	msg := func(text, result string) *upkeepv1.RunMsg {
		return &upkeepv1.RunMsg{AtUnixMs: 1000, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: text, Result: result}}}
	}
	for run, msgs := range map[string][]*upkeepv1.RunMsg{"backup-1": {msg("started", "")}, "patch-9": {msg("started", ""), msg("step patch", "")},
		"health-1": {msg("started", ""), msg("over", "succeeded")}, "patch-5": {msg("started", ""), msg("step patch", "")},
		"patch-6": {msg("started", ""), msg("step patch", "")}} {
		if _, err := store.Born(m.name, run, 1000, 1000, true, true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Add(m.name, run, 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
	runs := t.TempDir()
	another := `{"at":5000,"text":"another started"}` + "\n" + `{"at":5001,"text":"step patch"}` + "\n"
	for run, data := range map[string][2]string{"backup-1": {`{"at":1000,"text":"started"}` + "\n" + `{"at":1001,"command":1,"text":"The copy is there","next":2}` + "\n" +
		`{"at":1002,"text":"succeeded","result":"succeeded"}` + "\n", "3\n"}, "patch-5": {another, "2\n"}, "patch-6": {another, "2\n"}} {
		if err := errors.Join(os.Mkdir(filepath.Join(runs, run), 0o700), os.WriteFile(filepath.Join(runs, run, outboxFile), []byte(data[0]), 0o600),
			os.WriteFile(filepath.Join(runs, run, ackedFile), []byte(data[1]), 0o600)); err != nil {
			t.Fatal(err)
		}
	}

	addr, _, _ := upkeepServerToo(t, k, store, nil)
	w := newWired(t, m, addr)
	o := newOutbox(runs, withLimit(1<<20), slog.New(slog.DiscardHandler), w.post)
	o.end = func(id runner.RunID) (jobs.Event, bool) {
		if id.String() == "patch-6" { // the agent stopped before it told this
			return jobs.Event{Run: id, At: time.UnixMilli(5002), Text: "succeeded after 2s", Result: jobs.Succeeded}, true
		}
		return jobs.Event{}, id.String() != "patch-5" // which goes on
	}
	o.load()
	if len(o.boxes) != 2 {
		t.Fatalf("to send: %v", o.boxes)
	}
	o.finish()
	go o.run(t.Context())
	w.serveServer(make(chan *link.Request, 1), func(*link.Abort) {}, o.acknowledged, o.again, func() uint64 { return 0 })
	o2 := &onTheWire{wired: w}
	o2.start(t)
	eventually(t, "patch-6.1 ended", func() bool { r, _, _ := store.Run(m.name, "patch-6.1"); return r.Result == "lost" })
	o.Event(jobs.Event{Run: runner.RunID{Job: "patch", Number: 5}, At: time.UnixMilli(5003), Text: "step post-check"})
	for run, want := range map[string]string{"backup-1": "succeeded", "patch-9": "lost", "patch-5.1": "lost", "patch-6.1": "lost", "patch-6": "succeeded"} {
		eventually(t, run+" ended", func() bool { r, _, _ := store.Run(m.name, run); return r.Result == want })
	}
	eventually(t, "patch-5 is whole", func() bool { got, _ := store.Messages(m.name, "patch-5", 1, 100); return len(got) == 3 })
	for run, n := range map[string]int{"backup-1": 3, "patch-9": 3, "health-1": 2, "patch-5": 3, "patch-5.1": 3, "patch-6": 3, "patch-6.1": 3} {
		if got, _ := store.Messages(m.name, run, 1, 100); len(got) != n {
			t.Errorf("the server has %d messages of %s, want %d: %v", len(got), run, n, got)
		}
	}
}

// What the server may ask for again: only runs, no more than reopensAnHour an hour, and nothing of one that goes on and that it has.
func TestOutboxReopen(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "runs", "patch-1"), 0o700)
	os.MkdirAll(filepath.Join(dir, "other-1"), 0o700)
	line := []byte(`{"at":1,"text":"started"}` + "\n")
	for _, d := range []string{"runs/patch-1", "other-1"} {
		if err := os.WriteFile(filepath.Join(dir, d, outboxFile), line, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "runs", "patch-1", ackedFile), []byte("1\n"), 0o600)
	var sent []link.Msg
	o := newOutbox(filepath.Join(dir, "runs"), withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, m); return true })
	now := time.Unix(1_797_000_000, 0)
	o.now = func() time.Time { return now }
	for _, run := range []string{"../other-1", "patch", "/patch-1", "patch-1/../patch-1"} {
		o.acknowledged(&link.Ack{Run: run, Unended: true})
	}
	goesOn := "patch-1"
	o.end = func(id runner.RunID) (jobs.Event, bool) { return jobs.Event{}, id.String() != goesOn }
	o.acknowledged(&link.Ack{Run: "patch-1", Upto: 1, Unended: true})
	o.acknowledged(&link.Ack{Run: "patch-1", Upto: 0}) // late, and of a run that is done
	if o.flush(); len(sent) != 0 || len(o.boxes) != 0 {
		t.Fatalf("sent %+v, boxes %v", sent, o.boxes)
	}
	for i := range reopensAnHour + 5 {
		o.acknowledged(&link.Ack{Run: fmt.Sprintf("gone-%d", i+1), Upto: 7, Unended: true})
	}
	if o.flush(); len(sent) != reopensAnHour-1 || len(o.gone) != len(sent) || sent[0].Runs.First != 8 || sent[0].Runs.Msgs[0].Result != resultLost {
		t.Fatalf("%d answers: %+v", len(sent), sent)
	}
	// Each again until the server says that it has it, or that it has less of the run than it said.
	answers := len(sent)
	if o.flush(); len(sent) != answers {
		t.Errorf("%d more at once", len(sent)-answers)
	}
	for _, m := range sent[2:] {
		o.acknowledged(&link.Ack{Run: m.Runs.Run, Upto: 8})
	}
	again, less := sent[0].Runs.Run, sent[1].Runs.Run
	sent = nil
	o.acknowledged(&link.Ack{Run: again, Upto: 7})
	o.acknowledged(&link.Ack{Run: less, Upto: 3})
	if o.flush(); len(sent) != 1 || sent[0].Runs.Run != less || sent[0].Runs.First != 4 {
		t.Errorf("of the one that the server has less of: %+v", sent)
	}
	sent, now = nil, now.Add(ackWithin)
	if o.flush(); len(sent) != 2 {
		t.Errorf("%d answers again, want 2", len(sent))
	}
	for _, run := range []string{again, less} {
		o.acknowledged(&link.Ack{Run: run, Upto: 8})
	}
	if len(o.gone) != 0 {
		t.Errorf("left: %v", o.gone)
	}
	// One that cannot be sent now goes later, and none is sent with the lock held: to send takes the connection's lock.
	sent, now = nil, now.Add(time.Hour)
	busy := true
	o.send = func(m link.Msg) bool {
		if !o.mu.TryLock() {
			t.Error("sent with the lock held")
		} else {
			o.mu.Unlock()
		}
		if !busy {
			sent = append(sent, m)
		}
		return !busy
	}
	o.acknowledged(&link.Ack{Run: "gone-1", Unended: true})
	o.flush()
	busy = false
	if o.flush(); len(sent) != 1 || sent[0].Runs.Run != "gone-1" {
		t.Errorf("sent later: %+v", sent)
	}
	sent = nil
	o.acknowledged(&link.Ack{Run: "patch-1", Unended: true})
	if o.flush(); len(sent) != 1 || sent[0].Runs.First != 1 || len(sent[0].Runs.Msgs) != 1 {
		t.Fatalf("sent %+v", sent)
	}
	// The run's folder does not become new by it, also when the server takes back what it said: runs.keep goes by that.
	long, old := filepath.Join(dir, "runs", "patch-2"), time.Unix(1_700_000_000, 0)
	os.Mkdir(long, 0o700)
	os.WriteFile(filepath.Join(long, outboxFile), append(bytes.Repeat(line, batchMsgs), `{"at":2,"text":"over","result":"succeeded"}`+"\n"...), 0o600)
	os.WriteFile(filepath.Join(long, ackedFile), []byte(fmt.Sprintln(batchMsgs+1)), 0o600)
	os.Chtimes(long, old, old)
	sent = nil
	o.acknowledged(&link.Ack{Run: "patch-2", Unended: true})
	for _, upto := range []uint64{batchMsgs, 0, batchMsgs + 1} {
		o.flush()
		o.acknowledged(&link.Ack{Run: "patch-2", Upto: upto})
	}
	if len(sent) != 4 || o.boxes["patch-2"] != nil {
		t.Errorf("sent %d batches, want all of it twice, and then no more", len(sent))
	}
	if fi, err := os.Stat(long); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("the folder is from %v now, %v", fi.ModTime(), err)
	}
}

// The agent stopped, or lost what it kept, before it could hand in a run's end. The server hears one all the same, or a schedule
// would wait for it for ever: the true one if the run's own record has it, and never one while the run goes on.
func TestOutboxWithoutEnd(t *testing.T) {
	dir := t.TempDir()
	line, end := `{"at":1,"text":"started"}`+"\n", `{"at":2,"text":"over","result":"succeeded"}`+"\n"
	for run, data := range map[string]string{"patch-1": line, "patch-2": line, "backup-1": line, "patch-3": line + end + line, "patch-4": "{\n", "patch-5": "{\n", "find-1": ""} {
		os.Mkdir(filepath.Join(dir, run), 0o700)
		if data != "" { // of find-1 only the folder is left
			os.WriteFile(filepath.Join(dir, run, outboxFile), []byte(data), 0o600)
		}
		os.WriteFile(filepath.Join(dir, run, ackedFile), []byte("1\n"), 0o600)
	}
	sent := map[string]*link.Runs{}
	o := newOutbox(dir, withLimit(1<<20), slog.New(slog.DiscardHandler), func(m link.Msg) bool {
		if sent[m.Runs.Run] != nil {
			t.Errorf("%s was sent twice: %+v", m.Runs.Run, m.Runs)
		}
		sent[m.Runs.Run] = m.Runs
		return true
	})
	goesOn := []string{"patch-2", "patch-5"}
	o.end = func(id runner.RunID) (jobs.Event, bool) {
		switch {
		case slices.Contains(goesOn, id.String()):
			return jobs.Event{}, false
		case id.String() == "patch-1":
			return jobs.Event{Run: id, At: time.UnixMilli(5), Text: "succeeded after 5s", Result: jobs.Succeeded}, true
		}
		return jobs.Event{}, true
	}
	o.load()
	o.finish()
	for _, run := range []string{"patch-2", "patch-4", "patch-5", "find-1"} {
		o.acknowledged(&link.Ack{Run: run, Upto: 1, Unended: true})
	}
	o.flush()
	check := func(run string, first uint64, result, text string) {
		t.Helper()
		r := sent[run]
		if r == nil || r.First != first || r.Msgs[len(r.Msgs)-1].Result != result || !strings.HasPrefix(r.Msgs[len(r.Msgs)-1].Text, text) {
			t.Errorf("%s: %+v", run, r)
		}
	}
	check("patch-1", 2, "succeeded", "succeeded after 5s")
	check("backup-1", 2, resultLost, "its end is not known")
	check("patch-4", 2, resultLost, "its end is not known")
	check("find-1", 2, resultLost, "its end is not known")
	if r := sent["patch-3"]; r == nil || len(r.Msgs) != 2 || r.Msgs[1].Result != "" {
		t.Errorf("one with an end got another: %+v", r)
	}
	if sent["patch-2"] != nil || sent["patch-5"] != nil {
		t.Errorf("something of one that goes on: %+v, %+v", sent["patch-2"], sent["patch-5"])
	}
	goesOn = nil
	os.RemoveAll(filepath.Join(dir, "patch-2")) // as too old, before its end was written
	o.finish()
	o.acknowledged(&link.Ack{Run: "patch-2", Upto: 1, Unended: true})
	o.flush()
	check("patch-2", 2, resultLost, "its end is not known")
	check("patch-5", 2, resultLost, "its end is not known")
	for run := range maps.Clone(o.gone) {
		o.acknowledged(&link.Ack{Run: run, Upto: 2})
	}
	if len(o.gone) != 0 {
		t.Errorf("left: %v", o.gone)
	}
}

// A server that takes back what it acknowledged gets the run from there again, and only so often an hour. Afterwards it still gets it all.
func TestTakenBackWithoutEnd(t *testing.T) {
	for _, unended := range []bool{false, true} {
		t.Run(fmt.Sprintf("unended=%v", unended), func(t *testing.T) {
			dir := t.TempDir()
			id := runner.RunID{Job: "patch", Number: 1}
			if err := os.MkdirAll(filepath.Join(dir, id.String()), 0o700); err != nil {
				t.Fatal(err)
			}
			sends, l, now := 0, &logs{}, time.Now()
			o := newOutbox(dir, withLimit(1<<20), slog.New(slog.NewTextHandler(l, nil)), func(link.Msg) bool { sends++; return true })
			o.now = func() time.Time { return now }
			for range 3 {
				o.Event(jobs.Event{Run: id, Text: "x"})
			}
			takesBack := func(times int) {
				for range times {
					o.flush()
					o.acknowledged(&link.Ack{Run: "patch-1", Upto: 3})
					o.acknowledged(&link.Ack{Run: "patch-1", Upto: 0, Unended: unended})
				}
			}
			takesBack(5 * reopensAnHour)
			if lines := strings.Count(l.String(), "\n"); sends != 1+reopensAnHour || lines > reopensAnHour {
				t.Errorf("sent the same messages %d times within the hour, and logged %d lines; want no more than %d", sends, lines, reopensAnHour)
			}
			now, sends = now.Add(time.Hour), 0
			if takesBack(2); sends != 1 { // the first has nothing to send, and is what is taken back
				t.Errorf("an hour later it sent them %d times", sends)
			}
		})
	}
}
