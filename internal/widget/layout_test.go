package widget

import (
	"testing"

	"devtools/internal/screen"
)

// rectsOf lays root out at w by h and returns the rectangles by key.
func rectsOf(root *Element, w, h int) map[string]screen.Rect {
	return NewPainter(paletteTheme).Layout(root, w, h).Rects()
}

func wantRects(t *testing.T, got map[string]screen.Rect, want map[string]screen.Rect) {
	t.Helper()
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: %+v, want %+v", k, g, w)
		}
	}
}

func TestFillSharesTheRestByWeight(t *testing.T) {
	root := &Element{Dir: Row, Children: []*Element{
		{Key: "fixed", W: Fixed(10)},
		{Key: "one", W: Fill(1)},
		{Key: "three", W: Fill(3)},
	}}
	// 90 cells are left: 22.5 and 67.5, rounded down, the cell over to the
	// first fill
	wantRects(t, rectsOf(root, 100, 4), map[string]screen.Rect{
		"fixed": {X: 0, Y: 0, W: 10, H: 4},
		"one":   {X: 10, Y: 0, W: 23, H: 4},
		"three": {X: 33, Y: 0, W: 67, H: 4},
	})

	col := &Element{Children: []*Element{
		{Key: "a", H: Fill(1)},
		{Key: "b", H: Fill(1)},
		{Key: "c", H: Fixed(2)},
	}}
	wantRects(t, rectsOf(col, 10, 12), map[string]screen.Rect{
		"a": {X: 0, Y: 0, W: 10, H: 5},
		"b": {X: 0, Y: 5, W: 10, H: 5},
		"c": {X: 0, Y: 10, W: 10, H: 2},
	})
}

func TestFitTakesItsContent(t *testing.T) {
	row := &Element{Dir: Row, Children: []*Element{
		{Key: "label", Spans: []Span{{Text: "hello"}}},
		{Key: "rest", W: Fill(1)},
	}}
	wantRects(t, rectsOf(row, 40, 1), map[string]screen.Rect{
		"label": {X: 0, Y: 0, W: 5, H: 1},
		"rest":  {X: 5, Y: 0, W: 35, H: 1},
	})

	// a fitting text in a column is as high as its wrapped lines
	col := &Element{Children: []*Element{
		{Key: "text", Spans: []Span{{Text: "one two three four five six"}}},
		{Key: "after", H: Fixed(1)},
	}}
	wantRects(t, rectsOf(col, 10, -1), map[string]screen.Rect{
		"text":  {X: 0, Y: 0, W: 10, H: 3}, // "one two", "three four", "five six"
		"after": {X: 0, Y: 3, W: 10, H: 1},
	})

	// a fitting container with padding and a border fits around its
	// children
	box := &Element{Dir: Row, Children: []*Element{{
		Key: "box", Border: BorderThin, Pad: PadXY(1, 0), Align: AlignStart,
		Children: []*Element{{Key: "in", Spans: []Span{{Text: "abc"}}}},
	}}, Align: AlignStart}
	wantRects(t, rectsOf(box, 40, 10), map[string]screen.Rect{
		"box": {X: 0, Y: 0, W: 7, H: 3},
		"in":  {X: 2, Y: 1, W: 3, H: 1},
	})
}

func TestMinAndMaxClampASize(t *testing.T) {
	row := &Element{Dir: Row, Children: []*Element{
		{Key: "capped", W: Fill(1), MaxW: 10},
		{Key: "free", W: Fill(1)},
		{Key: "small", W: Fixed(2), MinW: 5},
	}}
	// the capped fill gives what it cannot take to the other one
	wantRects(t, rectsOf(row, 100, 1), map[string]screen.Rect{
		"capped": {X: 0, Y: 0, W: 10, H: 1},
		"free":   {X: 10, Y: 0, W: 85, H: 1},
		"small":  {X: 95, Y: 0, W: 5, H: 1},
	})

	col := &Element{Align: AlignStart, Children: []*Element{
		{Key: "short", Spans: []Span{{Text: "hi"}}, MinW: 8, MinH: 3},
		{Key: "tall", Spans: []Span{{Text: "a\nb\nc\nd\ne"}}, MaxH: 2, MaxW: 1},
	}}
	wantRects(t, rectsOf(col, 20, -1), map[string]screen.Rect{
		"short": {X: 0, Y: 0, W: 8, H: 3},
		"tall":  {X: 0, Y: 3, W: 1, H: 2},
	})

	// a column its MaxH holds below its content shrinks its children
	// into it, as one given that height does: the text gives way and
	// the line under it, which has a minimum, stays inside
	held := &Element{Key: "held", MaxH: 5, Border: BorderRounded, Children: []*Element{
		{Key: "text", Spans: []Span{{Text: "a\nb\nc\nd\ne\nf"}}},
		{Key: "line", Spans: []Span{{Text: "keep"}}, MinH: 1},
	}}
	wantRects(t, rectsOf(held, 20, -1), map[string]screen.Rect{
		"held": {X: 0, Y: 0, W: 20, H: 5},
		"text": {X: 1, Y: 1, W: 18, H: 2},
		"line": {X: 1, Y: 3, W: 18, H: 1},
	})

	// a fill with a minimum keeps it when there is too little to share
	tight := &Element{Dir: Row, Children: []*Element{
		{Key: "min", W: Fill(1), MinW: 7},
		{Key: "other", W: Fill(1)},
	}}
	wantRects(t, rectsOf(tight, 10, 1), map[string]screen.Rect{
		"min":   {X: 0, Y: 0, W: 7, H: 1},
		"other": {X: 7, Y: 0, W: 3, H: 1},
	})
}

