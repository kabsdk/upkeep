package server

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A name in the record means one person, and never what isn't one (decision 59). And who asked for a run is what the Upkeep server knows,
// not what an agent says that the server did.

const namesSchema = `
CREATE TABLE IF NOT EXISTS people ( -- whose each name is that somebody signed in with
	name TEXT PRIMARY KEY,         -- in lower case
	sub  TEXT NOT NULL             -- the provider's ID of that person
) WITHOUT ROWID;
`

// The server's own word for whom it asked for a run. A request whose answer was lost may be asked again for somebody else, so there may be two.
const askedSchema = `
CREATE TABLE asked (
	agent TEXT NOT NULL,
	run   TEXT NOT NULL,
	by    TEXT NOT NULL,
	PRIMARY KEY (agent, run, by)
) WITHOUT ROWID;
INSERT INTO asked (agent, run, by) SELECT r.agent, r.run, substr(m.by, length('` + throughServer + `') + 1) FROM runs AS r
	JOIN msgs AS m ON m.agent = r.agent AND m.run = r.run AND m.n = 1 WHERE m.by GLOB '` + throughServer + `?*';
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

// Asked notes for whom the server asked an agent for a run.
func (st *SQLStore) Asked(agent, run, by string) error {
	_, err := st.db.Exec(`INSERT INTO asked (agent, run, by) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, agent, run, by)
	return err
}

func (st *SQLStore) askedFor(agent, run string) (all []string, err error) {
	rows, err := st.db.Query(`SELECT by FROM asked WHERE agent = ? AND run = ?`, agent, run)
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
	name = strings.ToLower(name)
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

// notAPerson says whether the record uses a name for something other than a person who signed in, or could be read so.
func notAPerson(name string) bool {
	n := strings.ToLower(name)
	return n == "root" || strings.HasSuffix(n, rootsWord) || strings.HasPrefix(n, "schedule ") || strings.HasPrefix(n, "upkeep-server ") ||
		strings.HasPrefix(n, "the upkeep server") || strings.HasPrefix(n, "the agent") || strings.HasSuffix(n, ")") // as nameFor adds
}

// nameFor is what the record calls somebody who signed in as name: that name, unless it is an API token's, something else's or another
// person's. With take it is theirs from then on.
func (in *signIn) nameFor(name, sub string, take bool) string {
	if in.tokens[strings.ToLower(name)] || notAPerson(name) {
		name += " (signed in)"
	}
	if len(sub) > 128 { // a name has to fit in a request
		sub = fmt.Sprintf("%x", sha256.Sum256([]byte(sub)))
	}
	for called, n := name, 8; ; called, n = name+" ("+clip(sub, n)+")", 2*n {
		theirs, err := in.names.Person(called, sub, take)
		if err != nil {
			in.log.Warn("can't read whose name "+called+" is, so the log says it with the person's ID: "+err.Error(), "error", err)
			return name + " (" + sub + ")"
		}
		if theirs || n > 4*len(sub) {
			return called
		}
	}
}

func (m *memoryStore) Asked(agent, run, by string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked[[2]string{agent, run}] = append(m.asked[[2]string{agent, run}], by)
	return nil
}

func (m *memoryStore) Person(name, sub string, take bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name = strings.ToLower(name)
	whose, ok := m.people[name]
	if !ok && take {
		m.people[name] = sub
	}
	return !ok || whose == sub, nil
}
