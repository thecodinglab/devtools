package widget

import "devtools/internal/screen"

// Layout, a subset of flexbox. A container lays its children along its
// main axis (Dir) and places each across it:
//
//   - Along the main axis a Fixed child gets N cells, a Fit child its
//     content, and Fill children share what is left (after the gaps) in
//     proportion to their weights. Min and max clamp every size; a fill
//     clamped by them gives up or takes the difference from the other
//     fills. When fixed and fitting children together need more than
//     there is, the fitting ones shrink in proportion to their size, never
//     below their minimum; what still does not fit is cut by the canvas.
//   - Across it a Fixed child gets N, a Fill child all of it, a Fit child
//     all of it under AlignStretch, else its content, placed by Align.
//   - Justify places the children along the main axis when no child fills.
//
// A height of -1 is "the element's own height for this width": a column
// is the sum of its children, a row the tallest of them, text its lines;
// a container whose MaxH holds it below that lays its children out in the
// height it has, as if it were given it.
// A scroll view has no height of its own (it is MinH); a Draw element has
// what Measure says.

// Box is the layout of an element at one size. Children's positions are
// relative to the box, so a cached box is reused wherever the element is.
type Box struct {
	el       *Element
	w, h     int
	fit      bool // h is the element's own height for w
	kids     []kid
	lines    []line
	volatile bool // the box holds a scroll view and is never cached
	// content is the rows of a capped panel's whole content (its lines,
	// or the height of its children), of which the box shows a window.
	content int
	// items are the item indices of the kids of a scroll view, in order.
	items []int
	// marks are the Marks of the element as clusters of its paragraphs,
	// sorted by paragraph and first cluster.
	marks []glyphMark
}

// kid is a child box at its position inside its parent.
type kid struct {
	b    *Box
	x, y int
}

// Size is the size of the box.
func (b *Box) Size() (w, h int) { return b.w, b.h }

// Rects returns the rectangle of every element with a Key in the box,
// relative to the box. Items of a scroll view that are shown are included
// at the place they are drawn.
func (b *Box) Rects() map[string]screen.Rect {
	out := make(map[string]screen.Rect)
	b.rects(0, 0, out)
	return out
}

func (b *Box) rects(x, y int, out map[string]screen.Rect) {
	if b.el.Key != "" {
		out[b.el.Key] = screen.Rect{X: x, Y: y, W: b.w, H: b.h}
	}
	for _, k := range b.kids {
		k.b.rects(x+k.x, y+k.y, out)
	}
}

// Layout lays e out w cells wide and h high, or with its own height when h
// is negative. Frame calls it for the root; tests and callers that need a
// size before painting call it too. The boxes are cached like those of a
// frame.
func (p *Painter) Layout(e *Element, w, h int) *Box { return p.layout(e, w, h) }

// layout returns the box of e at w by h (h < 0: its own height), from the
// cache when e has a Key and a Version and was laid out at that size.
func (p *Painter) layout(e *Element, w, h int) *Box {
	w = max(w, 0)
	if e.cacheable() {
		if b := p.cache.box(e.Key, e.Version, w, h); b != nil {
			return b
		}
		if b := p.panelAgain(e, w, h); b != nil {
			return b
		}
	}
	b := p.layoutNew(e, w, h)
	if e.cacheable() && !b.volatile && !p.measuring {
		p.cache.put(e.Key, e.Version, b)
	}
	return b
}

func (p *Painter) layoutNew(e *Element, w, h int) *Box {
	p.stats.Laid++
	b := &Box{el: e, w: w, fit: h < 0}
	in := e.insets()
	iw := max(w-in.Left-in.Right, 0)
	ih := -1
	if h >= 0 {
		ih = max(h-in.Top-in.Bottom, 0)
	}
	content := 0
	switch {
	case e.Scroll != nil:
		if ih < 0 {
			ih = max(e.MinH-in.Top-in.Bottom, 0)
		}
		b.kids = e.Scroll.layout(p, e.Items, iw, ih, in.Left, in.Top)
		b.items = make([]int, len(e.Scroll.shown))
		for k, v := range e.Scroll.shown {
			b.items[k] = v.Index
		}
		b.volatile = true
		content = ih
	case e.Stream != nil || len(e.Spans) > 0:
		b.lines = p.textLines(e, panelWidth(e, iw))
		content = len(b.lines)
		if len(e.Marks) > 0 {
			b.marks = markGlyphs(e)
		}
	case e.Draw != nil:
		if e.Measure != nil {
			content = max(e.Measure(iw), 0)
		}
	case len(e.Children) > 0 && e.capped():
		// the whole content at its own height: the panel shows a window
		content = p.flex(b, e, panelWidth(e, iw), -1, in)
	case len(e.Children) > 0:
		content = p.flex(b, e, iw, ih, in)
	}
	if e.capped() {
		b.content = content
	}
	if h < 0 {
		h = ownHeight(e, content, in)
		// a container held below its content (by MaxH) lays its
		// children out again in the height it has, so they shrink as
		// in a container of that height instead of being cut; a panel
		// scrolls them instead
		if e.Scroll == nil && e.Stream == nil && len(e.Spans) == 0 && e.Draw == nil && e.Panel == nil && len(e.Children) > 0 && h < content+in.Top+in.Bottom {
			p.flex(b, e, iw, max(h-in.Top-in.Bottom, 0), in)
		}
	}
	b.h = h
	return b
}

