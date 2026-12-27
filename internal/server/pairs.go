package server

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/setup"
)

// The server notes each key that an agent's name has had in its list of machines (decision 83). A quarantine puts all of them out, and
// what ends it lets in one of them at most. So an old list that somebody puts back, or a quarantine that ends too soon, lets no key in
// again that somebody else may have. Nor does another name: a key that is out is out for each.

// Pair is a key that an agent's name has had in the list of machines.
type Pair struct {
	Key   keys.Hash
	Since int64 // when the list got it, for the last time, in Unix milliseconds
	Gone  int64 // when the list lost it, or 0 while it is there
	Out   int64 // when a quarantine put it out, or 0. The server refuses it from then on
}

const pairsSchema = `
CREATE TABLE IF NOT EXISTS agent_keys (
	agent TEXT NOT NULL,
	key   TEXT NOT NULL,
	since INTEGER NOT NULL,
	gone  INTEGER NOT NULL,
	out   INTEGER NOT NULL,
	PRIMARY KEY (agent, key)
) WITHOUT ROWID;
`

func savePairs(tx *sql.Tx, agent string, pairs []Pair) error {
	for _, p := range pairs {
		if _, err := tx.Exec(`INSERT INTO agent_keys (agent, key, since, gone, out) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (agent, key) DO UPDATE SET since = excluded.since, gone = excluded.gone, out = excluded.out`, agent, p.Key.String(), p.Since, p.Gone, p.Out); err != nil {
			return err
		}
	}
	return nil
}

// KeyNotes is what a change of the list of machines brings: all the keys that these agents have had, what holds them back, if that says
// more now, and what the feed has of it. All of that is written down, or nothing: else a change could be known and never said.
type KeyNotes struct {
	Pairs map[string][]Pair
	Held  map[string]Held
	Said  []Entry
}

