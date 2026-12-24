package server

import (
	"cmp"
	"context"
	"crypto/sha256"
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
	file  TEXT NOT NULL,    -- empty if the server didn't get it, see keepVersion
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
			file = CASE excluded.file WHEN '' THEN file ELSE excluded.file END`, agent, hash, file); err != nil {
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

func (st *SQLStore) Version(agent, hash string) (file string, found bool, err error) {
	err = st.look.QueryRow(`SELECT file FROM configs WHERE agent = ? AND hash = ?`, agent, hash).Scan(&file)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return file, err == nil, err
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
func (m *memoryStore) SaveVersion(agent, hash, file string, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hash != "" {
		k := [2]string{agent, hash}
		m.versions[k] = cmp.Or(file, m.versions[k])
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

func (m *memoryStore) Version(agent, hash string) (file string, found bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	file, found = m.versions[[2]string{agent, hash}]
	return file, found, nil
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

// keepVersion keeps the config that an agent has now, as its Hello says. A text that isn't the one of the hash it leaves out: an agent that
// somebody broke into could change what the runs before that show, and those once it is repaired.
func (s *Server) keepVersion(agent string, c *upkeepv1.AgentConfig) {
	hash, file := configHash(c.GetFileSha256()), ""
	if f, sum := c.GetFile(), sha256.Sum256([]byte(c.GetFile())); len(f) <= link.MaxConfigFile && configHash(sum[:]) == hash {
		file = shown(f, link.MaxConfigFile)
	}
	if err := s.store.SaveVersion(agent, hash, file, s.now().UnixMilli()); err != nil && s.agentSays(agent, aboutStream) {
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

// LastConfig is the config that an agent had when it said so last.
type LastConfig struct {
	ConfigVersion
	Heard int64 `json:"heard,omitempty"` // Unix milliseconds
}

// PassedConfig is the config of another run.
type PassedConfig struct {
	Run string `json:"run"`
	ConfigVersion
}

const (
	whyUnsaid = "nobody noted which config it was, as when the agent or the server was of an older version"
	whyGone   = "the server never got this version of the file, or no longer has it"
	whyNoText = "the server has only its hash, as an agent doesn't send a file of more than %d KiB, and one whose hash is another isn't kept"
)

// ofRun is the config that a run began with.
func (s *Server) ofRun(agent, run string) (ConfigVersion, error) {
	hash, err := s.store.VersionOf(agent, run)
	if err != nil {
		return ConfigVersion{}, err
	}
	return s.version(agent, hash)
}

// version is an agent's config of that hash, or of none.
func (s *Server) version(agent, hash string) (ConfigVersion, error) {
	if hash == "" {
		return ConfigVersion{Why: whyUnsaid}, nil
	}
	file, found, err := s.store.Version(agent, hash)
	switch {
	case !found:
		return ConfigVersion{SHA256: hash, Why: whyGone}, err
	case file == "":
		return ConfigVersion{SHA256: hash, Why: fmt.Sprintf(whyNoText, link.MaxConfigFile>>10)}, err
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
	if c, why := s.configOf(a); c == nil {
		out.Now.Why = noConfig(a, why)
	} else if err == nil {
		out.Now.Heard = c.Heard
		out.Now.ConfigVersion, err = s.version(a, c.FileSHA256)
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
