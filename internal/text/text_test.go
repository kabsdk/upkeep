package text

import "testing"

func TestText(t *testing.T) {
	for _, c := range []struct{ in, line, entry string }{
		{"Complete!", "Complete!", "Complete!"},
		{"a\tb  c\u00a0d é 日本 👍", "a\tb  c\u00a0d é 日本 👍", "a\tb  c\u00a0d é 日本 👍"},
		{"\x1b[1;32mok\x1b[0m\r\n", "ok", "?[1;32mok?[0m"},
		{"one\ntwo\r\n three\n", "one two   three", "one; two ;  three"},
		{"10%\r20%", "10% 20%", "10% 20%"},
		{"a\x07b\x1b]0;title", "ab]0;title", "a?b?]0;title"},
		{"a\u202eb\u2066c\u200bd", "abcd", "a?b?c?d"}, // turned, set apart and a space that nobody sees
		{"می\u200cروم 👩\u200d🔧", "می\u200cروم 👩\u200d🔧", "می\u200cروم 👩\u200d🔧"},
		{"a\u0085b\u2028c\u009bd", "a b cd", "a b c?d"},
		{"a\xffb", "a\ufffdb", "a\ufffdb"},
		{"", "", ""},
	} {
		if got := Line(c.in); got != c.line {
			t.Errorf("Line(%q) = %q, not %q", c.in, got, c.line)
		}
		if got := Entry(c.in); got != c.entry {
			t.Errorf("Entry(%q) = %q, not %q", c.in, got, c.entry)
		}
	}
}
