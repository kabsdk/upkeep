package server

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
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

// A run's page gets the config that the run began with, today's, and for one that didn't pass that of the last run before it that did. Where
// the server doesn't have one, it says why, and never takes another for it.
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
			ver := func(file string) ConfigVersion { return ConfigVersion{SHA256: configHash(sumOf(file)), File: file} }
			same := func(file string) ConfigVersion { return ConfigVersion{SHA256: configHash(sumOf(file))} }
			but := func(file, why string) ConfigVersion { return ConfigVersion{SHA256: configHash(sumOf(file)), Why: why} }
			passed := func(run string, v ConfigVersion) *PassedConfig { return &PassedConfig{run, v} }

			const one, two, never = "jobs: one\n", "jobs: two\n", "jobs: never sent\n"
			long := strings.Repeat("#", link.MaxConfigFile+1)
			unsaid := ConfigVersion{Why: "nobody noted which config it was, as when the agent or the server was of an older version"}
			begins("old-1", nil, "succeeded", "") // the agent hasn't connected since
			is("old-1", unsaid, ConfigVersion{Why: "the server has nothing of " + a + "'s config: it hasn't connected since the server started keeping that"}, nil)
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
			has(long)
			begins("patch-6", sumOf(one), "failed", "")
			begins("patch-7", sumOf(never), "nothing to do", "")
			begins("patch-8", sumOf(long), "failed", "")
			begins("patch-9", nil, "failed", "")
			noText := but(long, "the server has only its hash, as an agent doesn't send a file of more than 64 KiB, and one whose hash is another isn't kept")
			gone := but(never, "the server never got this version of the file, or no longer has it")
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
			is("patch-7", but(never, noText.Why), but(never, noText.Why), nil)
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

			// What the agent has now, when it doesn't say it, isn't what it had last.
			says(&upkeepv1.AgentConfig{File: two})
			is("patch-2", ver(two), unsaid, passed("patch-1", ver(one)))
			says(&upkeepv1.AgentConfig{TooMany: true, FileSha256: sumOf(two)})
			heard = 0
			is("patch-2", ver(two), ConfigVersion{Why: "the server has nothing of " + a + "'s config: it has more than 256 jobs or members, or 1024 steps, and doesn't tell the server of them"},
				passed("patch-1", ver(one)))

			for _, bad := range []string{"/agents/" + a + "/runs/patch-99/config", "/agents/z.example.com/runs/patch-1/config"} {
				if resp, body := pp.get("GET", "/api/v1"+bad, opToken); resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s: %s %s", bad, resp.Status, body)
				}
			}
		})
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
		_, err := st.Add(a, run, 1, ran(at, "succeeded", ""))
		must(err)
		must(st.RanWith(a, run, hash))
	}
	must(st.SaveVersion("b.example.com", "3", "x", 1)) // which goes of the other agent
	must(st.SaveVersion(a, "0", "", 1))
	must(st.SaveVersion(a, "0", "its text", 1))
	must(st.SaveVersion(a, "0", "", 1))
	if file, found, err := st.Version(a, "0"); file != "its text" || !found || err != nil {
		t.Errorf("a text that came once isn't kept: %q, %v, %v", file, found, err)
	}
	add("patch-1", 5, "0")
	must(st.RanWith(a, "patch-1", "1")) // it began with one
	for i := range keptConfigs + 9 {
		must(st.SaveVersion(a, fmt.Sprint(i+1), "x", int64(i+10)))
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
	must(st.SaveVersion(a, "11", "x", 300)) // it is the last one again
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
		t.Errorf("0.1.0 can't add a run: %v", err)
	}
}
