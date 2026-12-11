package tui

import (
	"image"
	"image/color"

	"devtools/internal/screen"
)

// Images in half blocks (section 8 of docs/ai-plan.md, "Images"): the
// renderer of every terminal that is not known to draw kitty graphics,
// and of every devtools pane. A cell is one pixel wide and two tall at
// the image's scale, which keeps the aspect of a cell (about twice as
// tall as wide): its upper pixel is the foreground of U+2580 (upper half
// block), its lower pixel the background. A terminal that reported 24-bit
// colour gets every pixel's own colour; any other gets the nearest of the
// 16 colours of the palette. A pixel less than half opaque is not drawn,
// so the ground of the item shows through it.

// Glyphs of the half blocks. They are not words, and not glyphs of the
// theme: a terminal whose locale is not UTF-8 gets an image's chip
// instead (imageMode).
const (
	upperHalf = "▀"
	lowerHalf = "▄"
)

// opaqueFrom is the alpha from which a pixel is drawn.
const opaqueFrom = 0x80

// fitCells is the size in cells of an image of w by h pixels drawn at
// most maxCols wide and maxRows tall (fitPixels): its rows hold two of its
// pixel rows each, the last of an odd height only its upper one.
func fitCells(w, h, maxCols, maxRows int) (cols, rows int) {
	cols, ph := fitPixels(w, h, maxCols, maxRows)
	return cols, pixelRows(ph)
}

// pixelRows is the number of cell rows of an image ph pixels tall.
func pixelRows(ph int) int { return (ph + 1) / 2 }

// fitPixels is the size of an image of w by h pixels drawn at most maxCols
// cells wide and maxRows cells tall: cols cells across, one pixel each,
// and ph pixels down, two per cell, scaled down (never up) to fit both
// bounds, each side rounded to the nearest pixel and at least one. So ph
// is at most 2*maxRows, and an image of one pixel row is one pixel tall,
// never stretched over both halves of its cell. Neither bound below 1 is
// taken as 1.
func fitPixels(w, h, maxCols, maxRows int) (cols, ph int) {
	maxCols, maxRows = max(maxCols, 1), max(maxRows, 1)
	if w <= 0 || h <= 0 {
		return 1, 1
	}
	// The scale is the smallest of 1, maxCols/w and 2*maxRows/h, kept as
	// a fraction num/den to stay exact.
	num, den := 1, 1
	if maxCols*den < num*w {
		num, den = maxCols, w
	}
	if 2*maxRows*den < num*h {
		num, den = 2*maxRows, h
	}
	cols = max((w*num+den/2)/den, 1)
	ph = max((h*num+den/2)/den, 1)
	return min(cols, maxCols), min(ph, 2*maxRows)
}

// scalePixels is src scaled to cols by h pixels, each the mean of the
// pixels of src its area covers (at least one), weighted by their alpha.
func scalePixels(src *image.NRGBA, cols, h int) []color.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	out := make([]color.NRGBA, cols*h)
	if sw == 0 || sh == 0 {
		return out
	}
	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		for x := range cols {
			x0 := x * sw / cols
			x1 := max((x+1)*sw/cols, x0+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride:]
				for sx := x0; sx < x1; sx++ {
					p := row[sx*4 : sx*4+4]
					pa := uint64(p[3])
					r += uint64(p[0]) * pa
					g += uint64(p[1]) * pa
					bl += uint64(p[2]) * pa
					a += pa
					n++
				}
			}
			if a == 0 {
				continue
			}
			out[y*cols+x] = color.NRGBA{R: uint8(r / a), G: uint8(g / a), B: uint8(bl / a), A: uint8(a / n)}
		}
	}
	return out
}

