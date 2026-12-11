package widget

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// wrapped returns the lines of s wrapped to w cells.
func wrapped(s string, w int) []string {
	p := NewPainter(paletteTheme)
	var out []line
	for _, para := range paragraphs([]Span{{Text: s}}) {
		out = p.wrapPara(para, w, out)
	}
	return lineTexts(out)
}

func TestWrapBreaksAtSpacesAndLongTokensAnywhere(t *testing.T) {
	for _, c := range []struct {
		text string
		w    int
		want []string
	}{
		{"the quick brown fox", 10, []string{"the quick", "brown fox"}},
		{"the quick brown fox", 9, []string{"the quick", "brown fox"}},
		{"the quick brown fox", 5, []string{"the", "quick", "brown", "fox"}},
		// a token longer than the line breaks anywhere, the rest of it
		// shares a line with the next word
		{"abcdefghijklmnop qr", 5, []string{"abcde", "fghij", "klmno", "p qr"}},
		{"see https://example.com/a/long/path now", 12, []string{"see", "https://exam", "ple.com/a/lo", "ng/path now"}},
		// the spaces a line breaks at are dropped, indentation is kept
		{"a    b", 3, []string{"a", "b"}},
		{"  indented text", 10, []string{"  indented", "text"}},
		// paragraphs stay apart, an empty one is an empty line
		{"one\n\ntwo", 10, []string{"one", "", "two"}},
		{"", 10, []string{""}},
	} {
		if got := wrapped(c.text, c.w); !slices.Equal(got, c.want) {
			t.Errorf("%q at %d: %q, want %q", c.text, c.w, got, c.want)
		}
	}
}

func TestWideGraphemesNeverSplitAcrossLines(t *testing.T) {
	text := "日本語のテキスト👩‍👩‍👧é́x"
	for w := 1; w <= 9; w++ {
		lines := wrapped(text, w)
		if got := strings.Join(lines, ""); got != text {
			t.Fatalf("at %d the lines %q do not join to the text", w, lines)
		}
		for _, l := range lines {
			if lw := textWidth(l); lw > max(w, 2) {
				t.Errorf("at %d the line %q is %d cells", w, l, lw)
			}
		}
		// every cluster of the text is whole on one line
		for _, l := range lines {
			for len(l) > 0 {
				cl, _ := screen.FirstCluster(l)
				if !strings.Contains(text, cl) {
					t.Errorf("at %d the cluster %q is cut", w, cl)
				}
				l = l[len(cl):]
			}
		}
	}
	if got := wrapped("日本語", 5); !slices.Equal(got, []string{"日本", "語"}) {
		t.Errorf("at 5: %q", got)
	}

	// painted, the wide characters sit whole in their cells
	c := paintAt(NewPainter(paletteTheme), Text(Span{Text: "ab日本語"}), 5)
	if got := plainRows(c); !slices.Equal(got, []string{"ab日", "本語"}) {
		t.Errorf("painted: %q", got)
	}
}

