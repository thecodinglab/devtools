package tui

import (
	"image"
	"image/color"
	"testing"

	"devtools/internal/screen"
)

func TestAnImageFitsItsCellsKeepingTheAspectOfACellAndIsNeverScaledUp(t *testing.T) {
	for _, c := range []struct {
		w, h, maxCols, maxRows int
		cols, rows             int
	}{
		{48, 36, 200, 100, 48, 18}, // fits: one pixel a cell across, two down
		{48, 36, 200, 8, 21, 8},    // the height bounds it
		{48, 36, 24, 100, 24, 9},   // the width bounds it
		{48, 37, 200, 100, 48, 19}, // an odd last row takes a cell
		{1, 1, 80, 8, 1, 1},
		{4000, 10, 80, 8, 80, 1},    // a strip
		{10, 4000, 80, 8, 1, 8},     // a column
		{48, 36, 0, 0, 1, 1},        // no room is one cell
		{0, 36, 80, 8, 1, 1},        // no image is one cell
		{100, 100, 50, 100, 50, 25}, // a square is half as many rows as columns
		{8, 1, 80, 8, 8, 1},         // one pixel row is one row, its upper half
		{8, 3, 80, 8, 8, 2},         // three pixel rows are two rows
	} {
		cols, rows := fitCells(c.w, c.h, c.maxCols, c.maxRows)
		if cols != c.cols || rows != c.rows {
			t.Errorf("fitCells(%d, %d, %d, %d) = %d, %d; want %d, %d", c.w, c.h, c.maxCols, c.maxRows, cols, rows, c.cols, c.rows)
		}
	}
}

func TestTheNearestOfTheSixteenColoursIsTheOneTheEyeTakes(t *testing.T) {
	for _, c := range []struct {
		p    color.NRGBA
		want uint32
	}{
		{color.NRGBA{0, 0, 0, 255}, 0},
		{color.NRGBA{255, 255, 255, 255}, 15},
		{color.NRGBA{200, 10, 10, 255}, 1},
		{color.NRGBA{250, 20, 20, 255}, 9},
		{color.NRGBA{10, 10, 210, 255}, 4},
		{color.NRGBA{20, 190, 30, 255}, 2},
		{color.NRGBA{90, 90, 250, 255}, 12},
		{color.NRGBA{255, 220, 40, 255}, 11},
		{color.NRGBA{128, 128, 128, 255}, 8},
	} {
		if got := nearest16(c.p); got != c.want {
			t.Errorf("nearest16(%v) = %d, want %d", c.p, got, c.want)
		}
	}
}

// pixels is an image of w by h pixels, each from f.
func pixels(w, h int, f func(x, y int) color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, f(x, y))
		}
	}
	return img
}

func TestACellIsItsUpperPixelOverItsLowerAndATransparentPixelIsNotDrawn(t *testing.T) {
	red, blue := color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 0, 255, 255}
	clear := color.NRGBA{}
	// Column 0: red over blue; 1: red over nothing; 2: nothing over blue;
	// 3: nothing.
	img := pixels(4, 2, func(x, y int) color.NRGBA {
		switch {
		case x == 0:
			return [2]color.NRGBA{red, blue}[y]
		case x == 1:
			return [2]color.NRGBA{red, clear}[y]
		case x == 2:
			return [2]color.NRGBA{clear, blue}[y]
		}
		return clear
	})
	rgb := func(v uint32) screen.Color { return screen.Color{Kind: 3, V: v} }
	cells := halfBlockCells(img, 4, 2, true)
	want := []screen.Cell{
		{S: upperHalf, W: 1, Style: screen.Style{Fg: rgb(0xff0000), Bg: rgb(0x0000ff)}},
		{S: upperHalf, W: 1, Style: screen.Style{Fg: rgb(0xff0000)}},
		{S: lowerHalf, W: 1, Style: screen.Style{Fg: rgb(0x0000ff)}},
		{S: " ", W: 1},
	}
	for x, w := range want {
		if cells[0][x] != w {
			t.Errorf("rgb cell %d = %+v, want %+v", x, cells[0][x], w)
		}
	}
	pal := halfBlockCells(img, 4, 2, false)
	if c := pal[0][0]; c.Style.Fg != (screen.Color{Kind: 1, V: 9}) || c.Style.Bg != (screen.Color{Kind: 1, V: 4}) {
		t.Errorf("palette cell 0 = %+v, want bright red over blue", c)
	}

	// Drawn on a ground, the unset colours and the blanks take it.
	c := screen.New(6, 2)
	ground := screen.Style{Bg: rgb(0x303030)}
	drawImageCells(c, cells, ground)
	if got := c.At(1, 0).Style.Bg; got != ground.Bg {
		t.Errorf("red over nothing has the background %+v, want the ground's", got)
	}
	for _, p := range [][2]int{{3, 0}, {4, 0}, {5, 0}, {0, 1}, {5, 1}} {
		if got := c.At(p[0], p[1]); got != (screen.Cell{S: " ", W: 1, Style: ground}) {
			t.Errorf("cell %v = %+v, want a blank of the ground", p, got)
		}
	}
}

