package server

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// A name in the record means one person, and never what is not one (decision 59). And who asked for a run is what the Upkeep server knows,
// not what an agent says that the server did.

const namesSchema = `
CREATE TABLE IF NOT EXISTS people ( -- whose each name is that somebody signed in with
	name TEXT PRIMARY KEY,         -- as alike has it, and as looks has it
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
	case says == "" || says == "root":
		return says
	}
	if who, ok := strings.CutSuffix(says, rootsWord); ok && loginName.MatchString(who) && !notAPerson(who) {
		return says
	}
	return agentSays + says
}

// loginName is what a user of a machine is called, also one from a directory, and a user ID without a name, as local.Login has it.
var loginName = regexp.MustCompile(`^(uid [0-9]+|[A-Za-z0-9_][A-Za-z0-9._@\\+$-]*)$`)

// alsoByLooks adds each name as looks has it, which the database of an older server lacks. If two of them look alike, both keep theirs.
func alsoByLooks(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT name, sub FROM people ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var lack [][2]string
	for rows.Next() {
		var name, sub string
		if err := rows.Scan(&name, &sub); err != nil {
			return err
		}
		if l := looks(name); l != name {
			lack = append(lack, [2]string{l, sub})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range lack {
		if _, err := tx.Exec(`INSERT INTO people (name, sub) VALUES (?, ?) ON CONFLICT DO NOTHING`, x[0], x[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Person says whether a name is this person's, by the provider's ID of them, or nobody's yet, also by its looks. With take it is theirs from
// then on.
func (st *SQLStore) Person(name, sub string, take bool) (bool, error) {
	const theirs = `(EXISTS (SELECT 1 FROM people WHERE name = ?1 AND sub = ?3) OR NOT EXISTS (SELECT 1 FROM people WHERE name IN (?1, ?2) AND sub <> ?3))`
	if take {
		if _, err := st.db.Exec(`INSERT INTO people (name, sub) SELECT name, ?3 FROM (SELECT ?1 AS name UNION SELECT ?2) WHERE `+theirs+` ON CONFLICT DO NOTHING`,
			alike(name), looks(name), sub); err != nil {
			return false, err
		}
	}
	var ok bool
	err := st.db.QueryRow(`SELECT `+theirs, alike(name), looks(name), sub).Scan(&ok)
	return ok, err
}

// alike is the same for names that look the same to a reader: in lower case, and in one form of the characters that Unicode has several of.
func alike(name string) string { return norm.NFKC.String(strings.ToLower(norm.NFKC.String(name))) }

// looks is alike with a Latin letter in place of each character that looks like it.
func looks(name string) string {
	return alike(strings.Map(func(r rune) rune {
		if l, ok := resembles[r]; ok {
			return l
		}
		return r
	}, norm.NFKC.String(name)))
}

// resembles has what most fonts draw as a Latin letter, or nearly so: digits, and letters of the scripts that doubtful lets through.
var resembles = func() map[rune]rune {
	all := map[rune]rune{}
	for _, x := range [][2]string{
		{"I1|0\u0196\u01c0\u0131\u0269\u0138\u0184\u0185\u0237\u01bf\u01f7", "lllolliikbbjpP"},
		{"\u0410\u0412\u0415\u0405\u0406\u0408\u041a\u041c\u041d\u041e\u0420\u0421\u0422\u0423\u0425\u04ae\u050c\u0401\u0407", "ABESlJKMHOPCTYXYG\u00cb\u00cf"}, // Cyrillic
		{"\u0430\u0432\u0435\u0455\u0456\u0458\u043a\u043c\u043d\u043e\u0440\u0441\u0442\u0443\u0445\u0433\u043f\u04bb\u0501\u051b\u051d\u04cf\u0451\u0457", "abesijkmhopctyxrnhdqwl\u00eb\u00ef"},
		{"\u0391\u0392\u0395\u0396\u0397\u0399\u039a\u039c\u039d\u039f\u03a1\u03a4\u03a5\u03a7", "ABEZHlKMNOPTYX"}, // Greek
		{"\u03b1\u03b3\u03b7\u03b9\u03ba\u03bd\u03bf\u03c1\u03c4\u03c5\u03c7\u03c9", "aynikvoptuxw"},
		{"\u0555\u054d\u054f\u0585\u0578\u057d\u0570\u0581\u0566", "OUSonuhgq"}, // Armenian
	} {
		latin := []rune(x[1])
		for i, r := range []rune(x[0]) {
			all[r] = latin[i]
		}
	}
	return all
}()

// The scripts that Unicode's Standard Annex 31 recommends for names, in table 5. Japanese alone is written in three of those in farEast.
var (
	farEast = []*unicode.RangeTable{unicode.Bopomofo, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana}
	usual   = [][]*unicode.RangeTable{farEast, {unicode.Latin}, {unicode.Arabic}, {unicode.Armenian}, {unicode.Bengali}, {unicode.Cyrillic}, {unicode.Devanagari},
		{unicode.Ethiopic}, {unicode.Georgian}, {unicode.Greek}, {unicode.Gujarati}, {unicode.Gurmukhi}, {unicode.Hebrew}, {unicode.Kannada}, {unicode.Khmer}, {unicode.Lao},
		{unicode.Malayalam}, {unicode.Myanmar}, {unicode.Oriya}, {unicode.Sinhala}, {unicode.Tamil}, {unicode.Telugu}, {unicode.Thaana}, {unicode.Thai}, {unicode.Tibetan}}
)

// Latin letters past this are for phonetics and old texts, such as small capitals, but for those of Vietnamese, African languages and Azerbaijani.
const latinEnds, livingLetters = 0x250, "\u0253\u0254\u0256\u0257\u0259\u025b\u0263\u0268\u0269\u0272\u0289\u028a\u028b\u0292"

// doubtful says whether nobody can tell from its looks which letters a name has: they are of two scripts, or of one that hardly anybody has a
// name in today, or there are symbols among them.
func doubtful(name string) bool {
	if strings.ContainsFunc(name, func(r rune) bool { return r > unicode.MaxASCII && unicode.In(r, unicode.Sm, unicode.Sc, unicode.So) }) {
		return true // here, as alike makes letters of some, such as \u2122
	}
	one := -1
	for _, r := range alike(name) {
		switch {
		case r <= unicode.MaxASCII && !unicode.IsLetter(r), unicode.In(r, unicode.Common, unicode.Inherited) && !unicode.IsSymbol(r) && !unicode.IsNumber(r):
			continue // any script has it
		case unicode.Is(unicode.Latin, r) && r >= latinEnds && (r < 0x1e00 || r > 0x1eff) && !strings.ContainsRune(livingLetters, r):
			return true
		}
		is := slices.IndexFunc(usual, func(script []*unicode.RangeTable) bool { return unicode.In(r, script...) })
		if is < 0 || one >= 0 && is != one {
			return true
		}
		one = is
	}
	return false
}

// unseen says whether a character can be printed, and nobody sees it: Unicode has those to be ignored, or they are blank.
func unseen(r rune) bool {
	return unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) || strings.ContainsRune("\u2800\U00013441\U00013442\U00016fe4\U0001d159", r)
}

// recordsWords finds what the record uses for something other than a person: the words that a name begins with, and "as root" anywhere. In what
// it reads, letters and numbers are as looks has them. What notAPerson puts between two \x00 is a sign, which is both: a gap between two words, as
// in "root|", and the letter that it looks like, as in "r\u24eaot".
var recordsWords = func() *regexp.Regexp {
	const words = `^(?:| )(?:root|schedule|(?:the |)upkeep server|the agent)(?: |$)|(?:^| )as root(?: |$)`
	letters := regexp.MustCompile(`[a-z]`).ReplaceAllString(words, `(?:${0}|\x00${0}\x00)`)
	return regexp.MustCompile(strings.ReplaceAll(letters, " ", `(?:\x00[^\x00]*\x00)+`))
}()

// notAPerson says whether the record uses a name for something other than a person who signed in, or could be read so, without accents and
// marks. nameFor adds the brackets.
func notAPerson(name string) bool {
	// Of the letters without a case, a Latin one looks like a sign, such as \u01c3, and so does one that belongs to no script.
	sign := func(r rune) bool {
		return !unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Lo, unicode.Nd, unicode.M) || unicode.Is(unicode.Lo, r) && unicode.In(r, unicode.Latin, unicode.Common)
	}
	var says strings.Builder
	for _, r := range name {
		is := strings.Map(func(r rune) rune {
			if unicode.Is(unicode.M, r) {
				return -1
			}
			return r
		}, norm.NFKD.String(string(r)))
		if sign(r) || strings.ContainsFunc(is, sign) {
			says.WriteString("\x00" + looks(is) + "\x00")
		} else {
			says.WriteString(looks(is))
		}
	}
	return recordsWords.MatchString(says.String()) || strings.ContainsFunc(norm.NFKD.String(name), func(r rune) bool { return unicode.In(r, unicode.Ps, unicode.Pe) })
}

// nameFor is what the record calls somebody who signed in as name: that name, unless it is an API token's, something else's or another
// person's, or could be read as one that it is not. With take it is theirs from then on.
func (in *signIn) nameFor(name, sub string, take bool) string {
	unclear := doubtful(name)
	if in.tokens[alike(name)] || in.tokens[looks(name)] || notAPerson(name) {
		name += " (signed in)"
	}
	if len(sub) > 128 { // a name has to fit in a request
		sub = fmt.Sprintf("%x", sha256.Sum256([]byte(sub)))
	}
	withID := func(n int) string { return name + " (" + clip(sub, n) + ")" }
	called, whole, n := name, false, 8
	if unclear {
		called, whole, n = withID(n), n >= len(sub), 2*n
	}
	for ; ; n *= 2 {
		theirs, err := in.names.Person(called, sub, take)
		if err != nil {
			in.log.Warn("cannot read whose name "+called+" is, so the log says it with the person's ID", "error", err)
			return name + " (" + sub + ")"
		}
		if theirs || whole {
			return called
		}
		called, whole = withID(n), n >= len(sub)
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
	for _, n := range []string{alike(name), looks(name)} {
		if whose, ok := m.people[n]; ok && whose != sub {
			return false, nil
		}
	}
	if take { // there is no older one of these, in which two may look alike
		m.people[alike(name)], m.people[looks(name)] = sub, sub
	}
	return true, nil
}
