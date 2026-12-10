package widget

import (
	"strings"
	"testing"

	"devtools/internal/screen"
)

func TestAnUnchangedItemIsNotLaidOutAgain(t *testing.T) {
	tr := newTranscript(500, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 30)
	p.Frame(c, view(s, tr))
	first := p.Stats()

	// the same items again: only the root, which holds the scroll view
	p.Frame(c, view(s, tr))
	if got := p.Stats(); got.Laid-first.Laid != 1 || got.Wrapped != first.Wrapped {
		t.Errorf("an unchanged frame laid out %d elements and wrapped %d paragraphs", got.Laid-first.Laid, got.Wrapped-first.Wrapped)
	}

	// a new version of one item lays out that item alone
	v := s.Visible()
	i := v[0].Index
	tr.texts[i] += " changed"
	tr.versions[i]++
	before := p.Stats()
	p.Frame(c, view(s, tr))
	if got := p.Stats(); got.Laid-before.Laid != 2 || got.Wrapped-before.Wrapped != 1 {
		t.Errorf("a changed item: %d elements laid out, %d paragraphs wrapped", got.Laid-before.Laid, got.Wrapped-before.Wrapped)
	}

	// outside a scroll view too: a keyed, versioned subtree is taken whole
	// from the cache, while what has no version is laid out again
	tree := func(v uint64) *Element {
		return &Element{Children: []*Element{
			{Key: "card", Version: v, Border: BorderRounded, Title: "card", Children: []*Element{
				Text(Span{Text: "a paragraph\nand another"}),
				{Dir: Row, Children: []*Element{Label("left", screen.Style{}), {W: Fill(1)}}},
			}},
			Text(Span{Text: "unversioned"}),
		}}
	}
	q := NewPainter(paletteTheme)
	c = screen.New(40, 10)
	q.Frame(c, tree(1))
	a := q.Stats()
	q.Frame(c, tree(1))
	b := q.Stats()
	if b.Laid-a.Laid != 2 || b.Wrapped-a.Wrapped != 1 {
		t.Errorf("the second frame laid out %d elements and wrapped %d paragraphs, want the root and the unversioned text", b.Laid-a.Laid, b.Wrapped-a.Wrapped)
	}
	q.Frame(c, tree(2))
	if got := q.Stats(); got.Laid-b.Laid != a.Laid {
		t.Errorf("a new version laid out %d elements, want as many as the first frame, %d", got.Laid-b.Laid, a.Laid)
	}
}

func TestADeltaLaysOutOnlyTheLastParagraph(t *testing.T) {
	tr := newTranscript(200, true)
	for i := range 40 {
		tr.stream.Append(Span{Text: "\nparagraph " + strings.Repeat("of words ", i%9+1)})
	}
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(60, 30)
	p.Frame(c, view(s, tr))
	if n := tr.stream.Paragraphs(); n != 41 {
		t.Fatalf("%d paragraphs", n)
	}

	step := func(delta string, want int) {
		t.Helper()
		before := p.Stats()
		tr.stream.Append(Span{Text: delta})
		p.Frame(c, view(s, tr))
		got := p.Stats()
		if w := got.Wrapped - before.Wrapped; w != want {
			t.Errorf("after %q %d paragraphs were wrapped, want %d", delta, w, want)
		}
		// the streaming item alone is laid out again, with the root
		if l := got.Laid - before.Laid; l != 2 {
			t.Errorf("after %q %d elements were laid out, want 2", delta, l)
		}
		// and the screen shows the end of the stream
		rows := plainRows(c)
		lines := lineTexts(tr.stream.lines(NewPainter(paletteTheme), 60))
		if last := strings.TrimRight(lines[len(lines)-1], " "); rows[29] != last {
			t.Errorf("after %q the last row is %q, want %q", delta, rows[29], last)
		}
	}
	step(" and more", 1)
	step(" words that wrap the last paragraph onto a second line of the stream", 1)
	step("\na new paragraph", 1)
	step(" end\nand two", 2)
	step("\n\n", 2)

	// a new width wraps every paragraph again
	before := p.Stats()
	c.Resize(50, 30)
	p.Frame(c, view(s, tr))
	if w := p.Stats().Wrapped - before.Wrapped; w < tr.stream.Paragraphs() {
		t.Errorf("a resize wrapped %d paragraphs of %d", w, tr.stream.Paragraphs())
	}
}

func TestAFittedBoxIsNotTakenForAnExactHeight(t *testing.T) {
	row := func() *Element {
		return &Element{Key: "row", Version: 1, Dir: Row, MinH: 4, Children: []*Element{
			{Key: "fill", H: Fill(1), Spans: []Span{{Text: "one line"}}},
		}}
	}
	p := NewPainter(paletteTheme)
	fit := p.Layout(row(), 20, -1)
	if _, h := fit.Size(); h != 4 || fit.Rects()["fill"].H != 1 {
		t.Fatalf("the fitted row: height %d, the fill %+v", h, fit.Rects()["fill"])
	}
	want := NewPainter(paletteTheme).Layout(row(), 20, 4).Rects()["fill"]
	if want.H != 4 {
		t.Fatalf("uncached, the fill at height 4 is %+v", want)
	}
	if got := p.Layout(row(), 20, 4).Rects()["fill"]; got != want {
		t.Errorf("after a fitted layout the fill at height 4 is %+v, want %+v", got, want)
	}
	// and the exact box does not answer for the fitted one either
	if got := p.Layout(row(), 20, -1).Rects()["fill"]; got.H != 1 {
		t.Errorf("after an exact layout the fitted fill is %+v", got)
	}
}
