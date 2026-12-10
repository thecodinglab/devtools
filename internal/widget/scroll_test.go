package widget

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"devtools/internal/screen"
)

// transcript is Items over n text items of varied length, the last of
// them a Stream when stream is set. built counts the elements it built.
type transcript struct {
	texts    []string
	versions []uint64
	stream   *Stream
	built    int
}

func newTranscript(n int, stream bool) *transcript {
	tr := &transcript{}
	for i := range n {
		tr.texts = append(tr.texts, fmt.Sprintf("item %d: %s", i, strings.Repeat("word ", (4+i*7%23)*3)))
		tr.versions = append(tr.versions, 1)
	}
	if stream {
		tr.stream = NewStream(Span{Text: "streaming"})
	}
	return tr
}

func (tr *transcript) Len() int {
	if tr.stream != nil {
		return len(tr.texts) + 1
	}
	return len(tr.texts)
}

func (tr *transcript) Key(i int) string { return "item-" + fmt.Sprint(i) }

func (tr *transcript) Version(i int) uint64 {
	if i == len(tr.texts) {
		return tr.stream.Version()
	}
	return tr.versions[i]
}

func (tr *transcript) Element(i int) *Element {
	tr.built++
	if i == len(tr.texts) {
		return &Element{Key: tr.Key(i), Version: tr.stream.Version(), Stream: tr.stream}
	}
	return &Element{Key: tr.Key(i), Version: tr.versions[i], Spans: []Span{{Text: tr.texts[i]}}}
}

// lastLine is the last wrapped line of item i at width w.
func (tr *transcript) lastLine(i, w int) string {
	ls := wrapped(tr.texts[i], w)
	return strings.TrimRight(ls[len(ls)-1], " ")
}

// view is a scroll view over the transcript, the whole canvas.
func view(s *Scroll, items Items) *Element { return &Element{Scroll: s, Items: items, H: Fill(1)} }

