package widget

import (
	"fmt"
	"testing"
	"time"

	"devtools/internal/screen"
)

// button is a focusable label.
func button(key, text string) *Element {
	return &Element{Key: key, Focusable: true, Spans: []Span{{Text: text}}, Truncate: true}
}

func TestAClickReachesTheInnermostElement(t *testing.T) {
	root := &Element{Key: "root", Children: []*Element{
		Label("a title", screen.Style{}),
		{Key: "toolbar", Dir: Row, Gap: 1, Pad: PadXY(1, 0), Children: []*Element{
			button("ok", "OK"),
			{Key: "group", Dir: Row, Border: BorderThin, Children: []*Element{button("cancel", "Cancel")}},
		}},
	}}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 10)
	p.Frame(c, root)
	if r, ok := p.Rect("cancel"); !ok || r != (screen.Rect{X: 5, Y: 2, W: 6, H: 1}) {
		t.Fatalf("cancel is at %+v", r)
	}
	for _, c := range []struct {
		x, y   int
		target string
		lx, ly int
	}{
		{1, 1, "ok", 0, 0},
		{2, 1, "ok", 1, 0},
		{7, 2, "cancel", 2, 0},
		{4, 1, "group", 0, 0},   // the border of the group
		{3, 2, "toolbar", 3, 1}, // the gap between the two
		{30, 2, "toolbar", 30, 1},
		{0, 0, "root", 0, 0}, // the title has no key
		{39, 9, "root", 39, 9},
	} {
		r := p.Handle(Mouse{X: c.x, Y: c.y, Button: ButtonLeft})
		if r.Target != c.target || r.X != c.lx || r.Y != c.ly {
			t.Errorf("a click at %d,%d: %+v, want %s at %d,%d", c.x, c.y, r, c.target, c.lx, c.ly)
		}
	}
	// a click on a focusable element focuses it; motion hovers
	p.Handle(Mouse{X: 7, Y: 2, Button: ButtonLeft})
	if p.Focused() != "cancel" {
		t.Errorf("focus after a click on cancel: %q", p.Focused())
	}
	p.Handle(Mouse{X: 1, Y: 1, Action: Motion})
	if p.Hovered() != "ok" {
		t.Errorf("hovered: %q", p.Hovered())
	}
	// keys and pastes go to the focused element
	if r := p.Handle(Key{Code: KeyRune, Text: "x"}); r.Target != "cancel" {
		t.Errorf("a key went to %+v", r)
	}
	if r := p.Handle(Paste{Text: "pasted"}); r.Target != "cancel" {
		t.Errorf("a paste went to %+v", r)
	}
	if r := p.Handle(Key{Code: KeyTab}); !r.Handled || r.Target != "ok" || p.Focused() != "ok" {
		t.Errorf("tab: %+v, focus %q", r, p.Focused())
	}
	if p.Handle(Key{Code: KeyTab, Mod: ModShift}); p.Focused() != "cancel" {
		t.Errorf("shift+tab: focus %q", p.Focused())
	}
}

