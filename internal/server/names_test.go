package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// calledAs signs somebody in with this ID and this name at the provider, and says what the record calls them.
func (pp *people) calledAs(sub, called string) string {
	pp.t.Helper()
	resp, _ := pp.signIn(map[string]any{"sub": sub, "preferred_username": called, "groups": []string{"ops"}}, nil, nil)
	_, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie))
	var me struct{ Name string }
	if err := json.Unmarshal([]byte(body), &me); err != nil || me.Name == "" {
		pp.t.Fatalf("no name: %v, %s", err, body)
	}
	return me.Name
}

// A name in the record is one person's, and never what the record calls root, a schedule or the server itself.
func TestNamesMeanOne(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.UseStore(openStore(t))
	for _, called := range []string{"schedule nightly", "Schedule nightly", "root", "Root", "kabs as root", "upkeep-server restore", "the Upkeep server, for kabs",
		"the agent, which says: root", "ci", "CI", "ann (signed in)"} {
		if got := pp.calledAs("u-1", called); got != called+" (signed in)" {
			t.Errorf("somebody whose name at the provider is %q is %q in the record", called, got)
		}
	}
	for _, x := range [][3]string{
		{"11111111-aaaa", "ann", "ann"},
		{"11111111-aaaa", "ann", "ann"}, // again
		{"22222222-bbbb", "ann", "ann (22222222)"},
		{"22222222-cccc", "Ann", "Ann (22222222-cccc)"}, // whose ID begins as the other's does
		{"22222222-bbbb", "ann", "ann (22222222)"},
		{"11111111-aaaa", "ann", "ann"},
		{"33333333-dddd", "ann (22222222)", "ann (22222222) (signed in)"},
	} {
		if got := pp.calledAs(x[0], x[1]); got != x[2] {
			t.Errorf("%s, with the name %q at the provider, is %q and not %q", x[0], x[1], got, x[2])
		}
	}
	long := strings.Repeat("9", 255)
	pp.calledAs("44444444", strings.Repeat("n", 60))
	if got := pp.calledAs(long, strings.Repeat("n", 60)); len(got) > 256 || got == strings.Repeat("n", 60) {
		t.Errorf("%q has %d bytes", got, len(got))
	}
}

// Somebody without a role takes nobody's name.
func TestNameWithoutARole(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.signIn(map[string]any{"sub": "u-9", "preferred_username": "ann", "groups": []string{"others"}}, nil, nil)
	if got := pp.calledAs("u-1", "ann"); got != "ann" {
		t.Errorf("ann is %q, as somebody without a role was called so first", got)
	}
}

// When the names can't be read, somebody signs in all the same, with a name that is theirs alone.
func TestNameWithoutTheStore(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	st := openStore(t)
	st.Close()
	pp.srv.in.names = st
	if got := pp.calledAs("u-1", "ann"); got != "ann (u-1)" {
		t.Errorf("ann is %q", got)
	}
}

func openStore(t *testing.T) *SQLStore {
	t.Helper()
	st, err := OpenStore(filepath.Join(t.TempDir(), "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func startedBy(at int64, by string) *upkeepv1.RunMsg {
	return &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "started", By: by}}}
}

// Who asked for a run through the server is what the server knows. An agent that says so of a run that nobody asked for is shown as that.
func TestAgentDoesNotNameWhoAsked(t *testing.T) {
	for name, st := range map[string]Store{"memory": NewMemoryStore(), "sqlite": openStore(t)} {
		pp := newPeople(t, "a.example.com")
		pp.srv.UseStore(st)
		at := pp.clock().UnixMilli()
		says := map[string]string{"patch-1": "the Upkeep server, for kabs", "patch-2": "the Upkeep server, for kabs", "patch-3": "root", "patch-4": "kabs as root",
			"patch-5": "kabs", "patch-6": "the Upkeep server, for kabs as root", "patch-7": "root", "patch-8": "the Upkeep server, for ann", "patch-9": ""}
		for run, by := range says {
			if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{startedBy(at, by), event(at, "done", "failed")}); err != nil {
				t.Fatal(err)
			}
		}
		for _, x := range [][2]string{{"patch-2", "kabs"}, {"patch-7", "kabs"}, {"patch-8", "kabs"}, {"patch-8", "ann"}} {
			if err := st.Asked("a.example.com", x[0], x[1]); err != nil {
				t.Fatal(err)
			}
		}
		var feed struct{ Entries []Entry }
		_, body := pp.get("GET", "/api/v1/activity", "op-token-of-at-least-32-characters")
		if err := json.Unmarshal([]byte(body), &feed); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, e := range feed.Entries {
			if e.Run != "" {
				got[e.Run] = e.By
			}
		}
		for run, by := range got { // the run's own page has it from its first message
			_, body := pp.get("GET", "/api/v1/agents/a.example.com/runs/"+run+"/messages", "op-token-of-at-least-32-characters")
			var first Msg
			if err := json.NewDecoder(strings.NewReader(body)).Decode(&first); err != nil || first.N != 1 || first.By != by {
				t.Errorf("%s: the first message of %s is by %q, and Activity says %q; %v", name, run, first.By, by, err)
			}
		}
		for run, want := range map[string]string{"patch-1": "the agent, which says: the Upkeep server, for kabs", "patch-2": "the Upkeep server, for kabs",
			"patch-3": "root", "patch-4": "kabs as root", "patch-5": "the agent, which says: kabs", "patch-6": "the agent, which says: the Upkeep server, for kabs as root",
			"patch-7": "the Upkeep server, for kabs", "patch-8": "the Upkeep server, for ann", "patch-9": ""} {
			if got[run] != want {
				t.Errorf("%s: %s, of which the agent says %q, is by %q and not %q", name, run, says[run], got[run], want)
			}
		}
	}
}

