package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
)

// What one agent, which somebody else may control, can do to the others and to the server.

// Connections that show no certificate do not keep an agent out: with every place taken by them, the oldest goes.
func TestSilentConnectionsKeepNoAgentOut(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	w.srv.mu.Lock()
	total := placesFor(w.srv.list.Load())
	w.srv.mu.Unlock()
	for range total { // each says nothing, and has 10 seconds for it
		c, err := net.Dial("tcp", w.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.connect("a.example.com")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("with %d connections that show no certificate, an agent still waits after 5 seconds", total)
	}
	w.expectLog("its place was needed for a newer connection")
	// The agent has shown who it is: as many again push out each other, and not it.
	for range total {
		c, err := net.Dial("tcp", w.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	w.dropped("a.example.com", 0)
	if sess := w.session("a.example.com"); sess == nil || sess.ctx.Err() != nil {
		t.Error("connections that show no certificate pushed out an agent that is connected")
	}
}

// A place is given back once, however often its connection is closed, and closing the listener wakes whoever waits for one.
func TestPlacesGivenBackOnce(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	waits := make(chan struct{}, 1)
	p := newPlaces(inner, 2, func(string) {}, func() { waits <- struct{}{} })
	var got []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	for range 2 {
		c, err := p.Accept()
		if err != nil {
			t.Fatal(err)
		}
		c.(*placed).shown("somebody")
		got = append(got, c)
	}
	got[0].Close()
	got[0].Close()
	if p.all != 1 {
		t.Errorf("%d places taken after one of two was closed twice", p.all)
	}
	c, err := p.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c.(*placed).shown("somebody")
	over := make(chan error)
	go func() {
		_, err := p.Accept()
		over <- err
	}()
	last, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer last.Close()
	<-waits
	p.Close()
	select {
	case err := <-over:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the listener is closed, and Accept still waits for a place")
	}
}

// A place that is given back, or a close, just before Accept begins to wait is not missed.
func TestPlaceGivenBackBeforeTheWait(t *testing.T) {
	for name, meanwhile := range map[string]func(p *places, first net.Conn){
		"given back": func(_ *places, first net.Conn) { first.Close() },
		"closed":     func(p *places, _ net.Conn) { p.Close() },
	} {
		inner, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var p *places
		var first net.Conn
		p = newPlaces(inner, 1, func(string) {}, func() { meanwhile(p, first) })
		for range 2 {
			c, err := net.Dial("tcp", inner.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
		}
		if first, err = p.Accept(); err != nil {
			t.Fatal(err)
		}
		first.(*placed).shown("somebody")
		over := make(chan error, 1)
		go func() {
			_, err := p.Accept()
			over <- err
		}()
		select {
		case err := <-over:
			if errors.Is(err, net.ErrClosed) != (name == "closed") {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: Accept still waits", name)
		}
		p.Close()
	}
}

// manyRuns gives an agent n runs of patch, each started and ended.
func manyRuns(t *testing.T, st Store, agent string, at int64, n int) {
	t.Helper()
	for i := range n {
		msgs := []*upkeepv1.RunMsg{event(at+int64(i), "started", ""), event(at+int64(i), "done", "succeeded")}
		if _, err := st.Add(agent, fmt.Sprintf("patch-%d", i+1), 1, msgs, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// One agent that has many runs hides nobody else's: not in the feed, and not in the list of all runs. With nobody else's to
// hide, it has the whole list.
func TestRunsOfOneHideNobodys(t *testing.T) {
	for i, st := range bothStores(t) {
		pp := newPeople(t, "a.example.com", "b.example.com")
		pp.srv.UseStore(st)
		at := pp.clock().UnixMilli()
		manyRuns(t, st, "a.example.com", at+1, allRunsLimit)
		if all := ask[RunsAnswer](t, pp, "/runs", nil); len(all.Runs) != allRunsLimit || all.LeftOut != nil {
			t.Errorf("store %d: %d runs of the only agent, and %v left out", i, len(all.Runs), all.LeftOut)
		}
		if _, err := st.Add("b.example.com", "patch-1", 1, []*upkeepv1.RunMsg{event(at, "started", ""), event(at, "it failed", "failed")}, ""); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Entries []Entry
			Runs    []RunInfo
		}
		for _, path := range []string{"/api/v1/activity", "/api/v1/runs"} {
			_, body := pp.get("GET", path, "op-token-of-at-least-32-characters")
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.ContainsFunc(got.Entries, func(e Entry) bool { return e.Agent == "b.example.com" && e.Kind == actRun }) {
			t.Errorf("store %d: the feed has %d entries, and not that the run of b failed", i, len(got.Entries))
		}
		if !slices.ContainsFunc(got.Runs, func(r RunInfo) bool { return r.Agent == "b.example.com" }) {
			t.Errorf("store %d: the list of runs has %d, and none of b", i, len(got.Runs))
		}
		if len(got.Runs) != allRunsLimit/2+1 || !slices.IsSortedFunc(got.Runs, latestFirst) {
			t.Errorf("store %d: %d runs, the latest first: %v", i, len(got.Runs), slices.IsSortedFunc(got.Runs, latestFirst))
		}
	}
}

// What the server keeps of one agent has a bound: it keeps the last run for good of as many jobs as a config has, and no more.
func TestJobsOfOneAgent(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pp := newPeople(t, "a.example.com")
	pp.srv.UseStore(st)
	at := pp.clock().Add(-2 * keepRuns).UnixMilli()
	for i := range maxJobs + 50 {
		run, at := fmt.Sprintf("job%dx-1", i), at+int64(i)
		if _, err := st.Born("a.example.com", run, at, at, true, true); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{event(at, "started", ""), event(at, "done", "succeeded")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	manyRuns(t, st, "b.example.com", pp.clock().UnixMilli(), 1) // the newest run, so that the clock is believed
	pp.srv.forget(context.Background())
	runs, err := st.Runs(t.Context(), RunQuery{Agent: "a.example.com", Limit: 10 * maxJobs})
	if err != nil || len(runs) != maxJobs {
		t.Errorf("after two years the server has %d runs of an agent, each of another job, %v; its config can have %d", len(runs), err, maxJobs)
	}
	if len(runs) > 0 && runs[len(runs)-1].Run != "job50x-1" {
		t.Errorf("the oldest that is kept is %s, and not the last of the jobs that ran last", runs[len(runs)-1].Run)
	}
}

// oneAgent is a server that a test hands an agent's messages to, without a connection.
type oneAgent struct {
	*people
	t    *testing.T
	st   Store
	sess *session
}

func newOneAgent(t *testing.T, st Store) *oneAgent {
	pp := newPeople(t, "a.example.com")
	pp.srv.UseStore(st)
	return &oneAgent{pp, t, st, &session{name: "a.example.com", out: make(chan *upkeepv1.ServerMsg, queue)}}
}

// send stores a batch, and says up to which number it was acknowledged, or -1 if it was not.
func (o *oneAgent) send(run string, first uint64, msgs ...*upkeepv1.RunMsg) int {
	o.t.Helper()
	r := &upkeepv1.RunMsgs{Run: run, First: first, Msgs: msgs, BeganMs: 1000}
	if err := o.srv.stored(o.sess, proto.Clone(r).(*upkeepv1.RunMsgs)); err != nil {
		o.t.Fatal(err)
	}
	select {
	case m := <-o.sess.out:
		return int(m.GetAck().GetUpto())
	default:
		return -1
	}
}

// texts are what the server has of a run.
func (o *oneAgent) texts(run string) (all []string) {
	o.t.Helper()
	msgs, err := o.st.Messages("a.example.com", run, 1, 1000)
	if err != nil {
		o.t.Fatal(err)
	}
	for _, m := range msgs {
		all = append(all, fmt.Sprint(m.N, " ", m.Msg.GetEvent().GetText()+m.Msg.GetLine().GetText()))
	}
	return all
}

func (o *oneAgent) used() (bytes int64, runs int) {
	o.srv.mu.Lock()
	defer o.srv.mu.Unlock()
	d := o.srv.dayOf("a.example.com")
	return d.bytes, d.runs
}

func bound(t *testing.T, bytes int64, runs int) {
	b, r := dayBytes, dayRuns
	t.Cleanup(func() { dayBytes, dayRuns = b, r })
	dayBytes, dayRuns = bytes, runs
}

// Past what the server keeps of an agent in a day, it keeps how its runs end, and one note in each run in place of the rest. All
// of it is acknowledged, and nothing is taken for another run's when the agent sends it again. A day later it keeps all again.
func TestOutputOfOneAgentInADay(t *testing.T) {
	bound(t, 2<<20, dayRuns)
	for i, st := range bothStores(t) {
		o := newOneAgent(t, st)
		// A batch that the server has half of costs the other half.
		a, b := event(1000, "started", ""), line(1000, 1, "b")
		o.send("patch-9", 1, a)
		o.send("patch-9", 1, a, b)
		if used, _ := o.used(); used != int64(proto.Size(a)+proto.Size(b)+2*rowBytes) {
			t.Errorf("store %d: two messages of %d and %d bytes took %d of the day", i, proto.Size(a), proto.Size(b), used)
		}
		for used, n := int64(0), uint64(1); dayBytes-used > 28<<10; n++ { // until one line of the longest still fits, and not two
			o.send("patch-8", n, line(1000, 1, strings.Repeat("x", 8<<10)))
			used, _ = o.used()
		}
		big := strings.Repeat("x", maxLineText)
		first := []*upkeepv1.RunMsg{event(1000, "started", ""), line(1000, 1, big), line(1000, 1, "a"+big[1:]), line(1000, 1, "short"), line(1000, 1, "")}
		if n := o.send("patch-1", 1, first...); n != 5 {
			t.Fatalf("store %d: acknowledged %d", i, n)
		}
		used, _ := o.used()
		if n := o.send("patch-1", 1, first...); n != 5 {
			t.Errorf("store %d: sent again: acknowledged %d", i, n)
		}
		if n := o.send("patch-1", 3, first[2:]...); n != 5 {
			t.Errorf("store %d: sent again from the middle: acknowledged %d", i, n)
		}
		if again, _ := o.used(); again != used {
			t.Errorf("store %d: what was sent again took %d bytes of the day", i, again-used)
		}
		over := event(1001, "it has no lease any more", "")
		over.GetEvent().Lease = link.LeaseOver
		if n := o.send("patch-1", 6, line(1000, 1, "more"), over, event(1002, "patch #1 failed", "failed"), event(1003, "again", "failed")); n != 9 {
			t.Errorf("store %d: acknowledged %d", i, n)
		}
		got := o.texts("patch-1")
		if len(got) != 4 || got[0] != "1 started" || !strings.HasPrefix(got[2], "3 what came here is not kept: the Upkeep server keeps 2 MiB") || got[3] != "8 patch #1 failed" {
			t.Errorf("store %d: kept %.90q", i, got)
		}
		if r, _, _ := st.Run("a.example.com", "patch-1"); r.Result != "failed" || r.Ended != 1002 {
			t.Errorf("store %d: %+v", i, r)
		}
		if at, _ := st.LastOut("a.example.com"); at != 1001 {
			t.Errorf("store %d: the lease was last over at %d", i, at)
		}
		if _, aside, _ := st.Run("a.example.com", "patch-1.1"); aside {
			t.Errorf("store %d: the note was taken for another run's message, and the run was put aside", i)
		}
		// Another run has a note too, and its end. Blocked ends it once more, and only once.
		o.send("patch-2", 1, startedBy(1000, "kabs as root"), event(1001, "done", "succeeded"), event(1002, "blocked", "blocked"), event(1003, "blocked", "blocked"))
		if got := o.texts("patch-2"); len(got) != 3 || !strings.HasPrefix(got[0], "1 "+notKept) || got[1] != "2 done" || got[2] != "3 blocked" {
			t.Errorf("store %d: kept %.90q", i, got)
		}
		by := []RunInfo{{Agent: "a.example.com", Run: "patch-2"}}
		if err := st.Detail(by); err != nil || by[0].By != "kabs as root" {
			t.Errorf("store %d: the run is by %q, %v", i, by[0].By, err)
		}
		if n := strings.Count(o.logs.String(), "it has sent more than 2 MiB of output since "); n != 1 {
			t.Errorf("store %d: the log says %d times that the day is full", i, n)
		}
		if all, _ := st.Entries(t.Context(), EntryQuery{Kinds: []string{actConnection}, Agent: "a.example.com", Limit: 10}); len(all) != 1 || !strings.Contains(all[0].Text, "the Upkeep server keeps only how its runs end") {
			t.Errorf("store %d: the feed: %+v", i, all)
		}
		o.wait(aDay)
		o.send("patch-3", 1, event(1000, "started", ""), line(1000, 1, "kept"))
		if got := o.texts("patch-3"); len(got) != 2 {
			t.Errorf("store %d: a day later, kept %q", i, got)
		}
	}
}

// Past the most messages of a run, a result does not make a message one that is kept: only the end is.
func TestResultsPastTheMostMessagesOfARun(t *testing.T) {
	defer func(n uint64) { maxRunMsgs = n }(maxRunMsgs)
	maxRunMsgs = 2
	st := bothStores(t)[0]
	msgs := []*upkeepv1.RunMsg{event(1, "started", ""), line(2, 1, "a"), event(3, "failed", "failed"), event(4, "b", "failed"), event(5, "c", "succeeded")}
	if n, err := st.Add("a.example.com", "patch-1", 1, msgs, ""); err != nil || n != 5 {
		t.Fatalf("Add = %d, %v", n, err)
	}
	if got, err := st.Messages("a.example.com", "patch-1", 1, 10); err != nil || len(got) != 3 {
		t.Errorf("%d messages, %v: %v", len(got), err, got)
	}
}

// An agent begins only so many runs in a day. One more is not stored or acknowledged, so the agent has it still when the server
// takes it.
func TestRunsOfOneAgentInADay(t *testing.T) {
	bound(t, dayBytes, 3)
	for i, st := range bothStores(t) {
		o := newOneAgent(t, st)
		for n := range 3 {
			if got := o.send(fmt.Sprintf("patch-%d", n+1), 1, event(1000, "started", "")); got != 1 {
				t.Fatalf("store %d: run %d: acknowledged %d", i, n+1, got)
			}
		}
		if got := o.send("patch-4", 1, event(1000, "started", "")); got != -1 {
			t.Errorf("store %d: one more run: acknowledged %d", i, got)
		}
		if sq, ok := st.(*SQLStore); ok {
			var rows int
			if err := sq.db.QueryRow(`SELECT (SELECT count(*) FROM born) + (SELECT count(*) FROM runs)`).Scan(&rows); err != nil || rows != 6 {
				t.Errorf("%d rows of 3 runs, %v", rows, err)
			}
		}
		if got := o.send("patch-1", 2, event(1001, "done", "succeeded")); got != 2 {
			t.Errorf("store %d: the end of a run that had begun: acknowledged %d", i, got)
		}
		if l := o.logs.String(); !strings.Contains(l, "the agent began 3 runs since ") {
			t.Errorf("store %d: the log does not say why:\n%s", i, l)
		}
		o.wait(aDay)
		if got := o.send("patch-4", 1, event(1000, "started", "")); got != 1 {
			t.Errorf("store %d: a day later: acknowledged %d", i, got)
		}
	}
}

// What could not be stored takes nothing of the day, or an agent that sends it again and again while the disk is full had none left.
func TestFullDiskTakesNothingOfTheDay(t *testing.T) {
	o := newOneAgent(t, &noAdd{NewMemoryStore()})
	if got := o.send("patch-1", 1, event(1000, "started", "")); got != -1 {
		t.Fatalf("acknowledged %d", got)
	}
	if bytes, runs := o.used(); bytes != 0 || runs != 0 {
		t.Errorf("%d bytes and %d runs of the day", bytes, runs)
	}
}

type noAdd struct{ Store }

func (*noAdd) Add(string, string, uint64, []*upkeepv1.RunMsg, string) (uint64, error) {
	return 0, errors.New("database or disk is full")
}

// An agent with its config as it comes never meets the bound: not with a run each hour that writes all that runs.max_output lets
// it, in lines of 60 characters, nor with a job that runs each minute.
func TestHonestAgentNeverMeetsTheBound(t *testing.T) {
	cfg, err := agentconfig.Parse([]byte("version: 1\nagent_name: a.example.com\njobs: {}\n"))
	if cfg == nil {
		t.Fatal(err)
	}
	most := int(cfg.Runs.MaxOutput.Bytes)
	if most < 1<<20 {
		t.Fatalf("runs.max_output is %d as it comes", most)
	}
	o := newOneAgent(t, NewMemoryStore())
	text := strings.Repeat("x", 60)
	n := uint64(1)
	for left := most; left > 0; {
		var batch []*upkeepv1.RunMsg
		for ; left > 0 && len(batch) < 256; left -= len(text) + 1 {
			batch = append(batch, line(1000, 1, text))
		}
		o.send("patch-1", n, batch...)
		n += uint64(len(batch))
	}
	bytes, _ := o.used()
	if bytes < int64(most) || 24*bytes > dayBytes*3/4 {
		t.Errorf("a run with %d bytes of output takes %d of the day's %d: 24 of them do not leave a quarter", most, bytes, dayBytes)
	}
	if 24*60*4 > dayRuns {
		t.Errorf("the server takes %d runs a day, fewer than of four jobs that each run every minute", dayRuns)
	}
}

// A line of output that says no command is not an event: else it is one that tidy has not seen, of any length.
func TestLineWithoutACommand(t *testing.T) {
	for _, command := range []int32{0, -1} {
		o := newOneAgent(t, bothStores(t)[0])
		m := line(1, command, "a\x1b[2Jb"+strings.Repeat("x", 2*maxEventText))
		if err := o.srv.stored(o.sess, &upkeepv1.RunMsgs{Run: "patch-1", First: 1, Msgs: []*upkeepv1.RunMsg{m}}); err == nil {
			t.Errorf("command %d: the server took it, and has %.40q", command, o.texts("patch-1"))
		}
	}
}

// A lease message with fields that the server does not know is not passed on with them: they count for no limit.
func TestLeaseMessageWithMore(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	a, b := &session{name: "a.example.com", ctx: t.Context()}, &session{name: "b.example.com", out: make(chan *upkeepv1.ServerMsg, queue)}
	w.srv.mu.Lock()
	w.srv.sessions["b.example.com"] = b
	w.srv.mu.Unlock()
	m := leaseTo("b.example.com", "x").GetLease()
	want := proto.Clone(m)
	m.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), make([]byte, 200<<10)))
	w.srv.relay(a, m)
	select {
	case got := <-b.out:
		if n, most := proto.Size(got), sealed.MaxBody+sealed.KeySize+sealed.SigSize+1024; n > most {
			t.Errorf("the server passed on a lease message of %d bytes; the longest that an agent takes has fewer than %d", n, most)
		}
		if !proto.Equal(got.GetLease(), want) {
			t.Errorf("passed on %v, not %v", got.GetLease(), want)
		}
	default:
		t.Error("the server did not pass it on")
	}
}

// fullDisk is a store that cannot write down what holds an agent back, nor the feed, while it is full.
type fullDisk struct {
	Store
	full bool
}

func (f *fullDisk) SaveHeld(agent string, h Held, pairs ...Pair) error {
	if f.full {
		return errors.New("database or disk is full")
	}
	return f.Store.SaveHeld(agent, h, pairs...)
}

// A quarantine cuts an agent off also when it cannot be written down: whoever asks for one has a reason to hurry. It is written
// down as soon as it can be, and is in the feed then. Nothing else counts that is not written down.
func TestQuarantineOnAFullDisk(t *testing.T) {
	w := newWorld(t, "a.example.com")
	disk := &fullDisk{Store: NewMemoryStore(), full: true}
	w.store = disk
	w.start()
	w.connect("a.example.com")
	sess := w.session("a.example.com")
	quarantine := func(h *Held) error {
		h.Quarantined = &Action{At: 7, By: "kabs", Reason: "somebody broke into it"}
		return nil
	}
	pause := func(h *Held) error { h.Paused = &Pause{Action: Action{At: 1, By: "kabs", Reason: "x"}}; return nil }
	if err := w.srv.hold("a.example.com", pause); err == nil || w.srv.heldOf("a.example.com").Paused != nil {
		t.Errorf("a pause that cannot be written down: %v", err)
	}
	if err := w.srv.hold("a.example.com", quarantine); !errors.Is(err, errUnsaved) || !strings.Contains(err.Error(), "A restart before that forgets it. So until then take its line out of the list of machines too, and after a restart quarantine it again") {
		t.Errorf("whoever asked is told: %v", err)
	}
	if w.srv.admits(sess.conn) == nil {
		t.Error("the server still takes the agent")
	}
	if sess.ctx.Err() == nil {
		t.Error("the agent still has its stream")
	}
	if err := w.srv.hold("a.example.com", func(h *Held) error { h.Quarantined = nil; return nil }); err == nil || w.srv.admits(sess.conn) == nil {
		t.Errorf("the end of a quarantine that cannot be written down: %v", err)
	}
	w.srv.saveHeld()
	if err := w.srv.hold("a.example.com", pause); err == nil {
		t.Error("a pause was written down, on a full disk")
	}
	// watch may do it between any two of these lines, so they ask only for what is so after either.
	w.srv.holding.Lock()
	disk.full = false
	w.srv.holding.Unlock()
	w.srv.saveHeld()
	w.srv.saveHeld()
	if held, _ := disk.Held(); held["a.example.com"].Quarantined == nil || held["a.example.com"].Paused != nil {
		t.Errorf("once the disk has room, the server has written down %+v", held)
	}
	if pairs, _ := disk.Pairs(); len(pairs["a.example.com"]) != 1 || pairs["a.example.com"][0].Out != 7 {
		t.Errorf("without its keys, which a restart would let in again: %+v", pairs)
	}
	w.expectLog("quarantine is written down now")
	if all, _ := disk.Entries(t.Context(), EntryQuery{Kinds: []string{actPerson}, Limit: 10}); len(all) != 1 || all[0].At != 7 || all[0].By != "kabs" || all[0].Reason != "somebody broke into it" {
		t.Errorf("the feed: %+v", all)
	}
}

// Whoever asks for a quarantine on a full disk is told that it counts, and that a restart would forget it. The log has who and why.
func TestQuarantineOnAFullDiskAnswers(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.UseStore(&fullDisk{Store: NewMemoryStore(), full: true})
	pp.begins()
	pp.srv.cfg.People.Tokens = append(pp.srv.cfg.People.Tokens, Token{Name: "root", Role: "admin", SHA256: hexSum("admin-token-of-at-least-32-characters"), Expires: "2999-01-01"})
	for _, x := range []struct {
		code int
		says string
	}{{http.StatusInsufficientStorage, `"error":"a.example.com is quarantined now, and the Upkeep server refuses it, but that cannot be written down: database or disk is full.`},
		{http.StatusConflict, "root quarantined it already"}} {
		req, _ := http.NewRequest("POST", pp.base+"/api/v1/agents/a.example.com/quarantine", strings.NewReader(`{"reason":"the-reason-given"}`))
		req.Header.Set("Authorization", "Bearer admin-token-of-at-least-32-characters")
		resp, err := pp.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body := make([]byte, 4096)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode != x.code || !strings.Contains(string(body[:n]), x.says) {
			t.Errorf("%d %s, not %d %s", resp.StatusCode, body[:n], x.code, x.says)
		}
	}
	if l := pp.logs.String(); !strings.Contains(l, "a.example.com: root quarantined the agent, which is not written down yet") || !strings.Contains(l, "the-reason-given") {
		t.Errorf("the log:\n%s", l)
	}
}

// The note of a run of which the server did not keep everything is known in the words of each version: a fact that the run does not have
// is not older for that, and the note is not another run's message.
func TestNotKeptOfEachVersion(t *testing.T) {
	for _, note := range []string{notKept, "what came here isn't kept: "} { // 0.1.0 had the second
		if !noteOfNotKept(0, "", note+"the Upkeep server keeps 100 MiB") || noteOfNotKept(1, "", note) || noteOfNotKept(0, "patch", note) {
			t.Errorf("%q is not known, or not only as the server's own", note)
		}
		for i, st := range bothStores(t) {
			for run, msgs := range map[string][]*upkeepv1.RunMsg{
				"patch-1": {reported(1000, "check", "pending=3"), event(1001, "done", "succeeded")},
				"patch-2": {event(2000, note+"x", ""), event(2001, "done", "succeeded")},
			} {
				if _, err := st.Add("a.example.com", run, 1, msgs, ""); err != nil {
					t.Fatal(err)
				}
			}
			old := func(when string) {
				t.Helper()
				if f, err := st.LatestFacts("a.example.com"); err != nil || len(f["a.example.com"]) != 1 || f["a.example.com"][0].Old {
					t.Errorf("store %d, %q, %s: %+v, %v", i, note, when, f, err)
				}
			}
			old("as it comes")
			if s, ok := st.(*SQLStore); ok {
				if _, err := s.db.Exec(`DROP TABLE job_passed`); err != nil {
					t.Fatal(err)
				}
				if err := passedPerJob(s.db); err != nil {
					t.Fatal(err)
				}
				old("from a database of an older server")
			}
		}
	}
}
