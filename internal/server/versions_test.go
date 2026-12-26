package server

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

func sumOf(file string) []byte {
	sum := sha256.Sum256([]byte(file))
	return sum[:]
}

// A run's page gets the config that the run began with, today's, and for one that did not pass that of the last run before it that did. Where
// the server does not have one, it says why, and never takes another for it.
func TestConfigOfARun(t *testing.T) {
	const a = asideAgent
	sqlite, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlite.Close() })
	for name, st := range map[string]Store{"memory": NewMemoryStore(), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			pp := newPeople(t, a)
			pp.srv.UseStore(st)
			sess := &session{name: a, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 99)}
			var heard int64
			says := func(c *upkeepv1.AgentConfig) {
				pp.wait(time.Second)
				heard = pp.clock().UnixMilli()
				c.BootTimeoutMs = 1000
				pp.srv.heard(a, &upkeepv1.Hello{Version: "9", Config: c})
			}
			has := func(file string) { says(&upkeepv1.AgentConfig{File: file, FileSha256: sumOf(file)}) }
			began, at := map[string]int64{}, pp.clock().UnixMilli()-1_000_000
			sends := func(run string, hash []byte, result, unblocks string) {
				t.Helper()
				for i, m := range ran(began[run], result, unblocks) { // in two batches, as from a run that goes on
					if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: uint64(i + 1), BeganMs: began[run], ConfigSha256: hash, Msgs: []*upkeepv1.RunMsg{m}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			begins := func(run string, hash []byte, result, unblocks string) {
				t.Helper()
				at += 1000
				began[run] = at
				sends(run, hash, result, unblocks)
			}
			is := func(run string, ran, now ConfigVersion, passed *PassedConfig) {
				t.Helper()
				got := ask[RunConfigAnswer](t, pp, "/agents/"+a+"/runs/"+run+"/config", nil)
				if want := (LastConfig{now, heard}); got.ConfigVersion != ran || got.Now != want {
					t.Errorf("%s: %+v, now %+v\nwant %+v, now %+v", run, got.ConfigVersion, got.Now, ran, want)
				}
				if p := got.Passed; (p == nil) != (passed == nil) || p != nil && *p != *passed {
					t.Errorf("%s: the one that passed is %+v, want %+v", run, p, passed)
				}
			}
			ver := func(file string) ConfigVersion {
				return ConfigVersion{SHA256: configHash(sumOf(file)), File: strings.ReplaceAll(file, "\u202e", "?")}
			}
			same := func(file string) ConfigVersion { return ConfigVersion{SHA256: configHash(sumOf(file))} }
			but := func(file, why string) ConfigVersion { return ConfigVersion{SHA256: configHash(sumOf(file)), Why: why} }
			passed := func(run string, v ConfigVersion) *PassedConfig { return &PassedConfig{run, v} }

			const one, two, never = "jobs: one\n", "jobs: two\u202e\n", "jobs: never sent\n" // two would turn the text round
			long := strings.Repeat("#", link.MaxConfigFile+1)
			unsaid := ConfigVersion{Why: whyUnsaid}
			begins("old-1", nil, "succeeded", "") // the agent has not connected since
			is("old-1", unsaid, ConfigVersion{Why: "the Upkeep server has nothing of " + a + "'s config: it has not connected since the Upkeep server started to keep that"}, nil)
			has(one)
			begins("patch-1", sumOf(one), "succeeded", "")
			is("patch-1", ver(one), same(one), nil)
			has(two)
			begins("other-9", sumOf(two), "succeeded", "") // another job
			begins("patch-2", sumOf(two), "failed", "")
			begins("patch-3", sumOf(two), "succeeded", "patch-2") // only unblocks the agent
			begins("patch-4", sumOf(two), "aborted", "")
			is("patch-1", ver(one), ver(two), nil)
			is("patch-2", ver(two), same(two), passed("patch-1", ver(one)))
			is("patch-4", ver(two), same(two), passed("patch-1", ver(one)))
			begins("patch-5", sumOf(two), "", "") // it goes on

			// Its messages come after the agent has another config: one that the server had, or one that it never got.
			says(&upkeepv1.AgentConfig{FileSha256: sumOf(long)})
			begins("patch-6", sumOf(one), "failed", "")
			begins("patch-7", sumOf(never), "nothing to do", "")
			begins("patch-8", sumOf(long), "failed", "")
			begins("patch-9", nil, "failed", "")
			noText := but(long, "the file is longer than 64 KiB, so the agent did not send it")
			gone := but(never, "the Upkeep server does not have this version of the file: it never got it, or did not keep it")
			is("patch-5", ver(two), noText, nil)
			is("patch-6", ver(one), noText, passed("patch-1", same(one)))
			is("patch-7", gone, noText, nil)
			is("patch-8", noText, noText, passed("patch-7", gone))
			is("patch-9", unsaid, noText, passed("patch-7", gone))

			// What an agent says later of a run that has ended, or of a version, changes neither.
			sends("patch-9", sumOf(one), "failed", "")
			sends("patch-6", sumOf(two), "failed", "")
			begins("patch-10", []byte("short"), "failed", "")
			says(&upkeepv1.AgentConfig{File: "jobs: forged\n", FileSha256: sumOf(one)})
			is("patch-1", ver(one), same(one), nil)
			is("patch-6", ver(one), same(one), passed("patch-1", same(one)))
			is("patch-9", unsaid, ver(one), passed("patch-7", gone))
			is("patch-10", unsaid, ver(one), passed("patch-7", gone))
			says(&upkeepv1.AgentConfig{File: "jobs: forged\n", FileSha256: sumOf(never)})
			is("patch-7", gone, gone, nil)
			if want := "has the hash " + configHash(sumOf(never)) + ", and sent one that has another"; !strings.Contains(pp.logs.String(), want) {
				t.Errorf("the log does not say of a false text that it %s", want)
			}
			has(never) // the agent has it at last
			is("patch-7", ver(never), same(never), nil)
			says(&upkeepv1.AgentConfig{FileSha256: sumOf(two)}) // it sent that text once
			is("patch-2", ver(two), same(two), passed("patch-1", ver(one)))

			// The server had an older version when the run began.
			at += 1000
			for i, m := range ran(at, "failed", "") {
				if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: "patch-11", First: uint64(i + 1), BeganMs: at, ConfigSha256: [][]byte{nil, sumOf(two)}[min(i, 1)], Msgs: []*upkeepv1.RunMsg{m}}); err != nil {
					t.Fatal(err)
				}
			}
			is("patch-11", ver(two), same(two), passed("patch-7", ver(never)))

			// The first that it says of a run counts, and nothing after the run's end.
			at += 1000
			late := func(run string, n uint64, began int64, hash []byte, m *upkeepv1.RunMsg) {
				t.Helper()
				if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: n, BeganMs: began, ConfigSha256: hash, Msgs: []*upkeepv1.RunMsg{m}}); err != nil {
					t.Fatal(err)
				}
			}
			for i, m := range ran(at, "failed", "") {
				late("patch-12", uint64(i+1), at, [][]byte{sumOf(one), sumOf(two)}[min(i, 1)], m)
			}
			late("patch-9", 3, began["patch-9"], sumOf(one), event(began["patch-9"]+2, "more", ""))
			for run, want := range map[string]string{"patch-12": configHash(sumOf(one)), "patch-9": ""} {
				if hash, err := st.VersionOf(a, run); hash != want || err != nil {
					t.Errorf("%s began with %q, want %q: %v", run, hash, want, err)
				}
			}

			// What the agent has now, when it does not say it, is not what it had last.
			says(&upkeepv1.AgentConfig{File: two})
			is("patch-2", ver(two), unsaid, passed("patch-1", ver(one)))
			says(&upkeepv1.AgentConfig{TooMany: true, FileSha256: sumOf(two)})
			heard = 0
			is("patch-2", ver(two), ConfigVersion{Why: "the Upkeep server has nothing of " + a + "'s config: it has more than 256 jobs or members, or 1024 steps, and does not tell the Upkeep server of them"},
				passed("patch-1", ver(one)))

			if _, err := st.Born(a, "patch-1", 77, 77, true, true); err != nil { // another run takes its name
				t.Fatal(err)
			}
			for run, want := range map[string]string{"patch-1": "", "patch-1.1": configHash(sumOf(one))} {
				if hash, err := st.VersionOf(a, run); hash != want || err != nil {
					t.Errorf("%s began with %q, want %q: %v", run, hash, want, err)
				}
			}

			for _, bad := range []string{"/agents/" + a + "/runs/patch-99/config", "/agents/z.example.com/runs/patch-1/config"} {
				if resp, body := pp.get("GET", "/api/v1"+bad, opToken); resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s: %s %s", bad, resp.Status, body)
				}
			}
		})
	}
}