// halfBlockCells are the cells of src drawn in half blocks at cols cells
// by ph pixels, pixelRows(ph) rows: in RGB when rgb, else in the 16
// colours. A cell whose two pixels are both drawn is an upper half block
// over its lower pixel; with one pixel drawn it is the half block of that
// pixel on no background; with none it is a blank. The lower half of the
// last row of an odd ph has no pixel and is left to the ground. A colour
// left unset is the item's ground when the cell is drawn (drawImageCells).
func halfBlockCells(src *image.NRGBA, cols, ph int, rgb bool) [][]screen.Cell {
	rows := pixelRows(ph)
	px := scalePixels(src, cols, ph)
	// The pixel at x of pixel row y: none (transparent) below the image.
	at := func(x, y int) color.NRGBA {
		if y >= ph {
			return color.NRGBA{}
		}
		return px[y*cols+x]
	}
	paint := func(p color.NRGBA) screen.Color {
		if rgb {
			return screen.Color{Kind: 3, V: uint32(p.R)<<16 | uint32(p.G)<<8 | uint32(p.B)}
		}
		return screen.Color{Kind: 1, V: nearest16(p)}
	}
	out := make([][]screen.Cell, rows)
	for r := range rows {
		line := make([]screen.Cell, cols)
		for x := range cols {
			top, bottom := at(x, 2*r), at(x, 2*r+1)
			up, down := top.A >= opaqueFrom, bottom.A >= opaqueFrom
			cell := screen.Cell{S: " ", W: 1}
			switch {
			case up && down:
				cell.S, cell.Style.Fg, cell.Style.Bg = upperHalf, paint(top), paint(bottom)
			case up:
				cell.S, cell.Style.Fg = upperHalf, paint(top)
			case down:
				cell.S, cell.Style.Fg = lowerHalf, paint(bottom)
			}
			line[x] = cell
		}
		out[r] = line
	}
	return out
}

// palette16 are the 16 colours of the palette as xterm draws them by
// default: the colours a terminal of the palette tier is assumed to have.
var palette16 = [16][3]int{
	{0x00, 0x00, 0x00}, {0xcd, 0x00, 0x00}, {0x00, 0xcd, 0x00}, {0xcd, 0xcd, 0x00},
	{0x00, 0x00, 0xee}, {0xcd, 0x00, 0xcd}, {0x00, 0xcd, 0xcd}, {0xe5, 0xe5, 0xe5},
	{0x7f, 0x7f, 0x7f}, {0xff, 0x00, 0x00}, {0x00, 0xff, 0x00}, {0xff, 0xff, 0x00},
	{0x5c, 0x5c, 0xff}, {0xff, 0x00, 0xff}, {0x00, 0xff, 0xff}, {0xff, 0xff, 0xff},
}

// nearest16 is the index of the colour of palette16 nearest to p, by the
// "redmean" weighting of the distance, which follows the eye more closely
// than a plain one at no cost.
func nearest16(p color.NRGBA) uint32 {
	best, bestD := 0, -1
	for i, c := range palette16 {
		rm := (int(p.R) + c[0]) / 2
		dr, dg, db := int(p.R)-c[0], int(p.G)-c[1], int(p.B)-c[2]
		d := (512+rm)*dr*dr>>8 + 4*dg*dg + (767-rm)*db*db>>8
		if bestD < 0 || d < bestD {
			best, bestD = i, d
		}
	}
	return uint32(best)
}

// drawImageCells writes cells, the rows of an image, at the top left of c,
// and blanks of ground everywhere else; an image cell takes the colours it
// leaves unset from ground. Every cell of c is written once, in place, so
// a frame that draws the same image again leaves its rows clean in the
// canvas's row cache (a cell written twice, blank first, would not).
func drawImageCells(c *screen.Canvas, cells [][]screen.Cell, ground screen.Style) {
	w, h := c.Size()
	g := ground
	g.Link = ""
	blank := screen.Cell{S: " ", W: 1, Style: g}
	for y := range h {
		var line []screen.Cell
		if y < len(cells) {
			line = cells[y]
		}
		for x := range w {
			if x >= len(line) {
				c.Set(x, y, blank)
				continue
			}
			cell := line[x]
			if cell.Style.Bg.Kind == 0 {
				cell.Style.Bg = g.Bg
			}
			if cell.Style.Fg.Kind == 0 && cell.S == " " {
				cell.Style = g
			}
			c.Set(x, y, cell)
		}
	}
}
