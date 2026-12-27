package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
	for _, called := range []string{"schedule nightly", "Schedule nightly", "root", "Root", "kabs as root", "root on the server's machine", "Kabs as root on the server's machine", "root on the server", "ann as root on the server", "ann as root on the server’s machine", "upkeep-server restore", "the Upkeep server, for kabs",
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
	for i, want := range []string{"bo", "bo (2)", "bo (3)", "bo (2)", "bo (3)"} { // at a provider whose IDs are numbers
		if got := pp.calledAs([]string{"1", "2", "3", "2", "3"}[i], "bo"); got != want {
			t.Errorf("the ID is short: %q and not %q", got, want)
		}
	}
	for i, x := range [][2]string{{"eva berg", "eva berg"}, {"eva  berg ", "eva berg (55555551)"}, {"\uff45va berg", "\uff45va berg (55555552)"}, {"ＣＩ", "ＣＩ (signed in) (55555553)"}, {"ｒoot", "ｒoot (signed in) (55555554)"}} {
		if got := pp.calledAs(fmt.Sprintf("5555555%d", i), x[0]); got != x[1] { // each looks like the first one, a token or root
			t.Errorf("%q at the provider is %q and not %q", x[0], got, x[1])
		}
	}
	long := strings.Repeat("9", 255)
	pp.calledAs("44444444", strings.Repeat("n", 60))
	if got := pp.calledAs(long, strings.Repeat("n", 60)); len(got) > 256 || got == strings.Repeat("n", 60) {
		t.Errorf("%q has %d bytes", got, len(got))
	}
}