// ownHeight is the height of e for content rows of content inside insets
// in: the content clamped by MinH and MaxH, or its Fixed height.
func ownHeight(e *Element, content int, in Insets) int {
	if e.H.Kind == SizeFixed {
		return clamp(e.H.N, e.MinH, e.MaxH)
	}
	return clamp(content+in.Top+in.Bottom, e.MinH, e.MaxH)
}

// natural is the width e takes when it fits its content: the widest
// paragraph of its text, the sum of a row's children and its gaps, the
// widest child of a column; with padding, border and room for its title,
// clamped by MinW and MaxW. It is cached with the boxes of e.
func (p *Painter) natural(e *Element) int {
	if e.W.Kind == SizeFixed {
		return clamp(e.W.N, e.MinW, e.MaxW)
	}
	if e.cacheable() {
		if ent := p.cache.peek(e.Key, e.Version); ent != nil && ent.natural > 0 {
			return ent.natural - 1
		}
	}
	content := 0
	switch {
	case e.Scroll != nil, e.Draw != nil:
	case e.Stream != nil || len(e.Spans) > 0:
		content = textNatural(e)
	case len(e.Children) > 0:
		for _, c := range e.Children {
			if e.Dir == Row {
				content += p.natural(c)
			} else {
				content = max(content, p.natural(c))
			}
		}
		if e.Dir == Row {
			content += max(e.Gap, 0) * (len(e.Children) - 1)
		}
	}
	if e.Border != BorderNone && e.Title != "" {
		// "─ title ─" between the corners: the title and three cells
		content = max(content, textWidth(oneLine(e.Title))+3)
	}
	if e.capped() {
		content += panelGutter // the column of the scroll indicator
	}
	in := e.insets()
	n := clamp(content+in.Left+in.Right, e.MinW, e.MaxW)
	if e.cacheable() {
		p.cache.entry(e.Key, e.Version).natural = n + 1
	}
	return n
}

// mainOf and crossOf are the sizing and bounds of c along and across the
// main axis of a row (row true) or a column.
func mainOf(c *Element, row bool) (Size, int, int) {
	if row {
		return c.W, c.MinW, c.MaxW
	}
	return c.H, c.MinH, c.MaxH
}

func crossOf(c *Element, row bool) (Size, int, int) { return mainOf(c, !row) }

// flex lays out the children of e inside iw by ih (ih < 0: their own
// height) and returns the height they take.
func (p *Painter) flex(b *Box, e *Element, iw, ih int, in Insets) int {
	row := e.Dir == Row
	n := len(e.Children)
	gap := max(e.Gap, 0)
	gaps := gap * (n - 1)
	mainAvail, crossAvail := ih, iw
	if row {
		mainAvail, crossAvail = iw, ih
	}

	boxes := make([]*Box, n)
	mains := make([]int, n)
	cross := make([]int, n) // for a column, the widths; known before the heights
	isFit := make([]bool, n)
	var fills []int
	if !row {
		for i, c := range e.Children {
			cross[i] = p.crossWidth(c, e.Align, iw)
		}
	}
	for i, c := range e.Children {
		sz, lo, hi := mainOf(c, row)
		if sz.Kind == SizeFixed {
			mains[i] = clamp(sz.N, lo, hi)
			continue
		}
		if sz.Kind == SizeFill && mainAvail >= 0 {
			fills = append(fills, i)
			continue
		}
		// Fit, and Fill where there is no space to share: the content
		isFit[i] = true
		if row {
			mains[i] = p.natural(c)
		} else {
			boxes[i] = p.layout(c, cross[i], -1)
			mains[i] = boxes[i].h
		}
	}

	if mainAvail >= 0 {
		used := gaps
		for i := range mains {
			used += mains[i]
		}
		if over := used - mainAvail; over > 0 {
			shrink(e.Children, row, mains, isFit, over)
		}
		rest := mainAvail - gaps
		for i := range mains {
			rest -= mains[i]
		}
		distribute(e.Children, row, fills, mains, max(rest, 0))
	}

	// the final size of every child
	for i, c := range e.Children {
		if !row {
			if boxes[i] == nil || boxes[i].h != mains[i] {
				boxes[i] = p.layout(c, cross[i], mains[i])
			}
			continue
		}
		cs, lo, hi := crossOf(c, true)
		ch := -1
		switch {
		case cs.Kind == SizeFixed:
			ch = clamp(cs.N, lo, hi)
		case ih >= 0 && (cs.Kind == SizeFill || e.Align == AlignStretch):
			ch = clamp(ih, lo, hi)
		}
		boxes[i] = p.layout(c, mains[i], ch)
		cross[i] = boxes[i].h
	}
	height := 0
	if row {
		for _, kb := range boxes {
			height = max(height, kb.h)
		}
		if ih < 0 {
			// the row is as high as its tallest child; children that
			// stretch or fill take that height
			for i, c := range e.Children {
				cs, lo, hi := crossOf(c, true)
				if cs.Kind != SizeFixed && (cs.Kind == SizeFill || e.Align == AlignStretch) && boxes[i].h != height {
					boxes[i] = p.layout(c, mains[i], clamp(height, lo, hi))
					cross[i] = boxes[i].h
				}
			}
			crossAvail = height
		}
	} else {
		height = gaps
		for i := range mains {
			height += mains[i]
		}
	}

	// positions
	pos := 0
	if len(fills) == 0 && mainAvail >= 0 {
		total := gaps
		for i := range mains {
			total += mains[i]
		}
		if left := mainAvail - total; left > 0 {
			switch e.Justify {
			case AlignCenter:
				pos = left / 2
			case AlignEnd:
				pos = left
			}
		}
	}
	b.kids = make([]kid, n)
	for i, kb := range boxes {
		off := 0
		if space := crossAvail - cross[i]; space > 0 {
			switch e.Align {
			case AlignCenter:
				off = space / 2
			case AlignEnd:
				off = space
			}
		}
		if row {
			b.kids[i] = kid{b: kb, x: in.Left + pos, y: in.Top + off}
		} else {
			b.kids[i] = kid{b: kb, x: in.Left + off, y: in.Top + pos}
		}
		pos += mains[i] + gap
		if kb.volatile {
			b.volatile = true
		}
	}
	return height
}

