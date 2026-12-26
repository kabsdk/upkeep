package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/runner"
)

var patch15 = runner.RunID{Job: "patch", Number: 15}

// fakeEngine plays the jobs' engine. Each of its functions runs when somebody asks for that.
type fakeEngine struct {
	start   func(job, by string) (runner.RunID, error)
	running bool
	abort   func(run runner.RunID, by string) error
	resume  func(by, from string) (runner.RunID, error)
	hand    func(by string, there func() bool, what string) (runner.RunID, error)
	forget  func(member, by string) (string, error)
	status  error
	changed string
	there   func() bool // whether whoever asked last is still there
	ignored bool        // whether they let it ignore the reboot limit
}

func (f *fakeEngine) Start(job, by string, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	f.there, f.ignored = there, ignoreLimit
	return f.start(job, by)
}
func (f *fakeEngine) Current() (runner.RunID, bool) { return patch15, f.running }
func (f *fakeEngine) Status() (jobs.Status, error) {
	return jobs.Status{Blocked: []jobs.Block{{Run: patch15}}}, f.status
}
func (f *fakeEngine) Resume(by, from string, ignoreLimit bool, there func() bool) (runner.RunID, error) {
	f.there, f.ignored = there, ignoreLimit
	return f.resume(by, from)
}
func (f *fakeEngine) Take(by string, there func() bool) (runner.RunID, error) {
	return f.hand(by, there, "take")
}
func (f *fakeEngine) Release(by string, there func() bool) (runner.RunID, error) {
	return f.hand(by, there, "release")
}
func (f *fakeEngine) Forget(member, by string) (string, error) { return f.forget(member, by) }
func (f *fakeEngine) Abort(_ context.Context, run runner.RunID, by string) error {
	return f.abort(run, by)
}

// serving starts a server for a test's own user, who plays root.
func serving(t *testing.T, f *fakeEngine) (s *server, socket string, stop func()) {
	t.Helper()
	return servingTo(t, f, os.Getuid())
}

func servingTo(t *testing.T, f *fakeEngine, root int) (s *server, socket string, stop func()) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "run", "agent.sock")
	l, err := listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s = &server{engine: f, hub: new(hub), log: slog.New(slog.NewTextHandler(t.Output(), nil)), root: uint32(root),
		changed: func() string { return f.changed }}
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, l) }()
	stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		done <- nil
	}
	t.Cleanup(stop)
	return s, socket, stop
}

