package phone

import (
	"strings"
	"unicode/utf8"
)

// cut is s in valid UTF-8 without control characters but line breaks and
// tabs, at most n bytes, cut at a character.
func cut(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r >= 0x7f && r <= 0x9f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// oneLine is cut with every blank a single space.
func oneLine(s string, n int) string { return cut(strings.Join(strings.Fields(s), " "), n) }
