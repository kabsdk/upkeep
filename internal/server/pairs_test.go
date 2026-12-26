package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/setup"
)

// ends asks for the end of an agent's quarantine, as the page and upkeepctl do.
func (w *world) ends(agent, body string) (int, string) {
	w.t.Helper()
	r, resp := httptest.NewRequest("POST", "/", strings.NewReader(body)), httptest.NewRecorder()
	r.SetPathValue("agent", agent)
	w.srv.apiEndQuarantine(resp, r, caller{name: "kabs"})
	return resp.Code, strings.TrimSpace(resp.Body.String())
}

// quarantines quarantines an agent, as the page and upkeepctl do.
func (w *world) quarantines(agent string) (int, string) {
	w.t.Helper()
	r, resp := httptest.NewRequest("POST", "/", strings.NewReader(`{"reason":"a break-in"}`)), httptest.NewRecorder()
	r.SetPathValue("agent", agent)
	w.srv.apiHold(true, true)(resp, r, caller{name: "kabs"})
	return resp.Code, strings.TrimSpace(resp.Body.String())
}

// again starts another server on what the one before wrote down.
func (w *world) again() {
	w.t.Helper()
	var srv *Server
	if w.srv == nil {
		srv = must(New(w.cfg, w.machine(), w.clock, testLog(w)))
	} else { // its certificates take long to make, and are the same each time
		srv = newServer(w.cfg, w.machine(), files{}, w.srv.cert, w.srv.other, w.clock, testLog(w))
	}
	srv.settle = 0
	srv.UseStore(w.store)
	w.srv = srv
	held, err := srv.store.Held()
	pairs, err2 := srv.store.Pairs()
	if err := errors.Join(err, err2); err != nil {
		w.t.Fatal(err)
	}
	srv.firstList(held, pairs, true)
}

// After a break-in, people do the steps in any order, also in a wrong one, and somebody puts an old list back, or one that cannot be used. The
// test goes through every state that this can lead to, and does every step in it, also before the server has looked at a list that they wrote.
// What counts is always the same: a key that the list had before a quarantine, or that was not the one in the list when it ended, is never let
// in again. Only the one that it had when the quarantine began is, at its end, if somebody says that nobody else can have it, and no earlier
// quarantine had put it out. If the list cannot be used at that moment, that is the one in the next that can.
func TestEveryOrderAfterABreakIn(t *testing.T) {
	t.Run("three keys", func(t *testing.T) { everyOrder(t, 3, false) })
	t.Run("two keys, and a list that cannot be used", func(t *testing.T) { everyOrder(t, 2, true) }) // both together find nothing else, and take half a minute
}

func everyOrder(t *testing.T, many int, unusable bool) {
	const a = "a.example.com"
	w := newWorld(t)
	mine := []*keys.Key{newKey(t, keys.Agent, a), newKey(t, keys.Agent, a), newKey(t, keys.Agent, a)}
	type state struct {
		file        int  // whose key the file has: 0 to 2, 3 for none, 4 for no line, 5 if it cannot be used
		line        int  // and the last list that the server could use
		none        bool // it has started since with one that cannot be used, and goes by none
		quarantined bool
		before      int // the key that it had when the quarantine began, 3 for none, or 4 while nobody can say
		seen, out   [3]bool
		early       [3]bool // and those that were out when it began, for as long
	}
	burn := func(s *state, but int) {
		for i := range s.out {
			s.out[i] = s.out[i] || s.seen[i]
		}
		if but < 3 {
			s.out[but] = false
		}
	}
	names := []string{"key 1", "key 2", "key 3", "none", "no line", "a list that cannot be used", "quarantine", "end", "end with the same key", "restart", "look"}
	look := func(s *state) bool { // and whether it can use the file
		if s.file == 5 {
			return false
		}
		if s.line, s.none = s.file, false; s.line < 3 {
			s.seen[s.line] = true
		}
		if s.before == 4 {
			s.before = 3
			if s.line < 3 {
				if s.out[s.line] = true; !s.early[s.line] {
					s.before = s.line
				}
			}
			s.early = [3]bool{}
		}
		return true
	}
	step := func(s state, n int) (state, bool) { // and whether the server is to do it
		switch {
		case n < 6:
			s.file = n
			return s, true
		case n == 6:
			if s.quarantined || !slices.Contains(s.seen[:], true) && (s.line == 4 || s.none) { // a name that it never knew cannot be
				return s, false
			}
			s.quarantined, s.before, s.early = true, 4, s.out
			burn(&s, 3)
			look(&s)
		case n < 9:
			if !s.quarantined || !look(&s) || s.line < 3 && s.out[s.line] != (n == 8) || n == 8 && (s.line > 2 || s.line != s.before) {
				return s, false
			}
			s.quarantined, s.before = false, 0
			burn(&s, s.line)
		case n == 9:
			if !look(&s) {
				s.none = true
			}
		case n == 10:
			return s, look(&s)
		}
		return s, true
	}
	do := func(n int) bool {
		w.wait(time.Second)
		code := http.StatusOK
		switch {
		case n == 5:
			w.write("machines", nil)
		case n < 5:
			line := "# " + a
			if n < 3 {
				line = mine[n].Line()
			} else if n == 3 {
				line = "agent " + a + " none"
			}
			w.lists("agent b.example.com none", line)
		case n == 6:
			code, _ = w.quarantines(a)
		case n == 7:
			var says string
			if code, says = w.ends(a, `{"reason":"x"}`); strings.Contains(says, "same") {
				t.Errorf("a refusal proposes the key that may be stolen, which whoever is in a hurry then lets in: %s", says)
			}
		case n == 8:
			code, _ = w.ends(a, `{"reason":"x","same_key":true}`)
		case n == 9:
			w.again()
		case n == 10:
			if w.srv.lookAtList() != nil {
				code = 0
			}
		}
		return code == http.StatusOK
	}
	wrote := func(s state) string { // the key from before, as it is written down
		switch {
		case !s.quarantined || s.before == 4:
			return ""
		case s.before == 3:
			return noKey
		}
		return mine[s.before].Hash().String()
	}
	is := func(s state) error {
		w.srv.mu.Lock()
		defer w.srv.mu.Unlock()
		if got := w.srv.held[a].Quarantined != nil; got != s.quarantined {
			return fmt.Errorf("quarantined: %v", got)
		}
		if got := w.srv.held[a].Before; got != wrote(s) {
			return fmt.Errorf("the key from before is %q, not %q", got, wrote(s))
		}
		for i, k := range mine {
			if why := w.srv.refuses(a, k.Hash()); (why != "") != (s.line != i || s.none) {
				return fmt.Errorf("key %d: %q", i+1, why)
			}
			if o := w.srv.outOf(a, k.Hash()); (o != nil) != (s.out[i] && !s.quarantined) {
				return fmt.Errorf("key %d is out: %+v", i+1, o)
			}
			if p, seen := w.srv.pairOf(a, k.Hash()); seen != s.seen[i] || (p.Out != 0) != s.out[i] || seen && (p.Gone == 0) != (s.line == i) {
				return fmt.Errorf("key %d: %+v", i+1, p)
			}
		}
		if kept, err := w.store.Pairs(); err != nil || !reflect.DeepEqual(slices.SortedFunc(slices.Values(kept[a]), byKeyOf), slices.SortedFunc(slices.Values(w.srv.pairs[a]), byKeyOf)) {
			return fmt.Errorf("written down is %+v, %v", kept[a], err)
		}
		return nil
	}
	begin := state{file: 4, line: 4}
	paths, next := map[state][]int{begin: {}}, []state{begin}
	stores, began := map[state]Store{}, map[state]time.Time{} // what is written down in each, and when it began: a quarantine is known by its time
	steps := 0
	for len(next) > 0 {
		from := next[0]
		next = next[1:]
		for n := range names {
			if n == 5 && !unusable || n < 3 && n >= many {
				continue
			}
			w.store = NewMemoryStore()
			at := w.clock()
			w.lists("agent b.example.com none")
			w.again()
			said := func() string {
				var all []string
				for _, p := range append(slices.Clone(paths[from]), n) {
					all = append(all, names[p])
				}
				return strings.Join(all, ", ")
			}
			for _, p := range paths[from] {
				do(p)
			}
			to, may := step(from, n)
			if did := do(n); did != may {
				t.Fatalf("%s: done %v", said(), did)
			}
			if err := is(to); err != nil {
				t.Fatalf("%s: %v, want %+v", said(), err, to)
			}
			steps++
			if _, known := paths[to]; !known {
				if to.file == to.line || to.file == 5 {
					stores[to], began[to] = w.store, at
				}
				paths[to] = append(slices.Clone(paths[from]), n)
				next = append(next, to)
			}
		}
	}
	if len(paths) < 500 {
		t.Errorf("only %d states", len(paths))
	}
	t.Logf("%d states, %d steps", len(paths), steps)

	// And somebody restores a copy that was made in any of these states, in place of the database of any other. Each two are
	// an agent.
	dir := t.TempDir()
	path := filepath.Join(dir, DBFile)
	st := must(OpenStore(path))
	copied, now, wants := KeyNotes{Pairs: map[string][]Pair{}, Held: map[string]Held{}}, KeyNotes{Pairs: map[string][]Pair{}, Held: map[string]Held{}}, map[string][2]state{}
	put := func(n KeyNotes, agent string, st Store) {
		pairs, held := must(st.Pairs()), must(st.Held())
		if len(pairs[a]) > 0 {
			n.Pairs[agent] = pairs[a]
		}
		if h, ok := held[a]; ok {
			n.Held[agent] = h
		}
	}
	all := slices.SortedFunc(maps.Keys(stores), func(x, y state) int { return strings.Compare(fmt.Sprint(x), fmt.Sprint(y)) })
	pair := func(x, y state, copy Store) {
		agent := fmt.Sprintf("a%06d.example.com", len(wants))
		wants[agent] = [2]state{x, y}
		put(copied, agent, copy)
		put(now, agent, stores[y])
	}
	for _, y := range all { // first the copies of a server that saw the end of the very quarantine that the other one is in
		for n := range 4 {
			x, _ := step(y, n)
			x, may := step(x, 7)
			if !y.quarantined || !may || n < 3 && n >= many {
				continue
			}
			w.store, w.now = NewMemoryStore(), began[y]
			w.lists("agent b.example.com none")
			w.again()
			for _, p := range append(slices.Clone(paths[y]), n, 7) {
				do(p)
			}
			pair(x, y, w.store)
		}
	}
	ends := len(wants)
	for i, x := range all {
		for j, y := range all {
			if (i+j)%max(1, len(all)*len(all)/20000) != 0 { // each still meets many of the others both ways, and the rest takes much longer
				continue
			}
			pair(x, y, stores[x])
		}
	}
	if err := st.SaveKeys(copied); err != nil {
		t.Fatal(err)
	}
	restored := func() (map[string][]Pair, map[string]Held) {
		data := copyMade(t, dir)
		for _, q := range []string{`DELETE FROM agent_keys`, `DELETE FROM agent_held`} {
			must(st.db.Exec(q))
		}
		must(0, st.SaveKeys(now))
		st.Close()
		must(Restore(dir, bytes.NewReader(data)))
		st = must(OpenStore(path))
		return must(st.Pairs()), must(st.Held())
	}
	pairs, held := restored()
	// Then the machine is put back to the disk that it had, and a copy of what came of the first restore is restored: nobody knows less now.
	pairs2, held2 := restored()
	defer func() { st.Close() }()
	wrong := 0
	for agent, of := range wants {
		x, y := of[0], of[1]
		h, before := held[agent], ""
		switch {
		case y.quarantined && y.before == 4 && h.Before == noKey: // or nobody can say it yet: see below
			before = noKey
		case y.quarantined:
			if before = wrote(y); y.before < 3 && x.out[y.before] && wrote(x) != before { // a quarantine that has ended put it out
				before = noKey
			}
		case x.quarantined: // which has ended since: only what that end let in can be the one from before
			if before = noKey; x.before < 3 && y.seen[x.before] && !y.out[x.before] {
				before = wrote(x)
			}
		}
		odd := ""
		for i, k := range mine {
			var p Pair
			j := find(pairs[agent], k.Hash())
			if j >= 0 {
				p = pairs[agent][j]
			}
			if (j >= 0) != (x.seen[i] || y.seen[i]) || (p.Out != 0) != (x.out[i] || y.out[i]) {
				odd += " " + names[i]
			}
			// While nobody can say which is the one from before, it is whichever comes that had not been out.
			if h.Quarantined != nil && h.Before == "" && (p.Out == 0 || p.Out == h.Quarantined.At) == (y.early[i] || x.out[i] && x != y) {
				odd += " " + names[i] + " as the one from before"
			}
		}
		for _, p := range pairs[agent] {
			if j := find(pairs2[agent], p.Key); held2[agent].Before != h.Before || (pairs2[agent][j].Out != 0) != (p.Out != 0) {
				odd += fmt.Sprintf(" and after the second one %+v, %+v", held2[agent], pairs2[agent])
				break
			}
		}
		if (h.Quarantined != nil) != (x.quarantined || y.quarantined) || h.Before != before || odd != "" {
			if wrong++; wrong < 5 {
				t.Errorf("a copy from %+v in place of %+v: %+v, %+v, want before to be %q;%s", x, y, held[agent], pairs[agent], before, odd)
			}
		}
	}
	t.Logf("%d restores, %d of a copy that saw the end of that quarantine, %d wrong", len(wants), ends, wrong)
}