// asked is what came back, one line for each message.
func asked(t *testing.T, socket string, req Request) []string {
	t.Helper()
	var all []string
	if err := Ask(t.Context(), socket, req, func(m Message) {
		all = append(all, strings.TrimSpace(string(m.Kind)+" "+m.Run+": "+m.Text+" "+string(m.Result)))
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

func is(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAsk(t *testing.T) {
	f := &fakeEngine{}
	s, socket, _ := serving(t, f)
	by := ""
	var telling sync.WaitGroup
	tell := func() {
		s.hub.Output(runner.RunID{Job: "patch", Number: 14}, 4, runner.Line{Text: "of the run before"})
		s.hub.Event(jobs.Event{Run: patch15, Text: "started"})
		telling.Go(func() {
			s.hub.Output(patch15, 1, runner.Line{Text: "Installing <kernel>"})
			s.hub.Event(jobs.Event{Run: patch15, Text: "succeeded after 3m", Result: jobs.Succeeded})
			s.hub.Event(jobs.Event{Run: patch15, Text: "nothing comes after that"})
		})
	}
	asked := func(t *testing.T, socket string, req Request) []string {
		defer telling.Wait() // or the next one hears the end of this
		return asked(t, socket, req)
	}
	all := []string{"event patch #15: started", "output patch #15: Installing <kernel>", "ended patch #15: succeeded after 3m succeeded"}

	f.start = func(job, who string) (runner.RunID, error) {
		if by = who; job != "patch" {
			return runner.RunID{}, jobs.Refused{Why: "the config has no job " + job}
		}
		tell()
		return patch15, nil
	}
	is(t, asked(t, socket, Request{Do: DoRun, Job: "patch"}), all...)
	if by == "" || f.ignored {
		t.Errorf("asked for by %q, ignoring the reboot limit: %v", by, f.ignored)
	}
	is(t, asked(t, socket, Request{Do: DoRun, Job: "patch", IgnoreLimit: true}), all...)
	if !f.ignored {
		t.Error("it does not ignore the reboot limit")
	}
	is(t, asked(t, socket, Request{Do: DoRun, Job: "pacth"}), "refused : refused: the config has no job pacth")

	// The engine, which logs what it refuses, is not even asked then.
	var log bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&log, nil))
	is(t, asked(t, socket, Request{Do: DoAbort}), "refused : refused: no job is running")
	if s := strings.ReplaceAll(log.String(), `"`, ""); !strings.Contains(s, "msg=not aborted by="+by+" error=refused: no job is running\n") {
		t.Errorf("the log says %q", log.String())
	}
	f.running = true
	f.abort = func(run runner.RunID, _ string) error {
		if run != patch15 {
			t.Errorf("it aborts %s", run)
		}
		tell()
		return nil
	}
	is(t, asked(t, socket, Request{Do: DoAbort}), all...)
	f.abort = func(runner.RunID, string) error { return jobs.Refused{Why: "nothing is reverted"} }
	is(t, asked(t, socket, Request{Do: DoAbort}), "refused : refused: nothing is reverted")
	// An abort that cannot be written down goes on all the same.
	f.abort = func(runner.RunID, string) error { return errors.New("the disk is full") }
	var got []string
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := Ask(ctx, socket, Request{Do: DoAbort}, func(m Message) {
		if got = append(got, m.Text); len(got) == 1 {
			tell() // the run ends after the abort was answered, as in the engine
		}
	}); err != nil {
		t.Error(err)
	}
	telling.Wait()
	is(t, got, "the disk is full", "started", "Installing <kernel>", "succeeded after 3m")

	from := "nobody has asked"
	f.resume = func(_, step string) (runner.RunID, error) { from = step; tell(); return patch15, nil }
	is(t, asked(t, socket, Request{Do: DoResume}), all...)
	if from != "" || f.ignored {
		t.Errorf("resumed from %q, ignoring the reboot limit: %v", from, f.ignored)
	}
	is(t, asked(t, socket, Request{Do: DoResume, Step: "reboot", IgnoreLimit: true}), all...)
	if from != "reboot" || !f.ignored {
		t.Errorf("resumed from %q, ignoring the reboot limit: %v", from, f.ignored)
	}

	did := ""
	f.hand = func(_ string, _ func() bool, what string) (runner.RunID, error) {
		did += what
		tell()
		return patch15, nil
	}
	is(t, asked(t, socket, Request{Do: DoTake}), all...)
	is(t, asked(t, socket, Request{Do: DoRelease}), all...)
	if did != "takerelease" {
		t.Errorf("it did %s", did)
	}
	is(t, asked(t, socket, Request{Do: DoTake, Job: "patch"}), "refused : run needs a job, and nothing else takes one")

	// forget answers at once with what it did, and then with what the machine knows now.
	f.forget = func(member, by string) (string, error) {
		if member != "app02.example.com" || by == "" {
			t.Errorf("forget %q for %q", member, by)
		}
		return "this machine has forgotten that app02.example.com has the lease", nil
	}
	is(t, asked(t, socket, Request{Do: DoForget, Member: "app02.example.com"}), "notice : this machine has forgotten that app02.example.com has the lease",
		"status :")
	f.forget = func(string, string) (string, error) {
		return "", jobs.Refused{Why: "this machine has noted no lease of app02.example.com"}
	}
	is(t, asked(t, socket, Request{Do: DoForget, Member: "app02.example.com"}), "refused : refused: this machine has noted no lease of app02.example.com")
}

// Whoever starts something hears first that the agent has an older config than the disk, also if it refuses. And where the
// output is of a run that ended badly.
func TestNotices(t *testing.T) {
	f := &fakeEngine{changed: "agent.yaml has changed", running: true}
	s, socket, _ := serving(t, f)
	ends := jobs.Failed
	f.start = func(job, _ string) (runner.RunID, error) {
		if job != "patch" {
			return runner.RunID{}, jobs.Refused{Why: "the config has no such job"}
		}
		s.hub.Event(jobs.Event{Run: patch15, Text: "it ended", Result: ends})
		return patch15, nil
	}
	f.resume = func(by, _ string) (runner.RunID, error) { return f.start("patch", by) }
	f.abort = func(_ runner.RunID, by string) error { _, err := f.start("patch", by); return err }
	const notice = "notice : agent.yaml has changed"
	is(t, asked(t, socket, Request{Do: DoRun, Job: "new"}), notice, "refused : refused: the config has no such job")
	is(t, asked(t, socket, Request{Do: DoResume}), notice, "ended patch #15: it ended failed")
	is(t, asked(t, socket, Request{Do: DoAbort}), "ended patch #15: it ended failed")
	for ends = range map[jobs.Result]bool{jobs.Failed: true, jobs.Blocked: true, jobs.Succeeded: false, jobs.Deferred: false} {
		var last Message
		if err := Ask(t.Context(), socket, Request{Do: DoRun, Job: "patch"}, func(m Message) { last = m }); err != nil {
			t.Fatal(err)
		}
		if bad := ends == jobs.Failed || ends == jobs.Blocked; last.Result != ends || bad != (last.Folder == "/var/lib/upkeep/runs/patch-15") || !bad && last.Folder != "" {
			t.Errorf("%+v", last)
		}
	}
	for _, reboots := range []bool{true, false} {
		s.hub.Event(jobs.Event{Run: patch15, Text: "it goes on", Reboots: reboots})
		if last := s.hub.last[len(s.hub.last)-1]; last.Reboots != reboots {
			t.Errorf("%+v", last)
		}
	}
}

// Somebody who comes later sees what has happened in the run already, and nothing of the run before it.
func TestWatch(t *testing.T) {
	f := &fakeEngine{}
	s, socket, _ := serving(t, f)
	is(t, asked(t, socket, Request{Do: DoWatch}), "refused : refused: no job is running")
	s.hub.Event(jobs.Event{Run: runner.RunID{Job: "patch", Number: 14}, Text: "succeeded", Result: jobs.Succeeded})
	f.running = true
	s.hub.Event(jobs.Event{Run: patch15, Text: "started"})
	s.hub.Output(patch15, 1, runner.Line{Text: "Installing"})
	if len(s.hub.last) != 2 {
		t.Errorf("it keeps the run before this one too: %+v", s.hub.last)
	}
	var got []string
	err := Ask(t.Context(), socket, Request{Do: DoWatch}, func(m Message) {
		if got = append(got, m.Text); m.Kind == Output {
			s.hub.Event(jobs.Event{Run: patch15, Text: "succeeded", Result: jobs.Succeeded})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	is(t, got, "started", "Installing", "succeeded")

	// Only the end of a long one.
	const lines = 100000
	for n := range lines {
		s.hub.Output(patch15, 2, runner.Line{Text: strconv.Itoa(n)})
	}
	s.hub.Event(jobs.Event{Run: patch15, Text: "succeeded", Result: jobs.Succeeded})
	if len(s.hub.last)*200 > maxWaiting {
		t.Errorf("%d messages are kept", len(s.hub.last))
	}
	w := s.hub.watch(true)
	defer w.close()
	q := w.take()
	if last := q[len(q)-2]; last.Text != strconv.Itoa(lines-1) || q[0].lost+len(q)-2 != lines+1 {
		t.Errorf("%d left out, then %d, ending in %+v", q[0].lost, len(q)-2, last)
	}
}

// lateEngine only says whether whoever asks is still there.
type lateEngine struct {
	fakeEngine
	asked chan bool
}

func (l *lateEngine) Start(_, by string, _ bool, there func() bool) (runner.RunID, error) {
	return l.Resume(by, "", false, there)
}
func (l *lateEngine) Resume(_, _ string, _ bool, there func() bool) (runner.RunID, error) {
	l.asked <- there()
	return patch15, jobs.Refused{}
}

// A deployment waits for the answer, so there has to be an end to it. And a job that somebody has given up on must not start
// hours later, when the disk is back.
func TestWithoutAnswer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "agent.sock")
	l, err := listen(socket) // and nobody who takes the connection
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	defer func(was time.Duration) { answerTime = was }(answerTime)
	answerTime = 50 * time.Millisecond
	for _, req := range []Request{{Do: DoStatus}, {Do: DoRun, Job: "patch"}, {Do: DoResume}} {
		if err := Ask(t.Context(), socket, req, nil); !errors.Is(err, ErrNoAnswer) || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s: err = %v", req.Do, err)
		}
	}

	// The agent takes the connections now.
	asked := make(chan bool, 2)
	s := &server{engine: &lateEngine{asked: asked}, hub: new(hub), log: slog.New(slog.DiscardHandler), root: uint32(os.Getuid()), changed: func() string { return "" }}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() { _ = s.serve(ctx, l) }()
	for range 2 {
		if <-asked {
			t.Error("whoever has given up counts as still there")
		}
	}
}

// An agent that hangs may still say that it has an older config than the disk. That is not its answer yet. Once it has begun
// to answer, a job may take hours.
func TestAnswerTime(t *testing.T) {
	defer func(was time.Duration) { answerTime = was }(answerTime)
	answerTime = 100 * time.Millisecond
	f := &fakeEngine{changed: "agent.yaml has changed"}
	s, socket, _ := serving(t, f)
	hung := make(chan bool)
	f.start = func(string, string) (runner.RunID, error) {
		if !f.there() {
			t.Error("whoever waits counts as gone")
		}
		<-hung
		if f.there() {
			t.Error("whoever has given up counts as still there")
		}
		hung <- false
		return patch15, jobs.Refused{}
	}
	if err := Ask(t.Context(), socket, Request{Do: DoRun, Job: "patch"}, func(Message) {}); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	hung <- false
	<-hung
	f.start = func(string, string) (runner.RunID, error) {
		s.hub.Event(jobs.Event{Run: patch15, Text: "started"})
		time.AfterFunc(3*answerTime, func() { s.hub.Event(jobs.Event{Run: patch15, Text: "succeeded", Result: jobs.Succeeded}) })
		return patch15, nil
	}
	is(t, asked(t, socket, Request{Do: DoRun, Job: "patch"}), "notice : agent.yaml has changed", "event patch #15: started", "ended patch #15: succeeded succeeded")
}

func TestStatus(t *testing.T) {
	f := &fakeEngine{changed: "agent.yaml has changed"}
	_, socket, _ := serving(t, f)
	for range 2 {
		var got *Status
		if err := Ask(t.Context(), socket, Request{Do: DoStatus}, func(m Message) { got = m.Status }); err != nil {
			t.Fatal(err)
		}
		if f.status == nil && (got == nil || got.Blocked[0].Run != patch15 || got.Changed != f.changed) || f.status != nil && got != nil {
			t.Errorf("%+v", got)
		}
		f.status = errors.New("too many open files")
	}
}

func TestChanges(t *testing.T) {
	dir := t.TempDir()
	config, program := filepath.Join(dir, "agent.yaml"), filepath.Join(dir, "upkeep-agent")
	write := func(path, text string) {
		t.Helper()
		if err := errors.Join(os.WriteFile(path+".new", []byte(text), 0o600), os.Rename(path+".new", path)); err != nil {
			t.Fatal(err)
		}
	}
	write(config, "one")
	write(program, "one")
	fi, err := os.Stat(program)
	if err != nil {
		t.Fatal(err)
	}
	one := sha256.Sum256([]byte("one"))
	nothing := func() []string { return nil }
	c := changes([]file{{path: config, sum: one}}, fi, program, nothing)
	says := func(got, want string) {
		t.Helper()
		if want != "" {
			want = strings.Replace(want, ":", " changed, and the agent does not use that yet. To use it:", 1) + "sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent"
		}
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
	write(config, "one")
	says(c(), "")
	write(config, "two")
	says(c(), config+": ")
	write(program, "one")
	says(c(), config+" and "+program+": ")
	write(config, "one")
	says(c(), program+": ")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	says(c(), config+" and "+program+": ")
	service := filepath.Join(dir, "upkeep-agent.service")
	says(changes([]file{{path: config, sum: one}, {path: service, sum: one, service: true}}, fi, program, nothing)(), // it is not there
		config+" and "+service+" and "+program+": sudo systemctl daemon-reload && ")

	// A key that was not there when the agent started, and is now.
	write(config, "one")
	if fi, err = os.Stat(program); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "agent.key")
	c = changes([]file{{path: config, sum: one}, asRead(key, nil)}, fi, program, nothing)
	says(c(), "")
	write(key, "one")
	says(c(), key+": ")
	// And what else has changed, such as the user upkeep-connect.
	says(changes([]file{{path: config, sum: one}}, fi, program, func() []string { return []string{"the user or group upkeep-connect"} })(),
		"the user or group upkeep-connect: ")
	if f := asRead(key, nil); f.absent || f.sum != one {
		t.Fatalf("%+v", f)
	}
}

// What cannot be a request is refused, and nothing is done.
func TestBadRequests(t *testing.T) {
	_, socket, _ := serving(t, &fakeEngine{})
	for req, why := range map[string]string{
		"{\"do\": \"run\", \"job\": \"patch\", \"args\": [\"-x\"]}\n": `unknown field "args"`,
		"{\"do\": \"run\"}\n":                                          "run needs a job",
		"{\"do\": \"abort\", \"job\": \"patch\"}\n":                    "nothing else takes one",
		"{\"do\": \"forget\"}\n":                                       "forget needs a member",
		"{\"do\": \"take\", \"member\": \"app02.example.com\"}\n":      "nothing else takes one",
		"{\"do\": \"reboot\"}\n":                                       `cannot "reboot"`,
		"{\"do\": \"abort\", \"ignore_reboot_limit\": true}\n":         "only run and resume can ignore the reboot limit",
		"{\"do\": \"run\", \"job\": \"patch\", \"step\": \"patch\"}\n": "only resume takes a step",
		"{\"do\": \"unblock\"}\n":                                      `cannot "unblock"`,
		"{\"do\": \"abort\"} {\"do\": \"resume\"}\n":                   "more after its end",
		"patch\n": "cannot be read",
		"\n":      "cannot be read",
		"{\"do\": \"" + strings.Repeat("x", maxRequest) + "\"}\n": "no line of at most 4096 bytes",
	} {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte(req)); err != nil {
			t.Fatal(err)
		}
		var m Message
		if err := json.NewDecoder(conn).Decode(&m); err != nil || m.Kind != Refused || !strings.Contains(m.Text, why) {
			t.Errorf("%.50q: %v, %+v; want %q", req, err, m, why)
		}
		conn.Close()
	}
}

// The kernel says who asks: another user is refused, also one who could open the socket.
func TestOtherUser(t *testing.T) {
	_, socket, _ := servingTo(t, &fakeEngine{}, os.Getuid()+1)
	got := asked(t, socket, Request{Do: DoAbort})
	if len(got) != 1 || !strings.HasPrefix(got[0], "refused : only root may ask, and this is user ID ") {
		t.Errorf("%q", got)
	}
	fi, err := os.Stat(socket)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi.Mode(), err)
	}
}

func TestListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.sock")
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(path); err == nil || !strings.Contains(err.Error(), "is not a socket") {
		t.Errorf("err = %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "mine" {
		t.Errorf("%q, %v", b, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second one finds what is left of the first
		l, err := listen(path)
		if err != nil {
			t.Fatal(err)
		}
		l.SetUnlinkOnClose(false)
		l.Close()
	}
}

// Whoever asks stops watching, the agent stops, or it is not there at all.
func TestCutOff(t *testing.T) {
	f := &fakeEngine{}
	s, socket, stop := serving(t, f)
	f.start = func(string, string) (runner.RunID, error) {
		s.hub.Event(jobs.Event{Run: patch15, Text: "started"})
		return patch15, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := Ask(ctx, socket, Request{Do: DoRun, Job: "patch"}, func(Message) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	for start := time.Now(); ; time.Sleep(time.Millisecond) { // nobody is left who watches
		s.hub.mu.Lock()
		n := len(s.hub.watchers)
		s.hub.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%d still watch", n)
		}
	}
	if err := Ask(t.Context(), socket, Request{Do: DoRun, Job: "patch"}, func(Message) { go stop() }); !errors.Is(err, ErrCutOff) {
		t.Errorf("err = %v", err)
	}
	// While it stops, and once it has.
	if err := Ask(t.Context(), socket, Request{Do: DoAbort}, nil); !errors.Is(err, ErrNoAnswer) && !errors.Is(err, ErrCutOff) {
		t.Errorf("err = %v", err)
	}
	stop()
	if err := Ask(t.Context(), socket, Request{Do: DoAbort}, nil); !errors.Is(err, ErrNoAnswer) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
	// It stops after it was asked, and before it has answered: it may have done it.
	l, err := listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if conn, err := l.Accept(); err == nil {
			_, _ = conn.Read(make([]byte, 100))
			conn.Close()
		}
	}()
	if err := Ask(t.Context(), socket, Request{Do: DoAbort}, nil); !errors.Is(err, ErrCutOff) {
		t.Errorf("err = %v", err)
	}
}

// Once a line had to be left out, so are the shorter ones after it, until there is room for all.
func TestLeftOut(t *testing.T) {
	h := new(hub)
	w := h.watch(false)
	for n := range 10000 {
		h.Output(patch15, 1, runner.Line{Text: strings.Repeat("x", n%2*1000)})
	}
	q := w.take()
	if i := slices.IndexFunc(q, func(m Message) bool { return m.lost > 0 }); i != len(q)-1 || q[i].lost != 10000-i {
		t.Errorf("lines are left out after message %d of %d", i, len(q))
	}
	h.Output(patch15, 1, runner.Line{Text: "there is room again"})
	if q := w.take(); len(q) != 1 || q[0].Text != "there is room again" {
		t.Errorf("%+v", q)
	}
}

// Somebody whose terminal stands still does not make the run wait, nor the agent grow. They miss output, but no event.
func TestSlowWatcher(t *testing.T) {
	f := &fakeEngine{}
	s, socket, _ := serving(t, f)
	f.start = func(string, string) (runner.RunID, error) { return patch15, nil }
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("{\"do\": \"run\", \"job\": \"patch\"}\n")); err != nil {
		t.Fatal(err)
	}
	for watched := false; !watched; time.Sleep(time.Millisecond) {
		s.hub.mu.Lock()
		watched = len(s.hub.watchers) == 1
		s.hub.mu.Unlock()
	}
	const lines = 50000
	for n := range lines { // some of them empty, which take memory too
		s.hub.Output(patch15, 1, runner.Line{Text: strings.Repeat("x", n%2*1000)})
	}
	s.hub.mu.Lock()
	if w := s.hub.watchers[0]; w.waiting > maxWaiting || len(w.queue)*200 > maxWaiting {
		t.Errorf("%d messages wait, %d bytes", len(w.queue), w.waiting)
	}
	s.hub.mu.Unlock()
	s.hub.Event(jobs.Event{Run: patch15, Text: "step patch passed"})
	s.hub.Event(jobs.Event{Run: patch15, Text: "succeeded", Result: jobs.Succeeded})
	from := json.NewDecoder(bufio.NewReader(conn))
	got, left := 0, 0
	var last []string
	for len(last) < 2 {
		var m Message
		if err := from.Decode(&m); err != nil {
			t.Fatal(err)
		}
		switch {
		case m.Kind == Output:
			got++
		case strings.HasSuffix(m.Text, " lines of output are left out here: see /var/lib/upkeep/runs/patch-15"):
			n, _ := strconv.Atoi(strings.Fields(m.Text)[0])
			left += n
		default:
			last = append(last, m.Text)
		}
	}
	is(t, last, "step patch passed", "succeeded")
	if got == 0 || left == 0 || got+left != lines {
		t.Errorf("%d lines, and %d left out, of %d", got, left, lines)
	}
}