// SaveKeys writes that down.
func (st *SQLStore) SaveKeys(n KeyNotes) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for a, pairs := range n.Pairs {
		if err := savePairs(tx, a, pairs); err != nil {
			return err
		}
	}
	for a, h := range n.Held {
		if err := saveHeld(tx, a, h); err != nil {
			return err
		}
	}
	for _, e := range n.Said {
		if err := saveEntry(tx, e); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Pairs are the keys that each agent has had.
func (st *SQLStore) Pairs() (map[string][]Pair, error) {
	all := map[string][]Pair{}
	return all, readPairs(st.db, func(agent string, p Pair, err error) error {
		if err == nil {
			all[agent] = append(all[agent], p)
		}
		return err
	})
}

// readPairs gives each row of the table to one, with why it cannot be understood, until one returns an error.
func readPairs(db *sql.DB, one func(agent string, p Pair, err error) error) error {
	rows, err := db.Query(`SELECT agent, key, since, gone, out FROM agent_keys ORDER BY agent, since, key`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agent, key string
		var p Pair
		err := rows.Scan(&agent, &key, &p.Since, &p.Gone, &p.Out)
		if err == nil {
			p.Key, err = keys.ParseHash(key)
		}
		if err != nil {
			err = fmt.Errorf("a key that %s has had cannot be read: %w", short(agent), err)
		}
		if err := one(agent, p, err); err != nil {
			return err
		}
	}
	return rows.Err()
}

// putOutOf are the keys that are out among an agent's pairs. had is how many agents have had each key.
func putOutOf(agent string, pairs []Pair, had map[keys.Hash]int) (all []setup.PutOut) {
	for _, p := range pairs {
		if p.Out == 0 {
			continue
		}
		all = append(all, setup.PutOut{Agent: agent, Key: p.Key, At: p.Out, Newer: newerThan(p, pairs, had)})
	}
	return all
}

// newerThan is the key that belongs in the list in place of p, which is out: the one that the list lost in the same look that brought p back,
// or, if p is not in the list that the server knows, the one that it has. If there is none, the agent had left the list meanwhile, or never had
// another. After a restore several may have left in one look: then it is the one that came last. One that another agent has had too may have been
// the mistake, so it is never named: with another key the machine gets in, whatever happened.
func newerThan(p Pair, pairs []Pair, had map[keys.Hash]int) *setup.Newer {
	var newer *Pair
	for _, n := range pairs {
		fits := n.Out == 0 && had[n.Key] < 2 && (p.Gone == 0 && n.Gone == p.Since || p.Gone != 0 && n.Gone == 0)
		if fits && (newer == nil || n.Since > newer.Since) {
			newer = &n
		}
	}
	if newer == nil {
		return nil
	}
	return &setup.Newer{Key: newer.Key, Until: newer.Gone}
}

// outOfAll are the keys that are out, by agent.
func outOfAll(pairs map[string][]Pair, held map[string]Held) (all []setup.PutOut) {
	had := map[keys.Hash]int{}
	for _, ps := range pairs {
		for _, p := range ps {
			had[p.Key]++
		}
	}
	for _, a := range slices.Sorted(maps.Keys(pairs)) {
		out := putOutOf(a, pairs[a], had)
		for i := range out {
			out[i].Goes = held[a].Quarantined != nil
		}
		all = append(all, out...)
	}
	return all
}

// knownOf is what root's commands hear of the keys.
// roster is the list that the server goes by, or nil if it does not run or never could use one.
func knownOf(r *roster, pairs map[string][]Pair, held map[string]Held) setup.Known {
	is := setup.Known{Agents: inLast(pairs), Out: outOfAll(pairs, held)}
	if r != nil {
		is.Agents, is.Now = r.expected(), true
	}
	return is
}

// inLast are the agents with a key in the last list that the server could use.
func inLast(all map[string][]Pair) (names []string) {
	for a, pairs := range all {
		if slices.ContainsFunc(pairs, func(p Pair) bool { return p.Gone == 0 }) {
			names = append(names, a)
		}
	}
	slices.Sort(names)
	return names
}

// LastKnown is what the database in dir has of the keys, also while no server runs. That is nothing if there is no database, or one from
// before the server noted them.
func LastKnown(dir string) (is setup.Known, err error) {
	path := filepath.Join(dir, DBFile)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return is, nil
	}
	db, err := open(path, url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(5000)"}}) // with ro, SQLite leaves two files
	if err != nil {
		return is, err
	}
	defer db.Close()
	var notes int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'agent_keys'`).Scan(&notes); err != nil || notes == 0 {
		return is, err
	}
	all, held := map[string][]Pair{}, map[string]Held{}
	if err := pairs(db, `SELECT agent, held FROM agent_held`, func(agent, data string) { held[agent], _ = heldFrom(data) }); err != nil {
		return is, err
	}
	err = readPairs(db, func(agent string, p Pair, err error) error {
		if err == nil {
			all[agent] = append(all[agent], p)
		}
		return nil // whoever cannot be read is missing here, and the server says so when it starts
	})
	return knownOf(nil, all, held), err
}

func (m *memorySchedules) SaveKeys(n KeyNotes) error {
	for a, h := range n.Held {
		m.SaveHeld(a, h)
	}
	for _, e := range n.Said {
		m.SaveEntry(e)
	}
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.pairs == nil {
		m.pairs = map[string][]Pair{}
	}
	for a, pairs := range n.Pairs {
		m.pairs[a] = slices.Clone(pairs)
	}
	return nil
}

func (m *memorySchedules) Pairs() (map[string][]Pair, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	all := map[string][]Pair{}
	for a, pairs := range m.pairs {
		all[a] = slices.Clone(pairs)
	}
	return all, nil
}

// find is that key's place among pairs, or -1.
func find(pairs []Pair, key keys.Hash) int {
	return slices.IndexFunc(pairs, func(p Pair) bool { return p.Key == key })
}

// withKey are pairs once the list has key for their agent, or nil for none, and whether that changes anything.
func withKey(pairs []Pair, key *keys.Hash, now int64) ([]Pair, bool) {
	is := slices.Clone(pairs)
	for i := range is {
		if p := &is[i]; p.Gone == 0 && (key == nil || p.Key != *key) {
			p.Gone = now
		}
	}
	if key != nil {
		if i := find(is, *key); i < 0 {
			is = append(is, Pair{Key: *key, Since: now})
		} else if is[i].Gone != 0 {
			is[i].Since, is[i].Gone = now, 0
		}
	}
	return is, !slices.Equal(is, pairs)
}

// putOut are pairs with each of them put out but keep, which are let in.
func putOut(pairs []Pair, keep []keys.Hash, now int64) []Pair {
	is := slices.Clone(pairs)
	for i := range is {
		if p := &is[i]; slices.Contains(keep, p.Key) {
			p.Out = 0
		} else if p.Out == 0 {
			p.Out = now
		}
	}
	return is
}

// pairOf is what the server knows of an agent's key, and whether it has noted it. s.mu is held.
func (s *Server) pairOf(agent string, key keys.Hash) (Pair, bool) {
	pairs := s.pairs[agent]
	if i := find(pairs, key); i >= 0 {
		return pairs[i], true
	}
	return Pair{}, false
}

// setPairs is how an agent's pairs change, after what holds it back, if that does too. s.mu is held.
func (s *Server) setPairs(agent string, pairs []Pair) {
	s.pairs[agent], s.outs = pairs, nil
}

// out is each name that a quarantine has put this key out with. s.mu is held.
func (s *Server) out(key keys.Hash) []setup.PutOut {
	if s.outs == nil {
		s.outs = map[keys.Hash][]setup.PutOut{}
		for _, o := range outOfAll(s.pairs, s.held) {
			s.outs[o.Key] = append(s.outs[o.Key], o)
		}
	}
	return s.outs[key]
}

// newer is the key that belongs in the agent's line in place of this one, which is out, or nil. s.mu is held.
func (s *Server) newer(agent string, key keys.Hash) *setup.Newer {
	for _, o := range s.out(key) {
		if o.Agent == agent {
			return o.Newer
		}
	}
	return nil
}

// outOf is what the server knows of an agent's key that is put out, or nil if it is not, or if the agent is quarantined: that comes first, and
// ends some day. s.mu is held.
func (s *Server) outOf(agent string, key keys.Hash) *setup.PutOut {
	if s.held[agent].Quarantined != nil {
		return nil
	}
	return setup.Refuses(agent, s.out(key))
}

// outWith are the other agents in the list whose keys went out with this one's, by the quarantine that began at that time: this one had had
// them too. s.mu is held.
func (s *Server) outWith(agent string, at int64) (names []string) {
	r := s.list.Load()
	for _, a := range r.names {
		if k := r.agents[a].Key; k != nil && a != agent && slices.ContainsFunc(s.out(*k), func(o setup.PutOut) bool { return o.Agent == agent && o.At == at }) {
			names = append(names, a)
		}
	}
	return names
}

// falseAlarm is what the end of an agent's quarantine that began at that time lets in, if it was a false alarm, besides the agent itself with its
// key: keep are the keys that the list had for another agent when it began, as one that came since is another mistake, or worse. also are
// the agents that can connect then: nothing else keeps them out. s.mu is held.
func (s *Server) falseAlarm(agent string, at int64) (keep []keys.Hash, also []string) {
	r, with := s.list.Load(), s.outWith(agent, at)
	for _, a := range with {
		if p, _ := s.pairOf(a, *r.agents[a].Key); p.Since <= at {
			keep = append(keep, p.Key)
		}
	}
	own := r.agents[agent].Key
	for _, a := range with {
		k := *r.agents[a].Key
		if (own != nil && *own == k || slices.Contains(keep, k)) && s.held[a].Quarantined == nil &&
			!slices.ContainsFunc(s.out(k), func(o setup.PutOut) bool { return o.Agent != agent }) {
			also = append(also, a)
		}
	}
	return keep, also
}

// endsFirst is whether each quarantine of another agent that put this key out can end as a false alarm now, and lets it in again then. s.mu is held.
func (s *Server) endsFirst(agent string, key keys.Hash) bool {
	r := s.list.Load()
	return !slices.ContainsFunc(s.out(key), func(o setup.PutOut) bool {
		if o.Agent == agent {
			return false
		}
		h, is := s.held[o.Agent], r.agents[o.Agent].Key
		if h.Quarantined == nil || is == nil || *is == key || h.Before != is.String() || setup.AsAnothers(o.Agent, s.out(*is)) != nil {
			return true
		}
		keep, _ := s.falseAlarm(o.Agent, h.Quarantined.At)
		return !slices.Contains(keep, key)
	})
}

// cutOff is outWith for a quarantine that has just begun, and says it of each of them.
func (s *Server) cutOff(agent string, at int64) []string {
	s.mu.Lock()
	also := s.outWith(agent, at)
	s.mu.Unlock()
	for _, a := range also {
		what := "the quarantine of " + agent + " put its key out, so the Upkeep server refuses it"
		s.log.Warn(a+": "+what, "agent", a)
		s.toSay(Entry{Kind: actConnection, Text: what, Agent: a})
	}
	if len(also) > 0 {
		s.saveKeys()
	}
	return also
}

// putOutInList are the lines of the list that have a key which is put out, for people.
func (s *Server) putOutInList() (all []string) {
	r := s.list.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range r.names {
		if k := r.agents[a].Key; k != nil {
			if o := s.outOf(a, *k); o != nil {
				all = append(all, fmt.Sprintf("the Upkeep server refuses %s: %s", a, o.Why(s.sched.when)))
			}
		}
	}
	return few(all)
}

// takePairs notes the keys that a list has now, and gives those that the agents had had until then, or nil before the store has been read.
// Whoever calls it says what changed, and then calls saveKeys.
func (s *Server) takePairs(r *roster) map[string][]Pair {
	s.holding.Lock() // whoever changes pairs holds it
	defer s.holding.Unlock()
	now := s.now().UnixMilli()
	s.mu.Lock()
	if s.pairs == nil || r.empty {
		defer s.mu.Unlock()
		return maps.Clone(s.pairs)
	}
	was := maps.Clone(s.pairs)
	for _, a := range slices.Concat(slices.Collect(maps.Keys(was)), r.names) {
		if is, changed := withKey(s.pairs[a], r.agents[a].Key, now); changed {
			s.setPairs(a, is)
			s.unnoted[a] = true
		}
	}
	s.knowBefore(r, now)
	s.mu.Unlock()
	return was
}

// toSay has the feed get an entry together with the keys that it is about.
func (s *Server) toSay(e Entry) {
	e.At = s.now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsaid = append(s.unsaid, e); len(s.unsaid) > unsaidMost { // on a disk that is full for long. The log has them all
		s.unsaid = slices.Delete(s.unsaid, 0, len(s.unsaid)-unsaidMost)
	}
}

// unsaidMost is more than one list can change.
const unsaidMost = 25_000

// saveKeys writes down what is not yet of the keys that the agents have had, and of what the feed is to say of them. The list counts also when
// that cannot be: watch tries again.
func (s *Server) saveKeys() {
	s.holding.Lock()
	defer s.holding.Unlock()
	s.noteKeys()
}

// noteKeys is saveKeys for who has holding.
func (s *Server) noteKeys() {
	s.mu.Lock()
	n := KeyNotes{Pairs: map[string][]Pair{}, Held: map[string]Held{}, Said: slices.Clone(s.unsaid)}
	for a := range s.unnoted {
		n.Pairs[a] = s.pairs[a]
		if h := s.held[a]; h.Quarantined != nil {
			n.Held[a] = h
		}
	}
	s.mu.Unlock()
	if len(n.Pairs)+len(n.Said) == 0 {
		return
	}
	err := s.store.SaveKeys(n)
	s.mu.Lock()
	was := s.unwritten
	s.unwritten = err != nil
	if err == nil {
		clear(s.unnoted)
		s.unsaid = s.unsaid[len(n.Said):]
	}
	s.mu.Unlock()
	switch {
	case err != nil && !was:
		s.log.Error("which keys the agents have in the list of machines cannot be written down: "+err.Error()+". The list counts all the same, and the Upkeep server tries again every 30 seconds", "error", err)
	case err == nil && was:
		s.log.Info("which keys the agents have in the list of machines is written down now")
	}
}
