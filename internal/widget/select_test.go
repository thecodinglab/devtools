package widget

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// cellOf returns the line and column of byte off of text s wrapped to w
// cells (ASCII words separated by single spaces).
func cellOf(s string, w, off int) (int, int) {
	at := 0
	for li, l := range wrapped(s, w) {
		start := strings.Index(s[at:], l) + at
		if off < start+len(l) {
			return li, off - start
		}
		at = start + len(l)
	}
	return -1, -1
}

func TestASelectionKeepsItsTextAcrossScrollingAndAResize(t *testing.T) {
	tr := newTranscript(300, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 20)
	frame := func() { p.Frame(c, view(s, tr)) }
	frame()
	s.ScrollTo(tr.Key(40))
	frame()

	// from column 3 of item 40 to line 1, column 5 of item 42
	ls := wrapped(tr.texts[42], 80)
	endOff := len(ls[0]) + 1 + 5
	want := strings.Join([]string{
		strings.TrimRight(tr.texts[40][3:], " "),
		strings.TrimRight(tr.texts[41], " "),
		strings.TrimRight(tr.texts[42][:endOff+1], " "),
	}, "\n")
	start := Point{Key: tr.Key(40), Line: 0, Col: 3}
	end := Point{Key: tr.Key(42), Line: 1, Col: 5}
	p.Select(start, end)
	if got := p.SelectedText(); got != want {
		t.Fatalf("the selected text is\n%q\nwant\n%q", got, want)
	}
	sel, ok := p.Selection()
	if !ok || sel.Start != start || sel.End != end {
		t.Errorf("the selection is %+v %v", sel, ok)
	}
	// the selected cells are painted in reverse video, the others not
	frame()
	if st := c.At(3, 0).Style; st.Attrs&screen.Reverse == 0 {
		t.Errorf("a selected cell is %+v", c.At(3, 0))
	}
	if st := c.At(2, 0).Style; st.Attrs&screen.Reverse != 0 {
		t.Errorf("a cell before the selection is %+v", c.At(2, 0))
	}

	check := func(what string) {
		t.Helper()
		frame()
		if got := p.SelectedText(); got != want {
			t.Errorf("%s the selected text is\n%q\nwant\n%q", what, got, want)
		}
		sel, ok := p.Selection()
		if !ok || sel.Start.Key != start.Key || sel.End.Key != end.Key {
			t.Errorf("%s the selection is %+v %v", what, sel, ok)
		}
	}
	// the ends scrolled away, above and below
	s.ScrollBy(-30)
	check("scrolled up")
	s.ScrollBy(80)
	check("scrolled down")
	// a narrower screen wraps every item anew
	c.Resize(50, 20)
	s.ScrollTo(tr.Key(40))
	check("at 50 columns")
	sel, _ = p.Selection()
	el, ec := cellOf(tr.texts[42], 50, endOff)
	if sel.Start != start || sel.End != (Point{Key: end.Key, Line: el, Col: ec}) {
		t.Errorf("at 50 columns the selection is %+v, want the end at %d,%d", sel, el, ec)
	}
	// and back
	c.Resize(80, 20)
	check("back at 80 columns")
	if sel, _ := p.Selection(); sel.Start != start || sel.End != end {
		t.Errorf("back at 80 columns the selection is %+v", sel)
	}

	// an item that goes away takes the selection's end with it
	p.ClearSelection()
	if p.SelectedText() != "" {
		t.Error("a cleared selection has text")
	}
}