// An agent that somebody broke into can bring other configs and other runs, and what its older runs show stays.
func TestConfigsOfABrokenAgent(t *testing.T) {
	const a = asideAgent
	sqlite, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlite.Close() })
	for name, st := range map[string]Store{"memory": NewMemoryStore(), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			pp := newPeople(t, a)
			pp.srv.UseStore(st)
			sess := &session{name: a, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 9999)}
			has := func(file string) {
				pp.srv.heard(a, &upkeepv1.Hello{Version: "9", Config: &upkeepv1.AgentConfig{BootTimeoutMs: 1000, File: file, FileSha256: sumOf(file)}})
			}
			begins := func(run string, at int64, file, result string) {
				t.Helper()
				if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: 1, BeganMs: at, ConfigSha256: sumOf(file), Msgs: ran(at, result, "")}); err != nil {
					t.Fatal(err)
				}
			}
			passed := func(run string) string {
				t.Helper()
				p := ask[RunConfigAnswer](t, pp, "/agents/"+a+"/runs/"+run+"/config", nil).Passed
				if p == nil {
					return "none"
				}
				return p.Run + " " + p.File
			}
			said := func(what string) (n int) {
				t.Helper()
				for _, e := range ask[ActivityAnswer](t, pp, "/activity", url.Values{"kind": {"connection"}}).Entries {
					if strings.Contains(e.Text, what) {
						n++
					}
				}
				return n
			}

			// Runs that waited for the server come in the order of their names, and not of their time.
			at := pp.clock().UnixMilli() - 1_000_000
			has("one")
			has("two")
			begins("patch-10", at+10_000, "two", "failed")
			begins("patch-9", at, "one", "succeeded")
			if got := passed("patch-10"); got != "patch-9 one" {
				t.Errorf("the one that passed before patch-10: %s", got)
			}
			// One that comes later says that it began before.
			pp.wait(sentTogether + time.Second)
			begins("patch-900", at+9_000, "two", "succeeded")
			if got := passed("patch-10"); got != "patch-9 one" {
				t.Errorf("a run that came later is in its place: %s", got)
			}

			// It cannot push out what the older runs have: not in a day.
			for range 2 * dayConfigs { // to connect again is not to have another one
				has("two")
			}
			for i := range keptConfigs + 50 {
				has(fmt.Sprint("x: ", i))
				begins(fmt.Sprintf("noise-%d", i+1), at+int64(i), fmt.Sprint("x: ", i), "succeeded")
			}
			if got := passed("patch-10"); got != "patch-9 one" {
				t.Errorf("after %d configs in a day: %s", keptConfigs+50, got)
			}
			if n := said("more than 20 new versions of its config"); n != 1 {
				t.Errorf("Activity says %d times that it came with too many", n)
			}
			file := func(run string) (string, string) {
				c := ask[RunConfigAnswer](t, pp, "/agents/"+a+"/runs/"+run+"/config", nil)
				return c.File, c.Why
			}
			if f, why := file("noise-18"); f != "x: 17" || why != "" { // one and two were the first two of the 20
				t.Errorf("the last that is kept: %q, %q", f, why)
			}
			if f, why := file("noise-19"); f != "" || why != whyGone {
				t.Errorf("the first that is not: %q, %q", f, why)
			}
			has("x: 3") // it is not new
			if f, _ := file("noise-4"); f != "x: 3" {
				t.Errorf("one that it had before: %q", f)
			}
			if name == "memory" { // it keeps all
				return
			}
			var last string
			if err := sqlite.db.QueryRow(`SELECT file FROM configs WHERE until = 0`).Scan(&last); err != nil || last != "x: 3" {
				t.Errorf("the last that it had is %q, %v", last, err)
			}
			// In ten days it can, and Activity says so.
			for day := range 10 {
				pp.wait(aDay)
				for i := range 25 {
					has(fmt.Sprint("day: ", day, i))
					begins(fmt.Sprintf("more-%d", 100*day+i+1), pp.clock().UnixMilli(), fmt.Sprint("day: ", day, i), "succeeded")
				}
				if n := said("dropped the oldest that a run began with"); n != max(0, day-8) {
					t.Errorf("day %d: Activity says %d times that it dropped one", day, n)
				}
			}
			if got := passed("patch-10"); got != "patch-9 " {
				t.Errorf("after ten days: %s", got)
			}
		})
	}
}