func TestAReaderStaysOnTheSameLineAcrossAResize(t *testing.T) {
	tr := newTranscript(300, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 20)
	p.Frame(c, view(s, tr))
	s.ScrollToTop()
	p.Frame(c, view(s, tr))
	s.ScrollBy(137)
	p.Frame(c, view(s, tr))
	key, line := s.Top()
	for n := 0; line == 0 && n < 8; n++ {
		// one line further, off the boundary of two items
		s.ScrollBy(1)
		p.Frame(c, view(s, tr))
		key, line = s.Top()
	}
	if s.Following() || line == 0 {
		t.Fatalf("the reader is not inside an item: %s line %d, following %v", key, line, s.Following())
	}
	before := plainRows(c)

	// narrower: the same item at the top, the line mapped to its new wrapping
	c.Resize(50, 20)
	p.Frame(c, view(s, tr))
	k2, l2 := s.Top()
	var idx int
	fmt.Sscanf(key, "item-%d", &idx)
	oh, nh := len(wrapped(tr.texts[idx], 80)), len(wrapped(tr.texts[idx], 50))
	if k2 != key || l2 != line*nh/oh {
		t.Errorf("at 50 the top is %s line %d, want %s line %d", k2, l2, key, line*nh/oh)
	}
	if got := plainRows(c)[0]; got != strings.TrimRight(wrapped(tr.texts[idx], 50)[l2], " ") {
		t.Errorf("at 50 the first row is %q", got)
	}

	// and back: the very line, the very screen
	c.Resize(80, 20)
	p.Frame(c, view(s, tr))
	if k3, l3 := s.Top(); k3 != key || l3 != line {
		t.Errorf("back at 80 the top is %s line %d, want %s line %d", k3, l3, key, line)
	}
	if after := plainRows(c); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Errorf("back at 80 the screen differs:\n%s\nwant:\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}

	// items arriving below do not move a reader
	tr.texts = append(tr.texts, "new item")
	tr.versions = append(tr.versions, 1)
	p.Frame(c, view(s, tr))
	if k4, l4 := s.Top(); k4 != key || l4 != line || s.Following() {
		t.Errorf("after an append the top is %s line %d, following %v", k4, l4, s.Following())
	}
}

func TestAFollowerStaysAtTheBottomAcrossAResize(t *testing.T) {
	tr := newTranscript(300, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 20)
	p.Frame(c, view(s, tr))
	last := len(tr.texts) - 1
	if rows := plainRows(c); !s.Following() || rows[19] != tr.lastLine(last, 80) {
		t.Fatalf("following at 80, the last row is %q", rows[19])
	}
	for _, size := range [][2]int{{40, 12}, {120, 30}, {23, 5}} {
		c.Resize(size[0], size[1])
		p.Frame(c, view(s, tr))
		rows := plainRows(c)
		if !s.Following() || rows[size[1]-1] != tr.lastLine(last, size[0]) {
			t.Errorf("at %dx%d the last row is %q, want %q", size[0], size[1], rows[size[1]-1], tr.lastLine(last, size[0]))
		}
	}
	// new content pushes the view up
	tr.texts = append(tr.texts, "the newest item, appended at the bottom")
	tr.versions = append(tr.versions, 1)
	p.Frame(c, view(s, tr))
	if rows := plainRows(c); rows[4] != tr.lastLine(last+1, 23) {
		t.Errorf("after an append the last row is %q", rows[4])
	}

	// scrolling up stops following; scrolling back to the end resumes it
	s.ScrollBy(-7)
	p.Frame(c, view(s, tr))
	if s.Following() {
		t.Error("still following after scrolling up")
	}
	s.ScrollBy(100)
	p.Frame(c, view(s, tr))
	if !s.Following() {
		t.Error("not following after scrolling to the end")
	}
}

func TestOnlyVisibleChildrenAreLaidOut(t *testing.T) {
	tr := newTranscript(5000, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 40)
	p.Frame(c, view(s, tr))
	shown := len(s.Visible())
	if shown == 0 || shown > 40 {
		t.Fatalf("%d items shown", shown)
	}
	// the root and the items on screen, nothing else
	if got := p.Stats().Laid; got != shown+1 {
		t.Errorf("following: %d elements laid out for %d items shown", got, shown)
	}
	if tr.built != shown {
		t.Errorf("following: %d items built for %d shown", tr.built, shown)
	}

	before, built := p.Stats().Laid, tr.built
	s.ScrollToTop()
	p.Frame(c, view(s, tr))
	shown = len(s.Visible())
	if got := p.Stats().Laid - before; got != shown+1 {
		t.Errorf("at the top: %d elements laid out for %d items shown", got, shown)
	}
	// built: the items shown, and the first again for the end check
	if tr.built-built > shown+1 {
		t.Errorf("at the top: %d items built for %d shown", tr.built-built, shown)
	}
	if v := s.Visible(); v[0].Key != "item-0" || v[0].Y != 0 {
		t.Errorf("at the top the first item is %+v", v[0])
	}
}

func TestRemainingHeightsAreMeasuredInSlices(t *testing.T) {
	tr := newTranscript(300, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(80, 20)
	p.Frame(c, view(s, tr))
	for s.Measure(time.Hour) {
	}
	exact := func(w int) int {
		n := 0
		for _, text := range tr.texts {
			n += len(wrapped(text, w))
		}
		return n
	}
	if _, total := s.Position(); total != exact(80) {
		t.Fatalf("measured at 80 the total is %d, want %d", total, exact(80))
	}

	// a resize lays out the visible items only
	c.Resize(60, 20)
	before := p.Stats()
	p.Frame(c, view(s, tr))
	shown := len(s.Visible())
	if got := p.Stats().Laid - before.Laid; got != shown+1 {
		t.Errorf("the resize laid out %d elements for %d items shown", got, shown)
	}
	if _, total := s.Position(); total == exact(60) {
		t.Errorf("before measuring, the total %d is already exact", total)
	}

	// then the rest, one slice at a time: a budget of 0 measures one item
	calls := 0
	for {
		m := p.Stats().Measured
		more := s.Measure(0)
		calls++
		if got := p.Stats().Measured - m; got != 1 {
			t.Fatalf("call %d measured %d items", calls, got)
		}
		if !more {
			break
		}
	}
	if calls != len(tr.texts)-shown {
		t.Errorf("%d calls for %d items not shown", calls, len(tr.texts)-shown)
	}
	if _, total := s.Position(); total != exact(60) {
		t.Errorf("measured at 60 the total is %d, want %d", total, exact(60))
	}
	if s.Measure(time.Hour) {
		t.Error("more to measure after all was")
	}
	// measuring caches no boxes: the visible items are still there
	before = p.Stats()
	p.Frame(c, view(s, tr))
	if got := p.Stats().Laid - before.Laid; got != 1 {
		t.Errorf("a frame after measuring laid out %d elements, want the root only", got)
	}
	// a bounded budget stops early and goes on later
	c.Resize(70, 20)
	p.Frame(c, view(s, tr))
	if !s.Measure(time.Nanosecond) {
		t.Error("a nanosecond measured everything")
	}
}

func TestAWheelScrollsTheViewUnderThePointer(t *testing.T) {
	tr := newTranscript(100, false)
	s := NewScroll()
	p := NewPainter(paletteTheme)
	c := screen.New(40, 10)
	root := &Element{Dir: Row, Children: []*Element{
		{Key: "side", W: Fixed(10)},
		{Key: "list", W: Fill(1), Scroll: s, Items: tr},
	}}
	p.Frame(c, root)
	k0, l0 := s.Top()
	if r := p.Handle(Mouse{X: 2, Y: 3, Button: WheelUp}); r.Handled {
		t.Errorf("the wheel over the side bar: %+v", r)
	}
	r := p.Handle(Mouse{X: 20, Y: 3, Button: WheelUp})
	if !r.Handled || r.Target != "list" {
		t.Errorf("the wheel over the list: %+v", r)
	}
	p.Frame(c, root)
	k1, l1 := s.Top()
	if s.Following() || (k1 == k0 && l1 == l0) {
		t.Errorf("the wheel did not scroll: %s %d", k1, l1)
	}
	// a click on an item reaches it
	v := s.Visible()[0]
	if r := p.Handle(Mouse{X: 15, Y: max(v.Y, 0), Button: ButtonLeft}); r.Target != v.Key {
		t.Errorf("a click on the first item went to %+v", r)
	}
}