func TestAnOverlayTakesClicksAndFocusFirst(t *testing.T) {
	root := &Element{Key: "root", Dir: Row, Children: []*Element{button("a", "first"), button("b", "second")}}
	dialog := &Element{Key: "dialog", W: Fixed(20), Border: BorderRounded, Title: "Sure?", Children: []*Element{
		Text(Span{Text: "Remove the worktree?"}),
		{Dir: Row, Gap: 2, Children: []*Element{button("yes", "Yes"), button("no", "No")}},
	}}
	toast := &Element{Key: "toast", Spans: []Span{{Text: "saved"}}}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 12)
	p.Frame(c, root)
	p.Focus("a")

	overlays := []Overlay{{El: dialog, Modal: true}, {El: toast, Place: PlaceBottomRight}}
	p.Frame(c, root, overlays...)
	if p.Focused() != "yes" {
		t.Fatalf("an opened dialog has not the focus: %q", p.Focused())
	}
	d, _ := p.Rect("dialog")
	if d != (screen.Rect{X: 10, Y: 3, W: 20, H: 5}) {
		t.Fatalf("the dialog is at %+v", d)
	}
	// the ring is the dialog's alone
	for _, want := range []string{"no", "yes", "no"} {
		p.Handle(Key{Code: KeyTab})
		if p.Focused() != want {
			t.Errorf("tab in the dialog: %q, want %q", p.Focused(), want)
		}
	}
	if p.Focus("a") {
		t.Error("the focus left the dialog")
	}
	// the dialog is painted over the tree
	if row := plainRows(c)[3]; row != "          ╭─ Sure? ──────────╮" {
		t.Errorf("row 3: %q", row)
	}

	yes, _ := p.Rect("yes")
	if r := p.Handle(Mouse{X: yes.X, Y: yes.Y, Button: ButtonLeft}); r.Target != "yes" || r.Outside {
		t.Errorf("a click on yes: %+v", r)
	}
	if r := p.Handle(Mouse{X: d.X + 1, Y: d.Y + 1, Button: ButtonLeft}); r.Target != "dialog" || r.Outside {
		t.Errorf("a click inside the dialog: %+v", r)
	}
	// what lies under the dialog, and outside it, gets nothing
	for _, at := range [][2]int{{0, 0}, {d.X, d.Y - 1}, {39, 5}} {
		if r := p.Handle(Mouse{X: at[0], Y: at[1], Button: ButtonLeft}); r.Target != "dialog" || !r.Outside {
			t.Errorf("a click at %v: %+v", at, r)
		}
		if p.Focused() == "a" || p.Focused() == "b" {
			t.Errorf("a click at %v focused %q", at, p.Focused())
		}
	}
	if r := p.Handle(Key{Code: KeyEsc}); r.Target != "dialog" {
		t.Errorf("esc went to %+v", r)
	}

	// closed, the focus returns to where it was
	p.Frame(c, root, overlays[1])
	if p.Focused() != "a" {
		t.Errorf("after the dialog closed the focus is %q", p.Focused())
	}
	// a toast is not modal: it takes the clicks on it, the rest goes on
	tr, _ := p.Rect("toast")
	if tr != (screen.Rect{X: 35, Y: 11, W: 5, H: 1}) {
		t.Errorf("the toast is at %+v", tr)
	}
	if r := p.Handle(Mouse{X: 36, Y: 11, Button: ButtonLeft}); r.Target != "toast" {
		t.Errorf("a click on the toast: %+v", r)
	}
	if r := p.Handle(Mouse{X: 6, Y: 0, Button: ButtonLeft}); r.Target != "b" || p.Focused() != "b" {
		t.Errorf("a click on b: %+v, focus %q", r, p.Focused())
	}
}

func TestOverlaysArePlacedOnTheCanvas(t *testing.T) {
	p := NewPainter(paletteTheme)
	box := func() *Element { return &Element{Key: "o", W: Fixed(10), H: Fixed(3)} }
	for _, c := range []struct {
		o    Overlay
		want screen.Rect
	}{
		{Overlay{Place: PlaceCenter}, screen.Rect{X: 15, Y: 3, W: 10, H: 3}},
		{Overlay{Place: PlaceTop}, screen.Rect{X: 15, Y: 0, W: 10, H: 3}},
		{Overlay{Place: PlaceBottom}, screen.Rect{X: 15, Y: 7, W: 10, H: 3}},
		{Overlay{Place: PlaceTopRight}, screen.Rect{X: 30, Y: 0, W: 10, H: 3}},
		{Overlay{Place: PlaceBottomRight}, screen.Rect{X: 30, Y: 7, W: 10, H: 3}},
		{Overlay{Place: PlaceAt, X: 3, Y: 2}, screen.Rect{X: 3, Y: 3, W: 10, H: 3}},
		// no room below: above the anchor; no room right: moved left
		{Overlay{Place: PlaceAt, X: 35, Y: 8}, screen.Rect{X: 30, Y: 5, W: 10, H: 3}},
	} {
		c.o.El = box()
		r, _ := p.placeOverlay(c.o, 40, 10)
		if r != c.want {
			t.Errorf("%+v: %+v, want %+v", c.o, r, c.want)
		}
	}
	// a fitting overlay wider than the canvas is cut to it
	r, _ := p.placeOverlay(Overlay{El: Label("a label far wider than the canvas it is on", screen.Style{})}, 20, 5)
	if r.W != 20 || r.H != 1 {
		t.Errorf("a wide overlay: %+v", r)
	}
}

func TestTicksOnlyWhileSomethingAnimates(t *testing.T) {
	p := NewPainter(paletteTheme)
	c := screen.New(20, 3)
	spinner := &Element{Key: "spin", Animating: true, Spans: []Span{{Text: "working"}}}
	p.Frame(c, Col(spinner))
	if !p.Animating() {
		t.Error("a shown spinner does not animate")
	}
	p.Frame(c, Col(Label("done", screen.Style{})))
	if p.Animating() {
		t.Error("animating with no spinner on screen")
	}
	// a spinner scrolled out of view does not tick either
	items := ItemList{spinner}
	for i := range 20 {
		items = append(items, Label("line", screen.Style{}))
		items[len(items)-1].Key = "l" + string(rune('a'+i))
	}
	p.Frame(c, view(NewScroll(), items))
	if p.Animating() {
		t.Error("animating with the spinner scrolled away")
	}
}

