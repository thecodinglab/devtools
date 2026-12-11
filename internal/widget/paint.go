package widget

import (
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Painting. Every cell of a box is written once per frame, in place: text
// and children where they are, a blank of the element's ground everywhere
// else. Nothing is cleared first, because a cleared cell that is drawn
// again marks its row dirty in the canvas's row cache even when the frame
// shows what the last one did (clear-then-draw cost twice the encoding in
// P0). Overlays are the exception: they are painted over the tree, so the
// cells under them are written twice while one is open.
//
// Widths: the canvas measures with ansi.GraphemeWidth, and so does every
// layout here. An outer terminal that has not confirmed mode 2027 measures
// with WcWidth instead, and a cluster the two measure differently (VS16,
// skin-tone and ZWJ emoji) would shift every cell after it there. Unless
// Mode2027 is set, such a cluster is drawn as U+FFFD followed by blanks up
// to its canvas width, so both measures agree and the layout stays as it is.

// replacement is the cluster drawn in place of one whose widths disagree.
const replacement = "�"

// Stats count the work of a painter since it was made, for tests and
// benchmarks.
type Stats struct {
	Laid     int // elements laid out, not taken from the cache
	Wrapped  int // paragraphs wrapped or cut
	Measured int // items laid out by Scroll.Measure
}

// Painter lays out and paints element trees on a canvas, one frame after
// another, and keeps what lasts between frames: the layout cache, the hit
// map, the focus ring and the hovered element.
//
// Cached boxes hold text cut with the theme's ellipsis, so a theme with
// another glyph set (UTF-8 or ASCII) needs a new Painter; a change of
// colours does not, since styles are applied when painting.
type Painter struct {
	// Theme gives the ellipsis and tells whether glyphs are ASCII.
	Theme ui.Theme
	// Mode2027 is set when the terminal confirmed grapheme cluster mode
	// 2027, so it measures clusters as the canvas does.
	Mode2027 bool

	cache     cache
	stats     Stats
	measuring bool    // in Scroll.Measure: boxes are not cached
	glyphs    []glyph // scratch of wrapPara

	hits      []hit
	layers    []layer
	ring      []ringEntry
	focus     string
	modals    []modalSave
	hover     string
	animating bool

	// roots are the boxes of the last frame, the tree and the overlays,
	// for the selection and the marks to find their elements in.
	roots []frameRoot
	// path is the place of the box being painted: its layer, then the
	// index of every box on the way down (the item index in a scroll
	// view), the order the selection compares places in.
	path []int
	sel  selection
	drag drag
}

// frameRoot is a laid-out root of the last frame: the tree (layer 0) or an
// overlay (layer i), at r on the screen.
type frameRoot struct {
	b     *Box
	r     screen.Rect
	layer int
}

// NewPainter returns a painter drawing with theme t.
func NewPainter(t ui.Theme) *Painter { return &Painter{Theme: t} }

// Stats returns the counts of the work done so far.
func (p *Painter) Stats() Stats { return p.stats }

// Animating reports whether the last frame painted an element that
// animates: the caller ticks only while it does.
func (p *Painter) Animating() bool { return p.animating }

// Frame lays out root over the whole canvas, paints it, paints the
// overlays over it in order, and keeps the hit map and the focus ring of
// what it painted.
func (p *Painter) Frame(c *screen.Canvas, root *Element, overlays ...Overlay) {
	p.hits, p.layers, p.ring, p.animating = p.hits[:0], p.layers[:0], p.ring[:0], false
	clear(p.roots)
	p.roots = p.roots[:0]
	w, h := c.Size()
	full := screen.Rect{W: w, H: h}
	if root != nil {
		p.roots = append(p.roots, frameRoot{b: p.layout(root, w, h), r: full})
	}
	for i, o := range overlays {
		if o.El == nil {
			continue
		}
		r, b := p.placeOverlay(o, w, h)
		p.layers = append(p.layers, layer{key: o.El.Key, r: r, modal: o.Modal, n: i + 1})
		p.roots = append(p.roots, frameRoot{b: b, r: r, layer: i + 1})
	}
	// the selection is found in the boxes of this frame before they are
	// painted: its ends are anchored by key, not by where they were
	p.resolveSelection()
	for _, fr := range p.roots {
		p.path = append(p.path[:0], fr.layer)
		if fr.layer == 0 {
			p.paintBox(c, fr.b, 0, 0, full, 0, screen.Style{})
		} else {
			p.paintBox(c.Sub(fr.r), fr.b, fr.r.X, fr.r.Y, intersect(fr.r, full), fr.layer, screen.Style{})
		}
	}
	p.settleFocus()
	p.cache.sweep()
}

// ground is the style of the blanks of e on its parent's ground pg: its
// style without a link, with the colours it leaves unset from pg, so a
// child without a style of its own shows the ground of the box it is in.
func ground(e *Element, pg screen.Style) screen.Style {
	st := inherit(pg, &e.Style)
	st.Link = ""
	return st
}

// inherit is the style of a span drawn on ground g: the colours it leaves
// unset are those of the ground.
func inherit(g screen.Style, st *screen.Style) screen.Style {
	if st == nil {
		return g
	}
	out := *st
	if out.Fg.Kind == 0 {
		out.Fg = g.Fg
	}
	if out.Bg.Kind == 0 {
		out.Bg = g.Bg
	}
	if out.Ul.Kind == 0 {
		out.Ul = g.Ul
	}
	return out
}

// paintBox paints b on c, a canvas exactly over b, whose top left is ax, ay
// on the screen; clip is the part of the screen the box may show, layer 0
// the tree and i the i-th overlay, pg the ground of the parent.
func (p *Painter) paintBox(c *screen.Canvas, b *Box, ax, ay int, clip screen.Rect, layer int, pg screen.Style) {
	e := b.el
	r := screen.Rect{X: ax, Y: ay, W: b.w, H: b.h}
	vis := intersect(r, clip)
	if vis.W <= 0 || vis.H <= 0 {
		return
	}
	p.record(e, r, vis, layer)
	if e.Animating {
		p.animating = true
	}
	// the rows of the box that are on screen, in box coordinates
	y0, y1 := vis.Y-ay, vis.Y-ay+vis.H
	g := ground(e, pg)

	inner := screen.Rect{W: b.w, H: b.h}
	if e.Border != BorderNone && b.w >= 2 && b.h >= 2 {
		p.drawBorder(c, e, g, b.w, b.h, y0, y1)
		inner = screen.Rect{X: 1, Y: 1, W: b.w - 2, H: b.h - 2}
	}
	in := e.insets()
	content := screen.Rect{X: in.Left, Y: in.Top, W: max(b.w-in.Left-in.Right, 0), H: max(b.h-in.Top-in.Bottom, 0)}
	ry0, ry1 := max(y0, inner.Y), min(y1, inner.Y+inner.H)
	// a capped panel shows its content from row off, and keeps the last
	// column of the content for its indicator
	off, ind := 0, indicator{x: -1}
	if e.capped() {
		off = e.Panel.settle(b.content, content.H)
		ind = panelIndicator(b, content, off)
	}

	switch {
	case e.isText():
		tx1 := content.X + content.W
		if ind.x >= 0 {
			tx1 = ind.x
		}
		var ts textStyle
		styled := p.textStyles(b, &ts)
		for y := ry0; y < ry1; y++ {
			x := inner.X
			inContent := y >= content.Y && y < content.Y+content.H && content.W > 0
			if li := y - content.Y + off; inContent && li >= 0 && li < len(b.lines) {
				fillRow(c, x, content.X, y, g)
				if styled {
					x = p.drawStyledLine(c, content.X, y, tx1, b.lines[li], g, &ts)
				} else {
					x = p.drawLine(c, content.X, y, tx1, b.lines[li], g)
				}
			}
			if ind.x >= 0 && inContent {
				fillRow(c, x, ind.x, y, g)
				p.drawIndicator(c, ind, y, g)
				x = ind.x + panelGutter
			}
			fillRow(c, x, inner.X+inner.W, y, g)
		}
	case e.Scroll == nil && e.Draw != nil:
		// the content is the Draw function's to write: a kid of its size
		self := []kid{{b: &Box{w: content.W, h: content.H}, x: content.X, y: content.Y}}
		fillExcept(c, inner, content, self, ry0, ry1, g)
		if content.W > 0 && content.H > 0 {
			e.Draw(c.Sub(content))
		}
	default:
		// children are clipped to the content: an item of a scroll view
		// whose top is above the view does not reach into the border
		cc := c.Sub(content)
		cclip := intersect(vis, screen.Rect{X: ax + content.X, Y: ay + content.Y, W: content.W, H: content.H})
		kids := b.kids
		if e.capped() {
			// the kids moved up by the window's offset, and the
			// indicator's column as one more, so no cell is written twice
			kids = make([]kid, len(b.kids), len(b.kids)+1)
			for i, k := range b.kids {
				kids[i] = kid{b: k.b, x: k.x, y: k.y - off}
			}
		}
		depth := len(p.path)
		for i, k := range kids {
			kr := k.rect()
			kr.X -= content.X
			kr.Y -= content.Y
			idx := i
			if b.items != nil {
				idx = b.items[i]
			}
			p.path = append(p.path[:depth], idx)
			p.paintBox(cc.Sub(kr), k.b, ax+k.x, ay+k.y, cclip, layer, g)
		}
		p.path = p.path[:depth]
		if ind.x >= 0 {
			kids = append(kids, kid{b: &Box{w: panelGutter, h: content.H}, x: ind.x, y: content.Y})
			for y := max(ry0, content.Y); y < min(ry1, content.Y+content.H); y++ {
				p.drawIndicator(c, ind, y, g)
			}
		}
		fillExcept(c, inner, content, kids, ry0, ry1, g)
	}
}

// drawLine draws one line of text from column x of row y, up to maxX, and
// returns the column after it.
func (p *Painter) drawLine(c *screen.Canvas, x, y, maxX int, ln line, g screen.Style) int {
	for _, r := range ln.runs {
		if x >= maxX {
			break
		}
		x = p.drawText(c, x, y, maxX, r.text, inherit(g, r.st))
	}
	return x
}

// drawText draws sanitized text from column x of row y in style st, up to
// maxX: a cluster that would cross it is left out. It returns the column
// after the last cluster drawn.
func (p *Painter) drawText(c *screen.Canvas, x, y, maxX int, s string, st screen.Style) int {
	return DrawText(c, x, y, maxX, s, st, p.Mode2027)
}

// DrawText draws text from column x of row y of c in style st, up to maxX,
// as a painter draws the text of spans: a cluster that would cross maxX is
// left out (as one that would cross the canvas's right edge), control
// characters are dropped, and invalid UTF-8, or (unless
// mode2027: the terminal confirmed mode 2027, as Painter.Mode2027) a
// cluster whose widths disagree, is drawn as U+FFFD and blanks up to its
// width. A Draw function that writes text itself draws it with this, so
// that the terminal puts what follows where the canvas does. It returns
// the column after the last cluster drawn.
func DrawText(c *screen.Canvas, x, y, maxX int, s string, st screen.Style, mode2027 bool) int {
	if cw, _ := c.Size(); maxX > cw {
		maxX = cw
	}
	for len(s) > 0 {
		cl, w := screen.FirstCluster(s)
		s = s[len(cl):]
		if w == 0 {
			continue
		}
		if x+w > maxX {
			break
		}
		// drawCluster's body, written out: this loop draws every cell of
		// text and a call per cluster costs the frame several per cent
		if !utf8.ValidString(cl) || (!mode2027 && len(cl) > 1 && disagrees(cl, w)) {
			c.Set(x, y, screen.Cell{S: replacement, W: 1, Style: st})
			for k := 1; k < w; k++ {
				c.Set(x+k, y, screen.Cell{S: " ", W: 1, Style: st})
			}
		} else {
			c.Set(x, y, screen.Cell{S: cl, W: uint8(w), Style: st})
		}
		x += w
	}
	return x
}

// drawCluster draws cluster cl, w cells wide, at x, y in style st, as
// DrawText does; the styled lines of a selection or marks draw with it.
func drawCluster(c *screen.Canvas, x, y int, cl string, w int, st screen.Style, mode2027 bool) {
	if !utf8.ValidString(cl) || (!mode2027 && len(cl) > 1 && disagrees(cl, w)) {
		c.Set(x, y, screen.Cell{S: replacement, W: 1, Style: st})
		for k := 1; k < w; k++ {
			c.Set(x+k, y, screen.Cell{S: " ", W: 1, Style: st})
		}
		return
	}
	c.Set(x, y, screen.Cell{S: cl, W: uint8(w), Style: st})
}

// disagrees reports whether WcWidth gives cluster cl another width than w,
// the canvas's.
func disagrees(cl string, w int) bool {
	_, wc := ansi.FirstGraphemeCluster(cl, ansi.WcWidth)
	return wc != w
}

// fillRow writes blanks of style g from x0 to x1 (exclusive) of row y.
func fillRow(c *screen.Canvas, x0, x1, y int, g screen.Style) {
	if x1 > x0 {
		c.Fill(screen.Rect{X: x0, Y: y, W: x1 - x0, H: 1}, screen.Cell{S: " ", W: 1, Style: g})
	}
}

// fillExcept writes blanks of style g into the cells of r, in rows y0 to y1,
// that no kid covers inside content, the rectangle kids are clipped to.
func fillExcept(c *screen.Canvas, r, content screen.Rect, kids []kid, y0, y1 int, g screen.Style) {
	var spans [][2]int
	for y := max(y0, r.Y); y < min(y1, r.Y+r.H); y++ {
		spans = spans[:0]
		for _, k := range kids {
			if y < k.y || y >= k.y+k.b.h || y < content.Y || y >= content.Y+content.H {
				continue
			}
			a, b := max(k.x, content.X, r.X), min(k.x+k.b.w, content.X+content.W, r.X+r.W)
			if a >= b {
				continue
			}
			// insertion keeps them sorted; the kids of a row come sorted
			i := len(spans)
			spans = append(spans, [2]int{a, b})
			for i > 0 && spans[i-1][0] > a {
				spans[i] = spans[i-1]
				i--
			}
			spans[i] = [2]int{a, b}
		}
		x := r.X
		for _, sp := range spans {
			fillRow(c, x, sp[0], y, g)
			x = max(x, sp[1])
		}
		fillRow(c, x, r.X+r.W, y, g)
	}
}

// intersect is the part of a inside b; empty rectangles have W or H 0.
func intersect(a, b screen.Rect) screen.Rect {
	x0, y0 := max(a.X, b.X), max(a.Y, b.Y)
	x1, y1 := min(a.X+a.W, b.X+b.W), min(a.Y+a.H, b.Y+b.H)
	return screen.Rect{X: x0, Y: y0, W: max(x1-x0, 0), H: max(y1-y0, 0)}
}

// FaceStyle is a face of the theme as a style of the canvas: a palette
// colour is one of the 16, RGB is RGB.
func FaceStyle(f ui.Face) screen.Style {
	st := screen.Style{Fg: paintColor(f.Fg), Bg: paintColor(f.Bg)}
	if f.Bold {
		st.Attrs |= screen.Bold
	}
	if f.Italic {
		st.Attrs |= screen.Italic
	}
	if f.Reverse {
		st.Attrs |= screen.Reverse
	}
	if f.Underline {
		st.Underline = 1
	}
	return st
}

// RoleStyle is the style of role r on ground g in theme t.
func RoleStyle(t ui.Theme, r ui.Role, g ui.Ground) screen.Style { return FaceStyle(t.Face(r, g)) }

func paintColor(c ui.Paint) screen.Color {
	switch c.Kind {
	case ui.PaintPalette:
		return screen.Color{Kind: 1, V: c.V & 0x0f}
	case ui.PaintRGB:
		return screen.Color{Kind: 3, V: c.V & 0xffffff}
	}
	return screen.Color{}
}

// Coalescer limits frames to a rate: a burst of changes (streamed deltas,
// each a message of its own) becomes one frame per interval. The caller
// asks with Want whenever something changed and schedules a frame after
// the delay it returns; it calls Drawn when it drew one.
type Coalescer struct {
	interval time.Duration
	last     time.Time
	pending  bool
}

// MaxFPS is the rate frames are coalesced to: tea calls View after every
// message, and 120 frames a second doubled the writes for nothing in P0.
const MaxFPS = 60

// NewCoalescer returns a coalescer of at most fps frames a second; fps
// below 1 or above MaxFPS is MaxFPS.
func NewCoalescer(fps int) *Coalescer {
	if fps < 1 || fps > MaxFPS {
		fps = MaxFPS
	}
	return &Coalescer{interval: time.Second / time.Duration(fps)}
}

// Want records a change at now. It reports whether the caller must
// schedule a frame, and after how long; while one is scheduled, a change
// asks for none.
func (c *Coalescer) Want(now time.Time) (time.Duration, bool) {
	if c.pending {
		return 0, false
	}
	c.pending = true
	return max(c.last.Add(c.interval).Sub(now), 0), true
}

// Drawn records that a frame was drawn at now.
func (c *Coalescer) Drawn(now time.Time) { c.last, c.pending = now, false }