// A name does not pass for root or for another person because of what a reader cannot see in it. One with a character that nobody sees is not
// taken, and the email address or the ID stands there. One with letters of two scripts has the person's ID. A letter that looks like a Latin one counts as that one.
func TestNamesThatLookLikeOthers(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.UseStore(openStore(t))
	for i, name := range []string{"ann", "coco", "paul", "max", "root beer", "kabs", "bob", "john"} {
		pp.calledAs(fmt.Sprintf("1000000%d", i), name)
	}
	called := func(called, email string, want string) {
		t.Helper()
		claims := map[string]any{"sub": "22222222-bbbb", "preferred_username": called, "groups": []string{"ops"}}
		if email != "" {
			claims["email"] = email
		}
		resp, _ := pp.signIn(claims, map[string]any{"sub": "22222222-bbbb"}, nil)
		_, body := pp.get("GET", "/api/v1/me", "", cookie(resp, sessionCookie))
		var me struct{ Name string }
		if err := json.Unmarshal([]byte(body), &me); err != nil || me.Name != want {
			t.Errorf("%+q at the provider is %+q in the record and not %+q; %v", called, me.Name, want, err)
		}
	}
	for _, unseen := range []string{"\ufe0f", "\u034f", "\u3164", "\uffa0", "\u115f", "\u17b4", "\U000e0100", "\u2800", "\u200b", "\u202e"} {
		for _, name := range []string{"root" + unseen, "ro" + unseen + "ot", unseen + "ann"} {
			called(name, "eve@example.com", "eve@example.com")
		}
		called("root"+unseen, "", "22222222-bbbb")
		called("root"+unseen, "root"+unseen+"@example.com", "22222222-bbbb")
	}
	for name, want := range map[string]string{
		// Letters of two scripts, or of one that nearly nobody writes a name in.
		"r\u043e\u043et":           " (signed in) (22222222)", // Cyrillic o
		"ro\u03bft":                " (signed in) (22222222)", // Greek omicron
		"kabs as r\u043eot":        " (signed in) (22222222)",
		"\u0430nn":                 " (22222222)",
		"b\u043e":                  " (22222222)", // also of nobody's name
		"\u0251nn":                 " (22222222)", // the Latin alpha of phonetic script
		"\u0280\u1d0f\u1d0f\u1d1b": " (22222222)", // small capitals
		"\ua4e3\ua4f3\ua4f3\ua4d4": " (22222222)", // Lisu, whose letters are Latin capitals
		"r\u0665\u0665t":           " (22222222)", // Arabic digits
		"tanaka\u592a\u90ce":       " (22222222)",
		"ann \u2713":               " (22222222)", // a symbol
		// Of one script only, but like a name that is there.
		"\u0433\u043e\u043e\u0442": " (signed in)",
		"\u0441\u043e\u0441\u043e": " (22222222)",
		"\u041c\u0410\u0425":       " (22222222)",
		"pauI":                     " (22222222)",
		"pau1":                     " (22222222)",
		"r00t":                     " (signed in)",
		// The record's own words, whatever stands between them.
		"root.": " (signed in)", "root, on the server's machine": " (signed in)", "root-1": " (signed in)", "ann as root.": " (signed in)",
		"ann as root, on the server's machine": " (signed in)", "ann (as root)": " (signed in)", "ann as-root": " (signed in)", "schedule: nightly": " (signed in)",
		"root\u02cc on the server's machine": " (signed in)", "ann as root\u02cc": " (signed in)", "root\u02bc": " (signed in)", "\u02bbroot": " (signed in)", "ann as\u02ccroot": " (signed in)", "root\u02bcs machine": " (signed in)",
		"schedule\u02d0 nightly": " (signed in)", "the Upkeep server\u02cc for kabs": " (signed in)", "root\u0332": " (signed in)", "root\u20dd": " (signed in)", "r\u1ecd\u1ecdt": " (signed in)", "\u0433\u04e7\u04e7\u0442": " (signed in)",
		// A sign can stand between them, and also be read as the letter or the number that it looks like.
		"root| on the server's machine": " (signed in)", "ann as root|": " (signed in)", "schedule| nightly": " (signed in)", "schedule|nightly": " (signed in)", "|root|": " (signed in)", "the Upkeep server| for ann": " (signed in)",
		"root\u01c3": " (signed in)", "root\u01c0 on the server's machine": " (signed in)", "root\u00ba": " (signed in)", "root\u00aa on the server's machine": " (signed in)", "root\u00b9 on the server's machine": " (signed in)",
		"ann as root\u00b9": " (signed in)", "root\u2488": " (signed in)", "root\u2122 on the server's machine": " (signed in) (22222222)", "root\u2120": " (signed in) (22222222)", "root\u3006 on the server's machine": " (signed in)", "root\ufe79 on the server's machine": " (signed in)",
		"schedu|e nightly": " (signed in)", "schedu|e| nightly": " (signed in)", "r\u24eaot": " (signed in)", "r\u24eaot| on the server's machine": " (signed in)", "\u02b3\u1d52\u1d52\u1d57": " (signed in)", "\u24e1\u24de\u24de\u24e3": " (signed in) (22222222)",
		"ann\u2122": " (22222222)",
		// Latin letters that look like others.
		"\u0138abs": " (22222222)", "\u0185ob": " (22222222)", "\u0184ob": " (22222222)", "\u0237ohn": " (22222222)", "\u01bfaul": " (22222222)", "\u01f7aul": " (22222222)",
		"upkeep-server: restore": " (signed in)", "the Upkeep-server, for kabs": " (signed in)", "ann (signed in).": " (signed in)", "ann (22222222) ": " (signed in)",
		// Ordinary names of one script stay as they are.
		"\u0410\u043d\u043d\u0430 \u041f\u0435\u0442\u0440\u043e\u0432\u0430": "", // Cyrillic
		"\u041e\u043b\u0435\u043a\u0441\u0456\u0439":                          "",
		"\u039c\u03b1\u03c1\u03af\u03b1":                                      "", // Greek
		"\u0645\u062d\u0645\u062f":                                            "", // Arabic
		"\u05d3\u05d5\u05d3":                                                  "", // Hebrew
		"\u738b\u5c0f\u660e":                                                  "", // Chinese
		"\u592a\u90ce\u30b9\u30df\u30b9\u30fc\u306e":                          "", // Japanese
		"\uae40\ubbfc\uc900":                                                  "", // Korean
		"\u092e\u093e\u092f\u093e":                                            "", // Devanagari
		"\u0531\u0580\u0561\u0574":                                            "", // Armenian
		"\u018fliyev":                                                         "", // Azerbaijani
		"J\u00f8rgen \u00c5s":                                                 "", "Nguy\u1ec5n": "", "\u0131\u015f\u0131k": "", "O'Neil": "", "ann.berg-2@example.com": "", "rootkit": "", "Hawai\u02bbi": "", "\u02bbIolani": "", "\u0416\u0438\u0436\u0435\u043a\u02bc": "", "Zo\u00eb \u017di\u017eek": "", "grassroots": "", "annas rootes": "", "Ian": "",
		"Llu\u00eds Col\u00b7lell": "", "Ann \u2167": "", "bob\u00b2": "", "M\u00aa Jos\u00e9": "", "J. R. Root": "", "Elihu Root": "", "ann|ops": "", "O\u00b4Neil": "", "\u3006\u6728": "",
	} {
		called(name, "", strings.TrimSpace(name)+want)
	}
	// Whoever comes first has the name, also if it is the one that looks like the other.
	if got := pp.calledAs("30000000", "\u0440\u043e\u0440\u0430"); got != "\u0440\u043e\u0440\u0430" {
		t.Errorf("%+q", got)
	}
	if got := pp.calledAs("30000001", "popa"); got != "popa (30000001)" {
		t.Errorf("%q", got)
	}
}

