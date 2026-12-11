package widget

import (
	"strings"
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

// BenchmarkLayingOutDenseMarks is a frame at 120x20 of a capped panel
// holding a line of command output with a mark on every one of its 32768
// clusters, as a search for a single character gives: placing the marks
// costs in proportion to the clusters and the marks, not their product
// (a walk over the line per mark took 1.3 s here).
func BenchmarkLayingOutDenseMarks(b *testing.B) {
	const n = 32768
	el := &Element{Key: "out", Panel: &Panel{}, MaxH: 20, Spans: []Span{{Text: strings.Repeat("a", n)}}, Marks: make([]Mark, n)}
	for i := range el.Marks {
		el.Marks[i] = Mark{Start: i, End: i + 1}
	}
	p := NewPainter(paletteTheme)
	c := screen.New(120, 20)
	b.ReportAllocs()
	for i := uint64(1); b.Loop(); i++ {
		el.Version = i
		p.Frame(c, Col(el))
	}
}
