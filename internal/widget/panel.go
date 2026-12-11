package widget

import (
	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Capped panels: an element with a Panel shows a window of its content,
// at most MaxH rows high (or its Fixed or given height), and scrolls the
// content inside it: the output of a command in a tool card, say.
//
// The content is laid out whole, once per width and version, like every
// element (it is an ordinary box: its text lines, or its children at their
// own height); the panel's height is min(content, MaxH) and is known after
// that one layout, so a panel in a virtualized transcript costs what any
// item does. The scroll offset is not part of the layout: it lives in the
// Panel the caller keeps and is applied when painting, so scrolling lays
// out nothing and a cached box stays valid. A Stream in a panel keeps its
// per-paragraph wrapping, so a delta wraps only its last paragraphs.
//
// The rightmost column of the content is the scroll indicator's: the
// content is laid out one column narrower. The indicator is a track of the
// window's height with a thumb in proportion to the window against the
// content; a panel whose content fits leaves the column blank.
//
// A panel follows its bottom while the content grows, as a scroll view
// does, until the reader scrolls up; reaching the bottom again follows
// again. The wheel scrolls the innermost panel under the pointer while it
// can move that way, and the scroll view around it once it is at its edge.

// panelGutter is the columns of the scroll indicator.
const panelGutter = 1

// Panel is the scroll state of a capped panel, kept by the caller across
// frames and put in an element (Element.Panel). The zero Panel follows its
// bottom.
type Panel struct {
	off  int  // the first content row to show: the next paint's
	held bool // the reader scrolled away from the bottom: no following
	// shown is the first content row the last paint showed. A scroll
	// moves off at once and shown only when painted, so the points and
	// the marks of the last frame (select.go, MarkRect) stay where the
	// screen shows them until the frame after the scroll.
	shown int
	// total and view are the rows of the content and of the window at
	// the last paint; they bound off between paints.
	total, view int
}

// Following reports whether the panel sticks to the bottom of its content.
func (pn *Panel) Following() bool { return !pn.held }

// Position returns the first content row to show (the last paint's, or
// where a scroll since moved it), the rows of the content and the rows of
// the window, as of the last paint.
func (pn *Panel) Position() (top, total, view int) { return pn.off, pn.total, pn.view }

// bottom is the offset that shows the last row of the content.
func (pn *Panel) bottom() int { return max(pn.total-pn.view, 0) }

// ScrollBy scrolls n rows down (negative: up), within the content as of
// the last paint. Leaving the bottom stops following; reaching it follows
// again.
func (pn *Panel) ScrollBy(n int) {
	bot := pn.bottom()
	pn.off = min(max(pn.off+n, 0), bot)
	pn.held = pn.off < bot
}

// ScrollToLine shows content row n at the top of the window (as far as
// the content reaches below it).
func (pn *Panel) ScrollToLine(n int) { pn.off, pn.held = max(n, 0), true }

// ScrollToBottom follows the bottom again.
func (pn *Panel) ScrollToBottom() { pn.held = false }

// canScroll reports whether ScrollBy(n) would move the window.
func (pn *Panel) canScroll(n int) bool {
	switch {
	case n < 0:
		return pn.off > 0
	case n > 0:
		return pn.off < pn.bottom()
	}
	return false
}

// settle fixes the window for a paint of content rows total in a window
// view rows high and returns the first row shown: the bottom while
// following, else the reader's row, kept inside the content.
func (pn *Panel) settle(total, view int) int {
	pn.total, pn.view = total, max(view, 0)
	bot := pn.bottom()
	if !pn.held || pn.off >= bot {
		pn.off, pn.held = bot, false
	}
	pn.off = max(pn.off, 0)
	pn.shown = pn.off
	return pn.off
}

// panelWidth is the width the content of e is laid out at in iw cells: one
// column less for a capped panel's indicator.
func panelWidth(e *Element, iw int) int {
	if e.capped() {
		return max(iw-panelGutter, 0)
	}
	return iw
}

// panelAgain returns a box of capped panel e at w by h made from a cached
// box of the same version and width laid out at another height: the
// content of a panel does not depend on the height, so a panel laid out by
// its own height and then at an exact one (a stretched row) lays its
// content out once. nil when e is no panel or there is no such box.
func (p *Painter) panelAgain(e *Element, w, h int) *Box {
	if !e.capped() || p.measuring {
		return nil
	}
	ent := p.cache.peek(e.Key, e.Version)
	if ent == nil {
		return nil
	}
	for _, b := range ent.boxes {
		if b == nil || b.w != w {
			continue
		}
		nb := *b
		nb.fit = h < 0
		if h < 0 {
			h = ownHeight(e, b.content, e.insets())
		}
		nb.h = h
		p.cache.put(e.Key, e.Version, &nb)
		return &nb
	}
	return nil
}

// indicator is the scroll indicator of a panel's window: its column in
// the box, the rows of the window, and the thumb's first row and height
// in it (thumbH 0: the content fits, the column is blank).
type indicator struct {
	x, y, h        int
	thumbY, thumbH int
}

// panelIndicator is the indicator of panel box b whose content rectangle
// is content, showing rows from off. A content rectangle narrower than
// the indicator has none (x -1): its column would be the border's or the
// padding's left of the content.
func panelIndicator(b *Box, content screen.Rect, off int) indicator {
	if content.W < panelGutter {
		return indicator{x: -1}
	}
	ind := indicator{x: content.X + content.W - panelGutter, y: content.Y, h: content.H}
	if b.content <= content.H || content.H <= 0 {
		return ind
	}
	ind.thumbH = max(content.H*content.H/b.content, 1)
	if span := b.content - content.H; span > 0 {
		ind.thumbY = (off*(content.H-ind.thumbH) + span/2) / span
	}
	return ind
}

// drawIndicator writes the indicator's cell of box row y: a track glyph
// in the comment face, the thumb's in the accent face and bold, a blank of
// the ground g when the content fits.
func (p *Painter) drawIndicator(c *screen.Canvas, ind indicator, y int, g screen.Style) {
	if ind.thumbH == 0 {
		fillRow(c, ind.x, ind.x+panelGutter, y, g)
		return
	}
	r := y - ind.y
	st := RoleStyle(p.Theme, ui.RoleComment, ui.GroundNone)
	if r >= ind.thumbY && r < ind.thumbY+ind.thumbH {
		st = RoleStyle(p.Theme, ui.RoleAccent, ui.GroundNone)
		st.Attrs |= screen.Bold
	}
	st = inherit(g, &st)
	st.Link = ""
	DrawText(c, ind.x, y, ind.x+panelGutter, p.Theme.Glyph(ui.GlyphDividerV), st, true)
}