// Nor is an ID at the provider taken that has a character which nobody sees: the record shows IDs too.
func TestUnseenInAnID(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	resp, body := pp.signIn(map[string]any{"sub": "u-1\ufe0f", "preferred_username": "ann", "groups": []string{"ops"}}, nil, nil)
	if cookie(resp, sessionCookie) != nil || !strings.Contains(body, "the ID token's subject is not printable text") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

// The groups that somebody is in, as they are told and as the log has them, are not those that server.yaml names if they only look so.
func TestGroupsThatLookLikeOthers(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	_, body := pp.signIn(map[string]any{"preferred_username": "ann", "groups": []string{"ops\ufe0f", "\u043eps", "\u0430\u0434\u043c\u0438\u043d\u044b"}}, nil, nil)
	if want := `you are in the groups ops?, "\u043eps", ` + "\u0430\u0434\u043c\u0438\u043d\u044b. None"; !strings.Contains(body, want) {
		t.Errorf("%+q", body)
	}
}

// A database of before has each name in one form only. Whoever has it there keeps it, whoever signs in first, also if two of them look alike.
func TestNamesOfBefore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upkeep.db")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO people (name, sub) VALUES ('ivan1', '1'), ('ian', '2'), ('` + "\u0430\u043d\u043d\u0430" + `', '3'), ('ann1', '4'), ('annl', '5')`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, x := range []struct {
		name, sub string
		take, ok  bool
	}{
		{"ivanl", "8", true, false}, {"ivanI", "8", true, false}, {"Ivan1", "1", true, true}, {"ivan1", "8", false, false},
		{"Ian", "2", true, true}, {"lan", "8", true, false}, {"ian", "8", true, false},
		{"ahha", "8", true, false}, {"\u0410\u043d\u043d\u0430", "3", true, true}, {"\u0410\u043d\u043d\u0430", "8", true, false},
		{"annl", "5", true, true}, {"ann1", "4", true, true}, {"annI", "8", true, false}, {"ann1", "5", true, false}, {"annl", "4", true, false},
	} {
		if ok, err := st.Person(x.name, x.sub, x.take); err != nil || ok != x.ok {
			t.Errorf("%q of %s: %t, %v", x.name, x.sub, ok, err)
		}
	}
}