func TestFramesAreCoalescedToSixtyPerSecond(t *testing.T) {
	c := NewCoalescer(0)
	t0 := time.Unix(1000, 0)
	if d, ok := c.Want(t0); !ok || d != 0 {
		t.Fatalf("the first change: %v %v", d, ok)
	}
	if _, ok := c.Want(t0.Add(time.Millisecond)); ok {
		t.Error("a second change asked for another frame while one is scheduled")
	}
	c.Drawn(t0)
	// the next change within the interval waits for the rest of it
	d, ok := c.Want(t0.Add(5 * time.Millisecond))
	if want := time.Second/60 - 5*time.Millisecond; !ok || d != want {
		t.Errorf("a change 5 ms after a frame waits %v, want %v", d, want)
	}
	c.Drawn(t0.Add(d + 5*time.Millisecond))
	if d, ok := c.Want(t0.Add(time.Second)); !ok || d != 0 {
		t.Errorf("a change long after the last frame waits %v", d)
	}
}

func TestPaintingWritesEveryCellInPlace(t *testing.T) {
	// a frame over a canvas full of other text leaves none of it: every
	// cell is written without the canvas being cleared
	p := NewPainter(paletteTheme)
	c := screen.New(30, 8)
	junk := screen.Cell{S: "#", W: 1}
	c.Fill(screen.Rect{W: 30, H: 8}, junk)
	root := &Element{Children: []*Element{
		{Border: BorderRounded, Pad: Pad(1), Title: "t", Children: []*Element{
			{Dir: Row, Justify: AlignCenter, Children: []*Element{Label("mid", screen.Style{})}},
		}},
		{Draw: func(c *screen.Canvas) { c.Text(0, 0, "drawn", screen.Style{}, 5) }, W: Fixed(5), H: Fixed(1)},
		{H: Fill(1)},
	}}
	p.Frame(c, root)
	w, h := c.Size()
	for y := range h {
		for x := range w {
			if c.At(x, y).S == "#" {
				t.Fatalf("cell %d,%d was not written:\n%q", x, y, plainRows(c))
			}
		}
	}
}

func TestAnOverlayWithoutAKeyHidesWhatItCovers(t *testing.T) {
	root := &Element{Key: "root", Dir: Row, Children: []*Element{button("a", "first"), button("b", "second")}}
	dialog := &Element{Key: "dialog", W: Fixed(20), Border: BorderRounded, Children: []*Element{
		{Dir: Row, Gap: 2, Children: []*Element{button("ok", "OK"), button("cancel", "Cancel")}},
	}}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 12)
	p.Frame(c, root, Overlay{El: dialog, Modal: true})
	ok, _ := p.Rect("ok")
	a, _ := p.Rect("a")
	// a notice without a key, painted over the OK button and over a
	cover := func(x, y int) Overlay {
		return Overlay{El: Label("notice", screen.Style{}), Place: PlaceAt, X: x, Y: y - 1}
	}
	p.Frame(c, root, Overlay{El: dialog, Modal: true}, cover(ok.X, ok.Y))
	if c.At(ok.X, ok.Y).S != "n" || c.At(ok.X+1, ok.Y).S != "o" {
		t.Fatalf("the notice is not over OK: %q", plainRows(c)[ok.Y])
	}
	if r := p.Handle(Mouse{X: ok.X, Y: ok.Y, Button: ButtonLeft}); r.Target == "ok" {
		t.Errorf("a click on the notice over OK reached it: %+v", r)
	}
	if r := p.Handle(Mouse{X: ok.X, Y: ok.Y, Action: Motion}); r.Target != "" || p.Hovered() != "" {
		t.Errorf("motion on the notice over OK: %+v, hovered %q", r, p.Hovered())
	}
	// without a modal overlay as well
	p.Frame(c, root, cover(a.X, a.Y))
	if r := p.Handle(Mouse{X: a.X + 1, Y: a.Y, Button: ButtonLeft}); r.Target != "" || p.Focused() == "a" {
		t.Errorf("a click on the notice over a: %+v, focus %q", r, p.Focused())
	}
	if r := p.Handle(Mouse{X: a.X + 7, Y: a.Y, Button: ButtonLeft}); r.Target != "b" {
		t.Errorf("a click beside the notice: %+v", r)
	}
}

