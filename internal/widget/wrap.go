package widget

import (
	"strings"
	"unicode/utf8"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Wrapping by grapheme width. Every width here comes from
// screen.FirstCluster, the measurement the canvas draws with, so a line
// wrapped to w cells takes exactly w cells or fewer on the canvas. Words
// break at spaces; a token wider than the line breaks between any two
// clusters; a cluster is never split, so a wide character that does not
// fit at the end of a line starts the next one.

// tabWidth is the number of spaces a tab of foreign text becomes.
const tabWidth = 4

// sanitize makes foreign text safe to measure and draw: C0 and C1 control
// characters and DEL are removed, except a newline (a paragraph break) and
// a tab (four spaces); CR LF is a newline and a lone CR is removed; invalid
// UTF-8 becomes U+FFFD. Text that needs none of it is returned as it is,
// without a copy.
func sanitize(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\n') || b == 0x7f || (b == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] < 0xa0) {
			clean = false
			break
		}
	}
	if clean && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n == 1:
			b.WriteRune(utf8.RuneError)
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString(strings.Repeat(" ", tabWidth))
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			// dropped: CR (a CR LF keeps its LF), ESC and every other control
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// oneLine is s sanitized with its newlines as spaces: a title or a label
// that has a single line to draw on.
func oneLine(s string) string {
	return strings.ReplaceAll(sanitize(s), "\n", " ")
}

// textWidth is the cells s takes on the canvas; s is sanitized.
func textWidth(s string) int {
	w := 0
	for len(s) > 0 {
		cl, cw := screen.FirstCluster(s)
		s = s[len(cl):]
		w += cw
	}
	return w
}

// paragraphs sanitizes spans and splits them at newlines. Each paragraph
// is a slice of spans without a newline; an empty paragraph is an empty
// line. The spans point into the text of the input, so splitting copies
// no text that needed no sanitizing.
func paragraphs(spans []Span) [][]Span {
	var out [][]Span
	cur := []Span{}
	for _, sp := range spans {
		t := sanitize(sp.Text)
		for {
			i := strings.IndexByte(t, '\n')
			if i < 0 {
				break
			}
			if i > 0 {
				cur = addSpan(cur, Span{Text: t[:i], Style: sp.Style})
			}
			out = append(out, cur)
			cur = []Span{}
			t = t[i+1:]
		}
		if t != "" {
			cur = addSpan(cur, Span{Text: t, Style: sp.Style})
		}
	}
	return append(out, cur)
}

// addSpan appends sp to a paragraph, mended so no cluster spans two
// spans: the start of sp's text that continues the last cluster of the
// paragraph (a combining mark after a letter, a ZWJ sequence cut in two)
// goes to the span before, in its style. Clusters are measured and drawn
// span by span, so a cluster cut at a span's edge would lose its marks.
// The last span is replaced, never changed in place.
func addSpan(para []Span, sp Span) []Span {
	if n := len(para); n > 0 {
		if k := continuation(para[n-1].Text, sp.Text); k > 0 {
			para = append(para[:n-1:n-1], Span{Text: para[n-1].Text + sp.Text[:k], Style: para[n-1].Style})
			sp.Text = sp.Text[k:]
		}
	}
	if sp.Text == "" {
		return para
	}
	return append(para, sp)
}

// continuation is the number of bytes at the start of t that belong to the
// last cluster of prev; 0 when a cluster boundary lies between the two.
func continuation(prev, t string) int {
	if prev == "" || t == "" || t[0] < utf8.RuneSelf && prev[len(prev)-1] < utf8.RuneSelf {
		return 0 // two ASCII bytes never form one cluster (but CR LF)
	}
	// the last cluster of prev, from a tail long enough for any cluster a
	// terminal draws
	tail := prev[max(len(prev)-64, 0):]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	last := tail
	for len(tail) > 0 {
		cl, _ := screen.FirstCluster(tail)
		last, tail = tail, tail[len(cl):]
	}
	cl, _ := screen.FirstCluster(last + t)
	return min(max(len(cl)-len(last), 0), len(t))
}

// glyph is one grapheme cluster of a paragraph: where its bytes are and the
// cells it takes.
type glyph struct {
	span  int32 // index of the span in the paragraph
	off   int32 // byte offset in the span's text
	n     int32 // bytes
	w     int8  // cells: 0, 1 or 2
	space bool  // an ASCII space: a line may break after it
}

// appendGlyphs appends the clusters of para to dst.
func appendGlyphs(dst []glyph, para []Span) []glyph {
	for si, sp := range para {
		s := sp.Text
		for off := 0; off < len(s); {
			cl, w := screen.FirstCluster(s[off:])
			dst = append(dst, glyph{span: int32(si), off: int32(off), n: int32(len(cl)), w: int8(w), space: cl == " "})
			off += len(cl)
		}
	}
	return dst
}

// run is a piece of one line in one span's style. text is a substring of
// the span; st points at the span's style (nil: the element's ground).
// mark is set for the ellipsis of a cut line, which is no text of the
// span: the selection and the marks pass over it.
type run struct {
	text string
	st   *screen.Style
	w    int
	mark bool
}

// line is one line of laid-out text. para and start are where it starts:
// the paragraph and the index of its first cluster there, the same at
// every width, so a reader's line can be found again after a resize (and
// a selection's end, or a mark, at any width).
type line struct {
	runs  []run
	w     int
	para  int32
	start int32
}