// The agent watches the service that systemd uses, and the places that systemd looks in before it.
func TestServiceFiles(t *testing.T) {
	root := t.TempDir()
	dirs := []string{filepath.Join(root, "etc"), filepath.Join(root, "local"), filepath.Join(root, "lib")}
	for _, d := range dirs {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in := func(i int) string { return filepath.Join(dirs[i], "upkeep-agent.service") }
	put := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	program := filepath.Join(root, "program")
	put(program, "")
	fi, err := os.Stat(program)
	if err != nil {
		t.Fatal(err)
	}
	says := func(files []file, want ...string) {
		t.Helper()
		got := changes(files, fi, program, func() []string { return nil })()
		if len(want) == 0 && got == "" {
			return
		}
		if len(want) == 0 || !strings.HasPrefix(got, strings.Join(want, " and ")+" changed, ") || !strings.Contains(got, "daemon-reload") {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	put(in(2), "package")
	files := serviceFiles(dirs, in(2), false, false)
	says(files)
	put(in(2), "package, changed")
	says(files, in(2))
	says(serviceFiles(dirs, in(2), true, false), in(2)) // before the agent started, and systemd has not read it
	files = serviceFiles(dirs, in(2), false, false)
	put(in(1), "somebody's")
	says(files, in(1))
	says(serviceFiles(dirs, in(2), false, false), in(1)) // systemd still uses the package's
	files = serviceFiles(dirs, in(1), false, false)
	says(files)
	put(in(2), "package, once more") // which is not the one that is used
	says(files)
	if err := os.Remove(in(1)); err != nil {
		t.Fatal(err)
	}
	says(files, in(1))
	says(serviceFiles(dirs, "", false, true), in(2)) // systemd could not be asked
	if got := serviceFiles(dirs, "", false, false); got != nil {
		t.Errorf("started by hand: %+v", got)
	}
	// /lib is a link to /usr/lib, and systemd may name either.
	if err := os.Symlink(dirs[2], filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	says(serviceFiles(dirs, filepath.Join(root, "link", "upkeep-agent.service"), false, false))
}