func TestSelectedTextKeepsTheOriginalEmojiWhereTheCellShowsTheStandIn(t *testing.T) {
	const text = "love ❤️ and family 👩‍👩‍👧 here"
	for _, mode2027 := range []bool{false, true} {
		p := NewPainter(paletteTheme)
		p.Mode2027 = mode2027
		root := Col(&Element{Key: "t", Spans: []Span{{Text: text}}})
		c := screen.New(40, 1)
		p.Frame(c, root)
		heart := c.At(5, 0).S
		if want := map[bool]string{false: replacement, true: "❤️"}[mode2027]; heart != want {
			t.Fatalf("mode 2027 %v: the heart's cell shows %q", mode2027, heart)
		}
		p.Select(Point{Key: "t"}, Point{Key: "t", Col: 39})
		if got := p.SelectedText(); got != text {
			t.Errorf("mode 2027 %v: the selected text is %q", mode2027, got)
		}
		// an end on the second cell of a wide cluster takes it whole
		p.Select(Point{Key: "t", Col: 6}, Point{Key: "t", Col: 20})
		if got, want := p.SelectedText(), "❤️ and family 👩‍👩‍👧"; got != want {
			t.Errorf("mode 2027 %v: from inside the heart to inside the family: %q, want %q", mode2027, got, want)
		}
		// the cluster is painted selected, the stand-in and its blank too
		p.Frame(c, root)
		for x := 5; x <= 6; x++ {
			if st := c.At(x, 0).Style; st.Attrs&screen.Reverse == 0 {
				t.Errorf("mode 2027 %v: the cell %d of the heart is %+v", mode2027, x, c.At(x, 0))
			}
		}
	}
}

func TestSelectedTextJoinsWrappedLinesAndTrimsTrailingBlanks(t *testing.T) {
	root := &Element{Children: []*Element{
		{Key: "t", Spans: []Span{{Text: "alpha beta gamma delta epsilon   \n\nsecond paragraph   "}}},
		{Dir: Row, Gap: 1, Children: []*Element{Label("you:", screen.Style{}), Text(Span{Text: "a row"})}},
		{Key: "last", Spans: []Span{{Text: "the end"}}},
	}}
	p := NewPainter(paletteTheme)
	c := screen.New(12, 9)
	p.Frame(c, root)
	rows := plainRows(c)
	if rows[0] != "alpha beta" || rows[3] != "" || rows[6] != "you: a row" {
		t.Fatalf("the screen:\n%s", strings.Join(rows, "\n"))
	}
	p.Select(Point{Key: "t"}, Point{Key: "last", Col: 2})
	want := "alpha beta gamma delta epsilon\n\nsecond paragraph\nyou: a row\nthe"
	if got := p.SelectedText(); got != want {
		t.Errorf("the selected text is\n%q\nwant\n%q", got, want)
	}
	// from past the end of a line: the next line, without the space the
	// wrap dropped; to past the end of one: that line
	p.Select(Point{Key: "t", Line: 0, Col: 11}, Point{Key: "t", Line: 1, Col: 11})
	if got := p.SelectedText(); got != "gamma delta" {
		t.Errorf("from past the first line to past the second: %q", got)
	}
	// backwards is the same
	p.Select(Point{Key: "t", Line: 1, Col: 3}, Point{Key: "t", Line: 0, Col: 6})
	if got := p.SelectedText(); got != "beta gamm" {
		t.Errorf("a selection made backwards: %q", got)
	}
}

