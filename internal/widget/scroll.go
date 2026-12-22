package widget

import (
	"time"

	"devtools/internal/screen"
)

// Items are the children of a scroll view, built only when they are shown
// or measured: a transcript of thousands of items builds a screenful of
// elements per frame. Key and Version must be those of the element Element
// returns, and cheap.
type Items interface {
	Len() int
	Key(i int) string
	Version(i int) uint64
	Element(i int) *Element
}

// ItemList is Items over elements already built.
type ItemList []*Element

func (l ItemList) Len() int               { return len(l) }
func (l ItemList) Key(i int) string       { return l[i].Key }
func (l ItemList) Version(i int) uint64   { return l[i].Version }
func (l ItemList) Element(i int) *Element { return l[i] }

// WheelLines is how far one notch of the mouse wheel scrolls.
const WheelLines = 3

// heightWidths is the number of widths the height of an item is kept for:
// enough for a resize there and back and a sidebar toggled in between.
const heightWidths = 4

// Scroll is the state of a virtualized scroll view, kept by the caller
// across frames and put in an element (Element.Scroll, with Element.Items).
//
// Only the items on screen are laid out. The position is an anchor: the
// key of the item at the top of the view and the line of it shown in the
// first row, so items that change size or arrive below the view do not
// move what a reader is looking at. Following, the view sticks to the
// bottom instead: new lines push the content up. Scrolling up stops
// following; reaching the bottom again resumes it.
//
// Heights of items not on screen come from a cache per width (for each
// item, the last heightWidths widths and its version), or from an
// estimate. After a resize only the items on screen are laid out at the
// new width, and the reader's anchor line is mapped to the new wrapping:
// the line that starts with the same character of the same paragraph, or
// the same proportion of a part of the item that is not text; Measure,
// which the caller runs between frames, lays out the rest in slices of a
// time budget, since a full pass over thousands of items takes longer than
// a frame. Scrolling far past items whose heights are known lays none of
// them out.
type Scroll struct {
	// Estimate is the height taken for an item not measured at the
	// current width; 0 is the mean of the items measured at that width,
	// or 1 before any.
	Estimate int

	top    anchor
	follow bool
	delta  int // lines scrolled since the last layout; down is positive

	w, h    int // the size of the last layout
	heights map[string]*[heightWidths]itemHeight
	sum, n  int // the heights measured at w and how many, for the mean
	next    int // the next item Measure looks at

	items Items
	p     *Painter
	shown []Visible
}

// anchor is the position of a reader: the item at the top (by key, its
// index a hint for finding it) and the line of it in the first row. ow and
// oline are the width and the line the reader chose it at: a resize maps
// oline to the new width from there, so a resize and its way back return
// to the very line however the rounding went in between (ow 0: not chosen
// yet; the next layout takes its own).
type anchor struct {
	key   string
	idx   int
	line  int
	ow    int
	oline int
}

// itemHeight is the height of one version of an item at one width.
type itemHeight struct {
	w   int
	v   uint64
	h   int
	set bool
}

// Visible is an item on screen: its index and key, and the rows it takes
// relative to the top of the view (Y is negative when its top is above).
type Visible struct {
	Index int
	Key   string
	Y, H  int
}

// NewScroll returns a scroll view that follows the bottom, as a
// transcript does when it opens. The zero Scroll is at the top.
func NewScroll() *Scroll { return &Scroll{follow: true} }

// Following reports whether the view sticks to the bottom.
func (s *Scroll) Following() bool { return s.follow }

// ScrollBy scrolls n lines down (negative: up). Up stops following. The
// lines are applied at the next layout, where the heights are known.
func (s *Scroll) ScrollBy(n int) {
	if n < 0 {
		s.follow = false
	}
	if s.follow {
		return
	}
	s.delta += n
}

// ScrollToBottom follows the bottom again.
func (s *Scroll) ScrollToBottom() { s.follow, s.delta = true, 0 }

// ScrollToTop shows the first item from its first line.
func (s *Scroll) ScrollToTop() { s.follow, s.delta, s.top = false, 0, anchor{} }