// A name is one person's also by its looks, in both stores.
func TestNamesByTheirLooks(t *testing.T) {
	for name, st := range map[string]Store{"sqlite": openStore(t), "memory": NewMemoryStore()} {
		for _, x := range []struct {
			name, sub string
			take, ok  bool
		}{
			{"Paul", "1", true, true}, {"pauI", "2", true, false}, {"paul", "2", false, false}, {"Paul", "1", true, true},
			{"eve1", "3", false, true}, {"evel", "4", true, true}, {"eve1", "3", true, false}, // only looking takes nothing
		} {
			if ok, err := st.Person(x.name, x.sub, x.take); err != nil || ok != x.ok {
				t.Errorf("%s: %q of %s: %t, %v", name, x.name, x.sub, ok, err)
			}
		}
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

// When the names cannot be read, somebody signs in all the same, with a name that is theirs alone.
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
			"patch-5": "kabs", "patch-6": "the Upkeep server, for kabs as root", "patch-7": "root", "patch-8": "the Upkeep server, for ann", "patch-9": "",
			"patch-10": "root on the server's machine", "patch-11": "kabs as root on the server's machine", "patch-12": "the Upkeep server, for kabs as root on the server's machine",
			"patch-13": "The Upkeep server, for ann as root", "patch-14": "the  Upkeep server, for ann as root", "patch-15": "schedule nightly as root", "patch-16": "schedule-nightly as root",
			"patch-17": "the Upkeep server on this machine, for ann as root", "patch-18": "ann as root as root", "patch-19": "r\u043eot as root", "patch-20": "\u00a0 as root",
			"patch-21": "uid 1000 as root", "patch-22": "ann.berg_2@example.com as root", "patch-23": `CORP\ann-1$ as root`}
		for run, by := range says {
			if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{startedBy(at, by), event(at, "done", "failed")}, ""); err != nil {
				t.Fatal(err)
			}
		}
		for _, x := range [][2]string{{"patch-2", "kabs"}, {"patch-7", "kabs"}, {"patch-8", "kabs"}, {"patch-8", "ann"}, {"patch-12", "kabs as root on the server's machine"}} {
			if err := st.Asked("a.example.com", x[0], x[1], at, 0); err != nil {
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
			"patch-7": "the Upkeep server, for kabs", "patch-8": "the Upkeep server, for ann", "patch-9": "",
			"patch-10": "the agent, which says: root on the server's machine", "patch-11": "the agent, which says: kabs as root on the server's machine",
			"patch-12": "the Upkeep server, for kabs as root on the server's machine"} {
			if got[run] != want {
				t.Errorf("%s: %s, of which the agent says %q, is by %q and not %q", name, run, says[run], got[run], want)
			}
		}
		for i := 13; i <= 23; i++ { // root on the agent's machine is named by a login name, and by nothing else
			run := fmt.Sprintf("patch-%d", i)
			want := agentSays + says[run]
			if i > 20 {
				want = says[run]
			}
			if got[run] != want {
				t.Errorf("%s: %s is by %q and not %q", name, run, got[run], want)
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
		if _, err := st.Add("a.example.com", run, 1, []*upkeepv1.RunMsg{startedBy(1, "the Upkeep server, for schedule night"), event(2, "done", "succeeded")}, ""); err != nil {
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
		sess.asking = newAsking(0)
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
			sess.asking.answers <- &upkeepv1.Answer{Seq: seq, LastSeq: seq, Job: "patch", Run: run, StartedMs: at}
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
	first("patch-5", "the Upkeep server, for ann") // who did not ask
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

	// An agent answers with a run that the server had before it asked. That one did not come of it.
	pp.wait(time.Minute)
	first("patch-9", "the Upkeep server, for kabs")
	pp.wait(time.Minute)
	if err := ask(t.Context(), "kabs", starts("patch-9")); err != nil {
		t.Fatal(err)
	}
	is("patch-9", "the agent, which says: the Upkeep server, for kabs")

	// An older agent does not say when the run began, so only its first message tells whether it is the one that the server knows already.
	pp.wait(time.Minute)
	first("patch-10", "root")
	pp.wait(time.Minute)
	if err := ask(t.Context(), "kabs", func(seq uint64) {
		sess.asking.answers <- &upkeepv1.Answer{Seq: seq, LastSeq: seq, Job: "patch", Run: "patch-10"}
	}); err != nil {
		t.Fatal(err)
	}
	at += 1000
	first("patch-10", "the Upkeep server, for kabs") // of a machine that was rebuilt
	is("patch-10", "the Upkeep server, for kabs")
	is("patch-10.1", "root")

	// The machine is restored from a backup before the run's first message came, and root's next run has the same name.
	pp.wait(time.Minute)
	if err := ask(t.Context(), "kabs", starts("patch-11")); err != nil {
		t.Fatal(err)
	}
	at += 1000
	first("patch-11", "the Upkeep server, for kabs") // which the agent only says
	is("patch-11", "the agent, which says: the Upkeep server, for kabs")
}

// An agent drops a request that is one too many for now. The server sends it again, with the same number, and hears the answer.
func TestDroppedRequestIsSentAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const agent = "a.example.com"
		sess := &session{name: agent, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 8)}
		sess.asking = newAsking(0)
		m := &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Request{Request: &upkeepv1.JobRequest{Seq: 7, Job: "patch"}}}
		began := time.Now()
		go func() {
			for _, a := range []*upkeepv1.Answer{{Seq: 6, Job: "patch", Refused: "to an older one"}, {Seq: 7, Job: "patch", Run: "patch-1"}} {
				if q := (<-sess.out).GetRequest(); q.GetSeq() != 7 || q.GetJob() != "patch" {
					t.Errorf("sent %v", q)
				}
				sess.answered(a)
			}
		}()
		a, err := sess.answer(t.Context(), m)
		if err != nil || a.GetRun() != "patch-1" {
			t.Errorf("%v, %v", a, err)
		}
		if took := time.Since(began); took != 2*askAgainAfter {
			t.Errorf("after %s", took)
		}
	})
}