func TestGapAndPaddingAreRespected(t *testing.T) {
	col := &Element{Pad: Insets{Top: 1, Right: 2, Bottom: 1, Left: 2}, Gap: 1, Children: []*Element{
		{Key: "a", H: Fixed(2)},
		{Key: "b", H: Fixed(2)},
		{Key: "c", H: Fill(1)},
	}}
	wantRects(t, rectsOf(col, 20, 12), map[string]screen.Rect{
		"a": {X: 2, Y: 1, W: 16, H: 2},
		"b": {X: 2, Y: 4, W: 16, H: 2},
		"c": {X: 2, Y: 7, W: 16, H: 4},
	})

	row := &Element{Dir: Row, Gap: 2, Pad: Pad(1), Children: []*Element{
		{Key: "x", W: Fixed(3)},
		{Key: "y", W: Fill(1)},
	}}
	wantRects(t, rectsOf(row, 20, 5), map[string]screen.Rect{
		"x": {X: 1, Y: 1, W: 3, H: 3},
		"y": {X: 6, Y: 1, W: 13, H: 3},
	})

	// alignment places what does not take the whole axis
	centred := &Element{Dir: Row, Justify: AlignCenter, Align: AlignEnd, Children: []*Element{
		{Key: "m", W: Fixed(4), H: Fixed(2)},
	}}
	wantRects(t, rectsOf(centred, 20, 6), map[string]screen.Rect{
		"m": {X: 8, Y: 4, W: 4, H: 2},
	})
}

func TestABorderTakesOneCellPerSideAndShowsItsTitle(t *testing.T) {
	root := &Element{Key: "box", Border: BorderRounded, Title: "Title", Children: []*Element{
		{Key: "in", H: Fill(1), Spans: []Span{{Text: "body"}}},
	}}
	wantRects(t, rectsOf(root, 20, 5), map[string]screen.Rect{
		"box": {X: 0, Y: 0, W: 20, H: 5},
		"in":  {X: 1, Y: 1, W: 18, H: 3},
	})
	c := screen.New(20, 5)
	NewPainter(paletteTheme).Frame(c, root)
	want := []string{
		"╭─ Title ──────────╮",
		"│body              │",
		"│                  │",
		"│                  │",
		"╰──────────────────╯",
	}
	for i, got := range plainRows(c) {
		if got != want[i] {
			t.Errorf("row %d: %q, want %q", i, got, want[i])
		}
	}

	// a title too long for the line is cut with the ellipsis; a fitting
	// box makes room for its whole title
	narrow := &Element{Border: BorderThin, Title: "A long title", W: Fixed(12), H: Fixed(3)}
	c = screen.New(12, 3)
	NewPainter(paletteTheme).Frame(c, narrow)
	if got := plainRows(c)[0]; got != "┌─ A long… ┐" {
		t.Errorf("cut title: %q", got)
	}
	if w, _ := NewPainter(paletteTheme).Layout(&Element{Dir: Row, Children: []*Element{{Border: BorderThick, Title: "Title"}}}, 40, -1).kids[0].b.Size(); w != 10 {
		t.Errorf("a fitting box with a title is %d wide, want 10", w)
	}

	// the ASCII glyph set draws an ASCII border
	c = screen.New(8, 3)
	NewPainter(asciiTheme(t)).Frame(c, &Element{Border: BorderRounded, Title: "T"})
	if got := plainRows(c); got[0] != "+- T --+" || got[1] != "|      |" || got[2] != "+------+" {
		t.Errorf("ascii border: %q", got)
	}
}

func TestOpposingBoundsOfFillsLeaveNoOverflow(t *testing.T) {
	// 6 and 6 by weight: the minimum takes 2 more and the maximum gives 1
	// back; 8 and 4 keeps both bounds within 12 cells
	row := &Element{Dir: Row, Children: []*Element{
		{Key: "min", W: Fill(1), MinW: 8},
		{Key: "max", W: Fill(1), MaxW: 5},
	}}
	wantRects(t, rectsOf(row, 12, 1), map[string]screen.Rect{
		"min": {X: 0, Y: 0, W: 8, H: 1},
		"max": {X: 8, Y: 0, W: 4, H: 1},
	})
	// the other way round: the maximum gives back more than the minimum
	// takes, so the maximum is frozen first and the rest goes to the other
	row = &Element{Dir: Row, Children: []*Element{
		{Key: "min", W: Fill(1), MinW: 11},
		{Key: "max", W: Fill(1), MaxW: 2},
	}}
	wantRects(t, rectsOf(row, 20, 1), map[string]screen.Rect{
		"min": {X: 0, Y: 0, W: 18, H: 1},
		"max": {X: 18, Y: 0, W: 2, H: 1},
	})
}
