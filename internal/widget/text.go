package widget

import (
	"cmp"
	"slices"
	"strings"

	"devtools/internal/screen"
)

// Text layout: the lines of a Spans element are wrapped (or cut) once per
// width and kept in the layout cache with its box; a Stream keeps its own
// lines per paragraph, so a delta wraps only the paragraphs it touched.

// textLines lays out the text of e at width w: one or more lines per
// paragraph.
func (p *Painter) textLines(e *Element, w int) []line {
	if e.Stream != nil {
		return e.Stream.lines(p, w)
	}
	paras := paragraphs(e.Spans)
	out := make([]line, 0, len(paras))
	for pi, para := range paras {
		p.stats.Wrapped++
		from := len(out)
		if e.Truncate {
			if w >= 1 {
				out = append(out, p.truncPara(para, w))
			}
		} else {
			out = p.wrapPara(para, w, out)
		}
		for k := from; k < len(out); k++ {
			out[k].para = int32(pi)
		}
	}
	return out
}

// textNatural is the width of the widest paragraph of e.
func textNatural(e *Element) int {
	if e.Stream != nil {
		return e.Stream.natural()
	}
	w := 0
	for _, para := range paragraphs(e.Spans) {
		w = max(w, paraWidth(para))
	}
	return w
}

// Stream is text that grows while a turn streams: an agent's message, the
// output of a command. The caller keeps one per item across frames, appends
// each delta and puts it in an element (Element.Stream) whose Version it
// bumps with Version. The stream keeps the wrapped lines of every paragraph
// for the width it was last laid out at; an append marks only the last
// paragraph and the ones it adds, so laying out after a delta wraps those
// alone. A new width wraps every paragraph again.
type Stream struct {
	paras   [][]Span // sanitized, without newlines
	version uint64

	w       int      // the width wrapped is valid for
	wrapped [][]line // per paragraph; valid for those below valid
	valid   int
}

// NewStream returns a stream holding spans.
func NewStream(spans ...Span) *Stream {
	s := &Stream{}
	s.Append(spans...)
	return s
}

// Version counts the changes of the stream; it grows with every append
// that changes the text.
func (s *Stream) Version() uint64 { return s.version }

// Paragraphs is the number of paragraphs.
func (s *Stream) Paragraphs() int { return len(s.paras) }

// Append adds text at the end: its first line continues the last
// paragraph, each newline starts a new one. Text is sanitized like every
// span. A span that continues a span of the same style extends it.
func (s *Stream) Append(spans ...Span) {
	for _, sp := range spans {
		t := sanitize(sp.Text)
		for first := true; ; first = false {
			i := strings.IndexByte(t, '\n')
			part := t
			if i >= 0 {
				part = t[:i]
			}
			if !first || len(s.paras) == 0 {
				s.paras = append(s.paras, nil)
				s.touch(len(s.paras) - 1)
			}
			if part != "" {
				last := len(s.paras) - 1
				s.paras[last] = appendSpan(s.paras[last], Span{Text: part, Style: sp.Style})
				s.touch(last)
			}
			if i < 0 {
				break
			}
			t = t[i+1:]
		}
	}
}

// appendSpan adds sp to a paragraph, joined to its last span when the
// styles are the same, else mended at the edge like the spans of an
// element (addSpan). The last span is replaced, never changed in place:
// lines wrapped before point into the text it had.
func appendSpan(para []Span, sp Span) []Span {
	if n := len(para); n > 0 && para[n-1].Style == sp.Style {
		joined := make([]Span, n)
		copy(joined, para)
		joined[n-1].Text += sp.Text
		return joined
	}
	return addSpan(para, sp)
}

// touch records that paragraph i changed.
func (s *Stream) touch(i int) {
	s.valid = min(s.valid, i)
	s.version++
}

// lines returns every line of the stream at width w, wrapping only the
// paragraphs that changed since the last call at that width. The slice is
// new on every call: a box laid out before keeps the lines it had.
func (s *Stream) lines(p *Painter, w int) []line {
	if w != s.w {
		s.w, s.valid = w, 0
	}
	if len(s.wrapped) > len(s.paras) {
		s.wrapped = s.wrapped[:len(s.paras)]
	}
	for len(s.wrapped) < len(s.paras) {
		s.wrapped = append(s.wrapped, nil)
	}
	n := 0
	for i := range s.paras {
		if i >= s.valid {
			s.wrapped[i] = p.wrapPara(s.paras[i], w, nil)
			for k := range s.wrapped[i] {
				s.wrapped[i][k].para = int32(i)
			}
			p.stats.Wrapped++
		}
		n += len(s.wrapped[i])
	}
	s.valid = len(s.paras)
	out := make([]line, 0, n)
	for _, ls := range s.wrapped {
		out = append(out, ls...)
	}
	return out
}

// natural is the width of the widest paragraph.
func (s *Stream) natural() int {
	w := 0
	for _, para := range s.paras {
		w = max(w, paraWidth(para))
	}
	return w
}

// Text is the text of the stream as Element.Text gives it: the paragraphs
// joined by newlines.
func (s *Stream) Text() string { return (&Element{Stream: s}).Text() }

