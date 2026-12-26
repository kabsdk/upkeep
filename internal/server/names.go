package server

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// A name in the record means one person, and never what is not one (decision 59). And who asked for a run is what the Upkeep server knows,
// not what an agent says that the server did.

const namesSchema = `
CREATE TABLE IF NOT EXISTS people ( -- whose each name is that somebody signed in with
	name TEXT PRIMARY KEY,         -- as alike has it
	sub  TEXT NOT NULL             -- the provider's ID of that person
) WITHOUT ROWID;
`

// The server's own word for whom it asked for a run. A request whose answer was lost may be asked again for somebody else, so there may be two.
// It goes for the run that began at that time only: a machine that was rebuilt or restored may give the name to another one.
const askedSchema = `
CREATE TABLE asked (
	agent TEXT NOT NULL,
	run   TEXT NOT NULL,
	by    TEXT NOT NULL,
	at    INTEGER NOT NULL, -- when the run began, as born has it
	PRIMARY KEY (agent, run, by, at)
) WITHOUT ROWID;
INSERT INTO asked (agent, run, by, at) SELECT r.agent, r.run, substr(m.by, length('` + throughServer + `') + 1), coalesce(b.at, r.started) FROM runs AS r
	JOIN msgs AS m ON m.agent = r.agent AND m.run = r.run AND m.n = 1
	LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run WHERE m.by GLOB '` + throughServer + `?*';
`

const (
	throughServer = "the Upkeep server, for " // how an agent names whoever the server asked for
	agentSays     = "the agent, which says: "
	rootsWord     = " as root" // how an agent names who became root on it
)

// askedOnce makes the table asked, if the database has none: an older server's runs keep what their agents said.
func askedOnce(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var there bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'asked')`).Scan(&there); err != nil || there {
		return err
	}
	if _, err := tx.Exec(askedSchema); err != nil {
		return err
	}
	return tx.Commit()
}

// Asked notes for whom the server asked an agent for a run, which began at at, by the agent's clock. Not for one that the server had heard of
// before since, when it asked: that one came of something else, whatever the agent answers.
func (st *SQLStore) Asked(agent, run, by string, at, since int64) error {
	_, err := st.db.Exec(`INSERT INTO asked (agent, run, by, at) SELECT ?1, ?2, ?3, ?4 WHERE NOT EXISTS (SELECT 1 FROM runs AS r
		LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run WHERE r.agent = ?1 AND r.run = ?2 AND coalesce(b.seen, 0) < ?5) ON CONFLICT DO NOTHING`,
		agent, run, by, at, since)
	return err
}

func (st *SQLStore) askedFor(agent, run string) (all []string, err error) {
	rows, err := st.db.Query(`SELECT by FROM asked WHERE agent = ?1 AND run = ?2 AND at = (SELECT coalesce(b.at, r.started) FROM runs AS r
		LEFT JOIN born AS b ON b.agent = r.agent AND b.run = r.run WHERE r.agent = ?1 AND r.run = ?2)`, agent, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var by string
		if err := rows.Scan(&by); err != nil {
			return nil, err
		}
		all = append(all, by)
	}
	return all, rows.Err()
}

// whoAsked is who asked for a run, by what its agent says and by whom the server asked for it. What only root on the machine can have
// done is the agent's to say. Of what came through the server, the server knows.
func whoAsked(says string, asked []string) string {
	switch by, through := strings.CutPrefix(says, throughServer); {
	case len(asked) > 0 && through && slices.Contains(asked, by):
		return says
	case len(asked) > 0:
		return throughServer + asked[0]
	case says == "" || says == "root" || strings.HasSuffix(says, rootsWord) && !through:
		return says
	}
	return agentSays + says
}

// Person says whether a name is this person's, by the provider's ID of them, or nobody's yet. With take it is theirs from then on.
func (st *SQLStore) Person(name, sub string, take bool) (bool, error) {
	name = alike(name)
	if take {
		if _, err := st.db.Exec(`INSERT INTO people (name, sub) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, sub); err != nil {
			return false, err
		}
	}
	var whose string
	err := st.db.QueryRow(`SELECT sub FROM people WHERE name = ?`, name).Scan(&whose)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return whose == sub, err
}

// alike is the same for names that look the same to a reader: in lower case, and in one form of the characters that Unicode has several of.
func alike(name string) string { return norm.NFKC.String(strings.ToLower(norm.NFKC.String(name))) }

// notAPerson says whether the record uses a name for something other than a person who signed in, or could be read so.
func notAPerson(name string) bool {
	n := alike(name)
	for strings.HasSuffix(n, onServer) {
		n = strings.TrimSuffix(n, onServer)
	}
	return n == "root" || strings.HasSuffix(n, rootsWord) || strings.HasPrefix(n, "schedule ") || strings.HasPrefix(n, "upkeep-server ") ||
		strings.HasPrefix(n, "the upkeep server") || strings.HasPrefix(n, "the agent") || strings.HasSuffix(n, ")") // as nameFor adds
}

// nameFor is what the record calls somebody who signed in as name: that name, unless it is an API token's, something else's or another
// person's. With take it is theirs from then on.
func (in *signIn) nameFor(name, sub string, take bool) string {
	if in.tokens[alike(name)] || notAPerson(name) {
		name += " (signed in)"
	}
	if len(sub) > 128 { // a name has to fit in a request
		sub = fmt.Sprintf("%x", sha256.Sum256([]byte(sub)))
	}
	called, whole := name, false
	for n := 8; ; n *= 2 {
		theirs, err := in.names.Person(called, sub, take)
		if err != nil {
			in.log.Warn("cannot read whose name "+called+" is, so the log says it with the person's ID", "error", err)
			return name + " (" + sub + ")"
		}
		if theirs || whole {
			return called
		}
		called, whole = name+" ("+clip(sub, n)+")", n >= len(sub)
	}
}

func (m *memoryStore) Asked(agent, run, by string, at, since int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{agent, run}
	if len(m.runs[k]) == 0 || m.seen[k] >= since {
		m.asked[k] = append(m.asked[k], askedAt{by, at})
	}
	return nil
}

// askedAt is for whom the server asked for the run that began then.
type askedAt struct {
	by string
	at int64
}

// askedFor is Detail's, with m.mu held.
func (m *memoryStore) askedFor(k [2]string) (all []string) {
	began := m.when[k]
	if began == 0 && len(m.runs[k]) > 0 {
		began = m.runs[k][0].GetAtUnixMs()
	}
	for _, a := range m.asked[k] {
		if a.at == began {
			all = append(all, a.by)
		}
	}
	return all
}

func (m *memoryStore) Person(name, sub string, take bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name = alike(name)
	whose, ok := m.people[name]
	if !ok && take {
		m.people[name] = sub
	}
	return !ok || whose == sub, nil
}