func byKeyOf(a, b Pair) int { return strings.Compare(a.Key.String(), b.Key.String()) }

// What ends a quarantine says which key it lets in, or why not, and what the feed then has. It reads the list at that moment.
func TestEndOfAQuarantine(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com", "c.example.com")
	w.start()
	short := func() string { return w.key("a.example.com").Hash().Short() }
	old := w.key("a.example.com")
	first := short()
	a := w.connect("a.example.com")
	when := func() string { return w.srv.sched.when(w.clock().UnixMilli()) }
	start := when()
	expect := func(want int, says string, code int, body string) {
		t.Helper()
		if code != want || !strings.Contains(body, says) {
			t.Errorf("%d %s\nnot %d %s", code, body, want, says)
		}
	}
	end := func(want int, says, body string) {
		t.Helper()
		code, got := w.ends("a.example.com", body)
		expect(want, says, code, got)
	}
	end(409, "it is not quarantined", `{"reason":"x"}`)
	code, body := w.quarantines("a.example.com")
	expect(200, `{"quarantined":true}`, code, body)
	expectEnd(t, a, nil, codes.Unavailable, "quarantined")
	outAt := w.clock().UnixMilli()

	end(400, "a reason", `{}`)
	end(400, "where key, which may be none, can be left out, with ", `{"reason":"x","samekey":true}`)
	end(409, "the list of machines still has the key that a.example.com had before the quarantine: "+first+", since "+start+". Whoever may have taken it would be let in again. "+
		`The machine needs another key first, and its new line has to be in the list. The guide has the steps, under \"Somebody has broken into a machine\"`, `{"reason":"x"}`)
	if _, got := w.ends("a.example.com", `{"reason":"x"}`); strings.Contains(got, "same") {
		t.Errorf("it proposes the old key: %s", got)
	}
	end(409, "the list of machines has a key for it now: "+first+", since "+start+". Look again", `{"reason":"x","key":"none","same_key":true}`)
	w.lists("agent a.example.com none", "b.example.com", "c.example.com")
	end(409, "the list of machines has no key for it any more. Look again", `{"reason":"x","key":"`+old.Hash().String()+`","same_key":true}`)

	delete(w.keys, "a.example.com")
	w.wait(24 * 3600e9)
	w.lists("a.example.com", "b.example.com", "c.example.com") // the server has not looked at it yet
	end(409, "the one that you were shown: "+short()+", since "+when()+". Look again", `{"reason":"x","key":"`+old.Hash().String()+`","same_key":true}`)
	end(409, "the list of machines has another key for it than before the quarantine: "+short()+", since "+when()+". So it cannot be ended with the same key", `{"reason":"x","same_key":true}`)
	os := w.path("machines")
	w.write("machines", nil)
	end(409, "the quarantine goes on, as the Upkeep server has to look at the list of machines first: "+os+" has no line that counts", `{"reason":"x"}`)
	if w.srv.heldOf("a.example.com").Quarantined == nil {
		t.Fatal("it is not quarantined any more")
	}
	w.lists("a.example.com", "b.example.com", "c.example.com")
	is := w.key("a.example.com").Hash().String()
	end(200, fmt.Sprintf(`{"quarantined":false,"key":"%s","since":%d}`, is, w.clock().UnixMilli()), `{"reason":"rebuilt","key":"`+is+`"}`)
	w.expectLog("a.example.com: kabs ended the agent's quarantine: its key is " + short() + ", and those that it had before stay out")
	w.connect("a.example.com")

	// An old list comes back, as from a deployment tool that was not told: its key stays out, and the log, the feed and the page say so.
	was := w.keys["a.example.com"]
	w.keys["a.example.com"] = old
	w.lists("a.example.com", "b.example.com", "c.example.com")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	out := "the list of machines has an old key for it again, " + first + ", which a quarantine put out on " + start + ". Its key is " + was.Hash().Short() + ", which the list had until " + when() +
		": put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one"
	refused := func(times int) {
		t.Helper()
		s, err := w.dial(old)
		if err == nil {
			err = s.Send(hello("a.example.com"))
		}
		expectEnd(t, s, err, codes.PermissionDenied, "a quarantine on the Upkeep server put this machine's key out, so it needs another one: sudo upkeep-agent key --new here, once the agent is stopped")
		w.expectLog("it says that it is a.example.com, and " + out)
		w.srv.mu.Lock()
		defer w.srv.mu.Unlock()
		if r := w.srv.refusalOf("a.example.com"); r == nil || r.Why != out || r.Times != times {
			t.Errorf("the page says %+v, not %d times", r, times)
		}
	}
	refused(1)
	refused(2) // the handshake succeeds each time, and that forgets nothing
	if n := strings.Count(w.logs.String(), out); n != 1 {
		t.Errorf("%d lines in the log say why", n)
	}
	if got := w.srv.putOutInList(); len(got) != 1 || got[0] != "the Upkeep server refuses a.example.com: "+out {
		t.Errorf("the page: %q", got)
	}
	r := w.roots()
	if status, body := r.ask("POST", ListPath, "ann", ""); status != 200 || strings.TrimSpace(body) != `{"agents":3}` {
		t.Errorf("add is told %d %s", status, body)
	}
	if status, body := r.ask("GET", KnowsPath, "ann", ""); status != 200 || strings.TrimSpace(body) != fmt.Sprintf(`{"agents":["a.example.com","b.example.com","c.example.com"],"now":true,`+
		`"out":[{"agent":"a.example.com","key":"%s","at":%d,"newer":{"key":"%s","until":%d}}]}`, old.Hash(), outAt, was.Hash(), w.clock().UnixMilli()) {
		t.Errorf("and check-config: %d %s", status, body)
	}
	feed := w.inFeed()
	if want := "a.example.com: root on the server's machine gave the agent another key in the list of machines, " + first + " in place of " + was.Hash().Short() +
		". A quarantine put that key out on " + start + ", so the Upkeep server refuses it"; feed[len(feed)-1] != want {
		t.Errorf("the feed has\n%s\nwant\n%s", feed[len(feed)-1], want)
	}
	// Another quarantine, as for a false alarm, is not a way back for the old one: it is not the key that the machine had when this one began.
	w.wait(24 * 3600e9)
	code, body = w.quarantines("a.example.com")
	expect(200, "", code, body)
	for _, same := range []string{"false", "true"} {
		end(409, "the list of machines has an old key for a.example.com, "+first+", since ", `{"reason":"a false alarm","same_key":`+same+`}`)
	}
	w.keys["a.example.com"] = was
	w.lists("a.example.com", "b.example.com", "c.example.com")
	end(409, "an old key for a.example.com, "+was.Hash().Short(), `{"reason":"a false alarm","same_key":true}`) // the end of the first one let it in, but the list had another one since
	delete(w.keys, "a.example.com")
	w.lists("a.example.com", "b.example.com", "c.example.com")
	end(200, `"quarantined":false`, `{"reason":"a new key"}`)
	w.connect("a.example.com")

	// The one that it had when it began can come back, if a person says that nobody else can have it.
	code, body = w.quarantines("a.example.com")
	expect(200, "", code, body)
	end(200, `"quarantined":false`, `{"reason":"a false alarm","same_key":true}`)
	w.connect("a.example.com")
	if feed = w.inFeed(); feed[len(feed)-1] != "a.example.com: kabs ended the agent's quarantine: it keeps its key, "+short() {
		t.Errorf("the feed has %s", feed[len(feed)-1])
	}

	// The new line is there already, and an old list comes back before the end: that is what is wrong.
	w.quarantines("a.example.com")
	was = w.keys["a.example.com"]
	delete(w.keys, "a.example.com")
	w.lists("a.example.com", "b.example.com", "c.example.com")
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	another := short()
	w.keys["a.example.com"] = was
	w.lists("a.example.com", "b.example.com", "c.example.com")
	code, body = w.ends("a.example.com", `{"reason":"rebuilt"}`)
	expect(409, "the list of machines has an old key for a.example.com again, "+was.Hash().Short()+", since ", code, body)
	expect(409, ". Until "+when()+" it had "+another+": put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one", code, body)

	// An end without a key in the list lets in nobody, and the keys stay out.
	w.quarantines("a.example.com")
	w.lists("agent a.example.com none", "b.example.com", "c.example.com")
	end(409, "the list of machines has no key for it. So it cannot be ended with the same key", `{"reason":"x","same_key":true}`)
	end(200, `{"quarantined":false,"no_key":true}`, `{"reason":"x","key":"none"}`)
	w.expectLog("ended the agent's quarantine: the list of machines has no key for it, and those that it had stay out")
}

