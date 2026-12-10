package widget

import "strings"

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