// Marks. An element's Marks are byte ranges of its Text; layout turns them
// into ranges of clusters of its paragraphs (glyphMark), the same at every
// width, which painting compares with the clusters of each line it draws,
// and from which MarkRect finds where a mark is.

// glyphMark is a mark as clusters g0 to g1 (exclusive) of paragraph para;
// idx is its index in Element.Marks. A mark across paragraphs is one per
// paragraph.
type glyphMark struct {
	para, g0, g1 int32
	idx          int32
	current      bool
}

// markGlyphs turns the marks of e into clusters of its paragraphs, sorted
// by paragraph and first cluster. A cluster any byte of which is in a mark
// is in it; an empty mark marks nothing. The clusters of a paragraph are
// found once, with the text offset each starts and ends at (both rising,
// the clusters being contiguous), and each mark's first and last cluster
// by a binary search in them: a search for one character in a long line
// of output marks every cluster, and a walk over the paragraph per mark
// took a second for 32768 of them.
func markGlyphs(e *Element) []glyphMark {
	order := make([]int, 0, len(e.Marks))
	for i, m := range e.Marks {
		if m.End > m.Start {
			order = append(order, i)
		}
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(e.Marks[a].Start, e.Marks[b].Start) })
	var out []glyphMark
	var gs []glyph
	var starts, ends []int
	base, first := 0, 0
	for pi, para := range textParas(e) {
		n := 0
		for _, sp := range para {
			n += len(sp.Text)
		}
		end := base + n
		for first < len(order) && e.Marks[order[first]].End <= base {
			first++
		}
		laid := false
		for _, mi := range order[first:] {
			m := e.Marks[mi]
			if m.Start >= end {
				break
			}
			if m.End <= base {
				continue
			}
			if !laid {
				gs = appendGlyphs(gs[:0], para)
				starts, ends = starts[:0], ends[:0]
				at := base
				for _, g := range gs {
					starts = append(starts, at)
					at += int(g.n)
					ends = append(ends, at)
				}
				laid = true
			}
			// the first cluster ending after the mark's start, up to the
			// first one starting at or after its end
			g0, _ := slices.BinarySearch(ends, m.Start+1)
			g1, _ := slices.BinarySearch(starts, m.End)
			if g0 < g1 {
				out = append(out, glyphMark{para: int32(pi), g0: int32(g0), g1: int32(g1), idx: int32(mi), current: m.Current})
			}
		}
		base = end + 1 // the newline between two paragraphs
	}
	slices.SortStableFunc(out, func(a, b glyphMark) int {
		if a.para != b.para {
			return cmp.Compare(a.para, b.para)
		}
		return cmp.Compare(a.g0, b.g0)
	})
	return out
}

// MarkRect returns the rectangle of mark i (an index of Marks) of the
// element key in b or below it, relative to b, and whether the element
// has that mark on a line. The rows are those of the layout: a capped
// panel's content is taken unscrolled, row r of its content at r plus its
// top inset. A mark over several lines takes the width of the text box.
func (b *Box) MarkRect(key string, i int) (screen.Rect, bool) {
	tb, x, y, ok := b.findBox(key, 0, 0)
	if !ok {
		return screen.Rect{}, false
	}
	r, ok := tb.markRect(i)
	r.X += x
	r.Y += y
	return r, ok
}

// MarkRect returns where mark i of the element key was painted in the
// last frame, on the screen and whole (it can lie outside a panel's window
// or a scroll view, whose rows it then names), and whether the frame
// painted the element and it has the mark.
func (p *Painter) MarkRect(key string, i int) (screen.Rect, bool) {
	k, ok := p.findKey(-1, key, "")
	if !ok || !k.shown {
		return screen.Rect{}, false
	}
	r, ok := k.b.markRect(i)
	r.X += k.x
	r.Y += k.y - panelOff(k.b)
	return r, ok
}

// findBox finds the box of key in b or below it, at x, y relative to b
// as laid out.
func (b *Box) findBox(key string, x, y int) (*Box, int, int, bool) {
	if b.el.Key == key {
		return b, x, y, true
	}
	for _, k := range b.kids {
		if f, fx, fy, ok := k.b.findBox(key, x+k.x, y+k.y); ok {
			return f, fx, fy, true
		}
	}
	return nil, 0, 0, false
}

// markRect is the rectangle of mark i in text box b, relative to it and
// unscrolled.
func (b *Box) markRect(i int) (screen.Rect, bool) {
	in := b.el.insets()
	var r screen.Rect
	found := false
	for _, m := range b.marks {
		if int(m.idx) != i {
			continue
		}
		for li, l := range b.lines {
			if l.para != m.para || m.g1 <= l.start {
				continue
			}
			end := l.end()
			if m.g0 >= end {
				continue
			}
			x0, x1 := lineCols(l, max(m.g0, l.start)), lineCols(l, min(m.g1, end))
			lr := screen.Rect{X: in.Left + x0, Y: in.Top + li, W: x1 - x0, H: 1}
			if !found {
				r, found = lr, true
				continue
			}
			// a second line: the rows between, the width of the text
			y1 := max(r.Y+r.H, lr.Y+1)
			r = screen.Rect{X: in.Left, Y: min(r.Y, lr.Y), W: max(b.w-in.Left-in.Right, 0), H: 0}
			r.H = y1 - r.Y
		}
	}
	return r, found
}
