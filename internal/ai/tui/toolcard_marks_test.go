package tui

import (
	"testing"

	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// TestTheMarksOfACardHeaderWriteEveryCell: the open or closed mark and the
// open affordance paint their cells themselves (Draw), on a canvas that is
// not cleared between frames, so they write every cell of it; a cell left
// alone shows what an earlier frame drew there, the ground of a selection
// that lay there say.
func TestTheMarksOfACardHeaderWriteEveryCell(t *testing.T) {
	theme, err := ui.NewTheme(ui.ThemeOptions{UTF8: true, Dark: true, Known: true, Colors: 1 << 24})
	if err != nil {
		t.Fatal(err)
	}
	st := newStyles(theme, 0)
	for name, el := range map[string]*widget.Element{
		"disclosure": disclosureMark(st.theme.Glyph(ui.GlyphRight), st),
		"open":       openMark("s1", st),
	} {
		w := el.MinW
		c := screen.New(w, 1)
		stale := screen.Cell{S: "#", W: 1, Style: screen.Style{Attrs: screen.Bold, Underline: 1}}
		c.Fill(screen.Rect{W: w, H: 1}, stale)
		el.Draw(c)
		for x := range w {
			if got := c.At(x, 0); got.S == "#" || got.Style == stale.Style {
				t.Errorf("%s mark: cell %d keeps what was drawn before: %+v", name, x, got)
			}
		}
	}
}