// ScrollTo shows the item key from its first line at the top.
func (s *Scroll) ScrollTo(key string) {
	s.follow, s.delta = false, 0
	s.top = anchor{key: key, idx: s.top.idx}
}

// ScrollToLine shows line n of the item key in the first row, as far as
// the items reach below it: where a search's match or a selection's end
// is, from the row of it in the item's box (Box.MarkRect).
func (s *Scroll) ScrollToLine(key string, n int) {
	s.follow, s.delta = false, 0
	s.top = anchor{key: key, idx: s.top.idx, line: max(n, 0)}
}

// Rekey keeps the anchor on the item was, whose key is now from the next
// layout on.
func (s *Scroll) Rekey(was, now string) {
	if s.top.key == was {
		s.top.key = now
	}
}

// Top returns the anchor after the last layout: the key of the item in the
// first row and the line of it shown there.
func (s *Scroll) Top() (key string, line int) { return s.top.key, s.top.line }

// Visible returns the items shown by the last layout, top to bottom. The
// slice is reused by the next layout.
func (s *Scroll) Visible() []Visible { return s.shown }

// Position returns the line at the top of the view and the lines of all
// items, from the measured heights and the estimate for the rest: what a
// scroll bar draws. It looks at every item.
func (s *Scroll) Position() (top, total int) {
	if s.items == nil {
		return 0, 0
	}
	n := s.items.Len()
	for i := range n {
		h, ok := s.known(i, s.w)
		if !ok {
			h = s.estimate()
		}
		if i < s.top.idx {
			top += h
		}
		total += h
	}
	return top + s.top.line, total
}

// Measure lays out items not measured at the current width, from where the
// last call stopped, until budget has passed: at least one per call, so a
// budget of 0 measures one. It reports whether items are left. The boxes it
// makes are not cached; only the heights are kept.
//
// It goes round the items from where it stopped, so an item that changed
// (or came) behind that point is found too: it reports no items left only
// after a whole round without one, which looks up every item's height.
func (s *Scroll) Measure(budget time.Duration) (more bool) {
	if s.items == nil || s.p == nil {
		return false
	}
	n := s.items.Len()
	if n == 0 {
		return false
	}
	p := s.p
	p.measuring = true
	defer func() { p.measuring = false }()
	start := time.Now()
	did := false
	for k := 0; k < n; k++ {
		if s.next >= n {
			s.next = 0
		}
		if _, ok := s.known(s.next, s.w); ok {
			s.next++
			continue
		}
		if did && time.Since(start) >= budget {
			return true
		}
		el := s.items.Element(s.next)
		b := p.layout(el, s.w, -1)
		s.record(el.Key, el.Version, s.w, b.h)
		p.stats.Measured++
		did = true
		s.next++
	}
	return false
}

// estimate is the height taken for an item not measured at the width.
func (s *Scroll) estimate() int {
	switch {
	case s.Estimate > 0:
		return s.Estimate
	case s.n > 0:
		return max(s.sum/s.n, 1)
	}
	return 1
}

// known returns the height of item i at width w when it was measured at
// its current version.
func (s *Scroll) known(i, w int) (int, bool) {
	hs := s.heights[s.items.Key(i)]
	if hs == nil {
		return 0, false
	}
	v := s.items.Version(i)
	for _, x := range hs {
		if x.set && x.w == w && x.v == v {
			return x.h, true
		}
	}
	return 0, false
}

// record keeps the height h of version v of item key at width w.
func (s *Scroll) record(key string, v uint64, w, h int) {
	if s.heights == nil {
		s.heights = make(map[string]*[heightWidths]itemHeight)
	}
	hs := s.heights[key]
	if hs == nil {
		hs = new([heightWidths]itemHeight)
		s.heights[key] = hs
	}
	slot := heightWidths - 1
	for i, x := range hs {
		if x.set && x.w == w {
			if x.v == v && x.h == h {
				return
			}
			slot = i
			break
		}
	}
	if w == s.w && !(hs[slot].set && hs[slot].w == w) {
		s.sum += h
		s.n++
	}
	copy(hs[1:slot+1], hs[:slot])
	hs[0] = itemHeight{w: w, v: v, h: h, set: true}
}