func TestADoubleClickSelectsAWordAndATripleClickALine(t *testing.T) {
	root := &Element{Children: []*Element{
		{Key: "t", Spans: []Span{{Text: "the quick brown-fox jumps over\nnext line"}}},
	}}
	p := NewPainter(paletteTheme)
	c := screen.New(16, 4)
	p.Frame(c, root)
	if rows := plainRows(c); rows[0] != "the quick" || rows[1] != "brown-fox jumps" {
		t.Fatalf("the screen: %q", rows)
	}
	t0 := time.Unix(1000, 0)
	click := func(x, y int, at time.Duration) SelectResult {
		p.SelectMouse(Mouse{X: x, Y: y, Button: ButtonLeft, Action: Press}, t0.Add(at))
		return p.SelectMouse(Mouse{X: x, Y: y, Button: ButtonLeft, Action: Release}, t0.Add(at))
	}
	if r := click(5, 0, 0); r.Done || p.SelectedText() != "" {
		t.Errorf("a single click selected %q (%+v)", p.SelectedText(), r)
	}
	if r := click(5, 0, 150*time.Millisecond); !r.Done || p.SelectedText() != "quick" {
		t.Errorf("a double click selected %q (%+v)", p.SelectedText(), r)
	}
	if s, _ := p.Selection(); s.Mode != ByWord {
		t.Errorf("the mode of a double click is %v", s.Mode)
	}
	if click(5, 0, 300*time.Millisecond); p.SelectedText() != "the quick brown-fox jumps over" {
		t.Errorf("a triple click selected %q", p.SelectedText())
	}
	// a fourth click starts over; so does one too late or elsewhere
	if click(5, 0, 450*time.Millisecond); p.SelectedText() != "" {
		t.Errorf("a fourth click selected %q", p.SelectedText())
	}
	click(6, 1, time.Second)
	if click(6, 1, time.Second+DoubleClick+time.Millisecond); p.SelectedText() != "" {
		t.Errorf("two clicks far apart selected %q", p.SelectedText())
	}
	click(6, 1, 3*time.Second)
	if click(7, 1, 3*time.Second+50*time.Millisecond); p.SelectedText() != "" {
		t.Errorf("two clicks on two cells selected %q", p.SelectedText())
	}
	// a click the caller took for a control of its own starts no run
	click(5, 0, 4*time.Second)
	p.ForgetClicks()
	if r := click(5, 0, 4*time.Second+50*time.Millisecond); r.Done || p.SelectedText() != "" {
		t.Errorf("a click after ForgetClicks selected %q (%+v)", p.SelectedText(), r)
	}
	if click(5, 0, 4*time.Second+100*time.Millisecond); p.SelectedText() != "quick" {
		t.Errorf("the click after it is no double click: %q", p.SelectedText())
	}
	// punctuation is a word of its own
	click(5, 1, 5*time.Second)
	if click(5, 1, 5*time.Second+10*time.Millisecond); p.SelectedText() != "-" {
		t.Errorf("a double click on a dash selected %q", p.SelectedText())
	}
	// a double click and a drag extends word by word
	at := 7 * time.Second
	click(1, 0, at)
	p.SelectMouse(Mouse{X: 1, Y: 0, Button: ButtonLeft, Action: Press}, t0.Add(at+10*time.Millisecond))
	p.SelectMouse(Mouse{X: 2, Y: 1, Button: ButtonLeft, Action: Motion}, t0.Add(at+20*time.Millisecond))
	if r := p.SelectMouse(Mouse{X: 2, Y: 1, Button: ButtonLeft, Action: Release}, t0.Add(at+30*time.Millisecond)); !r.Done {
		t.Errorf("the release of a drag: %+v", r)
	}
	if got := p.SelectedText(); got != "the quick brown" {
		t.Errorf("a double click dragged to brown selected %q", got)
	}
}

