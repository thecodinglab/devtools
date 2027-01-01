package rowfilter_test

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"devtools/internal/client/rowfilter"
	"github.com/charmbracelet/x/ansi"
)

// The app draws the rows with a parser of its own
// (ios/DevtoolsKit/Sources/Terminal), and what it measures has to be what is
// measured here, or its cells stand beside those of the desktop. Three files
// say it for both: widths.txt has the width of every Unicode scalar,
// conjuncts.txt the letters and signs that join into one cluster, which the
// tables of a phone may not know yet, and cells.txt what Parse makes of rows
// whose clusters are hard to tell. The tests of the app read the same files,
// and `ios/widths.sh` makes its tables from the first two.
//
// After an update of x/ansi or of the tables below it:
//
//	go test ./internal/client/rowfilter -run Golden -write
var write = flag.Bool("write", false, "write the golden files instead of comparing with them")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := "testdata/" + name
	if *write {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s is not what is measured now; write it anew with -write, and ios/widths.sh after it", path)
	}
}

// ranges writes a line for each range of the scalars a row can hold whose
// class is not "".
func ranges(b *strings.Builder, class func(r rune) string) {
	first, now := rune(0), ""
	for r := rune(0x20); r <= utf8.MaxRune+1; r++ {
		c := ""
		if utf8.ValidRune(r) && r != 0x7f && (r < 0x80 || r > 0x9f) {
			c = class(r)
		}
		if c == now {
			continue
		}
		if now != "" {
			fmt.Fprintf(b, "%04X %04X %s\n", first, r-1, now)
		}
		first, now = r, c
	}
}

func TestGoldenWidths(t *testing.T) {
	var b strings.Builder
	b.WriteString("# The scalars that are not one cell wide on their own: first, last, width.\n")
	b.WriteString("# Written by TestGoldenWidths of internal/client/rowfilter.\n")
	ranges(&b, func(r rune) string {
		if w := ansi.StringWidth(string(r)); w != 1 {
			return strconv.Itoa(w)
		}
		return ""
	})
	golden(t, "widths.txt", b.String())
}

// TestGoldenConjuncts finds the two classes of rule GB9c of Unicode by what
// they do: a consonant, a linker and a consonant are one cluster.
func TestGoldenConjuncts(t *testing.T) {
	const ka, virama = "\u0915", "\u094d"
	one := func(s string) bool {
		c, _ := ansi.FirstGraphemeCluster(s, ansi.GraphemeWidth)
		return c == s
	}
	var b strings.Builder
	b.WriteString("# The scalars that make conjuncts: first, last, consonant or linker.\n")
	b.WriteString("# Written by TestGoldenConjuncts of internal/client/rowfilter.\n")
	ranges(&b, func(r rune) string {
		switch {
		case one(ka + string(r) + ka):
			return "linker"
		case one(ka+virama+string(r)) && !one(ka+string(r)):
			return "consonant"
		}
		return ""
	})
	golden(t, "conjuncts.txt", b.String())
}

// clusters are rows whose division into clusters, or whose widths, depend on
// more than one scalar.
var clusters = []string{
	"plain ascii",
	"e\u0301a\u0308\u0304o", // combining marks
	"\u0301at the start",    // a mark with nothing to stand on
	"a\u200bb\u200cc\u200dd",
	"soft\u00adhyphen",
	"#\ufe0f\u20e3 1\ufe0f\u20e3 1\u20e3 a\ufe0f",   // keycaps
	"\u2764 \u2764\ufe0f \u2764\ufe0e \u231a\ufe0e", // text and emoji presentation
	"\u26a0\ufe0f\u2714\ufe0f\u2713\u2717\u23f5",
	"\U0001f44d\U0001f3fd\U0001f3fd \U0001f3fd",
	"\U0001f468\u200d\U0001f469\u200d\U0001f467\u200d\U0001f466 \U0001f3f3\ufe0f\u200d\U0001f308",
	"\U0001f468\u200d \u200d\U0001f469 a\u200d\U0001f469",
	"\U0001f1e6\U0001f1f9\U0001f1e9\U0001f1ea \U0001f1e6 \U0001f1e6\U0001f1f9\U0001f1e9", // flags, one of them half
	"\U0001f3f4\U000e0067\U000e0062\U000e0073\U000e0063\U000e0074\U000e007f",
	"\u1100\u1161\u11a8\uac00\u11a8\u1100 \u1161",                                      // Hangul from its letters
	"\u0915\u094d\u0937\u093f \u0928\u092e\u0938\u094d\u0924\u0947 \u0995\u09cd\u09b7", // Indic conjuncts
	"\u0e01\u0e33 \u0e40\u0e01\u0e35\u0e48 \u0eb3",                                     // Thai and Lao
	"\u0600\u0661 \u06dd\u0662 \u0644\u0627\u064e",                                     // signs before a number
	"\u05e9\u05c1\u05dc\u05d5\u05dd",
	"\u65e5\u672c\u8a9e\u3002\uff21\uff71\uff9e\u304b\u3099",
	"\u2500\u2502\u256d\u2588\u2592\u2801\ue0b0\uf120",
	"\u2026\u2014\u00b7\u2192\u25cf\u25cb\u2605\u00a9\u00a9\ufe0f\u2122",
	"\U0010eeee\u0305\u0305\U0010eeee\u0305\u030d",
	"\u2060\ufeffx\u180ey\u034fz",
	"\u0378\U0001faff\U0003fffd\U000e0001q",
	"\u0b95\u0bca \u1019\u1039\u1019 \u17c0\u1780\u17d2\u1781",
	"\U00013430\U00013431 \U0001d165\U0001d16e",
	"a\x1b[0;1m\u0301b\x1b[0m\u200d\U0001f469",
}

func TestGoldenCells(t *testing.T) {
	var b strings.Builder
	b.WriteString("# A row, and the width and the text of each of its cells.\n")
	b.WriteString("# Written by TestGoldenCells of internal/client/rowfilter.\n")
	for _, row := range clusters {
		cells, err := rowfilter.Parse(row, 200)
		if err != nil {
			t.Fatalf("%+q: %v", row, err)
		}
		b.WriteString(strconv.QuoteToASCII(row))
		for _, c := range cells {
			if c.W > 0 {
				fmt.Fprintf(&b, " %d%s", c.W, strconv.QuoteToASCII(c.S))
			}
		}
		b.WriteByte('\n')
	}
	golden(t, "cells.txt", b.String())
}