func TestAClickAboveAModalKeepsTheFocusInIt(t *testing.T) {
	root := &Element{Key: "root", Dir: Row, Children: []*Element{button("a", "first")}}
	dialog := &Element{Key: "dialog", W: Fixed(20), Border: BorderRounded, Children: []*Element{button("ok", "OK")}}
	toast := &Element{Key: "toast", Dir: Row, Children: []*Element{Label("saved ", screen.Style{}), button("dismiss", "Dismiss")}}
	p := NewPainter(paletteTheme)
	c := screen.New(40, 12)
	p.Frame(c, root, Overlay{El: dialog, Modal: true}, Overlay{El: toast, Place: PlaceBottomRight})
	if p.Focused() != "ok" {
		t.Fatalf("the dialog has not the focus: %q", p.Focused())
	}
	d, _ := p.Rect("dismiss")
	// the click reaches the toast's button, the focus stays in the dialog
	if r := p.Handle(Mouse{X: d.X, Y: d.Y, Button: ButtonLeft}); r.Target != "dismiss" || r.Outside {
		t.Errorf("a click on dismiss: %+v", r)
	}
	if p.Focused() != "ok" {
		t.Errorf("a click on dismiss moved the focus to %q", p.Focused())
	}
	if r := p.Handle(Paste{Text: "pasted"}); r.Target != "ok" {
		t.Errorf("a paste after the click went to %+v", r)
	}
	// with no modal open, the toast's button takes the focus
	p.Frame(c, root, Overlay{El: toast, Place: PlaceBottomRight})
	p.Handle(Mouse{X: d.X, Y: d.Y, Button: ButtonLeft})
	if p.Focused() != "dismiss" {
		t.Errorf("without a dialog a click on dismiss focused %q", p.Focused())
	}
}

func TestTheWheelScrollsTheInnermostPanelUntilItsEdgeThenTheOuterScroll(t *testing.T) {
	pn := &Panel{}
	items := ItemList{}
	for i := range 30 {
		items = append(items, &Element{Key: fmt.Sprintf("item %d", i), Version: 1, Spans: []Span{{Text: fmt.Sprintf("item %d", i)}}})
		if i == 10 {
			items = append(items, &Element{Key: "card", Version: 1, Border: BorderThin, Children: []*Element{
				{Key: "out", Version: 1, Panel: pn, MaxH: 5, Spans: []Span{{Text: numbered(1, 20)}}},
			}})
		}
	}
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(30, 12)
	frame := func() { p.Frame(c, view(s, items)) }
	frame()
	s.ScrollTo("item 9")
	frame()
	out, ok := p.Rect("out")
	if !ok || out.H != 5 {
		t.Fatalf("the panel is at %+v %v", out, ok)
	}
	wheel := func(b Button) Result {
		r := p.Handle(Mouse{X: out.X + 2, Y: out.Y + 2, Button: b})
		frame()
		return r
	}
	// the panel follows its bottom: up scrolls it, five notches to its top
	for i := range 5 {
		if r := wheel(WheelUp); !r.Handled || r.Target != "out" {
			t.Fatalf("notch %d up went to %+v", i, r)
		}
		if key, _ := s.Top(); key != "item 9" {
			t.Fatalf("notch %d up moved the transcript to %q", i, key)
		}
	}
	if top, _, _ := pn.Position(); top != 0 {
		t.Fatalf("after five notches the panel is at %d", top)
	}
	// at its top the transcript takes the wheel
	if r := wheel(WheelUp); !r.Handled || r.Target != "" {
		t.Errorf("a notch up at the panel's top went to %+v", r)
	}
	if key, line := s.Top(); key == "item 9" && line == 0 {
		t.Error("the transcript did not scroll up")
	}
	if top, _, _ := pn.Position(); top != 0 {
		t.Errorf("the panel moved to %d", top)
	}
	// down: the panel first, back to its bottom, then the transcript
	s.ScrollTo("item 9")
	frame()
	out, _ = p.Rect("out")
	for i := range 5 {
		if r := wheel(WheelDown); r.Target != "out" {
			t.Fatalf("notch %d down went to %+v", i, r)
		}
	}
	if !pn.Following() {
		t.Error("the panel at its bottom does not follow")
	}
	if r := wheel(WheelDown); r.Target != "" {
		t.Errorf("a notch down at the panel's bottom went to %+v", r)
	}
	if key, _ := s.Top(); key == "item 9" {
		t.Error("the transcript did not scroll down")
	}

	// a panel whose content fits hands every notch to the transcript
	fits := &Panel{}
	items[11] = &Element{Key: "card", Version: 2, Children: []*Element{
		{Key: "out", Version: 2, Panel: fits, MaxH: 5, Spans: []Span{{Text: "short"}}},
	}}
	s.ScrollTo("item 9")
	frame()
	out, _ = p.Rect("out")
	if r := wheel(WheelUp); r.Target == "out" {
		t.Errorf("a panel that fits took the wheel: %+v", r)
	}
}