// height is the height of item i at width w: the one known for its version,
// else laid out and recorded. Items passed over are not built.
func (s *Scroll) height(i, w int) int {
	if h, ok := s.known(i, w); ok {
		return h
	}
	return s.item(i, w).h
}

// item lays out item i at width w with its own height and records it.
func (s *Scroll) item(i, w int) *Box {
	el := s.items.Element(i)
	b := s.p.layout(el, w, -1)
	s.record(el.Key, el.Version, w, b.h)
	return b
}

// find returns the index of the anchor's item: near its last index first,
// then anywhere; -1 when it is gone.
func (s *Scroll) find() int {
	n := s.items.Len()
	if s.top.key == "" {
		if s.top.idx >= 0 && s.top.idx < n {
			return s.top.idx
		}
		return -1
	}
	for d := 0; d < 16; d++ {
		for _, i := range [2]int{s.top.idx - d, s.top.idx + d} {
			if i >= 0 && i < n && s.items.Key(i) == s.top.key {
				return i
			}
		}
	}
	for i := range n {
		if s.items.Key(i) == s.top.key {
			return i
		}
	}
	return -1
}

// layout lays out the items shown in a view w by h whose top left is ox,
// oy in its box, and moves the anchor by the lines scrolled since.
func (s *Scroll) layout(p *Painter, items Items, w, h, ox, oy int) []kid {
	s.p, s.items = p, items
	if s.items == nil {
		s.items = ItemList(nil)
	}
	n := s.items.Len()
	s.shown = s.shown[:0]
	if h <= 0 || w <= 0 {
		// no rows to show, for now: the reader's place is kept for when
		// the view has rows again, at the width it had
		return nil
	}
	if w != s.w {
		s.resize(w)
	}
	s.h = h
	if len(s.heights) > 2*n+256 {
		s.prune()
	}
	if n == 0 {
		s.top = anchor{}
		return nil
	}
	var kids []kid
	if !s.follow {
		kids = s.fromTop(w, h, ox, oy)
	}
	if s.follow {
		kids = s.fromBottom(w, h, ox, oy)
	}
	return kids
}

// resize moves to width w: the anchor's line is mapped from the width the
// reader chose it at to the new wrapping of its item (mapRow), and Measure
// starts over.
func (s *Scroll) resize(w int) {
	s.w, s.next, s.sum, s.n = w, 0, 0, 0
	if s.follow || s.top.ow == 0 || s.items.Len() == 0 {
		return
	}
	if s.top.ow == w || s.top.oline == 0 {
		s.top.line = s.top.oline
		return
	}
	i := s.find()
	if i < 0 {
		return
	}
	el := s.items.Element(i)
	ob := s.p.layout(el, s.top.ow, -1)
	nb := s.item(i, w)
	if ob.h > 0 && nb.h > 0 {
		s.top.line = min(mapRow(ob, nb, s.top.oline), nb.h-1)
	}
}

// mapRow returns the row of nb that shows what row y of ob showed, ob and
// nb being one element laid out at two widths. In text it is the line that
// holds the first character of ob's line y, so the reader sees the same
// words at the top; elsewhere it goes down to the innermost box at y that
// both have, and takes the same proportion of it.
func mapRow(ob, nb *Box, y int) int {
	if y <= 0 {
		return 0
	}
	if len(ob.lines) > 0 && len(nb.lines) > 0 {
		top := ob.el.insets().Top
		if li := y - top; li >= 0 && li < len(ob.lines) {
			at := ob.lines[li]
			k := 0
			for j, l := range nb.lines {
				if l.para > at.para || (l.para == at.para && l.start > at.start) {
					break
				}
				k = j
			}
			return top + k
		}
	}
	if len(ob.kids) == len(nb.kids) {
		// the first child at y, one with content of its own rather than a
		// spacer beside it when a row has both
		pick := -1
		for i, k := range ob.kids {
			if y < k.y || y >= k.y+k.b.h {
				continue
			}
			if pick < 0 {
				pick = i
			}
			if len(k.b.lines) > 0 || len(k.b.kids) > 0 {
				pick = i
				break
			}
		}
		if pick >= 0 {
			k, nk := ob.kids[pick], nb.kids[pick]
			return nk.y + min(mapRow(k.b, nk.b, y-k.y), max(nk.b.h-1, 0))
		}
	}
	if ob.h <= 0 {
		return 0
	}
	return y * nb.h / ob.h
}