// The runs that the server had before it noted whom it asked for keep what their agents said.
func TestAskedBeforeItWasNoted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upkeep.db")
	by := func(run string) string {
		st, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{startedBy(1, "the Upkeep server, for schedule night"), event(2, "done", "succeeded")}); err != nil {
			t.Fatal(err)
		}
		runs := []RunInfo{{Agent: "a.example.com", Run: run}}
		if err := st.Detail(runs); err != nil {
			t.Fatal(err)
		}
		return runs[0].By
	}
	by("patch-1")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE asked`); err != nil { // as an older server's database is
		t.Fatal(err)
	}
	db.Close()
	if got := by("patch-1"); got != "the Upkeep server, for schedule night" {
		t.Errorf("an older run is by %q", got)
	}
	if got := by("patch-2"); got != "the agent, which says: the Upkeep server, for schedule night" {
		t.Errorf("a new run that nobody asked for is by %q", got)
	}
}

// Whom the server asked for is noted with the run that came of it: by the answer; by the run's first message, which may come before the
// answer or without one; and for both people, if the first one's answer was lost and the agent has done what the first one asked for.
func TestWhoAskedIsNoted(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	const agent = "a.example.com"
	st := openStore(t)
	pp.srv.UseStore(st)
	at := pp.clock().UnixMilli()
	var sess *session
	connect := func() {
		sess = &session{name: agent, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 8)}
		sess.asking.answers = make(chan *upkeepv1.Answer, 1)
		pp.srv.mu.Lock()
		pp.srv.sessions[agent] = sess
		pp.srv.mu.Unlock()
	}
	connect()
	first := func(run, by string) {
		t.Helper()
		if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: 1, Msgs: []*upkeepv1.RunMsg{startedBy(at, by)}}); err != nil {
			t.Fatal(err)
		}
	}
	// ask asks for a run of patch, and answer is what the agent does with the request.
	ask := func(ctx context.Context, by string, answer func(seq uint64)) error {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for m := range sess.out { // some acknowledge messages
				if q := m.GetRequest(); q != nil {
					answer(q.GetSeq())
					return
				}
			}
		}()
		_, err := pp.srv.Ask(ctx, agent, "patch", by, "a test")
		<-done
		return err
	}
	starts := func(run string) func(uint64) {
		return func(seq uint64) {
			sess.asking.answers <- &upkeepv1.Answer{Seq: seq, LastSeq: seq, Job: "patch", Run: run}
		}
	}
	is := func(run, want string) {
		t.Helper()
		runs := []RunInfo{{Agent: agent, Run: run}}
		if err := st.Detail(runs); err != nil {
			t.Fatal(err)
		}
		if runs[0].By != want {
			t.Errorf("%s is by %q, not %q", run, runs[0].By, want)
		}
	}

	if err := ask(t.Context(), "kabs", starts("patch-1")); err != nil {
		t.Fatal(err)
	}
	first("patch-1", "the Upkeep server, for kabs")
	is("patch-1", "the Upkeep server, for kabs")
	first("patch-2", "the Upkeep server, for kabs") // the same words again, and nobody asked
	is("patch-2", "the agent, which says: the Upkeep server, for kabs")

	if err := ask(t.Context(), "kabs", func(seq uint64) { // the run's message comes first
		first("patch-3", "the Upkeep server, for kabs")
		is("patch-3", "the Upkeep server, for kabs")
		starts("patch-3")(seq)
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	if err := ask(ctx, "kabs", func(uint64) { cancel() }); err == nil { // no answer
		t.Fatal("an answer")
	}
	if err := ask(t.Context(), "ann", starts("patch-4")); err != nil { // the agent answers as it did the first time
		t.Fatal(err)
	}
	first("patch-4", "the Upkeep server, for kabs")
	is("patch-4", "the Upkeep server, for kabs")

	ctx, cancel = context.WithCancel(t.Context())
	if err := ask(ctx, "kabs", func(uint64) { cancel() }); err == nil {
		t.Fatal("an answer")
	}
	first("patch-5", "the Upkeep server, for ann") // who didn't ask
	first("patch-6", "the Upkeep server, for kabs")
	first("patch-7", "the Upkeep server, for kabs")
	is("patch-5", "the agent, which says: the Upkeep server, for ann")
	is("patch-6", "the Upkeep server, for kabs")
	is("patch-7", "the agent, which says: the Upkeep server, for kabs")

	connect()
	if err := ask(t.Context(), "kabs", func(seq uint64) {
		sess.asking.answers <- &upkeepv1.Answer{Seq: seq, LastSeq: seq, Job: "patch", Refused: "it is blocked"}
	}); err == nil {
		t.Fatal("no refusal")
	}
	first("patch-8", "the Upkeep server, for kabs")
	is("patch-8", "the agent, which says: the Upkeep server, for kabs")

	// A machine that was rebuilt begins another patch-1. The older one keeps its own.
	if err := pp.srv.born(agent, "patch-1", at+1000, true); err != nil {
		t.Fatal(err)
	}
	at += 1000
	first("patch-1", "the Upkeep server, for kabs")
	is("patch-1.1", "the Upkeep server, for kabs")
	is("patch-1", "the agent, which says: the Upkeep server, for kabs")
}