func TestADragPastTheBottomEdgeAsksToScroll(t *testing.T) {
	tr := newTranscript(50, false)
	s := NewScroll()
	root := func() *Element {
		return &Element{Children: []*Element{
			Label("header", screen.Style{}),
			{Scroll: s, Items: tr, H: Fill(1)},
			Label("status", screen.Style{}),
		}}
	}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 10)
	p.Frame(c, root())
	s.ScrollToTop()
	p.Frame(c, root())
	t0 := time.Unix(1000, 0)
	if r := p.SelectMouse(Mouse{X: 0, Y: 1, Button: ButtonLeft, Action: Press}, t0); r.Changed {
		t.Errorf("a press: %+v", r)
	}
	// on the status row, one past the view's last row
	r := p.SelectMouse(Mouse{X: 39, Y: 9, Button: ButtonLeft, Action: Motion}, t0)
	if !r.Changed || r.Scroll != 1 || r.View != s {
		t.Fatalf("a drag onto the status row: %+v", r)
	}
	first := p.SelectedText()
	if !strings.HasPrefix(first, "item 0:") {
		t.Fatalf("the selection starts with %q", first)
	}
	if last := strings.TrimRight(plainRows(c)[8], " "); !strings.HasSuffix(first, last) {
		t.Errorf("the selection %q does not end with the view's last row %q", first, last)
	}
	// the caller scrolls and sends the motion again: one more line
	for range 3 {
		s.ScrollBy(r.Scroll)
		p.Frame(c, root())
		r = p.SelectMouse(Mouse{X: 39, Y: 9, Button: ButtonLeft, Action: Motion}, t0)
	}
	got := p.SelectedText()
	if !strings.HasPrefix(got, "item 0:") || len(strings.Split(got, "\n")) < len(strings.Split(first, "\n")) || len(got) <= len(first) {
		t.Errorf("after scrolling the selection is %q, before %q", got, first)
	}
	if last := strings.TrimRight(plainRows(c)[8], " "); !strings.HasSuffix(got, last) {
		t.Errorf("the selection %q does not end with the view's last row %q", got, last)
	}
	// past the top edge: up
	if r := p.SelectMouse(Mouse{X: 3, Y: 0, Button: ButtonLeft, Action: Motion}, t0); r.Scroll != -1 {
		t.Errorf("a drag onto the header: %+v", r)
	}
	if r := p.SelectMouse(Mouse{X: 3, Y: 0, Button: ButtonLeft, Action: Release}, t0); !r.Done || r.Scroll != 0 {
		t.Errorf("the release: %+v", r)
	}
	// motion without a held button selects nothing
	if r := p.SelectMouse(Mouse{X: 3, Y: 5, Action: Motion}, t0); r.Changed {
		t.Errorf("motion after the release: %+v", r)
	}
}

// marked is a text with marks on every "needle", the second the current
// one, in a column with a label, for the goldens.
func marked(th ui.Theme) *Element {
	el := &Element{Key: "text", Version: 1, Spans: []Span{
		{Text: "find the needle in the haystack, "},
		{Text: "another needle", Style: RoleStyle(th, ui.RoleStrong, ui.GroundNone)},
		{Text: " here, and a third needle that is long enough to wrap: needle-needle"},
	}}
	text := el.Text()
	for i, n := 0, 0; ; n++ {
		k := strings.Index(text[i:], "needle")
		if k < 0 {
			break
		}
		el.Marks = append(el.Marks, Mark{Start: i + k, End: i + k + len("needle"), Current: n == 1})
		i += k + len("needle")
	}
	return &Element{Children: []*Element{Label("search: needle", RoleStyle(th, ui.RoleMuted, ui.GroundNone)), el}}
}

func TestMarksPaintInTheMatchStyleAndTheCurrentOneStronger(t *testing.T) {
	for _, tier := range tiers(t) {
		for _, w := range []int{20, 40, 80} {
			p := NewPainter(tier.theme)
			root := marked(tier.theme)
			c := paintAt(p, root, w)
			assertGolden(t, "marks-"+tier.name+"-"+strconv.Itoa(w), c)

			match, current := MatchStyles(tier.theme)
			r, ok := p.MarkRect("text", 0)
			if !ok || r.W != 6 || r.H != 1 {
				t.Fatalf("%s at %d: mark 0 is at %+v %v", tier.name, w, r, ok)
			}
			if got := c.At(r.X, r.Y); got.S != "n" || got.Style.Fg != match.Fg || got.Style.Attrs != match.Attrs {
				t.Errorf("%s at %d: the first match's cell is %+v", tier.name, w, got)
			}
			r, _ = p.MarkRect("text", 1)
			got := c.At(r.X+5, r.Y)
			if got.S != "e" || got.Style.Fg != current.Fg || got.Style.Attrs != current.Attrs {
				t.Errorf("%s at %d: the current match's cell is %+v", tier.name, w, got)
			}
			if c.At(r.X-1, r.Y).Style.Attrs&screen.Reverse != 0 {
				t.Errorf("%s at %d: the cell before the current match is marked", tier.name, w)
			}
			// the box gives the same rectangle relative to it
			if br, ok := p.Layout(root, w, -1).MarkRect("text", 1); !ok || br != r {
				t.Errorf("%s at %d: the box's rectangle is %+v, the painter's %+v", tier.name, w, br, r)
			}
		}
	}
	// a mark the wrap cuts takes the rows of both lines
	el := &Element{Key: "m", Spans: []Span{{Text: "aaaa bbbb cccc"}}, Marks: []Mark{{Start: 3, End: 7}}}
	p := NewPainter(paletteTheme)
	c := paintAt(p, el, 5)
	if r, ok := p.MarkRect("m", 0); !ok || r != (screen.Rect{X: 0, Y: 0, W: 5, H: 2}) {
		t.Errorf("a wrapped mark is at %+v", r)
	}
	if c.At(3, 0).Style.Attrs&screen.Reverse == 0 || c.At(1, 1).Style.Attrs&screen.Reverse == 0 || c.At(2, 1).Style.Attrs&screen.Reverse != 0 {
		t.Errorf("the wrapped mark is painted %q", plainRows(c))
	}
}