func TestControlCharactersAreStrippedFromForeignText(t *testing.T) {
	foreign := "ok\x1b[31mred\x07\u009b2J\x00x\ttab\r\nnext\rline\x7f\xffend"
	if got, want := sanitize(foreign), "ok[31mred2Jx    tab\nnextline�end"; got != want {
		t.Errorf("sanitized: %q, want %q", got, want)
	}
	if s := "plain text, nothing to strip"; sanitize(s) != s {
		t.Error("clean text changed")
	}

	root := &Element{Border: BorderThin, Title: "ti\x1b]0;x\atle\nend", Children: []*Element{
		Text(Span{Text: foreign}),
		Label("lab\x1b[2Jel", screen.Style{}),
	}}
	c := paintAt(NewPainter(paletteTheme), root, 30)
	w, h := c.Size()
	for y := range h {
		for x := range w {
			cell := c.At(x, y)
			for _, r := range cell.S {
				if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
					t.Fatalf("cell %d,%d holds the control %U", x, y, r)
				}
			}
		}
	}
	want := []string{
		"┌─ ti]0;xtle end ────────────┐",
		"│ok[31mred2Jx    tab         │",
		"│nextline�end                │",
		"│lab[2Jel                    │",
		"└────────────────────────────┘",
	}
	if got := plainRows(c); !slices.Equal(got, want) {
		t.Errorf("painted:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// a stream strips them too, delta by delta
	s := NewStream(Span{Text: "a\x1b"}, Span{Text: "[1mb\r"}, Span{Text: "\nc"})
	if s.Paragraphs() != 2 {
		t.Errorf("stream paragraphs: %d", s.Paragraphs())
	}
	if got := lineTexts(s.lines(NewPainter(paletteTheme), 20)); !slices.Equal(got, []string{"a[1mb", "c"}) {
		t.Errorf("stream: %q", got)
	}
}

func TestADisagreeingClusterIsDrawnAsReplacementWithoutMode2027(t *testing.T) {
	text := "a❤️b👍🏽c日d"
	el := Text(Span{Text: text})

	p := NewPainter(paletteTheme)
	c := paintAt(p, el, 12)
	var got []screen.Cell
	for x := range 10 {
		got = append(got, c.At(x, 0))
	}
	want := []screen.Cell{
		{S: "a", W: 1}, {S: "�", W: 1}, {S: " ", W: 1}, {S: "b", W: 1},
		{S: "�", W: 1}, {S: " ", W: 1}, {S: "c", W: 1},
		// a wide character both measures agree on stays
		{S: "日", W: 2}, {S: "", W: 0}, {S: "d", W: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("without 2027:\n got %+v\nwant %+v", got, want)
	}

	// once the terminal confirmed 2027 the clusters are drawn as they are,
	// in the same cells
	p = NewPainter(paletteTheme)
	p.Mode2027 = true
	c = paintAt(p, el, 12)
	if cell := c.At(1, 0); cell.S != "❤️" || cell.W != 2 {
		t.Errorf("with 2027 cell 1 is %+v", cell)
	}
	if cell := c.At(4, 0); cell.S != "👍🏽" || cell.W != 2 {
		t.Errorf("with 2027 cell 4 is %+v", cell)
	}
	if cell := c.At(9, 0); cell.S != "d" {
		t.Errorf("with 2027 cell 9 is %+v", cell)
	}
}

func TestEllipsisCutsAtAClusterBoundary(t *testing.T) {
	p := NewPainter(paletteTheme)
	for _, c := range []struct {
		text string
		w    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"a longer label", 10, "a longer …"},
		{"日本語テキスト", 6, "日本…"},
		{"ab", 1, "a"}, // no room for the mark and a cell of text
	} {
		ln := p.truncPara(paragraphs([]Span{{Text: c.text}})[0], c.w)
		if got := lineTexts([]line{ln})[0]; got != c.want {
			t.Errorf("%q at %d: %q, want %q", c.text, c.w, got, c.want)
		}
		if ln.w > c.w {
			t.Errorf("%q at %d is %d cells", c.text, c.w, ln.w)
		}
	}
	// the ASCII set's mark is three dots
	a := NewPainter(asciiTheme(t))
	if got := lineTexts([]line{a.truncPara([]Span{{Text: "a longer label"}}, 10)})[0]; got != "a longe..." {
		t.Errorf("ascii: %q", got)
	}
}

// goldenTree is a small screen of everything text does: styled spans, a
// link, a wrapped paragraph, a bordered box with a title, labels cut with
// an ellipsis and wide characters.
func goldenTree(th ui.Theme, which string) *Element {
	strong := RoleStyle(th, ui.RoleStrong, ui.GroundNone)
	muted := RoleStyle(th, ui.RoleMuted, ui.GroundNone)
	accent := RoleStyle(th, ui.RoleAccent, ui.GroundNone)
	warning := RoleStyle(th, ui.RoleWarning, ui.GroundNone)
	comment := RoleStyle(th, ui.RoleComment, ui.GroundNone)
	link := accent
	link.Underline = 1
	link.Link = "https://example.com/docs"
	raised := RoleStyle(th, ui.RoleInk, ui.GroundRaised)
	switch which {
	case "wrapped":
		return &Element{Gap: 1, Children: []*Element{
			Text(
				Span{Text: "Wrapping ", Style: strong},
				Span{Text: "follows the width of every grapheme cluster, so a line never spills over its box; ", Style: screen.Style{}},
				Span{Text: "see the docs", Style: link},
				Span{Text: " for the details of 日本語 text.", Style: muted},
			),
			{Pad: PadXY(2, 0), Style: raised, Children: []*Element{
				Text(Span{Text: "An indented block on a raised ground keeps its padding on every line it wraps to.", Style: warning}),
			}},
		}}
	case "borders":
		return &Element{Gap: 0, Children: []*Element{
			{Border: BorderRounded, Title: "Rounded", BorderStyle: comment, TitleStyle: strong, Children: []*Element{
				Text(Span{Text: "inside a rounded border"}),
			}},
			{Dir: Row, Gap: 1, Children: []*Element{
				{W: Fill(1), Border: BorderThin, Title: "Thin", BorderStyle: muted, Children: []*Element{Label("left", accent)}},
				{W: Fill(2), Border: BorderThick, Title: "A thick border with a long title", BorderStyle: warning, Children: []*Element{
					Text(Span{Text: "right, twice as wide"}),
				}},
			}},
			{Border: BorderThin, Children: []*Element{Text(Span{Text: "no title"})}},
		}}
	}
	// ellipsis
	return &Element{Children: []*Element{
		Label("A label that is cut with an ellipsis when the screen is narrow", strong),
		{Dir: Row, Gap: 1, Children: []*Element{
			Label("name", accent),
			{W: Fill(1), Spans: []Span{{Text: "a description that takes what is left of the row and no more", Style: muted}}, Truncate: true},
			Label("12:04", comment),
		}},
		Label("日本語のテキストも省略されます、幅に合わせて", warning),
	}}
}

func TestWrappedTextGolden(t *testing.T) { paintGoldens(t, "wrapped") }

func TestBordersGolden(t *testing.T) { paintGoldens(t, "borders") }

func TestEllipsisGolden(t *testing.T) { paintGoldens(t, "ellipsis") }

func paintGoldens(t *testing.T, which string) {
	for _, tier := range tiers(t) {
		for _, w := range []int{20, 80, 160} {
			p := NewPainter(tier.theme)
			c := paintAt(p, goldenTree(tier.theme, which), w)
			assertGolden(t, which+"-"+tier.name+"-"+strconv.Itoa(w), c)
			for _, l := range c.Lines() {
				if !utf8.ValidString(l) {
					t.Errorf("%s at %d: a row is not UTF-8", which, w)
				}
			}
		}
	}
}

func TestWidthsAgreeWithTheCanvas(t *testing.T) {
	for _, s := range []string{
		"plain ascii", "日本語", "é́ combining", "❤️ 👍🏽 👩‍👩‍👧", "áb", "́lead", "tab\there", "ok\x1b[1mbold",
	} {
		clean := oneLine(s)
		c := screen.New(80, 1)
		if drawn := c.Text(0, 0, clean, screen.Style{}, 80); drawn != textWidth(clean) {
			t.Errorf("%q: the canvas draws %d cells, widget measures %d", s, drawn, textWidth(clean))
		}
	}
}

func TestAClusterAcrossTwoSpansStaysWhole(t *testing.T) {
	bold := screen.Style{Attrs: screen.Bold}
	const accented = "e\u0301" // e and a combining acute accent: one cluster
	for _, c := range []struct {
		name  string
		spans []Span
		want  string
	}{
		{"same style", []Span{{Text: "e"}, {Text: "\u0301x"}}, accented + "x"},
		{"another style", []Span{{Text: "e"}, {Text: "\u0301x", Style: bold}}, accented + "x"},
		{"a mark alone", []Span{{Text: "ae"}, {Text: "\u0301"}, {Text: "x"}}, "a" + accented + "x"},
	} {
		p := NewPainter(paletteTheme)
		el := Text(c.spans...)
		if n, want := p.natural(el), textWidth(c.want); n != want {
			t.Errorf("%s: natural width %d, want %d", c.name, n, want)
		}
		canvas := paintAt(p, el, 10)
		if row := plainRows(canvas)[0]; row != c.want {
			t.Errorf("%s: the row is %q, want %q", c.name, row, c.want)
		}
		// the cluster is in the style of the span it starts in
		x := strings.Index(c.want, "e")
		if cell := canvas.At(x, 0); cell.S != accented || cell.Style.Attrs&screen.Bold != 0 {
			t.Errorf("%s: the cell is %+v", c.name, cell)
		}
	}
	// a stream mends a delta in another style the same way
	s := NewStream(Span{Text: "e"})
	s.Append(Span{Text: "\u0301x", Style: bold})
	if got := lineTexts(s.lines(NewPainter(paletteTheme), 10)); len(got) != 1 || got[0] != accented+"x" {
		t.Errorf("the stream's lines: %q", got)
	}
}

func TestMarksTakeEveryClusterAByteOfWhichTheyCover(t *testing.T) {
	// clusters of one to many bytes, across two spans and three paragraphs
	el := &Element{Spans: []Span{{Text: "ab❤️c é\nxy"}, {Text: "z👩‍👩‍👧w\n\nend"}}}
	text := el.Text()
	// want is the clusters of a mark the slow way: every cluster of every
	// paragraph, by its byte range in the text; an empty mark has none
	want := func(m Mark) []glyphMark {
		var out []glyphMark
		if m.End <= m.Start {
			return nil
		}
		base := 0
		for pi, para := range textParas(el) {
			g0, g1 := -1, -1
			at := base
			for gi, g := range appendGlyphs(nil, para) {
				if at < m.End && at+int(g.n) > m.Start {
					if g0 < 0 {
						g0 = gi
					}
					g1 = gi + 1
				}
				at += int(g.n)
			}
			if g0 >= 0 {
				out = append(out, glyphMark{para: int32(pi), g0: int32(g0), g1: int32(g1)})
			}
			base = at + 1
		}
		return out
	}
	for start := 0; start <= len(text); start++ {
		for end := start; end <= len(text)+1; end++ {
			m := Mark{Start: start, End: end}
			el.Marks = []Mark{m}
			got := markGlyphs(el)
			for i := range got {
				got[i].idx = 0
			}
			if w := want(m); len(got)+len(w) > 0 && !slices.Equal(got, w) {
				t.Errorf("bytes %d to %d of %q: the clusters are %+v, want %+v", start, end, text, got, w)
			}
		}
	}
	// a mark on every byte but a newline is one, in order
	el.Marks = el.Marks[:0]
	for i := range len(text) {
		el.Marks = append(el.Marks, Mark{Start: i, End: i + 1})
	}
	got := markGlyphs(el)
	if len(got) != len(text)-strings.Count(text, "\n") || !slices.IsSortedFunc(got, func(a, b glyphMark) int {
		return cmp.Or(cmp.Compare(a.para, b.para), cmp.Compare(a.g0, b.g0))
	}) {
		t.Errorf("a mark per byte gives %d marks: %+v", len(got), got)
	}
}
