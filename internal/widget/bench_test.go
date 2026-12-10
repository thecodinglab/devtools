package widget

import (
	"testing"

	"devtools/internal/screen"
)

// BenchmarkFollowingAStreamOverFiveThousandItems is a frame of a long
// transcript while its last message streams: one delta appended, then the
// layout and the paint of the screen and the canvas's encoding of the rows,
// at 120x40. P0 measured 0.4 to 1 ms for the layout and paint of such a
// frame; a frame has 16 ms.
func BenchmarkFollowingAStreamOverFiveThousandItems(b *testing.B) {
	tr := newTranscript(5000, true)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(120, 40)
	p.Frame(c, view(s, tr))
	c.Render()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		delta := "token "
		if i%40 == 39 {
			delta = "end of a line\n"
		}
		tr.stream.Append(Span{Text: delta})
		p.Frame(c, view(s, tr))
		c.Render()
	}
}