func TestScalingAveragesThePixelsACellCoversByTheirAlpha(t *testing.T) {
	// Four pixels into one: two black, one white and one transparent
	// white, which counts for nothing.
	img := pixels(2, 2, func(x, y int) color.NRGBA {
		switch {
		case x == 0:
			return color.NRGBA{0, 0, 0, 255}
		case y == 0:
			return color.NRGBA{255, 255, 255, 255}
		}
		return color.NRGBA{255, 255, 255, 0}
	})
	px := scalePixels(img, 1, 1)
	if got := px[0]; got != (color.NRGBA{85, 85, 85, 191}) {
		t.Fatalf("the mean is %v, want 85,85,85 at alpha 191", got)
	}
}

func TestAnImageOfAnOddHeightIsNotStretchedOverTheLowerHalfOfItsLastRow(t *testing.T) {
	// Eight by one pixels fit unscaled: eight cells of one row, the
	// pixels in their upper halves, the lower halves left to the ground.
	red := color.NRGBA{255, 0, 0, 255}
	img := pixels(8, 1, func(x, y int) color.NRGBA { return red })
	cols, ph := fitPixels(8, 1, 80, 8)
	if cols != 8 || ph != 1 {
		t.Fatalf("fitPixels(8, 1, 80, 8) = %d, %d; want 8, 1", cols, ph)
	}
	cells := halfBlockCells(img, cols, ph, true)
	if len(cells) != 1 || len(cells[0]) != 8 {
		t.Fatalf("%d rows of %d cells, want 1 of 8", len(cells), len(cells[0]))
	}
	want := screen.Cell{S: upperHalf, W: 1, Style: screen.Style{Fg: screen.Color{Kind: 3, V: 0xff0000}}}
	for x, c := range cells[0] {
		if c != want {
			t.Fatalf("cell %d = %+v, want the upper half red on no background", x, c)
		}
	}

	// Three rows of colours: two cells down, the third colour in the
	// upper half of the second, nothing under it.
	colours := []color.NRGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}}
	img = pixels(2, 3, func(x, y int) color.NRGBA { return colours[y] })
	cols, ph = fitPixels(2, 3, 80, 8)
	cells = halfBlockCells(img, cols, ph, true)
	if len(cells) != 2 {
		t.Fatalf("%d rows, want 2", len(cells))
	}
	if c := cells[0][0]; c.S != upperHalf || c.Style.Fg.V != 0xff0000 || c.Style.Bg.V != 0x00ff00 {
		t.Errorf("the first row is %+v, want red over green", c)
	}
	if c := cells[1][0]; c.S != upperHalf || c.Style.Fg.V != 0x0000ff || c.Style.Bg.Kind != 0 {
		t.Errorf("the last row is %+v, want blue on no background", c)
	}
}
