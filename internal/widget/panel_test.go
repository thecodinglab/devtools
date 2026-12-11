package widget

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// numbered is n lines "line 1" to "line n" as one text.
func numbered(from, n int) string {
	var b strings.Builder
	for i := from; i < from+n; i++ {
		if i > from {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "line %d", i)
	}
	return b.String()
}

func TestACappedPanelShowsOnlyItsWindowAndFollowsItsBottom(t *testing.T) {
	pn := &Panel{}
	out := NewStream(Span{Text: numbered(1, 2)})
	tree := func() *Element {
		return &Element{Children: []*Element{
			Label("header", screen.Style{}),
			{Key: "out", Version: out.Version(), Stream: out, Panel: pn, MaxH: 4},
			Label("footer", screen.Style{}),
		}}
	}
	p := NewPainter(paletteTheme)
	c := screen.New(12, 8)

	// content shorter than the cap: as high as its content
	wantRects(t, p.Layout(tree(), 12, -1).Rects(), map[string]screen.Rect{"out": {X: 0, Y: 1, W: 12, H: 2}})
	p.Frame(c, tree())
	if got := plainRows(c)[:4]; !slices.Equal(got, []string{"header", "line 1", "line 2", "footer"}) {
		t.Errorf("a panel that fits: %q", got)
	}

	// longer: capped, showing its last rows, the indicator at the right
	out.Append(Span{Text: "\n" + numbered(3, 6)})
	wantRects(t, p.Layout(tree(), 12, -1).Rects(), map[string]screen.Rect{"out": {X: 0, Y: 1, W: 12, H: 4}})
	p.Frame(c, tree())
	want := []string{"header", "line 5     │", "line 6     │", "line 7     │", "line 8     │", "footer"}
	if got := plainRows(c)[:6]; !slices.Equal(got, want) {
		t.Errorf("a capped panel:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if top, total, view := pn.Position(); top != 4 || total != 8 || view != 4 {
		t.Errorf("the position is %d of %d in %d", top, total, view)
	}
	// the thumb is the lower half of the track, in the accent face
	if th := c.At(11, 4).Style; th.Fg != (screen.Color{Kind: 1, V: 4}) || th.Attrs&screen.Bold == 0 {
		t.Errorf("the thumb's cell is %+v", c.At(11, 4))
	}
	if tr := c.At(11, 1).Style; tr.Fg != (screen.Color{Kind: 1, V: 8}) {
		t.Errorf("the track's cell is %+v", c.At(11, 1))
	}

	// it follows the bottom while the content grows
	out.Append(Span{Text: "\nline 9\nline 10"})
	p.Frame(c, tree())
	if got := plainRows(c)[1]; got != "line 7     │" || !pn.Following() {
		t.Errorf("after a delta the first row is %q, following %v", got, pn.Following())
	}

	// scrolled up, the reader keeps their place while it grows
	pn.ScrollBy(-3)
	p.Frame(c, tree())
	if got := plainRows(c)[1]; got != "line 4     │" || pn.Following() {
		t.Errorf("scrolled up the first row is %q, following %v", got, pn.Following())
	}
	out.Append(Span{Text: "\nline 11"})
	p.Frame(c, tree())
	if got := plainRows(c)[1]; got != "line 4     │" {
		t.Errorf("a delta moved the reader to %q", got)
	}
	assertGolden(t, "panel-scrolled", c)

	// reaching the bottom again follows again
	pn.ScrollBy(100)
	p.Frame(c, tree())
	out.Append(Span{Text: "\nline 12"})
	p.Frame(c, tree())
	if got := plainRows(c)[4]; got != "line 12    │" || !pn.Following() {
		t.Errorf("back at the bottom the last row is %q, following %v", got, pn.Following())
	}

	// a panel of children scrolls them the same way, clipped to its window
	kids := &Panel{}
	kids.ScrollToLine(1)
	box := &Element{Key: "kids", Version: 1, Panel: kids, MaxH: 3, Border: BorderThin, Children: []*Element{
		{Key: "a", Spans: []Span{{Text: "first"}}},
		{Key: "b", Spans: []Span{{Text: "second"}}},
		{Key: "c", Spans: []Span{{Text: "third"}}},
		{Key: "d", Spans: []Span{{Text: "fourth"}}},
	}}
	// the layout holds the whole content; the window is applied painting
	wantRects(t, p.Layout(box, 12, -1).Rects(), map[string]screen.Rect{
		"kids": {X: 0, Y: 0, W: 12, H: 3},
		"a":    {X: 1, Y: 1, W: 9, H: 1},
		"d":    {X: 1, Y: 4, W: 9, H: 1},
	})
	c = screen.New(12, 3)
	p.Frame(c, box)
	if got := plainRows(c); !slices.Equal(got, []string{"┌──────────┐", "│second   ││", "└──────────┘"}) {
		t.Errorf("a panel of children:\n%s", strings.Join(got, "\n"))
	}
	if r, ok := p.Rect("b"); !ok || r != (screen.Rect{X: 1, Y: 1, W: 9, H: 1}) {
		t.Errorf("the child shown is at %+v %v", r, ok)
	}
	if _, ok := p.Rect("a"); ok {
		t.Error("a child above the window is in the hit map")
	}
}

func TestAPanelLaysOutItsContentOncePerWidthAndVersion(t *testing.T) {
	var spans []Span
	for i := range 40 {
		spans = append(spans, Span{Text: fmt.Sprintf("paragraph %d with a few words to wrap\n", i)})
	}
	pn := &Panel{}
	tree := func(v uint64) *Element {
		return Col(&Element{Key: "panel", Version: v, Panel: pn, MaxH: 6, Spans: spans})
	}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 10)
	p.Frame(c, tree(1))
	a := p.Stats()
	if a.Wrapped != 41 {
		t.Fatalf("the first frame wrapped %d paragraphs, want 41", a.Wrapped)
	}
	step := func(what string, v uint64, laid, wrapped int) {
		t.Helper()
		before := p.Stats()
		p.Frame(c, tree(v))
		got := p.Stats()
		if got.Laid-before.Laid != laid || got.Wrapped-before.Wrapped != wrapped {
			t.Errorf("%s: %d elements laid out and %d paragraphs wrapped, want %d and %d",
				what, got.Laid-before.Laid, got.Wrapped-before.Wrapped, laid, wrapped)
		}
	}
	step("the same frame", 1, 1, 0)
	first := plainRows(c)[0]
	pn.ScrollBy(-10)
	step("scrolled", 1, 1, 0)
	if plainRows(c)[0] == first {
		t.Error("scrolling did not move the window")
	}
	c.Resize(30, 10)
	step("a new width", 1, 2, 41)
	step("again at that width", 1, 1, 0)
	step("a new version", 2, 2, 41)

	// laid out by its own height and then again at the exact height of
	// the row (its MaxH, short of the row's 6), a panel wraps its
	// content once
	q := NewPainter(paletteTheme)
	row := &Element{Dir: Row, Children: []*Element{
		{Key: "panel", Version: 1, W: Fill(1), Panel: &Panel{}, MaxH: 4, Spans: spans[:3]},
		{Key: "tall", W: Fixed(3), H: Fixed(6)},
	}}
	b := q.Layout(row, 30, -1)
	if got := b.Rects()["panel"]; got.H != 4 {
		t.Fatalf("the stretched panel is %+v", got)
	}
	if w := q.Stats().Wrapped; w != 4 {
		t.Errorf("the stretched panel wrapped %d paragraphs, want 4", w)
	}

	// a stream in a panel wraps only what a delta touched
	s := NewStream(Span{Text: numbered(1, 30)})
	sp := &Panel{}
	r := NewPainter(paletteTheme)
	c = screen.New(20, 8)
	streamed := func() *Element {
		return Col(&Element{Key: "out", Version: s.Version(), Stream: s, Panel: sp, MaxH: 5})
	}
	r.Frame(c, streamed())
	before := r.Stats()
	s.Append(Span{Text: " more"})
	r.Frame(c, streamed())
	if w := r.Stats().Wrapped - before.Wrapped; w != 1 {
		t.Errorf("a delta wrapped %d paragraphs, want 1", w)
	}
	if got := plainRows(c)[4]; got != "line 30 more       │" {
		t.Errorf("the last row after the delta is %q", got)
	}
}