func TestSelectionGolden(t *testing.T) {
	for _, tier := range tiers(t) {
		for _, w := range []int{20, 40, 80} {
			p := NewPainter(tier.theme)
			root := goldenTree(tier.theme, "wrapped")
			paintAt(p, root, w)
			// from the third cell of the first paragraph to the middle of
			// the second line of the indented block
			start := Point{Col: 2}
			_, h := p.Layout(root, w, -1).Size()
			end := Point{Line: h - 2, Col: w / 2}
			p.Select(start, end)
			c := paintAt(p, root, w)
			assertGolden(t, "select-"+tier.name+"-"+strconv.Itoa(w), c)
			if p.SelectedText() == "" {
				t.Errorf("%s at %d: nothing selected", tier.name, w)
			}
		}
	}
}

func TestAPointOnADrawnMarkBeforeTextStartsAtThatLineOfTheText(t *testing.T) {
	mark := &Element{W: Fixed(2), Measure: func(int) int { return 1 }, Draw: func(c *screen.Canvas) {
		w, h := c.Size()
		c.Fill(screen.Rect{W: w, H: h}, screen.Cell{S: "*", W: 1})
	}}
	text := &Element{Key: "t", W: Fill(1), Spans: []Span{{Text: "first line of it\nsecond line of it\nthird line"}}}
	row := RowOf(mark, text)
	row.Key = "row"
	p := NewPainter(paletteTheme)
	c := screen.New(30, 3)
	p.Frame(c, Col(row))
	// from the mark on the second line to the end of the third: the mark
	// is no text, and the selection starts at the second line, not at the
	// text's start
	p.Select(Point{Key: "row", Line: 1, Col: 0}, Point{Key: "row", Line: 2, Col: 29})
	if got, want := p.SelectedText(), "second line of it\nthird line"; got != want {
		t.Fatalf("the selected text is %q, want %q", got, want)
	}
	// a press on the mark, the same
	p.SelectMouse(Mouse{X: 1, Y: 1, Button: ButtonLeft, Action: Press}, time.Unix(1, 0))
	p.SelectMouse(Mouse{X: 9, Y: 1, Button: ButtonLeft, Action: Motion}, time.Unix(1, 0))
	if got, want := p.SelectedText(), "second l"; got != want {
		t.Errorf("a drag from the mark selected %q, want %q", got, want)
	}
}