// A key that comes back without a quarantine is let in, and the feed says that the agent had it before.
func TestKeyComesBack(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	first := w.key("a.example.com")
	was := first.Hash().Short()
	delete(w.keys, "a.example.com")
	w.lists("a.example.com")
	w.looks()
	between, until := w.key("a.example.com").Hash().Short(), w.srv.sched.when(w.clock().UnixMilli())
	w.wait(3600e9)
	w.keys["a.example.com"] = first
	w.lists("a.example.com")
	w.looks()
	w.connect("a.example.com")
	feed := w.inFeed()
	if want := "a.example.com: root on the server's machine gave the agent another key in the list of machines, " + was + " in place of " + between + ". It had that key before, until " + until; feed[len(feed)-1] != want {
		t.Errorf("the feed has %q, want %s", feed, want)
	}
}

// Root can have the server read the list while it starts. That is not when everybody in it came.
func TestLookWhileItStarts(t *testing.T) {
	for range 20 {
		w := newWorld(t, "a.example.com", "b.example.com")
		srv := must(New(w.cfg, w.machine(), w.clock, testLog(w)))
		srv.settle, w.srv = 5*time.Millisecond, srv
		w.lists("a.example.com")
		looked := make(chan error)
		go func() { looked <- srv.lookAtList() }()
		time.Sleep(time.Millisecond) // it is between its two looks
		if err := srv.startSchedules(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-looked; err != nil {
			t.Fatal(err)
		}
		if got := w.inFeed(); len(got) > 1 || len(got) == 1 && got[0] != "b.example.com: root on the server's machine took the agent out of the list of machines" {
			t.Fatalf("the feed has %q", got)
		}
	}
	w := newWorld(t, "a.example.com")
	srv, done := must(New(w.cfg, w.machine(), w.clock, testLog(w))), make(chan error)
	srv.listing.Lock()
	go func() { done <- srv.startSchedules(t.Context()) }()
	select {
	case <-done:
		t.Error("the server takes its first list while somebody looks at it")
	case <-time.After(100 * time.Millisecond):
		srv.listing.Unlock()
		<-done
	}
}

// An agent that an older server had quarantined gets its first key in the upgrade. Nobody can say whether that is one from before, so it counts
// as one, and the refusal says that and not what never was.
func TestQuarantineFromAnOlderServer(t *testing.T) {
	const a = "a.example.com"
	w := newWorld(t, a)
	w.store = NewMemoryStore()
	if err := w.store.SaveHeld(a, Held{Quarantined: &Action{At: w.clock().Add(-time.Hour).UnixMilli(), By: "kabs", Reason: "a break-in"}}); err != nil {
		t.Fatal(err)
	}
	w.again()
	want := "the list of machines has a key for a.example.com, " + w.key(a).Hash().Short() + ", since " + w.srv.sched.when(w.clock().UnixMilli()) +
		", after the quarantine had begun. It counts as the one from before: whoever may have taken it would be let in again. The machine needs another key first, "
	if code, body := w.ends(a, `{"reason":"rebuilt"}`); code != 409 || !strings.Contains(body, want) {
		t.Errorf("%d %s\nnot %s", code, body, want)
	}
	if code, body := w.ends(a, `{"reason":"a false alarm","same_key":true}`); code != 200 {
		t.Errorf("%d %s", code, body)
	}
}

// A machine that was retired is not wanted back, whichever of its keys an old list has: nobody is told to put its line back.
func TestOldListOfWhoLeft(t *testing.T) {
	const a = "a.example.com"
	for _, rebuilt := range []bool{false, true} {
		w := newWorld(t, a, "b.example.com")
		w.start()
		old := w.key(a)
		w.quarantines(a)
		if rebuilt {
			delete(w.keys, a)
			w.lists(a, "b.example.com")
			if code, body := w.ends(a, `{"reason":"rebuilt"}`); code != 200 {
				t.Fatalf("%d %s", code, body)
			}
			w.wait(time.Hour)
		} else {
			w.lists("b.example.com")
			if code, body := w.ends(a, `{"reason":"it is sold"}`); code != 200 {
				t.Fatalf("%d %s", code, body)
			}
		}
		w.lists("b.example.com")
		must(0, w.looks())
		w.wait(time.Hour)
		w.keys[a] = old
		w.lists(a, "b.example.com")
		must(0, w.looks())
		s, err := w.dial(old)
		if err == nil {
			err = s.Send(hello(a))
		}
		expectEnd(t, s, err, codes.PermissionDenied, "put this machine's key out")
		w.srv.mu.Lock()
		o := w.srv.outOf(a, old.Hash())
		w.srv.mu.Unlock()
		if o == nil || o.Newer != nil || !strings.Contains(o.Why(w.srv.sched.when), ". If the machine is gone for good, take its line out. Else it needs another key: sudo upkeep-agent key --new on that machine, once its agent is stopped") {
			t.Errorf("rebuilt %v: %+v", rebuilt, o)
		}
		w.quarantines(a)
		if code, body := w.ends(a, `{"reason":"x"}`); code != 409 || !strings.Contains(body, "It stays out. If the machine is gone for good, take its line out. Else the machine needs another key, ") {
			t.Errorf("rebuilt %v: %d %s", rebuilt, code, body)
		}
	}
}

// A key that is in the list when a quarantine begins is one from before, also if the server has not looked at the list since it came, or cannot
// at that moment.
func TestQuarantineLooksAtTheList(t *testing.T) {
	for _, when := range []string{"at once", "late", "on a full disk"} {
		late, disk, code := when == "late", &fullDisk{Store: NewMemoryStore()}, 200
		w := newWorld(t, "a.example.com", "b.example.com")
		w.store = disk
		w.start()
		if when == "on a full disk" {
			disk.full, code = true, 507
		}
		first := w.key("a.example.com")
		delete(w.keys, "a.example.com")
		w.lists("a.example.com", "b.example.com")
		list := must(os.ReadFile(w.path("machines")))
		if late {
			w.write("machines", nil)
		}
		if got, body := w.quarantines("a.example.com"); got != code {
			t.Fatalf("%s: %d %s", when, got, body)
		}
		if disk.full {
			if h, key := w.srv.heldOf("a.example.com"), w.key("a.example.com").Hash().String(); h.Before != key {
				t.Errorf("%s the key from before is %s, not %s", when, h.Before, key)
			}
			w.srv.holding.Lock()
			disk.full = false
			w.srv.holding.Unlock()
			w.srv.saveHeld()
			w.srv.saveKeys()
		}
		if late {
			w.expectLog("a.example.com is quarantined, and the Upkeep server cannot look at the list of machines now. The key that the next one has for it counts as the one from before: ")
			w.write("machines", list)
			w.looks()
		}
		if code, body := w.ends("a.example.com", `{"reason":"x"}`); code != 409 || !strings.Contains(body, "still has the key that a.example.com had before the quarantine: "+w.key("a.example.com").Hash().Short()) {
			t.Errorf("%s: its end: %d %s", when, code, body)
		}
		w.srv.mu.Lock()
		pairs, h := w.srv.pairs["a.example.com"], w.srv.held["a.example.com"]
		w.srv.mu.Unlock()
		if len(pairs) != 2 || pairs[0].Key != first.Hash() || pairs[0].Out != h.Quarantined.At || pairs[1].Out != h.Quarantined.At || h.Before != pairs[1].Key.String() {
			t.Errorf("%s: %+v, %+v", when, pairs, h)
		}
		// All of that is written down.
		if kept, err := w.srv.store.Pairs(); err != nil || !reflect.DeepEqual(slices.SortedFunc(slices.Values(kept["a.example.com"]), byKeyOf), slices.SortedFunc(slices.Values(pairs), byKeyOf)) {
			t.Errorf("%s: written down is %+v, %v", when, kept, err)
		}
		if kept, err := w.srv.store.Held(); err != nil || kept["a.example.com"].Before != h.Before {
			t.Errorf("%s: written down is %+v, %v", when, kept, err)
		}
	}
}

// Somebody can quarantine an agent while the server starts, and root have it read the list. Either it is refused as too early, or the key is out.
func TestQuarantineWhileItStarts(t *testing.T) {
	refused := 0
	for i := range 40 {
		w := newWorld(t, "a.example.com")
		srv := must(New(w.cfg, w.machine(), w.clock, testLog(w)))
		srv.settle, w.srv = 3*time.Millisecond, srv
		w.lists("a.example.com", "agent b.example.com none")
		looked, done := make(chan error), make(chan int)
		go func() { looked <- srv.lookAtList() }()
		go func() {
			time.Sleep(time.Duration(i) * 150 * time.Microsecond)
			code, _ := w.quarantines("a.example.com")
			done <- code
		}()
		if err := srv.startSchedules(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-looked; err != nil {
			t.Fatal(err)
		}
		if code := <-done; code != 200 {
			refused++
			continue
		}
		if code, body := w.ends("a.example.com", `{"reason":"x"}`); code != 409 || !strings.Contains(body, "still has the key") {
			t.Fatalf("its end: %d %s", code, body)
		}
	}
	if refused == 0 || refused == 40 {
		t.Logf("the test has only one of the two: refused %d", refused)
	}
}

// An agent whose line has gone can be quarantined all the same, so that an old list does not let it in. A name that the server never had cannot.
func TestQuarantineOfWhoLeft(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	w.start()
	w.connect("b.example.com")
	w.lists("b.example.com")
	w.looks()
	if code, body := w.quarantines("a.example.com"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := w.quarantines("z.example.com"); code != 404 || !strings.Contains(body, "z.example.com is not in the Upkeep server's list of machines") {
		t.Errorf("one that was never there: %d %s", code, body)
	}
	if code, body := w.ends("z.example.com", `{"reason":"x"}`); code != 404 {
		t.Errorf("the end of one that was never there: %d %s", code, body)
	}
	r, resp := httptest.NewRequest("GET", "/", nil), httptest.NewRecorder()
	r.SetPathValue("agent", "a.example.com")
	if got := w.srv.aboutList().AlsoQuarantined; len(got) != 1 || got[0].Name != "a.example.com" || got[0].By != "kabs" || got[0].Reason != "a break-in" {
		t.Errorf("for people it is %+v", got)
	}
	if _, ok := w.srv.agent(resp, r); ok || !strings.Contains(resp.Body.String(), "a.example.com is not in the Upkeep server's list of machines. It is quarantined, by kabs on "+w.srv.sched.when(w.clock().UnixMilli())+": a break-in") {
		t.Errorf("whoever asks for it is told %s", resp.Body)
	}
	w.lists("a.example.com", "b.example.com")
	w.looks()
	if got := w.srv.aboutList().AlsoQuarantined; got != nil {
		t.Errorf("it is in the list again, and the server says %+v", got)
	}
	s, err := w.dial(w.key("a.example.com"))
	if err == nil {
		err = s.Send(hello("a.example.com"))
	}
	expectEnd(t, s, err, codes.PermissionDenied, "quarantined")
	if code, body := w.ends("a.example.com", `{"reason":"x"}`); code != 409 {
		t.Errorf("its old key is let in: %d %s", code, body)
	}
}

// The server's machine was broken into and rebuilt, and has an agent: the copy of the list gets none for it before the server starts. The
// quarantine works then with a copy of the database, whose server knows the stolen key, and without one. After its end, a list with the old
// line lets the stolen key in only if the server does not know it.
func TestQuarantineOfWhoHasNone(t *testing.T) {
	for _, copied := range []bool{true, false} {
		w := newWorld(t, "a.example.com", "b.example.com")
		w.store = NewMemoryStore()
		w.again()
		old := w.key("a.example.com")
		if !copied {
			w.store = NewMemoryStore()
		}
		w.lists("agent a.example.com none", "b.example.com")
		w.again()
		w.start()
		if code, body := w.quarantines("a.example.com"); code != 200 {
			t.Fatalf("%t: %d %s", copied, code, body)
		}
		delete(w.keys, "a.example.com")
		w.lists("a.example.com", "b.example.com")
		w.looks()
		if code, body := w.ends("a.example.com", `{"reason":"rebuilt"}`); code != 200 || !strings.Contains(body, w.key("a.example.com").Hash().String()) {
			t.Errorf("%t: the end: %d %s", copied, code, body)
		}
		w.connect("a.example.com")
		s, err := w.dial(old)
		if err == nil {
			err = s.Send(hello("a.example.com"))
		}
		expectEnd(t, s, err, codes.Unavailable, "") // it is a stranger's now. The connection may be gone before the reason is read
		w.lists(old.Line(), "b.example.com")
		w.looks()
		if s, err = w.dial(old); err == nil {
			err = s.Send(hello("a.example.com"))
		}
		if copied {
			expectEnd(t, s, err, codes.PermissionDenied, "")
		} else if err == nil {
			_, err = s.Recv()
		}
		if !copied && err != nil {
			t.Errorf("the server refuses a key that it cannot know: %v", err)
		}
	}
}

// What changed in the list while the server was off is in the log and the feed at its start. A database from before the server noted the keys
// says nothing of when each came, so there is one line.
func TestListChangedWhileOff(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com", "c.example.com")
	w.store = NewMemoryStore()
	w.again()
	if all, _ := w.store.Entries(t.Context(), EntryQuery{Limit: 10}); len(all) != 1 || all[0].Text != "the Upkeep server notes from now on which keys its agents have had, and begins with 3 keys" {
		t.Errorf("at the first start: %+v", all)
	}
	w.again()
	if all, _ := w.store.Entries(t.Context(), EntryQuery{Limit: 10}); len(all) != 1 {
		t.Errorf("at a start without a change: %+v", all)
	}
	was, gone := w.key("b.example.com").Hash().Short(), w.key("c.example.com").Hash().Short()
	w.quarantines("a.example.com")
	delete(w.keys, "b.example.com")
	w.lists("a.example.com", "b.example.com", "d.example.com")
	w.wait(3600e9)
	w.again()
	const seen = ". The Upkeep server saw that as it started"
	want := []string{
		"a.example.com: kabs quarantined the agent",
		"b.example.com: root on the server's machine gave the agent another key in the list of machines, " + w.key("b.example.com").Hash().Short() + " in place of " + was + seen,
		"c.example.com: root on the server's machine took the agent out of the list of machines" + seen,
		"d.example.com: root on the server's machine gave the agent the key " + w.key("d.example.com").Hash().Short() + " in the list of machines" + seen, // it may have been there without one
	}
	if got := w.inFeed(); !slices.Equal(got, want) {
		t.Errorf("the feed has\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if p := w.srv.pairs["c.example.com"][0]; p.Key.Short() != gone || p.Gone != w.clock().UnixMilli() {
		t.Errorf("c: %+v", p)
	}
	// The list is gone at the start: nobody is said to have left it.
	w.write("machines", nil)
	w.again()
	if got := w.inFeed(); len(got) != len(want) {
		t.Errorf("without a list, the feed has %q", got[len(want):])
	}
	// Whom it knew is still known, for whoever is about to write a new list.
	root := w.roots()
	if status, body := root.ask("GET", KnowsPath, "ann", ""); status != 200 || !strings.HasPrefix(body, `{"agents":["a.example.com","b.example.com","d.example.com"],"now":false`) {
		t.Errorf("without a list it says %d, %s", status, body)
	}
	w.lists("a.example.com", "b.example.com")
	w.srv.settle = 0
	if err := w.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	if got := w.inFeed(); len(got) != len(want)+1 || got[len(want)] != "d.example.com: root on the server's machine took the agent out of the list of machines" {
		t.Errorf("once it is there again: %q", got[len(want):])
	}
}

// noPairs is a store that cannot write down which keys the agents have had.
type noPairs struct {
	Store
	full bool
}

func (n *noPairs) SaveKeys(all KeyNotes) error {
	if n.full {
		return errors.New("database or disk is full")
	}
	return n.Store.SaveKeys(all)
}

// The list counts also when the keys in it cannot be written down: whoever was put out is out. The server says so once, and writes them down
// when it can.
func TestKeysOnAFullDisk(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	disk := &noPairs{Store: NewMemoryStore()}
	w.store = disk
	w.start()
	a := w.connect("a.example.com")
	disk.full = true
	w.lists("b.example.com")
	w.looks()
	expectEnd(t, a, nil, codes.Unauthenticated, "it is not in the list of machines")
	w.srv.saveKeys()
	const cant = "cannot be written down: database or disk is full. The list counts all the same, and the Upkeep server tries again every 30 seconds"
	if n := strings.Count(w.logs.String(), cant); n != 1 {
		t.Errorf("the log says it %d times", n)
	}
	if kept, _ := disk.Pairs(); kept["a.example.com"][0].Gone != 0 || len(w.inFeed()) != 0 {
		t.Error("it is written down")
	}
	w.expectLog("a.example.com: root on the server's machine took the agent out of the list of machines")
	disk.full = false
	w.srv.saveKeys()
	w.srv.saveKeys()
	if got := w.inFeed(); len(got) != 1 || got[0] != "a.example.com: root on the server's machine took the agent out of the list of machines" {
		t.Errorf("the feed has %q", got)
	}
	w.expectLog("which keys the agents have in the list of machines is written down now")
	if kept, _ := disk.Pairs(); kept["a.example.com"][0].Gone == 0 {
		t.Error("it is not written down once it can be")
	}
	// A server that ends before that says it at its next start.
	disk.full = true
	w.lists("b.example.com", "c.example.com")
	w.looks()
	disk.full = false
	w.again()
	if got := w.inFeed(); len(got) != 2 || !strings.HasPrefix(got[1], "c.example.com: root on the server's machine gave the agent the key ") || !strings.HasSuffix(got[1], " in the list of machines. The Upkeep server saw that as it started") {
		t.Errorf("after a restart the feed has %q", got)
	}
	// It does not keep more of that than it can.
	disk.full = true
	for range unsaidMost + 10 {
		w.srv.toSay(Entry{Kind: actPerson, Text: "x"})
	}
	if len(w.srv.unsaid) != unsaidMost {
		t.Errorf("it keeps %d", len(w.srv.unsaid))
	}
}

// A quarantine and the keys that it puts out are written down together or not at all, and a store gives back what it got.
func TestPairsInTheStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st := must(OpenStore(path))
	all := map[string][]Pair{"a.example.com": {{Key: keys.Hash{1}, Since: 1, Gone: 2, Out: 3}, {Key: keys.Hash{2}, Since: 4}}, "b.example.com": {{Key: keys.Hash{1}, Since: 5}}}
	for _, s := range []Store{st, NewMemoryStore()} {
		if err := s.SaveKeys(KeyNotes{Pairs: all}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Pairs(); err != nil || !reflect.DeepEqual(got, all) {
			t.Errorf("%+v, %v", got, err)
		}
		is := maps.Clone(all)
		is["a.example.com"] = []Pair{{Key: keys.Hash{1}, Since: 1, Gone: 2, Out: 3}, {Key: keys.Hash{2}, Since: 4, Out: 6}}
		if err := s.SaveHeld("a.example.com", Held{Quarantined: &Action{At: 6, By: "kabs", Reason: "x"}}, is["a.example.com"]...); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Pairs(); err != nil || !reflect.DeepEqual(got, is) {
			t.Errorf("after a quarantine: %+v, %v", got, err)
		}
	}
	if _, err := st.db.Exec(`CREATE TRIGGER no BEFORE UPDATE ON agent_keys BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHeld("b.example.com", Held{Quarantined: &Action{At: 6, By: "kabs", Reason: "x"}}, all["b.example.com"]...); err == nil {
		t.Error("the keys could not be written down, and it does not say so")
	}
	if held, _ := st.Held(); held["b.example.com"].Quarantined != nil {
		t.Error("only half of it is written down")
	}
	if _, err := st.db.Exec(`INSERT INTO agent_keys VALUES ('c.example.com', 'sha256//cut', 1, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pairs(); err == nil || !strings.Contains(err.Error(), "a key that c.example.com has had cannot be read: the key's hash has ") {
		t.Errorf("got %v", err)
	}
	st.Close()
	w := newWorld(t, "a.example.com")
	st = must(OpenStore(path))
	defer st.Close()
	srv := must(New(w.cfg, w.machine(), w.clock, testLog(w)))
	srv.UseStore(st)
	if err := srv.startSchedules(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot read which keys the agents have had: a key that c.example.com") || !strings.Contains(err.Error(), "restore FILE") {
		t.Errorf("a server that does not know which keys are out starts: %v", err)
	}
}

// The database of a server from before takes the new table, and is refused by that server from then on. One of a later server is not touched.
func TestFormats(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	must(OpenStore(path)).Close()
	db := must(sql.Open("sqlite", path))
	defer db.Close()
	do := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	format := func() (f string) {
		t.Helper()
		if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'format'`).Scan(&f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if got := format(); got != "2" {
		t.Errorf("a new database has format %s", got)
	}
	do(`DROP TABLE agent_keys`)
	do(`UPDATE meta SET value = '1'`)
	must(OpenStore(path)).Close()
	if got := format(); got != "2" {
		t.Errorf("an older one has format %s afterwards", got)
	}
	do(`INSERT INTO agent_keys VALUES ('a.example.com', '` + keys.Hash{1}.String() + `', 1, 0, 0)`)
	do(`DROP TABLE agent_keys`)
	do(`UPDATE meta SET value = '3'`)
	if _, err := OpenStore(path); err == nil || !strings.Contains(err.Error(), "its format is 3, and this Upkeep server knows only 2") {
		t.Errorf("a later one: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'agent_keys'`).Scan(&n); err != nil || n != 0 || format() != "3" {
		t.Errorf("a later server's database was changed: %d, %v", n, err)
	}
}

// The API gives an agent's key, since when the list has it, and when a quarantine put it out.
func TestKeyOnThePage(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.lists("a.example.com", "agent b.example.com none")
	pp.srv.settle = 0
	pp.begins()
	if err := pp.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	agents := func() []AgentInfo {
		t.Helper()
		var got AgentsAnswer
		if _, body := pp.get("GET", "/api/v1/agents", "viewer-token-of-at-least-32-characters"); json.Unmarshal([]byte(body), &got) != nil {
			t.Fatal(body)
		}
		return got.Agents
	}
	at := pp.clock().UnixMilli()
	if got := agents(); !reflect.DeepEqual(*got[0].Key, KeyInfo{Hash: pp.key("a.example.com").Hash(), Since: at}) || got[1].Key != nil || !got[1].NoKey {
		t.Errorf("%+v, %+v", got[0].Key, got[1].Key)
	}
	pp.wait(3600e9)
	pp.quarantines("a.example.com")
	if got := agents()[0].Key; got.Out != at+3600e3 || got.Since != at || !got.Before || got.Newer != nil {
		t.Errorf("in a quarantine: %+v", got)
	}
	old := pp.keys["a.example.com"]
	delete(pp.keys, "a.example.com")
	pp.lists("a.example.com", "agent b.example.com none")
	if code, body := pp.ends("a.example.com", `{"reason":"rebuilt"}`); code != 200 {
		t.Fatal(body)
	}
	newer := pp.keys["a.example.com"].Hash()
	pp.keys["a.example.com"] = old
	pp.wait(3600e9)
	pp.lists("a.example.com", "agent b.example.com none")
	if err := pp.srv.lookAtList(); err != nil {
		t.Fatal(err)
	}
	if got := agents()[0].Key; got.Out != at+3600e3 || got.Before || got.Newer == nil || *got.Newer != (setup.Newer{Key: newer, Until: at + 7200e3}) {
		t.Errorf("once the old list is back: %+v", got)
	}

	// After a second break-in there are two keys that are out, and each has its own that belongs in the list, or none.
	list := func(k *keys.Key) {
		t.Helper()
		pp.wait(3600e9)
		pp.keys["a.example.com"] = k
		pp.lists("a.example.com", "agent b.example.com none")
		must(0, pp.srv.lookAtList())
	}
	second, third := newKey(t, keys.Agent, "a.example.com"), newKey(t, keys.Agent, "a.example.com")
	list(second)
	pp.quarantines("a.example.com")
	list(third)
	if code, body := pp.ends("a.example.com", `{"reason":"rebuilt again"}`); code != 200 {
		t.Fatal(body)
	}
	list(second)
	if got := agents()[0].Key; got.Hash != second.Hash() || got.Newer == nil || got.Newer.Key != third.Hash() {
		t.Errorf("the second one is back: %+v, not in place of %s", got, third.Hash().Short())
	}
	list(third)
	pp.wait(3600e9)
	pp.lists("agent b.example.com none")
	must(0, pp.srv.lookAtList())
	list(second)
	if got := agents()[0].Key; got.Hash != second.Hash() || got.Out == 0 || got.Newer != nil {
		t.Errorf("the second one is back after the agent had left: %+v", got)
	}
	list(third)
	list(old)
	if got := agents()[0].Key; got.Hash != old.Hash() || got.Newer == nil || got.Newer.Key != third.Hash() {
		t.Errorf("the first one is back: %+v", got)
	}
}

// During a quarantine an agent can connect with its old key, though nothing that it says counts. When the quarantine ends with another key, that
// connection ends too, and not only its stream.
func TestEndOfAQuarantineEndsTheOldConnection(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	w.srv.settle = 0
	old := w.key("a.example.com")
	w.quarantines("a.example.com")
	conn := w.conn(old)
	conn.Connect()
	var c *agentConn
	for range 200 {
		w.srv.mu.Lock()
		c = w.srv.conns["a.example.com"]
		w.srv.mu.Unlock()
		if c != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c == nil {
		t.Fatal("it does not connect")
	}
	if code, body := w.ends("a.example.com", `{"reason":"a false alarm","same_key":true}`); code != 200 || c.ctx.Err() != nil {
		t.Fatalf("a connection with the key that comes back has ended: %d %s, %v", code, body, context.Cause(c.ctx))
	}
	w.quarantines("a.example.com")
	conn2 := w.conn(old)
	conn2.Connect()
	for range 200 {
		w.srv.mu.Lock()
		c = w.srv.conns["a.example.com"]
		w.srv.mu.Unlock()
		if c != nil && c.ctx.Err() == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The list gets another key and the old one again before the server looks: only the end itself can tell.
	w.srv.mu.Lock()
	w.srv.pairs["a.example.com"] = append(w.srv.pairs["a.example.com"], Pair{Key: keys.Hash{1}, Since: 1, Gone: 2})
	w.srv.mu.Unlock()
	if err := w.srv.holdAndKeep("a.example.com", func(h *Held) ([]keys.Hash, error) { h.Quarantined = nil; return []keys.Hash{{1}}, nil }); err != nil {
		t.Fatal(err)
	}
	if err := context.Cause(c.ctx); err == nil || err.Error() != "a quarantine put its key out" {
		t.Errorf("the connection with the old key: %v", err)
	}
	// Nor does a stream begin that was let in just before the end.
	if w.srv.open(t.Context(), &agentConn{name: c.name, key: c.key, ctx: t.Context()}, &upkeepv1.Hello{}) != nil {
		t.Error("a stream with the old key begins after the end")
	}
	if err := endedBy(t.Context()); status.Code(err) != codes.Unavailable { // its connection may not have heard why yet
		t.Errorf("it is told %v", err)
	}
}

// The list stays as it is from the server's look at it until the quarantine has ended: somebody else's look waits.
func TestEndOfAQuarantineHoldsTheList(t *testing.T) {
	w := newWorld(t, "a.example.com")
	w.start()
	w.srv.settle = 0
	w.quarantines("a.example.com")
	w.srv.listing.Lock() // as another look has it
	done := make(chan int)
	go func() {
		code, _ := w.ends("a.example.com", `{"reason":"x","same_key":true}`)
		done <- code
	}()
	select {
	case code := <-done:
		t.Errorf("it ended while somebody looked at the list: %d", code)
	case <-time.After(100 * time.Millisecond):
		w.srv.listing.Unlock()
		if code := <-done; code != 200 {
			t.Errorf("after that: %d", code)
		}
	}
	w.quarantines("a.example.com")
	w.srv.holding.Lock() // the end has looked at the list, and gets no further
	go func() {
		code, _ := w.ends("a.example.com", `{"reason":"x","same_key":true}`)
		done <- code
	}()
	held := 0 // times in a row
	for range 200 {
		if held++; w.srv.listing.TryLock() {
			w.srv.listing.Unlock()
			held = 0
		}
		if held == 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.srv.holding.Unlock()
	if code := <-done; held != 5 || code != 200 {
		t.Errorf("somebody else can look at the list in the middle of the end: %d", code)
	}
}

// The server tries again by itself to write down what it could not.
func TestKeysAreWrittenDownLater(t *testing.T) {
	w := newWorld(t, "a.example.com", "b.example.com")
	disk := &noPairs{Store: NewMemoryStore()}
	srv := must(New(w.cfg, w.machine(), w.clock, testLog(w)))
	srv.UseStore(disk)
	srv.every, srv.settle, w.srv, w.store = 10*time.Millisecond, 0, srv, disk
	srv.firstList(map[string]Held{}, map[string][]Pair{}, true)
	disk.full = true
	w.lists("b.example.com")
	w.looks()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	disk.full = false
	go func() { srv.watch(ctx); close(ended) }()
	defer func() { stop(); <-ended }()
	for range 500 {
		if kept, _ := disk.Pairs(); len(kept["a.example.com"]) == 1 && kept["a.example.com"][0].Gone != 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("which key left the list is never written down")
}

// The key that belongs in the list is the one that it has, or that it lost as the old one came back. If the agent had left it meanwhile, none is.
func TestNewerKey(t *testing.T) {
	k := func(n byte, since, gone, out int64) Pair {
		return Pair{Key: keys.Hash{n}, Since: since, Gone: gone, Out: out}
	}
	for _, c := range []struct {
		want  byte
		pairs []Pair
	}{
		{0, []Pair{k(1, 5, 0, 9), k(2, 2, 6, 9), k(3, 3, 4, 0)}},
		{0, []Pair{k(1, 5, 7, 2), k(2, 2, 5, 0)}}, // the old one had been back once, and then the agent left the list
		{3, []Pair{k(1, 8, 0, 9), k(2, 2, 6, 0), k(3, 3, 8, 0), k(4, 4, 7, 0)}},
		{4, []Pair{k(4, 4, 0, 0), k(1, 1, 5, 9), k(3, 3, 8, 0)}},
		{5, []Pair{k(1, 5, 7, 2), k(2, 2, 5, 0), k(5, 7, 0, 0)}},                // it had been back, and a file that the server has not read has it again
		{6, []Pair{k(1, 8, 0, 9), k(2, 2, 8, 0), k(6, 3, 8, 0), k(4, 1, 8, 0)}}, // a restore had several leave in one look
	} {
		for range 2 {
			for _, o := range putOutOf("a", c.pairs, nil) {
				if got := o.Newer; (got == nil) != (c.want == 0) || got != nil && got.Key != (keys.Hash{c.want}) {
					t.Errorf("of %v: %v, not %d", c.pairs, got, c.want)
				}
			}
			slices.Reverse(c.pairs)
		}
	}
}

// A key that a quarantine put out is out under each name: whoever may have it needs only a line that somebody wrote by mistake.
func TestKeyUnderAnotherName(t *testing.T) {
	const a, b, c = "a.example.com", "b.example.com", "c.example.com"
	w := newWorld(t, a, b)
	w.store = openStore(t)
	w.start()
	old := w.key(a)
	as := func(name string) *keys.Key { return &keys.Key{Kind: keys.Agent, Name: name, Main: old.Main} }
	try := func(name string) string {
		t.Helper()
		s, err := w.dial(as(name))
		if err == nil {
			err = s.Send(hello(name))
		}
		if err == nil {
			if m, got := s.Recv(); got == nil && m.GetWelcome() != nil {
				return "welcome"
			} else if got != nil {
				err = got
			}
		}
		return ended(t, s, err).Message()
	}
	lists := func(lines ...string) {
		t.Helper()
		w.lists(lines...)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
	}
	info := func(name string) *AgentInfo {
		t.Helper()
		i := &AgentInfo{Name: name}
		w.srv.status(i, "")
		return i
	}
	both := []string{a, b, "agent " + c + " " + old.Hash().String()}

	// One key for two names: a quarantine of one ends the other's connection too.
	lists(both...)
	stream := w.connect(c, as(c))
	if code, body := w.quarantines(a); code != 200 {
		t.Fatal(code, body)
	}
	if why := ended(t, stream, nil); why.Message() != "a quarantine put its key out" || !strings.Contains(w.logs.String(), c+": the quarantine of "+a+" put its key out, so the Upkeep server refuses it") {
		t.Errorf("c's stream: %v; the log: %s", why, w.logs.String())
	}
	const refused = "a quarantine on the Upkeep server put this machine's key out"
	if got := try(c); !strings.Contains(got, refused) {
		t.Errorf("while a is quarantined, c hears %q", got)
	}
	if k := info(c).Key; k.Of != a || k.Out != w.clock().UnixMilli() || k.Before {
		t.Errorf("c's key: %+v", k)
	}
	if k := info(a).Key; k.Of != "" || !k.Before {
		t.Errorf("a's key: %+v", k)
	}
	says := "the list of machines has a key for it, " + old.Hash().Short() + ", that a quarantine of " + a + " put out on "
	if got := w.srv.putOutInList(); len(got) != 1 || !strings.HasPrefix(got[0], "the Upkeep server refuses "+c+": "+says) {
		t.Errorf("of the list it says %q", got)
	}
	// Nobody can say of it that nobody else has it, but of a's.
	if code, body := w.quarantines(c); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := w.ends(c, `{"reason":"x","same_key":true}`); code != 409 || !strings.Contains(body, "that a quarantine of "+a+" put out on ") ||
		!strings.Contains(body, ". It stays out. Put in the line that sudo upkeep-agent key prints on that machine. If that has the same key, the machine needs another key, and its new line has to be in the list.") {
		t.Errorf("c's quarantine: %d %s", code, body)
	}
	if k := info(c).Key; k.Of != a || k.Before {
		t.Errorf("c's key while it is quarantined: %+v", k)
	}

	// If the same key is out for c itself too, once c is not quarantined, that is what is said.
	w.srv.mu.Lock()
	w.srv.held[c], w.srv.outs = Held{}, nil
	w.srv.mu.Unlock()
	if k := info(c).Key; k.Of != "" || k.Out == 0 {
		t.Errorf("c's key, which c's own quarantine put out: %+v", k)
	}
	w.srv.mu.Lock()
	w.srv.held[c], w.srv.outs = Held{Quarantined: &Action{At: w.clock().UnixMilli(), By: "kabs", Reason: "x"}, Before: old.Hash().String()}, nil
	w.srv.mu.Unlock()

	// The same once a has another key, or no line any more, and after a restart.
	w.keys[a] = nil
	lists(a, b)
	if code, body := w.ends(c, `{"reason":"gone"}`); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := w.ends(a, `{"reason":"rebuilt"}`); code != 200 {
		t.Fatal(code, body)
	}
	w.connect(a)
	from := len(w.inFeed())
	lists(b, "agent d.example.com "+old.Hash().String())
	if got := try("d.example.com"); !strings.Contains(got, refused) {
		t.Errorf("under a new name it hears %q", got)
	}
	if got := strings.Join(w.inFeed()[from:], "\n"); !strings.Contains(got, "d.example.com: root on the server's machine put the agent in the list of machines, with the key "+old.Hash().Short()+". A quarantine of ") ||
		!strings.Contains(got, ", so the Upkeep server refuses it") {
		t.Errorf("Activity says %s", got)
	}
	w.start() // another server, on the same store
	if got := try("d.example.com"); !strings.Contains(got, refused) {
		t.Errorf("after a restart it hears %q", got)
	}
}

// Another machine's line had this one's key by mistake. A quarantine of that machine cuts this one off too, and says so. The end of a false alarm
// lets both in again, and any other end neither.
func TestQuarantineOfAKeyOfTwo(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	for _, c := range []struct {
		name, key string // what the list has for b when it is quarantined
		same      bool
	}{{"the line was put right, and it is a false alarm", "", true}, {"the line was put right", "", false}, {"it still has the key, and it is a false alarm", "a", true}} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, a, b)
			w.store = openStore(t)
			lists := func(b string) {
				t.Helper()
				w.lists(a, "agent c.example.com none", b)
				if w.srv == nil {
					return
				} else if err := w.looks(); err != nil {
					t.Fatal(err)
				}
			}
			with := func(name string) string { return "agent " + b + " " + w.key(name).Hash().String() }
			w.start()
			lists(with(a))
			if c.key == "" {
				lists(with(b))
			}
			stream := w.connect(a)
			if code, body := w.quarantines(b); code != 200 || body != `{"also":["a.example.com"],"quarantined":true}` {
				t.Fatal(code, body)
			}
			ended(t, stream, nil)
			if es := must(w.store.Entries(t.Context(), EntryQuery{Agent: a, Kinds: []string{actConnection}, Limit: 50})); !slices.ContainsFunc(es, func(e Entry) bool {
				return e.Text == "the quarantine of b.example.com put its key out, so the Upkeep server refuses it"
			}) {
				t.Errorf("Activity has of a %+v", es)
			}
			i := &AgentInfo{Name: a}
			if w.srv.status(i, ""); i.Key.Of != b {
				t.Errorf("a's key: %+v", i.Key)
			}
			if c.same {
				code, body := w.ends(b, `{"reason":"a false alarm","same_key":true}`)
				if code != 200 || !strings.Contains(body, `"also":["a.example.com"]`) || !strings.Contains(w.logs.String(), ", and a.example.com may connect again too") {
					t.Fatal(code, body, w.logs.String())
				}
				w.connect(a)
				w.start()
				w.connect(a)
				return
			}
			w.keys[b] = nil
			lists(with(b))
			if code, body := w.ends(b, `{"reason":"rebuilt"}`); code != 200 || strings.Contains(body, "also") {
				t.Fatal(code, body)
			}
			s, err := w.dial(w.key(a))
			if err == nil {
				err = s.Send(hello(a))
			}
			if got := ended(t, s, err).Message(); !strings.Contains(got, "put this machine's key out") {
				t.Errorf("a hears %q", got)
			}
		})
	}
}

// Whoever is said to be cut off or let in again is, also when two quarantines put out the same key.
func TestTwoQuarantinesOfOneKey(t *testing.T) {
	const a, b, c, d = "a.example.com", "b.example.com", "c.example.com", "d.example.com"
	w := newWorld(t, a, b, c, d)
	w.store = openStore(t)
	w.start()
	for _, wrong := range []string{a, c} { // both have had b's key in their line
		var lines []string
		for _, name := range []string{a, b, c, d} {
			lines = append(lines, "agent "+name+" "+w.key(name).Hash().String())
			if name == wrong {
				lines[len(lines)-1] = "agent " + name + " " + w.key(b).Hash().String()
			}
		}
		w.lists(lines...)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
	}
	w.lists(a, b, c, d)
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	const falseAlarm, bToo, alone = `{"reason":"a false alarm","same_key":true}`, `"also":["b.example.com"]`, `{"quarantined":true}`
	for _, x := range []struct {
		what  func(string) (int, string)
		agent string
		also  bool
	}{
		{w.quarantines, a, true},
		{w.quarantines, d, false}, // which never had it
		{w.quarantines, c, true},
		{func(agent string) (int, string) { return w.ends(agent, falseAlarm) }, a, false}, // c's still has it out
		{func(agent string) (int, string) { return w.ends(agent, falseAlarm) }, c, true},
	} {
		w.wait(time.Second)
		i := &AgentInfo{Name: x.agent}
		if w.srv.status(i, ""); i.Quarantined != nil && slices.Equal(i.Key.Also, []string{b}) != x.also {
			t.Errorf("before %s's end: %+v", x.agent, i.Key)
		}
		if code, body := x.what(x.agent); code != 200 || strings.Contains(body, bToo) != x.also || !x.also && strings.Contains(body, "also") {
			t.Fatalf("%s: %d %s", x.agent, code, body)
		}
	}
	w.connect(b)
	w.connect(a)

	// Nor is one named that is quarantined itself.
	w.wait(time.Second)
	for _, agent := range []string{a, b} {
		if code, body := w.quarantines(agent); code != 200 {
			t.Fatal(code, body)
		}
		w.wait(time.Second)
	}
	if code, body := w.ends(a, falseAlarm); code != 200 || strings.Contains(body, "also") {
		t.Errorf("while b is quarantined: %d %s", code, body)
	}
	// Nor if it got its key only then, which so is not one that its own quarantine put out.
	w.keys[b] = nil
	for _, line := range []string{"agent " + a + " " + w.key(b).Hash().String(), a} {
		w.wait(time.Second)
		w.lists(line, b, c, d)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
	}
	w.wait(time.Second)
	if code, body := w.quarantines(a); code != 200 || !strings.Contains(body, bToo) {
		t.Fatal(code, body)
	}
	if code, body := w.ends(a, falseAlarm); code != 200 || strings.Contains(body, "also") {
		t.Errorf("while b is quarantined, with another key: %d %s", code, body)
	}
}

// The list may change just before a quarantine, or be one that cannot be used then: a connection with a key that the next look puts out ends too.
func TestQuarantineBeforeTheNextLook(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	for _, way := range []string{"before", "after", "on a full disk"} {
		t.Run(way, func(t *testing.T) {
			w := newWorld(t, a, b)
			w.store = &fullDisk{Store: NewMemoryStore(), full: way == "on a full disk"}
			w.start()
			stream := w.connect(b)
			wrong := "agent " + a + " " + w.key(b).Hash().String()
			if way == "after" {
				w.write("machines", nil)
			} else {
				w.lists(wrong, b)
			}
			code, body := w.quarantines(a)
			switch way {
			case "before":
				if code != 200 || !strings.Contains(body, `"also":["b.example.com"]`) {
					t.Errorf("%d %s", code, body)
				}
			case "on a full disk":
				if code != http.StatusInsufficientStorage || !strings.Contains(body, "quarantine it again. b.example.com had the same key, so the Upkeep server refuses that there too") {
					t.Errorf("%d %s", code, body)
				}
			default:
				if code != 200 || strings.Contains(body, "also") {
					t.Errorf("%d %s", code, body)
				}
				w.lists(wrong, b)
				if err := w.looks(); err != nil {
					t.Fatal(err)
				}
			}
			if why := ended(t, stream, nil); why.Message() != b+": a quarantine put its key out" && why.Message() != "a quarantine put its key out" {
				t.Errorf("b's stream: %v", why)
			}
			if l := w.logs.String(); !strings.Contains(l, b+": the list of machines has a key for it, ") || !strings.Contains(l, ", that a quarantine of a.example.com put out on ") {
				t.Errorf("the log: %s", l)
			}
		})
	}
}

// A false alarm over a machine whose line had another one's key: once its own line is there, nobody says to put the wrong one back.
func TestWrongLineIsNotTheNewerOne(t *testing.T) {
	const a, b = "a.example.com", "b.example.com"
	w := newWorld(t, a, b)
	w.store = openStore(t)
	w.start()
	lists := func(lines ...string) {
		t.Helper()
		w.wait(time.Second)
		w.lists(lines...)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
	}
	lists(a, b)
	lists(a, "agent "+b+" "+w.key(a).Hash().String())
	w.wait(time.Second)
	if code, body := w.quarantines(b); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := w.ends(b, `{"reason":"a false alarm","same_key":true}`); code != 200 {
		t.Fatal(code, body)
	}
	lists(a, b)
	i := &AgentInfo{Name: b}
	if w.srv.status(i, ""); i.Key.Out == 0 || i.Key.Newer != nil {
		t.Errorf("b's key: %+v", i.Key)
	}
	if got := w.srv.putOutInList(); len(got) != 1 || !strings.Contains(got[0], "Else it needs another key: sudo upkeep-agent key --new") {
		t.Errorf("of the list it says %q", got)
	}
	w.connect(a)
	// While it is quarantined again, too.
	if code, body := w.quarantines(b); code != 200 {
		t.Fatal(code, body)
	}
	lists(a, "agent "+b+" none")
	lists(a, b)
	if code, body := w.ends(b, `{"reason":"x"}`); code != 409 || strings.Contains(body, w.key(a).Hash().Short()) {
		t.Errorf("%d %s", code, body)
	}
}

// The end of a false alarm lets in nobody who got such a key only during the quarantine, and says which quarantine to end first.
func TestFalseAlarmOfWhom(t *testing.T) {
	t.Run("lines that change meanwhile", func(t *testing.T) { // the other one's end is refused then, so nobody is sent there
		const a, b = "a.example.com", "b.example.com"
		w := newWorld(t, a, b)
		w.store = openStore(t)
		w.start()
		both := []string{a, "agent " + b + " " + w.key(a).Hash().String()}
		for _, lines := range [][]string{both, {a, b}} { // b's line is put right only once both are quarantined
			w.wait(time.Second)
			w.lists(lines...)
			if err := w.looks(); err != nil {
				t.Fatal(err)
			}
			for _, agent := range []string{a, b} {
				w.quarantines(agent)
				w.wait(time.Second)
			}
			code, body := w.ends(a, `{"reason":"a false alarm","same_key":true}`)
			if code != 409 || !strings.Contains(body, "that a quarantine of b.example.com put out on ") || strings.Contains(body, "end that one first") {
				t.Errorf("a's end: %d %s", code, body)
			}
		}
	})

	const a, b, c = "a.example.com", "b.example.com", "c.example.com"
	const falseAlarm = `{"reason":"a false alarm","same_key":true}`
	w := newWorld(t, a, b, c)
	w.store = openStore(t)
	w.start()
	old := w.key(a).Hash().String()
	w.keys[a] = nil
	w.wait(time.Second)
	w.lists(a, b, c)
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	w.wait(time.Second)
	if code, body := w.quarantines(a); code != 200 {
		t.Fatal(code, body)
	}
	w.wait(time.Second)
	w.lists(a, "agent "+b+" "+old, c)
	if err := w.looks(); err != nil {
		t.Fatal(err)
	}
	if code, body := w.quarantines(b); code != 200 {
		t.Fatal(code, body)
	}
	const first = "If that was a false alarm too, end that one first, with the same key. Else it stays out. Put in the line"
	key := func(agent string) *KeyInfo {
		i := &AgentInfo{Name: agent}
		w.srv.status(i, "")
		return i.Key
	}
	if code, body := w.ends(b, falseAlarm); code != 409 || !strings.Contains(body, "that a quarantine of a.example.com put out on ") || strings.Contains(body, first) || key(b).First {
		t.Errorf("b's end, while a's goes on, which does not let that key in: %d %s", code, body)
	}
	if code, body := w.ends(a, falseAlarm); code != 200 || strings.Contains(body, "also") {
		t.Errorf("a's end: %d %s", code, body)
	}
	if code, body := w.ends(b, falseAlarm); code != 409 || !strings.Contains(body, "that a quarantine of a.example.com put out on ") {
		t.Errorf("b's end, after a's: %d %s", code, body)
	}

	// b's line had a's key and was put right. Then a's quarantine can only end after b's.
	w = newWorld(t, a, b)
	w.store = openStore(t)
	w.start()
	for _, line := range []string{"agent " + b + " " + w.key(a).Hash().String(), b} {
		w.wait(time.Second)
		w.lists(a, line)
		if err := w.looks(); err != nil {
			t.Fatal(err)
		}
	}
	for _, agent := range []string{b, a} {
		w.wait(time.Second)
		if code, body := w.quarantines(agent); code != 200 {
			t.Fatal(code, body)
		}
	}
	if k := key(a); k.Of != b || !k.First || k.Before {
		t.Errorf("a's key: %+v", k)
	}
	if code, body := w.ends(a, falseAlarm); code != 409 || !strings.Contains(body, first) {
		t.Errorf("a's end, while b's goes on: %d %s", code, body)
	}
	for _, agent := range []string{b, a} {
		if k := key(agent); !k.Before || k.Also != nil {
			t.Errorf("%s's key: %+v", agent, k)
		}
		if code, body := w.ends(agent, falseAlarm); code != 200 || strings.Contains(body, "also") {
			t.Errorf("%s's end: %d %s", agent, code, body)
		}
		w.connect(agent)
	}
}

// Nobody is sent to another quarantine first if that leads nowhere.
func TestEndsFirstLeadsOut(t *testing.T) {
	const a, b, c = "a.example.com", "b.example.com", "c.example.com"
	line := func(w *world, name, key string) string { return "agent " + name + " " + w.key(key).Hash().String() }
	for _, x := range []struct {
		name  string
		wrong func(w *world) []string // the list before it was put right
		first []string                // who is quarantined before a
		ends  []string                // which of those end for good, before a is quarantined
		says  bool
	}{
		{"b's line had a's key", func(w *world) []string { return []string{a, line(w, b, a), c} }, []string{b}, nil, true},
		{"the two were swapped, so each waits for the other", func(w *world) []string { return []string{line(w, a, b), line(w, b, a), c} }, []string{b}, nil, false},
		{"b waits for c itself", func(w *world) []string { return []string{a, line(w, b, a), line(w, c, b)} }, []string{b, c}, nil, false},
		{"b's and c's lines had it", func(w *world) []string { return []string{a, line(w, b, a), line(w, c, a)} }, []string{b, c}, nil, true},
		{"c's quarantine has put it out for good", func(w *world) []string { return []string{a, line(w, b, a), line(w, c, a)} }, []string{c, b}, []string{c}, false},
	} {
		t.Run(x.name, func(t *testing.T) {
			w := newWorld(t, a, b, c)
			w.store = openStore(t)
			w.start()
			lists := func(lines ...string) {
				t.Helper()
				w.wait(time.Second)
				w.lists(lines...)
				if err := w.looks(); err != nil {
					t.Fatal(err)
				}
			}
			lists(x.wrong(w)...)
			lists(a, b, c)
			for _, agent := range x.first {
				w.wait(time.Second)
				if code, body := w.quarantines(agent); code != 200 {
					t.Fatal(code, body)
				}
				if slices.Contains(x.ends, agent) {
					w.keys[agent] = nil
					lists(a, b, c)
					if code, body := w.ends(agent, `{"reason":"rebuilt"}`); code != 200 {
						t.Fatal(code, body)
					}
				}
			}
			w.wait(time.Second)
			if code, body := w.quarantines(a); code != 200 {
				t.Fatal(code, body)
			}
			i := &AgentInfo{Name: a}
			w.srv.status(i, "")
			code, body := w.ends(a, `{"reason":"a false alarm","same_key":true}`)
			if code != 409 || i.Key.First != x.says || strings.Contains(body, "end that one first") != x.says {
				t.Fatalf("%+v; %d %s", i.Key, code, body)
			}
			if !x.says {
				return
			}
			for _, agent := range append(slices.Clone(x.first), a) {
				if code, body := w.ends(agent, `{"reason":"a false alarm","same_key":true}`); code != 200 {
					t.Errorf("the end of %s: %d %s", agent, code, body)
				}
			}
			w.connect(a)
		})
	}
}
