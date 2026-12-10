package widget

import (
	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Borders. A border takes the outer ring of cells of its element; the
// title sits in the top line after the first corner as "─ title ─", cut
// with the ellipsis when the line is too short, and is left out when not
// even one cell of it fits. Every set has an ASCII fallback, used when the
// theme draws its own glyphs from the ASCII set.

// borderGlyphs are the six glyphs of a border.
type borderGlyphs struct{ tl, tr, bl, br, h, v string }

var borderSets = [...]borderGlyphs{
	BorderRounded: {"╭", "╮", "╰", "╯", "─", "│"},
	BorderThin:    {"┌", "┐", "└", "┘", "─", "│"},
	BorderThick:   {"┏", "┓", "┗", "┛", "━", "┃"},
}

var asciiBorder = borderGlyphs{"+", "+", "+", "+", "-", "|"}

// glyphsOf is the set of border k in the painter's theme. The theme's
// vertical divider is "|" exactly when it draws from the ASCII set (the
// divider has no stand-in of its own).
func (p *Painter) glyphsOf(k Border) borderGlyphs {
	if int(k) >= len(borderSets) || p.Theme.Glyph(ui.GlyphDividerV) == "|" {
		return asciiBorder
	}
	return borderSets[k]
}

// drawBorder draws the border of e around a box w by h on c, on the ground
// gr, in rows y0 to y1 (exclusive) only: the rows that are visible. A box
// narrower or lower than 2 cells has no border to draw.
func (p *Painter) drawBorder(c *screen.Canvas, e *Element, gr screen.Style, w, h, y0, y1 int) {
	if w < 2 || h < 2 {
		return
	}
	g := p.glyphsOf(e.Border)
	st := inherit(gr, &e.BorderStyle)
	cell := func(s string) screen.Cell { return screen.Cell{S: s, W: 1, Style: st} }
	for y := max(y0, 0); y < min(y1, h); y++ {
		switch y {
		case 0:
			c.Set(0, 0, cell(g.tl))
			x := 1
			if e.Title != "" && w >= 6 {
				// corner, "─ ", title, " ", at least nothing more, corner
				title := p.cutLine(oneLine(e.Title), w-5)
				if title != "" {
					c.Set(1, 0, cell(g.h))
					c.Set(2, 0, cell(" "))
					ts := st
					if e.TitleStyle != (screen.Style{}) {
						ts = inherit(gr, &e.TitleStyle)
					}
					x = p.drawText(c, 3, 0, w-2, title, ts)
					c.Set(x, 0, cell(" "))
					x++
				}
			}
			for ; x < w-1; x++ {
				c.Set(x, 0, cell(g.h))
			}
			c.Set(w-1, 0, cell(g.tr))
		case h - 1:
			c.Set(0, y, cell(g.bl))
			for x := 1; x < w-1; x++ {
				c.Set(x, y, cell(g.h))
			}
			c.Set(w-1, y, cell(g.br))
		default:
			c.Set(0, y, cell(g.v))
			c.Set(w-1, y, cell(g.v))
		}
	}
}