func TestCopyingASelectionWhoseTextShrankTakesWhatIsLeft(t *testing.T) {
	step := func(v uint64, s string) *Element {
		return Col(&Element{Key: "step", Version: v, Spans: []Span{{Text: s}}})
	}
	p := NewPainter(paletteTheme)
	c := screen.New(30, 2)
	p.Frame(c, step(1, "new build running"))
	p.Select(Point{Key: "step"}, Point{Key: "step", Col: 16})
	if got := p.SelectedText(); got != "new build running" {
		t.Fatalf("the selected text is %q", got)
	}
	// the live step's label is replaced by its shorter completed label:
	// the ends anchored past its text take what is left of it
	p.Frame(c, step(2, "done"))
	if got := p.SelectedText(); got != "done" {
		t.Errorf("after the text shrank the selected text is %q, want %q", got, "done")
	}
	if sel, ok := p.Selection(); !ok || sel.End != (Point{Key: "step", Col: 4}) {
		t.Errorf("after the text shrank the selection is %+v %v", sel, ok)
	}
	// a paragraph that went away takes the end to the end of the text
	p.Frame(c, step(3, "one\ntwo\nthree"))
	p.Select(Point{Key: "step", Line: 1, Col: 1}, Point{Key: "step", Line: 2, Col: 3})
	p.Frame(c, step(4, "one"))
	if got := p.SelectedText(); got != "" {
		t.Errorf("with its paragraphs gone the selected text is %q", got)
	}
	p.Select(Point{Key: "step"}, Point{Key: "step", Col: 2})
	p.Frame(c, step(5, "on"))
	if got := p.SelectedText(); got != "on" {
		t.Errorf("a selection to a cluster that went away copies %q", got)
	}
}

func TestAnEndOnTheFirstCellAfterAWrapIsOnThatLine(t *testing.T) {
	p := NewPainter(paletteTheme)
	c := screen.New(3, 2)
	p.Frame(c, Col(&Element{Key: "t", Spans: []Span{{Text: "abcdef"}}}))
	d := Point{Key: "t", Line: 1, Col: 0}
	p.Select(d, d)
	if got := p.SelectedText(); got != "d" {
		t.Fatalf("the selected text is %q", got)
	}
	sel, ok := p.Selection()
	if !ok || sel.Start != d || sel.End != d {
		t.Errorf("the selection is %+v %v, want both ends at %+v", sel, ok, d)
	}
	// fed back, the points select the same
	p.Select(sel.Start, sel.End)
	if got := p.SelectedText(); got != "d" {
		t.Errorf("the selection fed back selects %q", got)
	}
	// a caret past the end of a line stays at the end of that line
	p.Frame(c, Col(&Element{Key: "t", Spans: []Span{{Text: "abc def"}}}))
	p.Select(Point{Key: "t", Line: 0, Col: 3}, Point{Key: "t", Line: 1, Col: 1})
	sel, _ = p.Selection()
	if got := p.SelectedText(); got != "de" || sel.Start != (Point{Key: "t", Line: 0, Col: 3}) {
		t.Errorf("from past the first line: %q, the selection %+v", got, sel)
	}
	p.Select(sel.Start, sel.End)
	if got := p.SelectedText(); got != "de" {
		t.Errorf("from past the first line fed back: %q", got)
	}
}

func TestCopyingARowKeepsAColumnBesideItsLabelOnTheLabelsLine(t *testing.T) {
	row := &Element{Key: "row", Dir: Row, Gap: 1, Children: []*Element{
		Label("label:", screen.Style{}),
		Col(Text(Span{Text: "one"}), Text(Span{Text: "two"})),
	}}
	p := NewPainter(paletteTheme)
	c := screen.New(20, 2)
	p.Frame(c, Col(row))
	if rows := plainRows(c); rows[0] != "label: one" || rows[1] != "       two" {
		t.Fatalf("the screen: %q", rows)
	}
	p.Select(Point{Key: "row"}, Point{Key: "row", Line: 1, Col: 19})
	if got, want := p.SelectedText(), "label: one\ntwo"; got != want {
		t.Errorf("the selected text is %q, want %q", got, want)
	}
}

func TestPointsOfAPanelAreWhereItWasPaintedUntilItIsPaintedAgain(t *testing.T) {
	pn := &Panel{}
	text := "one\ntwo\nthree\nfour"
	el := &Element{Key: "out", Version: 1, Panel: pn, MaxH: 2, Spans: []Span{{Text: text}},
		Marks: []Mark{{Start: strings.Index(text, "three"), End: strings.Index(text, "three") + len("three")}}}
	p := NewPainter(paletteTheme)
	c := screen.New(10, 2)
	p.Frame(c, Col(el))
	if rows := plainRows(c); rows[0] != "three    │" {
		t.Fatalf("the screen: %q", rows)
	}
	check := func(what string, row int, first string) {
		t.Helper()
		if r, ok := p.MarkRect("out", 0); !ok || r.Y != row {
			t.Errorf("%s the mark is at %+v %v, want row %d", what, r, ok, row)
		}
		p.Select(Point{Key: "out"}, Point{Key: "out"})
		if got := p.SelectedText(); got != first {
			t.Errorf("%s the first cell copies %q, want %q", what, got, first)
		}
	}
	check("painted at the bottom,", 0, "t")
	// scrolled, not painted yet: the frame on the screen still shows three
	pn.ScrollBy(-2)
	check("scrolled before a paint,", 0, "t")
	p.Frame(c, Col(el))
	check("painted at the top,", 2, "o")
}