// panelTree is a screen of capped panels for the goldens: one following
// its bottom in a border, one of children held at its top, one whose
// content fits.
func panelTree(th ui.Theme, follow, held, fits *Panel) *Element {
	muted := RoleStyle(th, ui.RoleMuted, ui.GroundNone)
	warning := RoleStyle(th, ui.RoleWarning, ui.GroundNone)
	raised := RoleStyle(th, ui.RoleInk, ui.GroundRaised)
	var out []Span
	for i := 1; i <= 12; i++ {
		st := screen.Style{}
		if i%4 == 0 {
			st = warning
		}
		text := fmt.Sprintf("$ step %d of the build writes a line that wraps on a narrow screen", i)
		if i > 1 {
			text = "\n" + text
		}
		out = append(out, Span{Text: text, Style: st})
	}
	var kids []*Element
	for i := 1; i <= 6; i++ {
		kids = append(kids, Text(Span{Text: fmt.Sprintf("child %d", i), Style: muted}))
	}
	return &Element{Children: []*Element{
		{Border: BorderRounded, Title: "output", Children: []*Element{
			{Key: "follow", Version: 1, Panel: follow, MaxH: 5, Spans: out},
		}},
		{Key: "held", Version: 1, Panel: held, MaxH: 3, Pad: PadXY(1, 0), Style: raised, Children: kids},
		{Key: "fits", Version: 1, Panel: fits, MaxH: 4, Spans: []Span{{Text: "a short output"}}},
	}}
}

func TestPanelGolden(t *testing.T) {
	for _, tier := range tiers(t) {
		for _, w := range []int{20, 40, 80} {
			held := &Panel{}
			held.ScrollToLine(0)
			p := NewPainter(tier.theme)
			c := paintAt(p, panelTree(tier.theme, &Panel{}, held, &Panel{}), w)
			assertGolden(t, "panel-"+tier.name+"-"+strconv.Itoa(w), c)
		}
	}
}

func TestAPanelWithoutContentColumnsKeepsItsBorder(t *testing.T) {
	el := &Element{Key: "p", Version: 1, Panel: &Panel{}, Border: BorderThin, Children: []*Element{Text(Span{Text: "x"})}}
	p := NewPainter(paletteTheme)
	c := screen.New(2, 3)
	p.Frame(c, el)
	if got, want := plainRows(c), []string{"┌┐", "││", "└┘"}; !slices.Equal(got, want) {
		t.Errorf("the panel is %q, want %q", got, want)
	}
}