// The hash and the messages are stored together, or neither is: the agent sends again what was not stored, and then the run may have ended.
func TestConfigIsStoredWithTheMessages(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.Exec(`CREATE TRIGGER full BEFORE UPDATE OF config ON runs BEGIN SELECT RAISE(FAIL, 'database or disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	if upto, err := st.Add("a", "patch-1", 1, ran(5, "failed", ""), "0"); upto != 0 || err == nil {
		t.Errorf("%d messages, %v", upto, err)
	}
	if _, err := st.db.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Add("a", "patch-1", 1, ran(5, "failed", ""), "0"); err != nil {
		t.Fatal(err)
	}
	if hash, err := st.VersionOf("a", "patch-1"); hash != "0" || err != nil {
		t.Errorf("%q, %v", hash, err)
	}
}

// The store keeps so many versions of an agent: first of all its last one, then those that runs have. After a year it drops those that no run
// has, but not by a clock that is years ahead. A run that gets another name keeps its own.
func TestKeptVersions(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	all := func(agent string) (hashes []string) {
		t.Helper()
		rows, err := st.db.Query(`SELECT hash FROM configs WHERE agent = ? ORDER BY CAST(hash AS INTEGER)`, agent)
		must(err)
		defer rows.Close()
		for rows.Next() {
			var h string
			must(rows.Scan(&h))
			hashes = append(hashes, h)
		}
		return hashes
	}
	const a, year = asideAgent, int64(365 * 24 * 60 * 60 * 1000)
	add := func(run string, at int64, hash string) {
		t.Helper()
		_, err := st.Add(a, run, 1, ran(at, "succeeded", ""), hash)
		must(err)
	}
	saves := func(agent, hash, file string, now int64) {
		t.Helper()
		if dropped, err := st.SaveVersion(agent, hash, file, now); dropped || err != nil {
			t.Fatalf("version %s: dropped one that a run has: %v, %v", hash, dropped, err)
		}
	}
	saves("b.example.com", "3", "x", 1) // which goes of the other agent
	saves(a, "0", "", 1)
	saves(a, "0", "its text", 1)
	saves(a, "0", "", 1)
	if file, found, err := st.Version(a, "0"); file != "its text" || !found || err != nil {
		t.Errorf("a text that came once is not kept: %q, %v, %v", file, found, err)
	}
	add("patch-1", 5, "0")
	add("patch-1", 5, "1")                                                         // it began with one
	if _, err := st.Add(a, "patch-1", 3, ran(5, "blocked", ""), "1"); err != nil { // what comes after its end does not change that
		t.Fatal(err)
	}
	for i := range keptConfigs + 9 {
		saves(a, fmt.Sprint(i+1), "x", int64(i+10))
	}
	if got := all(a); len(got) != keptConfigs || got[0] != "0" || got[1] != "11" || !slices.Contains(got, "209") {
		t.Errorf("%d versions: %q", len(got), got)
	}
	if _, err := st.Born(a, "patch-1", 77, 77, true, true); err != nil { // another run takes its name
		t.Fatal(err)
	}
	if hash, err := st.VersionOf(a, "patch-1.1"); err != nil || hash != "0" {
		t.Errorf("a run that got another name has version %q, %v", hash, err)
	}
	saves(a, "11", "x", 300) // it is the last one again
	must(st.ForgetVersions(year * 9))
	if got := all(a); len(got) != keptConfigs {
		t.Errorf("a clock that is years ahead leaves %d versions", len(got))
	}
	add("patch-2", year+100, "12")
	must(st.ForgetVersions(year * 9)) // it is the newest run that counts
	if got := all(a); len(got) != 123 || !slices.Equal(got[:4], []string{"0", "11", "12", "90"}) || !slices.Equal(all("b.example.com"), []string{"3"}) {
		t.Errorf("after a year %d versions: %q", len(got), got)
	}
}

// A database of 0.1.0 has no column for it, and that server goes on with one that has it.
func TestConfigsInAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP INDEX runs_config`, `ALTER TABLE runs DROP COLUMN config`, `DROP TABLE configs`,
		`INSERT INTO runs (agent, run, n, started, ended, result) VALUES ('a', 'patch-1', 1, 1, 2, 'failed')`} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	st.Close()
	for range 2 {
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		if hash, err := st.VersionOf("a", "patch-1"); err != nil || hash != "" {
			t.Errorf("%q, %v", hash, err)
		}
		st.Close()
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO runs (agent, run, n, started) VALUES ('a', 'patch-2', 0, 1)`); err != nil {
		t.Errorf("0.1.0 cannot add a run: %v", err)
	}
}