// crossWidth is the width of child c of a column iw cells wide.
func (p *Painter) crossWidth(c *Element, align Align, iw int) int {
	switch {
	case c.W.Kind == SizeFixed:
		return clamp(c.W.N, c.MinW, c.MaxW)
	case c.W.Kind == SizeFill || align == AlignStretch:
		return clamp(iw, c.MinW, c.MaxW)
	}
	return clamp(min(p.natural(c), iw), c.MinW, c.MaxW)
}

// shrink takes over cells from the fitting children in proportion to their
// size, none below its minimum.
func shrink(children []*Element, row bool, mains []int, isFit []bool, over int) {
	for over > 0 {
		total := 0
		for i, c := range children {
			if _, lo, _ := mainOf(c, row); isFit[i] && mains[i] > lo {
				total += mains[i] - lo
			}
		}
		if total == 0 {
			return
		}
		took := 0
		for i, c := range children {
			_, lo, _ := mainOf(c, row)
			if !isFit[i] || mains[i] <= lo {
				continue
			}
			cut := min(max(over*(mains[i]-lo)/total, 1), mains[i]-lo, over-took)
			mains[i] -= cut
			took += cut
			if took == over {
				break
			}
		}
		over -= took
	}
}

// distribute shares rest among the fill children by weight. A share is
// rounded down and the cells left over go one each to the first fills. A
// share outside a fill's bounds is clamped and that fill frozen, and the
// others share again what is left, until no share is clamped. When shares
// cross bounds both ways, only one side is frozen at a time, as flexbox
// does: the minimums when the clamps together take more than the shares,
// the maximums when they give back more, since freezing both at once can
// take more cells than there are while a split within every bound exists.
func distribute(children []*Element, row bool, fills []int, mains []int, rest int) {
	frozen := make(map[int]bool, len(fills))
	for {
		left, weight := rest, 0
		for _, i := range fills {
			if frozen[i] {
				left -= mains[i]
			} else {
				sz, _, _ := mainOf(children[i], row)
				weight += sz.N
			}
		}
		if weight == 0 {
			return
		}
		left = max(left, 0)
		given := 0
		for _, i := range fills {
			if !frozen[i] {
				sz, _, _ := mainOf(children[i], row)
				mains[i] = left * sz.N / weight
				given += mains[i]
			}
		}
		for _, i := range fills {
			if given >= left {
				break
			}
			if !frozen[i] {
				mains[i]++
				given++
			}
		}
		// the sum of what the clamps add (a minimum) and take (a maximum)
		total := 0
		for _, i := range fills {
			if !frozen[i] {
				_, lo, hi := mainOf(children[i], row)
				total += clamp(mains[i], lo, hi) - mains[i]
			}
		}
		clamped := false
		for _, i := range fills {
			if frozen[i] {
				continue
			}
			_, lo, hi := mainOf(children[i], row)
			v := clamp(mains[i], lo, hi)
			d := v - mains[i]
			if d == 0 || (total > 0 && d < 0) || (total < 0 && d > 0) {
				continue
			}
			mains[i] = v
			frozen[i] = true
			clamped = true
		}
		if !clamped {
			return
		}
	}
}