func TestADoubleClickOnAPanelsBorderSelectsNoHiddenText(t *testing.T) {
	for _, kids := range []bool{false, true} {
		el := &Element{Key: "p", Version: 1, Panel: &Panel{}, MaxH: 3, Border: BorderThin}
		if kids {
			el.Children = []*Element{Text(Span{Text: "first"}), Text(Span{Text: "second"}), Text(Span{Text: "third"})}
		} else {
			el.Spans = []Span{{Text: "first\nsecond\nthird"}}
		}
		p := NewPainter(paletteTheme)
		c := screen.New(12, 3)
		p.Frame(c, Col(el))
		if rows := plainRows(c); rows[1] != "│third    ││" {
			t.Fatalf("children %v: the screen: %q", kids, rows)
		}
		t0 := time.Unix(1000, 0)
		for _, y := range []int{0, 2} {
			for i := range 2 {
				at := t0.Add(time.Duration(10*y+i) * time.Millisecond)
				p.SelectMouse(Mouse{X: 3, Y: y, Button: ButtonLeft, Action: Press}, at)
				p.SelectMouse(Mouse{X: 3, Y: y, Button: ButtonLeft, Action: Release}, at)
			}
			if got := p.SelectedText(); got != "" {
				t.Errorf("children %v: a double click on the border's row %d selected %q", kids, y, got)
			}
			t0 = t0.Add(time.Second)
		}
		// a drag from the top border over the window takes what it shows
		p.SelectMouse(Mouse{X: 3, Y: 0, Button: ButtonLeft, Action: Press}, t0)
		p.SelectMouse(Mouse{X: 11, Y: 2, Button: ButtonLeft, Action: Motion}, t0)
		if got := p.SelectedText(); got != "third" {
			t.Errorf("children %v: a drag over the window selected %q", kids, got)
		}
	}
}

func TestTheTextOfASelectionUpToALimitLaysOutNoItemPastIt(t *testing.T) {
	tr := newTranscript(2000, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 20)
	p.Frame(c, view(s, tr))
	p.Select(Point{Key: tr.Key(0)}, Point{Key: tr.Key(1999), Line: 1 << 20, Col: 1 << 20})
	if _, ok := p.Selection(); !ok {
		t.Fatal("no selection")
	}
	tr.built = 0
	const limit = 2000
	got := p.SelectedTextUpTo(limit)
	if tr.built > 40 {
		t.Fatalf("the text up to %d bytes built %d items", limit, tr.built)
	}
	all := p.SelectedText()
	if len(all) < 100_000 || tr.built < 1900 {
		t.Fatalf("the whole selection is %d bytes, of %d items built", len(all), tr.built)
	}
	if len(got) <= limit || !strings.HasPrefix(all, got) {
		t.Fatalf("up to %d the text is %d bytes, a prefix of the whole %v", limit, len(got), strings.HasPrefix(all, got))
	}
	// One line longer than the limit is cut inside it.
	if got := p.SelectedTextUpTo(10); len(got) <= 10 || len(got) > 20 || !strings.HasPrefix(all, got) {
		t.Fatalf("up to 10 bytes the text is %q", got)
	}
	// A limit the selection is within gives it whole.
	if got := p.SelectedTextUpTo(len(all)); got != all {
		t.Fatalf("up to its own length the text is %d bytes of %d", len(got), len(all))
	}
}