// end is the index after the last cluster of the paragraph that l shows
// (the spaces a wrap drops between two lines are on neither). It counts
// the clusters: only the selection and the marks ask, so a line does not
// carry the count.
func (l line) end() int32 {
	g := l.start
	for _, r := range l.runs {
		if r.mark {
			break
		}
		for s := r.text; len(s) > 0; g++ {
			cl, _ := screen.FirstCluster(s)
			s = s[len(cl):]
		}
	}
	return g
}

// makeLine turns consecutive glyphs of para into a line, one run per span.
func makeLine(para []Span, gs []glyph) line {
	var ln line
	for i := 0; i < len(gs); {
		j := i
		w := 0
		for j < len(gs) && gs[j].span == gs[i].span {
			w += int(gs[j].w)
			j++
		}
		sp := &para[gs[i].span]
		ln.runs = append(ln.runs, run{text: sp.Text[gs[i].off : gs[j-1].off+gs[j-1].n], st: &sp.Style, w: w})
		ln.w += w
		i = j
	}
	return ln
}

// wrapPara appends the lines of one paragraph wrapped to width cells to
// out. Leading spaces of the paragraph are kept (indentation); the spaces
// a line breaks at are dropped. A width below 1 gives no lines.
func (p *Painter) wrapPara(para []Span, width int, out []line) []line {
	if width < 1 {
		return out
	}
	g := appendGlyphs(p.glyphs[:0], para)
	p.glyphs = g
	if len(g) == 0 {
		return append(out, line{})
	}
	for i := 0; i < len(g); {
		if i > 0 {
			for i < len(g) && g[i].space {
				i++
			}
			if i == len(g) {
				break
			}
		}
		cw, j, brk, word := 0, i, -1, false
		for j < len(g) {
			gw := int(g[j].w)
			if cw+gw > width {
				break
			}
			cw += gw
			if g[j].space {
				if word {
					brk = j + 1
				}
			} else {
				word = true
			}
			j++
		}
		end := j
		if j < len(g) {
			switch {
			case g[j].space:
				// the line ends at a space: break there
			case brk > i:
				end = brk
			case j == i:
				// one cluster wider than the whole line: it gets a line of
				// its own and the canvas cuts it
				end = i + 1
			}
		}
		e := end
		if end < len(g) {
			for e > i && g[e-1].space {
				e--
			}
		}
		ln := makeLine(para, g[i:e])
		ln.start = int32(i)
		out = append(out, ln)
		i = end
	}
	return out
}

// WrapSpans is spans broken into lines of at most width cells as a text
// element wraps them (wrapPara), each line its spans: for a custom
// painter that lays text out itself, such as a table's cell. A cluster
// wider than width is alone on a line that is wider, for the canvas to
// cut. The spans are sanitized, and a newline starts a line. A width
// below 1 gives no lines.
func WrapSpans(spans []Span, width int) [][]Span {
	var p Painter
	var out [][]Span
	var lines []line
	for _, para := range paragraphs(spans) {
		lines = p.wrapPara(para, width, lines[:0])
		for _, ln := range lines {
			l := make([]Span, 0, len(ln.runs))
			for _, r := range ln.runs {
				var st screen.Style
				if r.st != nil {
					st = *r.st
				}
				l = append(l, Span{Text: r.text, Style: st})
			}
			out = append(out, l)
		}
	}
	return out
}

// truncPara is one paragraph on one line of width cells: as it is when it
// fits, else cut between clusters with the theme's ellipsis after the cut
// in the style of the last span kept. When the width leaves no room for
// the ellipsis and one cell of text the cut has no mark, as ui.CutEnd.
func (p *Painter) truncPara(para []Span, width int) line {
	if width < 1 {
		return line{}
	}
	g := appendGlyphs(p.glyphs[:0], para)
	p.glyphs = g
	total := 0
	for _, x := range g {
		total += int(x.w)
	}
	if total <= width {
		return makeLine(para, g)
	}
	mark := p.Theme.Glyph(ui.GlyphEllipsis)
	mw := textWidth(mark)
	if mw >= width {
		mark, mw = "", 0
	}
	k, cw := 0, 0
	for k < len(g) && cw+int(g[k].w) <= width-mw {
		cw += int(g[k].w)
		k++
	}
	ln := makeLine(para, g[:k])
	if mark != "" {
		var st *screen.Style
		switch {
		case k > 0:
			st = &para[g[k-1].span].Style
		case len(para) > 0:
			st = &para[0].Style
		}
		ln.runs = append(ln.runs, run{text: mark, st: st, w: mw, mark: true})
		ln.w += mw
	}
	return ln
}

// cutLine cuts sanitized one-line text to width cells with the theme's
// ellipsis, for titles.
func (p *Painter) cutLine(s string, width int) string {
	ln := p.truncPara([]Span{{Text: s}}, width)
	var b strings.Builder
	for _, r := range ln.runs {
		b.WriteString(r.text)
	}
	return b.String()
}

// paraWidth is the cells a paragraph takes on one line.
func paraWidth(para []Span) int {
	w := 0
	for _, sp := range para {
		w += textWidth(sp.Text)
	}
	return w
}
