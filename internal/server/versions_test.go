package server

import (
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

func hashOf(c byte) []byte { return []byte(strings.Repeat(string(c), 32)) }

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
			says := func(hash []byte, file string) {
				pp.srv.heard(a, &upkeepv1.Hello{Config: &upkeepv1.AgentConfig{BootTimeoutMs: 1000, File: file, FileSha256: hash}})
			}
			at := pp.clock().UnixMilli() - 1_000_000
			begins := func(run string, hash []byte, result, unblocks string) {
				t.Helper()
				at += 1000
				for i, m := range ran(at, result, unblocks) { // in two batches, as from a run that goes on
					if err := pp.srv.stored(sess, &upkeepv1.RunMsgs{Run: run, First: uint64(i + 1), BeganMs: at, ConfigSha256: hash, Msgs: []*upkeepv1.RunMsg{m}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			is := func(run string, want RunConfigAnswer) {
				t.Helper()
				got := ask[RunConfigAnswer](t, pp, "/agents/"+a+"/runs/"+run+"/config", nil)
				if p, q := got.Passed, want.Passed; (p == nil) != (q == nil) || p != nil && *p != *q {
					t.Errorf("%s: the one that passed is %+v, want %+v", run, p, q)
				}
				if got.Passed, want.Passed = nil, nil; got != want {
					t.Errorf("%s: %+v\nwant %+v", run, got, want)
				}
			}
			hex := func(c byte) string { return configHash(hashOf(c)) }
			ver := func(c byte, file string) ConfigVersion { return ConfigVersion{SHA256: hex(c), File: file} }

			says(hashOf('1'), "jobs: one")
			begins("patch-1", hashOf('1'), "succeeded", "")
			is("patch-1", RunConfigAnswer{ConfigVersion: ver('1', "jobs: one"), Now: ver('1', "")})
			says(hashOf('2'), "jobs: two\x00")
			begins("other-9", hashOf('2'), "succeeded", "") // another job
			begins("patch-2", hashOf('2'), "failed", "")
			begins("patch-3", hashOf('2'), "succeeded", "patch-2") // only unblocks the agent
			begins("patch-4", hashOf('2'), "aborted", "")
			passed := func(c byte, file string) *PassedConfig { return &PassedConfig{"patch-1", ver(c, file)} }
			is("patch-1", RunConfigAnswer{ConfigVersion: ver('1', "jobs: one"), Now: ver('2', "jobs: two?")})
			is("patch-2", RunConfigAnswer{ver('2', "jobs: two?"), ver('2', ""), passed('1', "jobs: one")})
			is("patch-4", RunConfigAnswer{ver('2', "jobs: two?"), ver('2', ""), passed('1', "jobs: one")})
			begins("patch-5", hashOf('2'), "", "") // it goes on

			// Its messages come after the agent has another config: one that the server had, or one that it never got.
			says(hashOf('3'), strings.Repeat("#", link.MaxConfigFile+1))
			begins("patch-6", hashOf('1'), "failed", "")
			begins("patch-7", hashOf('9'), "nothing to do", "")
			begins("patch-8", hashOf('3'), "failed", "")
			begins("patch-9", nil, "failed", "")
			long := ConfigVersion{SHA256: hex('3'), Why: "the file is longer than 64 KiB, and an agent doesn't send such a one"}
			gone := ConfigVersion{SHA256: hex('9'), Why: "the server doesn't have this version: the agent had it only while it wasn't connected, or it is older than the last 200"}
			is("patch-5", RunConfigAnswer{ConfigVersion: ver('2', "jobs: two?"), Now: long})
			is("patch-6", RunConfigAnswer{ver('1', "jobs: one"), long, passed('1', "")})
			is("patch-7", RunConfigAnswer{ConfigVersion: gone, Now: long})
			is("patch-8", RunConfigAnswer{long, long, &PassedConfig{"patch-7", gone}})
			unsaid := ConfigVersion{Why: "the agent didn't say which config the run began with, as one of an older version doesn't"}
			is("patch-9", RunConfigAnswer{unsaid, long, &PassedConfig{"patch-7", gone}})

			// What an agent says later of a run or of a version changes neither.
			begins("patch-9", hashOf('1'), "failed", "")
			says(hashOf('1'), "jobs: something else")
			is("patch-1", RunConfigAnswer{ConfigVersion: ver('1', "jobs: one"), Now: ver('1', "")})
			pp.srv.heard(a, &upkeepv1.Hello{Version: "0.1.0", Config: &upkeepv1.AgentConfig{BootTimeoutMs: 1000, File: "jobs: old"}})
			begins("patch-10", []byte("short"), "succeeded", "")
			old := ConfigVersion{Why: "the agent doesn't say which config it has, as one of an older version doesn't"}
			is("patch-10", RunConfigAnswer{ConfigVersion: unsaid, Now: old})
			says(hashOf('2'), "") // it had that text once
			is("patch-2", RunConfigAnswer{ver('2', "jobs: two?"), ver('2', ""), passed('1', "jobs: one")})
			pp.srv.heard(a, &upkeepv1.Hello{Config: &upkeepv1.AgentConfig{TooMany: true, FileSha256: hashOf('3')}})
			is("patch-8", RunConfigAnswer{long, long, &PassedConfig{"patch-7", gone}})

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
	must(st.SaveVersion(a, "0", "first", 1))
	must(st.SaveVersion(a, "0", "second", 1))
	if _, file, err := st.Version(a, "0"); file != "first" || err != nil {
		t.Errorf("the text that came first isn't kept: %q, %v", file, err)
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
