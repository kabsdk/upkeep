// Package text shows what somebody else said, such as a script, an agent, the Upkeep server or a person, as no more than text: in a
// terminal, and in the log.
package text

import (
	"regexp"
	"strings"
	"unicode"
)

// Shown says whether a character is shown as itself and changes nothing around it: letters, marks, digits, signs, spaces and tabs. A
// line break, a control character and one that turns the direction of the text after it are not. The two that join letters, or keep them
// apart, are: Persian and some emoji need them.
func Shown(c rune) bool { return c == '\t' || c == '\u200c' || c == '\u200d' || unicode.IsGraphic(c) }

// escape is a terminal's control sequence, such as a colour.
var escape = regexp.MustCompile(`\x1b\[[0-9:;<=>?]*[ -/]*[@-~]`)

// Line is s for a terminal: one line, without what the terminal would take for more than text.
func Line(s string) string {
	return clean(strings.TrimRight(escape.ReplaceAllString(s, ""), "\r\n"), -1)
}

// Entry is s for a log's message, which is one line. What cannot be shown is a ? there, so that nobody takes the text for
// another one, and "; " stands between two lines, as of a list of problems.
func Entry(s string) string {
	return clean(strings.ReplaceAll(strings.TrimRight(s, "\r\n"), "\n", "; "), '?')
}

// clean puts a space for a line break of any sort, and other for whatever else is not shown; -1 leaves it out.
func clean(s string, other rune) string {
	return strings.Map(func(c rune) rune {
		switch {
		case Shown(c):
			return c
		case unicode.IsSpace(c):
			return ' '
		}
		return other
	}, s)
}

var key = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,39}$`)

// Key is a config's key in a message of check-config. That may have been given another file by mistake, such as a private key or
// /etc/shadow, and what it says goes into logs: so what looks like no key is not repeated.
func Key(s string) string {
	if key.MatchString(s) {
		return s
	}
	return "(not shown, as no key looks like that: is this the config?)"
}
