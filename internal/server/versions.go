package server

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

// The versions of each agent's config file that its runs began with (decision 76), by the hash that the agent gave them: its word counts for
// its own runs, and for no other agent's.

// keptConfigs is how many versions of an agent's config the store keeps. An honest agent's grow by one with each change; what an agent says at
// each connection could be another one.
const keptConfigs = 200

const configsSchema = `
CREATE TABLE IF NOT EXISTS configs (
	agent TEXT NOT NULL,
	hash  TEXT NOT NULL,
	file  TEXT NOT NULL,    -- empty if the agent didn't send it, as it is too long
	until INTEGER NOT NULL, -- when the agent had another one, by the server's clock, or 0 for its last
	PRIMARY KEY (agent, hash)
) WITHOUT ROWID;
`

// configsNoted gives the runs of an older server's database their column.
func configsNoted(db *sql.DB) error {
	var there bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('runs') WHERE name = 'config')`).Scan(&there); err != nil {
		return err
	}
	if !there {
		if _, err := db.Exec(`ALTER TABLE runs ADD COLUMN config TEXT`); err != nil {
			return err
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS runs_config ON runs (agent, config) WHERE config IS NOT NULL`)
	return err
}

// SaveVersion: a file that the store has stays as it first came, or an agent that somebody broke into could change what its old runs show.
func (st *SQLStore) SaveVersion(agent, hash, file string, now int64) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE configs SET until = ? WHERE agent = ? AND hash != ? AND until = 0`, now, agent, hash); err != nil {
		return err
	}
	if hash != "" {
		if _, err := tx.Exec(`INSERT INTO configs (agent, hash, file, until) VALUES (?, ?, ?, 0) ON CONFLICT (agent, hash) DO UPDATE SET until = 0,
			file = CASE file WHEN '' THEN excluded.file ELSE file END`, agent, hash, file); err != nil {
			return err
		}
	}
	// Those without a run go first, and of these the one that was replaced first.
	if _, err := tx.Exec(`DELETE FROM configs WHERE agent = ?1 AND hash IN (SELECT hash FROM configs AS c WHERE agent = ?1
		ORDER BY until = 0 DESC, EXISTS (SELECT 1 FROM runs AS r WHERE r.agent = ?1 AND r.config = c.hash) DESC, until DESC LIMIT -1 OFFSET ?2)`,
		agent, keptConfigs); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *SQLStore) RanWith(agent, run, hash string) error {
	_, err := st.db.Exec(`UPDATE runs SET config = ? WHERE agent = ? AND run = ? AND config IS NULL`, hash, agent, run)
	return err
}

func (st *SQLStore) VersionOf(agent, run string) (hash string, err error) {
	err = st.look.QueryRow(`SELECT coalesce((SELECT config FROM runs WHERE agent = ? AND run = ?), '')`, agent, run).Scan(&hash)
	return hash, err
}

func (st *SQLStore) Version(agent, hash string) (is, file string, err error) {
	err = st.look.QueryRow(`SELECT hash, file FROM configs WHERE agent = ?1 AND (hash = ?2 OR ?2 = '' AND until = 0)`, agent, hash).Scan(&is, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return is, file, err
}

func (st *SQLStore) PassedBefore(agent, run string) (string, error) {
	var passed string
	err := st.look.QueryRow(`SELECT run FROM runs WHERE agent = ? AND rtrim(run, '0123456789.') = ? AND unblocks IS NOT 1 AND result IN (`+marks(len(passes))+`)
		AND (started, run) < (SELECT started, run FROM runs WHERE agent = ? AND run = ?) ORDER BY started DESC, run DESC LIMIT 1`,
		slices.Concat([]any{agent, jobOf(run) + "-"}, anys(passes), []any{agent, run})...).Scan(&passed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return passed, err
}

// ForgetVersions: not by a clock that is years ahead, as Old.
func (st *SQLStore) ForgetVersions(before int64) error {
	_, err := st.db.Exec(`DELETE FROM configs WHERE until != 0 AND until < ?1 AND until < (SELECT max(started) FROM runs) - ?2
		AND NOT EXISTS (SELECT 1 FROM runs AS r WHERE r.agent = configs.agent AND r.config = configs.hash)`, before, keepRuns.Milliseconds())
	return err
}

// The memory store keeps every version.
type memoryVersion struct {
	hash, file string
	last       bool
}

func (m *memoryStore) SaveVersion(agent, hash, file string, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.versions[agent]
	for i := range all {
		all[i].last = all[i].hash == hash
	}
	if hash != "" && !slices.ContainsFunc(all, func(v memoryVersion) bool { return v.last }) {
		m.versions[agent] = append(all, memoryVersion{hash, file, true})
	}
	return nil
}

func (m *memoryStore) RanWith(agent, run, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k := [2]string{agent, run}; m.ranWith[k] == "" {
		m.ranWith[k] = hash
	}
	return nil
}

func (m *memoryStore) VersionOf(agent, run string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ranWith[[2]string{agent, run}], nil
}

func (m *memoryStore) Version(agent, hash string) (is, file string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.versions[agent] {
		if v.hash == hash || hash == "" && v.last {
			return v.hash, v.file, nil
		}
	}
	return "", "", nil
}

func (m *memoryStore) PassedBefore(agent, run string) (string, error) {
	all, err := m.Runs(context.Background(), RunQuery{Agent: agent, Limit: math.MaxInt})
	i := slices.IndexFunc(all, func(r RunInfo) bool { return r.Run == run })
	for _, r := range all[i+1:] {
		if !r.unblocks && jobOf(r.Run) == jobOf(run) && slices.Contains(passes, r.Result) {
			return r.Run, err
		}
	}
	return "", err
}

func (m *memoryStore) ForgetVersions(int64) error { return nil }

// configHash is a hash that an agent gave, in hex as sha256sum writes it, or "" if it is none.
func configHash(b []byte) string {
	if len(b) != 32 {
		return ""
	}
	return hex.EncodeToString(b)
}

// keepVersion keeps the config that an agent has now, as its Hello says.
func (s *Server) keepVersion(agent string, c *upkeepv1.AgentConfig) {
	file := ""
	if f := c.GetFile(); len(f) <= link.MaxConfigFile {
		file = shown(f, link.MaxConfigFile)
	}
	if err := s.store.SaveVersion(agent, configHash(c.GetFileSha256()), file, s.now().UnixMilli()); err != nil && s.agentSays(agent, aboutStream) {
		s.log.Warn(fmt.Sprintf("can't keep %s's config on the disk for the runs that begin with it; it tries again when the agent connects", agent),
			"agent", agent, "error", err)
	}
}

// ConfigVersion is a version of an agent's config file, or why the server doesn't have it.
type ConfigVersion struct {
	SHA256 string `json:"sha256,omitempty"` // of the file on the machine
	File   string `json:"file,omitempty"`
	Why    string `json:"why,omitempty"`
}

// PassedConfig is the config of another run.
type PassedConfig struct {
	Run string `json:"run"`
	ConfigVersion
}

const (
	whyUnsaid = "the agent didn't say which config the run began with, as one of an older version doesn't"
	whyGone   = "the server doesn't have this version: the agent had it only while it wasn't connected, or it is older than the last %d"
	whyLong   = "the file is longer than %d KiB, and an agent doesn't send such a one"
)

// ofRun is the config that a run began with.
func (s *Server) ofRun(agent, run string) (ConfigVersion, error) {
	hash, err := s.store.VersionOf(agent, run)
	if err != nil || hash == "" {
		return ConfigVersion{Why: whyUnsaid}, err
	}
	is, file, err := s.store.Version(agent, hash)
	switch {
	case is == "":
		return ConfigVersion{SHA256: hash, Why: fmt.Sprintf(whyGone, keptConfigs)}, err
	case file == "":
		return ConfigVersion{SHA256: hash, Why: fmt.Sprintf(whyLong, link.MaxConfigFile>>10)}, err
	}
	return ConfigVersion{SHA256: hash, File: file}, err
}

// apiRunConfig gives the config that a run began with, and what there is to compare it with.
func (s *Server) apiRunConfig(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	name := r.PathValue("run")
	run, found, err := s.store.Run(a, name)
	if err == nil && !found {
		fail(w, http.StatusNotFound, fmt.Sprintf("the Upkeep server has no run %s of %s", short(name), a))
		return
	}
	var out RunConfigAnswer
	if err == nil {
		out.ConfigVersion, err = s.ofRun(a, name)
	}
	if err == nil {
		out.Now.SHA256, out.Now.File, err = s.store.Version(a, "")
	}
	switch {
	case out.Now.SHA256 == "":
		out.Now.Why = "the agent doesn't say which config it has, as one of an older version doesn't"
	case out.Now.File == "":
		out.Now.Why = fmt.Sprintf(whyLong, link.MaxConfigFile>>10)
	}
	if err == nil && run.Result != "" && !slices.Contains(passes, run.Result) {
		var passed string
		if passed, err = s.store.PassedBefore(a, name); err == nil && passed != "" {
			out.Passed = &PassedConfig{Run: passed}
			out.Passed.ConfigVersion, err = s.ofRun(a, passed)
		}
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "the run's config can't be read: "+err.Error())
		return
	}
	if out.Now.SHA256 == out.SHA256 {
		out.Now.File = ""
	}
	if out.Passed != nil && out.Passed.SHA256 == out.SHA256 {
		out.Passed.File = ""
	}
	reply(w, http.StatusOK, out)
}
