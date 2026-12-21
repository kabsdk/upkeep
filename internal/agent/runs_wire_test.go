package agent

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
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
		return jobs.Answer{Job: job, Refused: fmt.Sprintf("request %d isn't the next one", seq), Last: f.last}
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
	ca := identitytest.New("Upkeep CA")
	m := newMember(t, ca, "a.example.com")
	store := upkeepserver.NewMemoryStore()
	addr, s, _ := upkeepServerToo(t, ca, store, nil, m.name)
	w := newWired(t, m, addr)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs := t.TempDir()
	o := newOutbox(runs, 1<<20, slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, func(a *link.Ack) { o.ack(a.Run, a.Upto) }, o.again, f.lastSeq)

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
	o.Event(jobs.Event{Run: id, At: at, Text: "started, asked for by the Upkeep server, for kabs", By: "the Upkeep server, for kabs"})
	o.Output(id, 1, runner.Line{Text: "Installing 3 packages", Next: 22, At: at})
	o.Output(id, 1, runner.Line{Text: "Installing 3 packages", Next: 22, At: at}) // again, after a restart
	o.Output(id, 1, runner.Line{Text: "Complete!", Next: 32, At: at})
	has := func(n int) func() bool {
		return func() bool { got, _ := store.Messages(m.name, id.String(), 1, 100); return len(got) == n }
	}
	eventually(t, "the server has 3 of patch-1's messages", has(3))

	// upkeep-connect is cut off: the agent keeps what happens, and sends it when it is back.
	o2.stop()
	eventually(t, "cut off", func() bool { return w.Down() != "" })
	o.Event(jobs.Event{Run: id, At: at, Step: "patch", Text: "step patch reported pending=0", Facts: []jobs.FactNews{{Key: "pending", Value: "0"}, {Key: "was", Value: "3", Before: true}}})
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
	if err != nil || len(facts) != 2 || facts[0].Key != "pending" || facts[0].Before != nil || facts[0].After.Value != "0" || facts[0].After.Step != "patch" ||
		facts[1].After != nil || facts[1].Before.Value != "3" {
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

	// The server doesn't get the answer in time. Asked for the same job again, it asks with the same number, and gets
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

// A restarted agent finds what the server doesn't have yet of a run, and sends it; half a line at the end is cut off.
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
	o := newOutbox(dir, 1<<20, slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, m); return true })
	o.load()
	o.Output(runner.RunID{Job: "patch", Number: 7}, 1, runner.Line{Text: "a", Next: 2}) // given again after the restart
	o.Output(runner.RunID{Job: "patch", Number: 7}, 1, runner.Line{Text: "b", Next: 4})
	o.flush()
	if len(sent) != 1 || sent[0].Runs.First != 2 || len(sent[0].Runs.Msgs) != 2 || sent[0].Runs.Msgs[1].Text != "b" {
		t.Fatalf("sent %+v", sent)
	}
	o.ack("patch-7", 3)
	if b := o.boxes["patch-7"]; b == nil || b.acked != 3 {
		t.Fatalf("box %+v", b)
	}

	// The server lost what it acknowledged, and says it has only the first: the rest goes again.
	sent = nil
	o.ack("patch-7", 1)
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
	o := newOutbox(dir, 1<<20, slog.New(slog.DiscardHandler), func(link.Msg) bool { sends++; return true })
	for range 600 {
		o.Event(jobs.Event{Run: id, Text: "x"})
	}
	o.flush()
	o.again()
	o.flush()
	for _, upto := range []uint64{256, 512, 600, 600, 600} { // the first copies', then the second copies'
		o.ack("patch-1", upto)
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

// A message that can't be written is lost, and the next one that can says how many were.
func TestOutboxLost(t *testing.T) {
	dir := t.TempDir()
	id := runner.RunID{Job: "patch", Number: 1}
	file := filepath.Join(dir, id.String(), outboxFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	var sent []link.RunMsg
	o := newOutbox(dir, 1<<20, slog.New(slog.DiscardHandler), func(m link.Msg) bool { sent = append(sent, m.Runs.Msgs...); return true })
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
		"as the agent couldn't keep them; the agent's journal says why" || !sent[1].Bad || sent[2].Text != "d" {
		t.Fatalf("sent %+v", sent)
	}

	// The run's end can't be written: it isn't lost, and goes once it can be.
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

// Output over runs.max_output isn't sent, and the run's end says how much.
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
	o := newOutbox(dir, size("12345", 10)+size("67890", 20), slog.New(slog.DiscardHandler),
		func(m link.Msg) bool { sent = append(sent, m.Runs.Msgs...); return true })
	for i, text := range []string{"12345", "67890", "x", "y"} {
		o.Output(id, 1, runner.Line{Text: text, Next: int64(i+1) * 10})
	}
	o.Event(jobs.Event{Run: id, Text: "patch #1 failed", Result: jobs.Failed})
	o.flush()
	if len(sent) != 4 || sent[2].Text != "2 lines of output weren't sent to the Upkeep server, as they were over runs.max_output; "+
		"the run's folder on the machine keeps what it can of them" {
		t.Fatalf("sent %+v", sent)
	}
}

// A person's program asks for a job through the people port with an API token, and follows its output while the run
// goes on. A viewer's token can look, and can't ask; a token that the server doesn't have, or that has expired, can't
// do either.
func TestPeopleOnTheWire(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	m := newMember(t, ca, "a.example.com")
	sum := func(secret string) string { h := sha256.Sum256([]byte(secret)); return hex.EncodeToString(h[:]) }
	people := &upkeepserver.People{Tokens: []upkeepserver.Token{
		{Name: "kabs", Role: "operator", SHA256: sum("op-secret"), Expires: "2999-01-01"},
		{Name: "grafana", Role: "viewer", SHA256: sum("view-secret"), Expires: "2999-01-01"},
		{Name: "old", Role: "admin", SHA256: sum("old-secret"), Expires: "2000-01-01"},
	}}
	store, err := upkeepserver.OpenStore(filepath.Join(t.TempDir(), upkeepserver.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	addr, _, api := upkeepServerToo(t, ca, store, people, m.name)
	w := newWired(t, m, addr)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs := t.TempDir()
	o := newOutbox(runs, 1<<20, slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, func(a *link.Ack) { o.ack(a.Run, a.Upto) }, o.again, f.lastSeq)
	(&onTheWire{wired: w}).start(t)
	eventually(t, "connected", func() bool { return w.Down() == "" })

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "upkeep.example.com"}}}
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
	if got := call("view-secret", "GET", "/api/v1/agents", "", 200); !strings.Contains(string(got), `{"name":"a.example.com","connected":true,"status":"online"`) {
		t.Errorf("agents: %s", got)
	}
	call("view-secret", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{"reason":"look"}`, 403)
	call("wrong", "GET", "/api/v1/agents", "", 401)
	call("old-secret", "GET", "/api/v1/agents", "", 401)
	call("op-secret", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{}`, 400) // no reason
	call("op-secret", "POST", "/api/v1/agents/b.example.com/jobs/patch/run", `{"reason":"x"}`, 404)
	if got := call("op-secret", "POST", "/api/v1/agents/a.example.com/jobs/patch/run", `{"reason":"Tuesday's patch"}`, 201); string(got) != `{"run":"patch-1"}`+"\n" {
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
		followed <- call("view-secret", "GET", "/api/v1/agents/a.example.com/runs/patch-1/messages?follow=1", "", 200)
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
	if got := call("view-secret", "GET", "/api/v1/agents/a.example.com/runs", "", 200); !strings.Contains(string(got), `"run":"patch-1"`) ||
		!strings.Contains(string(got), `"result":"succeeded"`) {
		t.Errorf("runs: %s", got)
	}
	// From the middle; a run that the server doesn't have; a name that isn't a run's.
	if got := call("view-secret", "GET", "/api/v1/agents/a.example.com/runs/patch-1/messages?from=3&follow=1", "", 200); string(got) !=
		`{"n":3,"at":1797000000000,"text":"patch #1 succeeded","result":"succeeded"}`+"\n" {
		t.Errorf("from 3: %s", got)
	}
	call("view-secret", "GET", "/api/v1/agents/a.example.com/runs/patch-9/messages", "", 404)
	call("view-secret", "GET", "/api/v1/agents/a.example.com/runs/..%2Fx-1/messages", "", 404)
	call("op-secret", "POST", "/api/v1/agents/a.example.com/runs/patch/abort", `{"reason":"x"}`, 404)
}

// Schedules over the people port, run against an agent on the wire: what the agent's Hello said of its config, a change
// with its revision, a run now, a failure that blocks the schedule, an unblock that doesn't end the block, and a success
// that does.
func TestSchedulesOnTheWire(t *testing.T) {
	ca := identitytest.New("Upkeep CA")
	m := newMember(t, ca, "a.example.com")
	sum := func(secret string) string { h := sha256.Sum256([]byte(secret)); return hex.EncodeToString(h[:]) }
	people := &upkeepserver.People{Tokens: []upkeepserver.Token{
		{Name: "kabs", Role: "operator", SHA256: sum("op-secret"), Expires: "2999-01-01"},
		{Name: "grafana", Role: "viewer", SHA256: sum("view-secret"), Expires: "2999-01-01"},
	}}
	store, err := upkeepserver.OpenStore(filepath.Join(t.TempDir(), upkeepserver.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	addr, _, api := upkeepServerToo(t, ca, store, people, m.name)
	w := newWired(t, m, addr)
	w.settings.Config = &link.AgentConfig{Jobs: []link.JobInfo{{Name: "patch", Remote: true, Lease: true, Reboot: true}},
		BootTimeout: 15 * time.Minute, TimeZone: "Europe/Copenhagen"}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fakeJobs{answers: map[uint64]jobs.Answer{}}
	runs := t.TempDir()
	o := newOutbox(runs, 1<<20, slog.New(slog.DiscardHandler), w.post)
	go o.run(ctx)
	requests := make(chan *link.Request, 16)
	go answer(ctx, f, requests, w.post, slog.New(slog.DiscardHandler))
	w.serveServer(requests, func(*link.Abort) {}, func(a *link.Ack) { o.ack(a.Run, a.Upto) }, o.again, f.lastSeq)
	(&onTheWire{wired: w}).start(t)
	eventually(t, "connected", func() bool { return w.Down() == "" })

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "upkeep.example.com"}}}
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
	if got := call("view-secret", "GET", "/api/v1/agents/a.example.com/config", "", 200); !strings.Contains(got,
		`"jobs":[{"name":"patch","remote":true,"lease":true,"reboot":true}],"boot_timeout":"15m0s","time_zone":"Europe/Copenhagen"`) {
		t.Errorf("config: %s", got)
	}

	doc := `{"revision":0,"schedules":[{"name":"nightly","job":"patch","targets":["a.example.com"],"at":"02:00"}],"reason":"the first"}`
	call("view-secret", "PUT", "/api/v1/schedules", doc, 403)
	call("op-secret", "PUT", "/api/v1/schedules", `{"revision":0,"schedules":[]}`, 400) // no reason
	if got := call("op-secret", "PUT", "/api/v1/schedules", strings.Replace(doc, "a.example.com", "b.example.com", 1), 400); !strings.Contains(got,
		"b.example.com, which isn't in the Upkeep server's list of agents") {
		t.Errorf("an unknown agent: %s", got)
	}
	if got := call("op-secret", "PUT", "/api/v1/schedules", doc, 200); got != `{"revision":1,"warnings":[],"what":["added nightly: patch on a.example.com, every day at 02:00"]}`+"\n" {
		t.Errorf("put: %s", got)
	}
	if got := call("op-secret", "PUT", "/api/v1/schedules", doc, 409); !strings.Contains(got, `"revision":1`) {
		t.Errorf("a change from an old revision: %s", got)
	}
	got := call("view-secret", "GET", "/api/v1/schedules", "", 200)
	if !strings.Contains(got, `"at_once":1,"stop_on_failure":true`) || !strings.Contains(got, `"runs":0`) {
		t.Errorf("schedules: %s", got)
	}
	if got := call("view-secret", "GET", "/api/v1/schedules/changes", "", 200); !strings.Contains(got, `"by":"kabs","reason":"the first"`) {
		t.Errorf("changes: %s", got)
	}

	// Run now, and the run fails: the schedule is blocked.
	if got := call("op-secret", "POST", "/api/v1/schedules/nightly/run", `{"reason":"try it"}`, 201); got != `{"run":1}`+"\n" {
		t.Fatalf("run now: %s", got)
	}
	eventually(t, "the agent was asked for patch", func() bool { return f.lastSeq() == 1 })
	at := time.Unix(1_797_000_000, 0) // before the server's clock, which it would keep a later one to
	tell := func(id runner.RunID, result jobs.Result, unblocks *runner.RunID) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(runs, id.String()), 0o700); err != nil {
			t.Fatal(err)
		}
		o.Event(jobs.Event{Run: id, At: at, Text: "started", Unblocks: unblocks})
		o.Event(jobs.Event{Run: id, At: at, Text: "ended", Result: result, Unblocks: unblocks})
	}
	status := func() string { return call("view-secret", "GET", "/api/v1/schedules", "", 200) }
	tell(runner.RunID{Job: "patch", Number: 1}, jobs.Failed, nil)
	eventually(t, "the schedule is blocked", func() bool { return strings.Contains(status(), `"blocked":{`) })
	if got := call("view-secret", "GET", "/api/v1/schedules/nightly/runs", "", 200); !strings.Contains(got, `"result":"failed"`) ||
		!strings.Contains(got, `"agent":"a.example.com","state":"failed","run":"patch-1"`) {
		t.Errorf("runs: %s", got)
	}
	// upkeep unblock's run succeeds: the schedule stays blocked. The job's own success ends it.
	tell(runner.RunID{Job: "patch", Number: 2}, jobs.Succeeded, &runner.RunID{Job: "patch", Number: 1})
	eventually(t, "the server has patch-2", func() bool {
		info, ok, _ := store.Run(m.name, "patch-2")
		return ok && info.Result != ""
	})
	if !strings.Contains(status(), `"blocked":{`) {
		t.Fatal("an unblock ended the schedule's block")
	}
	tell(runner.RunID{Job: "patch", Number: 3}, jobs.Succeeded, nil)
	eventually(t, "the block is over", func() bool { return !strings.Contains(status(), `"blocked":{`) })

	call("op-secret", "POST", "/api/v1/schedules/nightly/pause", `{"reason":"the network is down"}`, 200)
	call("op-secret", "POST", "/api/v1/schedules/nightly/pause", `{"reason":"again"}`, 409)
	if !strings.Contains(status(), `"paused":{"at":`) {
		t.Error("not paused")
	}
	call("op-secret", "POST", "/api/v1/schedules/nightly/resume", `{"reason":"it is back"}`, 200)
	call("op-secret", "POST", "/api/v1/schedules/nightly/resume-anyway", `{"reason":"x"}`, 409)
	call("op-secret", "POST", "/api/v1/schedules/nightly/runs/9/stop", `{"reason":"x"}`, 409)
	call("op-secret", "POST", "/api/v1/schedules/nope/run", `{"reason":"x"}`, 404)
}