// prune drops the heights of items that are gone.
func (s *Scroll) prune() {
	keep := make(map[string]*[heightWidths]itemHeight, s.items.Len())
	for i := range s.items.Len() {
		k := s.items.Key(i)
		if hs := s.heights[k]; hs != nil {
			keep[k] = hs
		}
	}
	s.heights = keep
}

// fromTop lays out from the anchor down. When the last item ends inside
// the view the reader has reached the bottom, and the view follows again.
func (s *Scroll) fromTop(w, h, ox, oy int) []kid {
	n := s.items.Len()
	i := s.find()
	if i < 0 {
		// the item is gone: the reader is at the item that took its
		// place, and the line chosen in the old one means nothing there
		i, s.top.line, s.top.ow = min(max(s.top.idx, 0), n-1), 0, 0
	}
	i0, line0 := i, s.top.line
	line := s.top.line + s.delta
	s.delta = 0
	// the items scrolled past are not shown: their known heights are
	// enough, and only those not known are laid out
	for line < 0 && i > 0 {
		i--
		line += s.height(i, w)
	}
	line = max(line, 0)
	for i < n {
		hh := s.height(i, w)
		if line < hh {
			break
		}
		line -= hh
		i++
	}
	if i >= n {
		s.follow = true
		return nil
	}
	var kids []kid
	y := -line
	j := i
	for ; j < n && y < h; j++ {
		b := s.item(j, w)
		kids = append(kids, kid{b: b, x: ox, y: oy + y})
		s.shown = append(s.shown, Visible{Index: j, Key: s.items.Key(j), Y: y, H: b.h})
		y += b.h
	}
	if j == n && y <= h {
		// the last line is in view: the reader is at the bottom and the
		// view follows it (laid out from the bottom, so no rows are left
		// empty below the last item while there is content above)
		s.follow = true
		s.shown = s.shown[:0]
		return nil
	}
	top := anchor{key: s.items.Key(i), idx: i, line: line, ow: s.top.ow, oline: s.top.oline}
	if top.ow == 0 || i != i0 || line != line0 {
		// the reader moved: this is the line they chose, at this width
		top.ow, top.oline = w, line
	}
	s.top = top
	return kids
}

// fromBottom lays out from the last item up, so the last line is in the
// last row. Content shorter than the view starts at its top.
func (s *Scroll) fromBottom(w, h, ox, oy int) []kid {
	s.delta = 0
	n := s.items.Len()
	y := h
	start := n
	var rev []kid
	for j := n - 1; j >= 0 && y > 0; j-- {
		b := s.item(j, w)
		y -= b.h
		start = j
		rev = append(rev, kid{b: b, x: ox, y: y})
	}
	shift := 0
	if y > 0 {
		shift = -y
	}
	kids := make([]kid, len(rev))
	for k := range rev {
		kd := rev[len(rev)-1-k]
		kd.y += shift
		s.shown = append(s.shown, Visible{Index: start + k, Key: s.items.Key(start + k), Y: kd.y, H: kd.b.h})
		kd.y += oy
		kids[k] = kd
	}
	line := max(-(y + shift), 0)
	s.top = anchor{key: s.items.Key(start), idx: start, line: line, ow: w, oline: line}
	return kids
}

// rect is the rectangle of a kid.
func (k kid) rect() screen.Rect { return screen.Rect{X: k.x, Y: k.y, W: k.b.w, H: k.b.h} }