// Whoever leaves while the server waits for the agent's answer to another request is not waited for.
func TestWaitForAnotherRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const agent = "a.example.com"
		sess := &session{name: agent, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 8), asking: newAsking(0)}
		srv := listed(&Server{now: time.Now, log: slog.New(slog.DiscardHandler), sessions: map[string]*session{agent: sess}, lost: map[string]unanswered{}, asked: map[string]asked{}}, agent)
		go srv.Ask(t.Context(), agent, "patch", "ann", "a test")
		synctest.Wait()
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		began := time.Now()
		if _, err := srv.Ask(ctx, agent, "patch", "kabs", "a test"); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) != time.Second {
			t.Errorf("%v, after %s", err, time.Since(began))
		}
		if len(sess.out) != 1 {
			t.Errorf("%d requests were sent", len(sess.out))
		}
	})
}

// An answer of the provider that was asked for before another one, and comes after it, does not bring back the role that it took away.
func TestOlderAnswerOfTheProvider(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	as := func(group string) map[string]any {
		return map[string]any{"preferred_username": "kabs", "groups": []string{group}}
	}
	meanwhile := func(group string) (then *http.Cookie) {
		pp.p.mu.Lock()
		pp.p.token = func(claims map[string]any) string { // the provider has made up its mind, and is slow to say so
			pp.p.mu.Lock()
			pp.p.token = nil
			pp.p.mu.Unlock()
			resp, _ := pp.signIn(as(group), nil, nil)
			then = cookie(resp, sessionCookie)
			return pp.p.sign(claims)
		}
		pp.p.mu.Unlock()
		resp, body := pp.signIn(as("ops"), nil, nil)
		if same := group == "ops"; same != (cookie(resp, sessionCookie) != nil) || same == strings.Contains(body, "sign in again") {
			t.Errorf("an operator's older answer, after one of %s: %d %s", group, resp.StatusCode, body)
		}
		return then
	}
	for _, group := range []string{"staff", "ops"} {
		s := meanwhile(group)
		if s == nil {
			t.Fatalf("%s: no session of the newer answer", group)
		}
		if resp, body := pp.get("GET", "/api/v1/me", "", s); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: the older answer ended the newer one's session: %s", group, body)
		}
	}
	if s := meanwhile("former"); s != nil {
		t.Error("a session without a role")
	}
}
