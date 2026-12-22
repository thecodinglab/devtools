package widget

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Text selection. The alternate screen takes the terminal's own selection
// away, so the painter keeps one of its own: two ends, each anchored to an
// element by its key, and painted over the text it covers in the theme's
// selection face (the selection ground in the truecolor tier, reverse video
// in the palette tier).
//
// An end is given as a Point (the key of the innermost element with one,
// the line of that element's box and the cell column in it) and kept in a
// form no layout changes: the key, the path of boxes from that element down
// to the text at the point, and the cluster there (its paragraph and its
// index in it, as a line's para and start are kept for a scroll anchor). So
// a selection survives scrolling, a re-layout and a resize, and an end in
// an item scrolled off the screen is found again through the scroll view's
// Items. An end that lies beside text rather than on it (in a padding, a
// border, between two children) is the boundary before the next child; one
// on a child of a row that holds no text (a mark a Draw function paints)
// is the start of the line of the next child in those rows.
//
// The order of two places is the order of their paths, a path being the
// layer, then the index of every box on the way down (the item index in a
// scroll view), then the paragraph and the cluster. A selection covers the
// clusters between its two ends, both included, and a boundary inside a
// wide cluster takes the whole cluster. Only text is selected: what a Draw
// function paints is not.
//
// SelectedText copies what the selection covers from the source of the
// text, never from the cells: a cluster drawn as U+FFFD (its widths
// disagree and mode 2027 is not on) is copied as itself, the lines a
// paragraph wraps to are joined without a newline (with the spaces the wrap
// dropped), each line loses its trailing blanks, and paragraphs and
// elements are separated by newlines (children of a row by a space).

// SelectMode is how far a selection reaches beyond the clusters at its
// ends: a double click selects words, a triple click lines.
type SelectMode uint8

const (
	ByCell SelectMode = iota // the clusters between the ends
	ByWord                   // out to the words at the ends
	ByLine                   // out to the paragraphs at the ends
)

// DoubleClick is the longest time between two presses on one cell that
// count as a double (or triple) click.
const DoubleClick = 400 * time.Millisecond

// Point is a place in the last frame: the element Key (the innermost one
// with a key there; "" is the tree's root), the Line of its box and the
// cell column Col in it, both from the box's top left as it was painted.
type Point struct {
	Key       string
	Line, Col int
}

// Selection is a selection as points of the last frame: Start where it
// began (the press), End where it was extended to; End may come before
// Start.
type Selection struct {
	Start, End Point
	Mode       SelectMode
}

// selEnd is one end of a selection in a form that outlasts layouts.
type selEnd struct {
	layer int
	key   string // the innermost element with a key; "" the layer's root
	item  string // the scroll view item the element lies in, or ""
	// sub are the indices of the boxes from the keyed element's down to
	// the one at the point (item indices in a scroll view). For a
	// boundary (para -1) the last index is the child the point is before.
	sub  []int
	para int32
	rank int32 // 2*cluster, or 2*cluster-1 for the caret before it
}

// place is a position in a frame: a path of boxes, then a paragraph and a
// rank in the text box the path ends at (box). para -1 is a boundary: the
// place before the subtree named by the path.
type place struct {
	path []int
	para int32
	rank int32
	box  *Box
}

// selection is the painter's selection: its ends as given and, found in
// the last frame, in order and widened by the mode.
type selection struct {
	on     bool
	a, b   selEnd
	mode   SelectMode
	ok     bool // both ends were found in the last frame
	lo, hi place
}

// cmpPlace orders two places in a frame.
func cmpPlace(a, b place) int {
	for i := range min(len(a.path), len(b.path)) {
		if a.path[i] != b.path[i] {
			return cmp.Compare(a.path[i], b.path[i])
		}
	}
	// a shorter path is a boundary before the longer one's subtree
	if len(a.path) != len(b.path) {
		return cmp.Compare(len(a.path), len(b.path))
	}
	if a.para != b.para {
		return cmp.Compare(a.para, b.para)
	}
	return cmp.Compare(a.rank, b.rank)
}

// cmpSub places the subtree at path against x: -1 when all of it comes
// before x, 1 when all of it comes after, 0 when x lies inside it.
func cmpSub(path []int, x place) int {
	for i := range min(len(path), len(x.path)) {
		if path[i] != x.path[i] {
			return cmp.Compare(path[i], x.path[i])
		}
	}
	switch {
	case len(path) < len(x.path):
		return 0
	case len(path) > len(x.path):
		// x is a boundary before a child of an ancestor that holds path
		return 1
	case x.para < 0:
		return 1
	}
	return 0
}

// Select selects the clusters from start to end, points of the last frame;
// a point the frame does not show clears the selection.
func (p *Painter) Select(start, end Point) { p.SelectBy(ByCell, start, end) }

// SelectBy selects from start to end, widened to words or lines by m.
func (p *Painter) SelectBy(m SelectMode, start, end Point) {
	a, okA := p.endAt(start)
	b, okB := p.endAt(end)
	if !okA || !okB {
		p.ClearSelection()
		return
	}
	p.sel = selection{on: true, a: a, b: b, mode: m}
	p.resolveSelection()
}

// ClearSelection drops the selection.
func (p *Painter) ClearSelection() { p.sel = selection{} }

// RekeySelection keeps the ends of the selection, and of a drag held, that lie in the item or
// element was, whose key is now from the next frame on.
func (p *Painter) RekeySelection(was, now string) {
	for _, e := range []*selEnd{&p.sel.a, &p.sel.b, &p.drag.anchor} {
		if e.key == was {
			e.key = now
		}
		if e.item == was {
			e.item = now
		}
	}
}

// Selection returns the selection as points of the last frame, and whether
// there is one whose ends the frame holds. An end in an item scrolled off
// the screen has the line it would be at.
func (p *Painter) Selection() (Selection, bool) {
	if !p.sel.on || !p.sel.ok {
		return Selection{}, false
	}
	return Selection{Start: p.pointOf(p.sel.a), End: p.pointOf(p.sel.b), Mode: p.sel.mode}, true
}

// SelectedText returns the source text the selection covers, as described
// at the top of this file; "" without a selection.
func (p *Painter) SelectedText() string { return p.SelectedTextUpTo(0) }

// SelectedTextUpTo is SelectedText when that is at most limit bytes long,
// and else a prefix of it longer than limit bytes (and at most a line of
// text longer): the collection stops once the text holds more than limit
// bytes, so the items of a scroll view past that point are not laid out
// for it. A limit of 0 is none.
func (p *Painter) SelectedTextUpTo(limit int) string {
	if !p.sel.on || !p.sel.ok {
		return ""
	}
	t := &textOut{limit: limit}
	for _, fr := range p.roots {
		if t.full {
			break
		}
		p.collect(fr.b, []int{fr.layer}, t)
	}
	for i, l := range t.lines {
		t.lines[i] = strings.TrimRight(l, " ")
	}
	return strings.Join(t.lines, "\n")
}

// resolveSelection finds the ends of the selection in the boxes of the
// last frame, puts them in order and widens them by the mode.
func (p *Painter) resolveSelection() {
	s := &p.sel
	s.ok = false
	if !s.on {
		return
	}
	a, ok := p.resolve(s.a)
	if !ok {
		return
	}
	b, ok := p.resolve(s.b)
	if !ok {
		return
	}
	if cmpPlace(a, b) > 0 {
		a, b = b, a
	}
	s.lo, s.hi, s.ok = widen(a, s.mode, false), widen(b, s.mode, true), true
}

// keyed is an element with a key found in the last frame: its box, its
// path, its top left on the screen (when shown: an item found through
// Items is not) and the scroll view item it lies in.
type keyed struct {
	b     *Box
	path  []int
	x, y  int
	shown bool
	item  string
}

// scrollAt is a scroll view of the last frame and its path.
type scrollAt struct {
	b    *Box
	path []int
}

// findKey finds the element key in layer (-1: any) of the last frame: among
// the boxes painted, else as or inside the item of a scroll view whose key
// is item, laid out at the view's width. key "" is the layer's root.
func (p *Painter) findKey(layer int, key, item string) (keyed, bool) {
	if key == "" && layer < 0 {
		layer = 0
	}
	for i := len(p.roots) - 1; i >= 0; i-- {
		fr := p.roots[i]
		if layer >= 0 && fr.layer != layer {
			continue
		}
		path := []int{fr.layer}
		if key == "" {
			return keyed{b: fr.b, path: path, x: fr.r.X, y: fr.r.Y, shown: true}, true
		}
		var scrolls []scrollAt
		if k, ok := p.findIn(fr.b, path, fr.r.X, fr.r.Y, key, "", &scrolls); ok {
			return k, true
		}
		if item == "" {
			continue
		}
		for _, sa := range scrolls {
			s := sa.b.el.Scroll
			idx := indexOf(s.items, item)
			if idx < 0 || s.w <= 0 {
				continue
			}
			ib := s.item(idx, s.w)
			if k, ok := p.findIn(ib, append(sa.path, idx), 0, 0, key, item, nil); ok {
				k.shown = false
				return k, true
			}
		}
	}
	return keyed{}, false
}

// findIn looks for key in the box b at path, whose top left is x, y, and
// below it, collecting the scroll views it passes in scrolls (when not
// nil). item is the scroll view item b lies in.
func (p *Painter) findIn(b *Box, path []int, x, y int, key, item string, scrolls *[]scrollAt) (keyed, bool) {
	e := b.el
	if e.Key == key {
		return keyed{b: b, path: slices.Clone(path), x: x, y: y, shown: true, item: item}, true
	}
	if e.Scroll != nil && scrolls != nil {
		*scrolls = append(*scrolls, scrollAt{b: b, path: slices.Clone(path)})
	}
	off := panelOff(b)
	for i, k := range b.kids {
		idx, it := i, item
		if b.items != nil {
			idx, it = b.items[i], k.b.el.Key
		}
		if r, ok := p.findIn(k.b, append(path, idx), x+k.x, y+k.y-off, key, it, scrolls); ok {
			return r, true
		}
	}
	return keyed{}, false
}

// indexOf is the index of the item key in items, or -1.
func indexOf(items Items, key string) int {
	if items == nil {
		return -1
	}
	for i := range items.Len() {
		if items.Key(i) == key {
			return i
		}
	}
	return -1
}

// panelOff is the first content row a capped panel box showed at its last
// paint, not where a scroll since then moved it: points and marks are of
// the frame on the screen. 0 for any other box.
func panelOff(b *Box) int {
	if b.el.capped() {
		return b.el.Panel.shown
	}
	return 0
}

// childAt is the box of child i of b: kid i, or for a scroll view item i,
// shown or laid out at the view's width; nil when there is none.
func (p *Painter) childAt(b *Box, i int) *Box {
	if s := b.el.Scroll; s != nil {
		for k, it := range b.items {
			if it == i {
				return b.kids[k].b
			}
		}
		if s.items == nil || i < 0 || i >= s.items.Len() || s.w <= 0 {
			return nil
		}
		return s.item(i, s.w)
	}
	if i < 0 || i >= len(b.kids) {
		return nil
	}
	return b.kids[i].b
}

// resolve finds end in the last frame. When the boxes under its element
// changed shape, it is the boundary where the path stops matching.
func (p *Painter) resolve(end selEnd) (place, bool) {
	k, ok := p.findKey(end.layer, end.key, end.item)
	if !ok {
		return place{}, false
	}
	b, path := k.b, k.path
	n := len(end.sub)
	if end.para < 0 {
		n--
	}
	for _, i := range end.sub[:max(n, 0)] {
		c := p.childAt(b, i)
		if c == nil {
			return place{path: append(path, i), para: -1}, true
		}
		b, path = c, append(path, i)
	}
	switch {
	case end.para < 0 && len(end.sub) > 0:
		return place{path: append(path, end.sub[len(end.sub)-1]), para: -1}, true
	case end.para < 0 || !b.el.isText():
		return place{path: append(path, 0), para: -1}, true
	}
	para, rank := clampEnd(b, end.para, end.rank)
	return place{path: path, para: para, rank: rank, box: b}, true
}

// clampEnd keeps a cluster end (para, rank) inside the text of box b as
// laid out now: a new version can have shortened the text the end was
// taken in (a live step's label replaced by its shorter completed one).
// An end past the last cluster of its paragraph is the caret after it, one
// in a paragraph that went away the caret after the last one. b without
// lines (laid out narrower than a cell) keeps every end.
func clampEnd(b *Box, para, rank int32) (int32, int32) {
	if len(b.lines) == 0 {
		return para, rank
	}
	if last := b.lines[len(b.lines)-1]; para > last.para {
		return last.para, 2*last.end() - 1
	}
	for i := len(b.lines) - 1; i >= 0; i-- {
		if l := b.lines[i]; l.para == para {
			return para, min(rank, 2*l.end()-1)
		}
	}
	return para, rank
}

// descent is what descend records on its way down: the innermost element
// with a key (its path length and its top left in the coordinates the
// descent started in) and the scroll view item it lies in.
type descent struct {
	keyAt  int
	key    string
	kx, ky int
	item   string // the item of the keyed element
	cur    string // the item the descent is in
}

// descend finds the place at x, y of box b (relative to it), whose path is
// path and whose top left is ox, oy. A point beside a child, in the rows
// it takes, goes into that child; a point between children is the
// boundary before the next one.
func (p *Painter) descend(b *Box, path []int, x, y, ox, oy int, d *descent) place {
	e := b.el
	if e.Key != "" {
		d.key, d.keyAt, d.kx, d.ky, d.item = e.Key, len(path), ox, oy, d.cur
	}
	in := e.insets()
	off := panelOff(b)
	if e.capped() {
		// a point above the window's rows (a border, a padding) is the
		// start of its first row, one below them the end of its last: never
		// a row the window hides, which the offset would map it to
		top, h := in.Top, b.h-in.Top-in.Bottom
		switch {
		case h <= 0:
			return place{path: append(path, 0), para: -1}
		case y < top:
			x, y = -1, top
		case y >= top+h:
			x, y = b.w, top+h-1
		}
	}
	if e.isText() {
		if len(b.lines) == 0 {
			return place{path: append(path, 0), para: -1}
		}
		return textPlace(b, path, x-in.Left, y-in.Top+off)
	}
	pick := -1
	for i, k := range b.kids {
		ky := k.y - off
		if y < ky || y >= ky+k.b.h {
			continue
		}
		if x >= k.x || pick < 0 {
			pick = i
		}
		if x < k.x+k.b.w {
			break
		}
	}
	if pick >= 0 && e.Dir == Row && b.items == nil {
		// a point on a child of a row that holds no text (a mark a Draw
		// function paints, a spacer) goes to the next child of those rows,
		// before its first cluster there: a press on the mark before a
		// message lands at the start of the message's line, not on a
		// boundary before all of its text
		for pick+1 < len(b.kids) && textless(b.kids[pick].b) {
			n := b.kids[pick+1]
			if ny := n.y - off; y < ny || y >= ny+n.b.h {
				break
			}
			pick++
			x = min(x, n.x-1)
		}
	}
	if pick >= 0 {
		k := b.kids[pick]
		idx := pick
		if b.items != nil {
			idx, d.cur = b.items[pick], k.b.el.Key
		}
		return p.descend(k.b, append(path, idx), x-k.x, y-(k.y-off), ox+k.x, oy+k.y-off, d)
	}
	// no child in these rows: the boundary before the first one below
	n := 0
	for _, k := range b.kids {
		if k.y-off+k.b.h <= y {
			n++
		}
	}
	idx := n
	if b.items != nil {
		switch {
		case n < len(b.items):
			idx = b.items[n]
		case n > 0:
			idx = b.items[n-1] + 1
		}
	}
	return place{path: append(path, idx), para: -1}
}

// textless reports whether box b is a leaf without text: a Draw element or
// an empty box, whose cells no selection takes.
func textless(b *Box) bool { return !b.el.isText() && b.el.Scroll == nil && len(b.kids) == 0 }

// textPlace is the place at column col of line li of text box b: the
// cluster there, a wide one whole; the caret before the line's first
// cluster left of it, after its last one right of it (before the next
// line's first, so the spaces a wrap dropped go with the line before);
// above the text its start, below it its end.
func textPlace(b *Box, path []int, col, li int) place {
	at := func(para, rank int32) place { return place{path: path, para: para, rank: rank, box: b} }
	switch {
	case li < 0:
		l := b.lines[0]
		return at(l.para, 2*l.start-1)
	case li >= len(b.lines):
		l := b.lines[len(b.lines)-1]
		return at(l.para, 2*l.end()-1)
	}
	l := b.lines[li]
	if col < 0 {
		return at(l.para, 2*l.start-1)
	}
	x, g := 0, l.start
	for _, r := range l.runs {
		if r.mark {
			break
		}
		for s := r.text; len(s) > 0; {
			cl, w := screen.FirstCluster(s)
			s = s[len(cl):]
			if w > 0 && col < x+w {
				return at(l.para, 2*g)
			}
			x += w
			g++
		}
	}
	end := g // past the last cluster shown
	if li+1 < len(b.lines) && b.lines[li+1].para == l.para {
		end = b.lines[li+1].start
	}
	return at(l.para, 2*end-1)
}

// endAt is the end at Point pt of the last frame.
func (p *Painter) endAt(pt Point) (selEnd, bool) {
	k, ok := p.findKey(-1, pt.Key, pt.Key)
	if !ok {
		return selEnd{}, false
	}
	d := descent{keyAt: len(k.path), key: pt.Key, item: k.item, cur: k.item}
	pl := p.descend(k.b, k.path, pt.Col, pt.Line, 0, 0, &d)
	return endOf(pl, &d), true
}

// endAtCell is the end at cell x, y of the screen, in layer (-1: the
// topmost there).
func (p *Painter) endAtCell(x, y, layer int) (selEnd, bool) {
	for i := len(p.roots) - 1; i >= 0; i-- {
		fr := p.roots[i]
		if (layer >= 0 && fr.layer != layer) || (layer < 0 && fr.layer > 0 && !fr.r.Contains(x, y)) {
			continue
		}
		d := descent{keyAt: 1}
		pl := p.descend(fr.b, []int{fr.layer}, x-fr.r.X, y-fr.r.Y, fr.r.X, fr.r.Y, &d)
		return endOf(pl, &d), true
	}
	return selEnd{}, false
}

// endOf is the end at place pl found by descent d.
func endOf(pl place, d *descent) selEnd {
	return selEnd{
		layer: pl.path[0], key: d.key, item: d.item,
		sub: slices.Clone(pl.path[d.keyAt:]), para: pl.para, rank: pl.rank,
	}
}

// pointOf is end as a point of the last frame: the line and column of its
// cluster (or of the child it is before) in its element's box as painted.
func (p *Painter) pointOf(end selEnd) Point {
	pt := Point{Key: end.key}
	k, ok := p.findKey(end.layer, end.key, end.item)
	if !ok {
		return pt
	}
	b := k.b
	n := len(end.sub)
	if end.para < 0 {
		n--
	}
	for j, i := range end.sub {
		off := panelOff(b)
		kid := -1
		for ki := range b.kids {
			if (b.items == nil && ki == i) || (b.items != nil && b.items[ki] == i) {
				kid = ki
				break
			}
		}
		if kid < 0 {
			// past the last child, or an item not shown: its top
			return pt
		}
		pt.Col += b.kids[kid].x
		pt.Line += b.kids[kid].y - off
		if j >= n {
			return pt // the boundary before this child
		}
		b = b.kids[kid].b
	}
	if end.para < 0 || !b.el.isText() || len(b.lines) == 0 {
		return pt
	}
	para, rank := clampEnd(b, end.para, end.rank)
	li := endLine(b.lines, para, rank)
	if li < 0 {
		return pt
	}
	in := b.el.insets()
	pt.Line += in.Top + li - panelOff(b)
	pt.Col += in.Left + lineCols(b.lines[li], (rank+1)/2)
	return pt
}

// endLine is the index of the line of lines the end (para, rank) is on, or
// -1: for a cluster the line that shows it, the first one of a wrapped
// paragraph's lines that starts at it or before; for a caret before
// cluster g the line it closes, so a caret at the end of a line (where
// textPlace puts a point right of it) stays on that line rather than going
// to the start of the next. A cluster a wrap dropped (a space at the
// break) is on the line before the break, at its end.
func endLine(lines []line, para, rank int32) int {
	caret := rank%2 != 0
	g := (rank + 1) / 2
	at := -1
	for li, l := range lines {
		if l.para != para {
			if at >= 0 {
				break
			}
			continue
		}
		if l.start > g || (l.start == g && caret && at >= 0) {
			break
		}
		at = li
	}
	return at
}

// lineCols is the columns of line l before its cluster g.
func lineCols(l line, g int32) int {
	x, at := 0, l.start
	for _, r := range l.runs {
		if r.mark {
			break
		}
		for s := r.text; len(s) > 0 && at < g; {
			cl, w := screen.FirstCluster(s)
			s = s[len(cl):]
			x += w
			at++
		}
	}
	return x
}

// widen moves a selection's end out to the word or the paragraph it is in:
// the low end (hi false) back to its start, the high end on to its end.
// An end that is a caret between clusters, or no text, stays.
func widen(pl place, m SelectMode, hi bool) place {
	if m == ByCell || pl.para < 0 || pl.box == nil {
		return pl
	}
	paras := textParas(pl.box.el)
	if int(pl.para) >= len(paras) {
		return pl
	}
	para := paras[pl.para]
	gs := appendGlyphs(nil, para)
	if m == ByLine {
		if hi {
			pl.rank = 2*int32(len(gs)) - 1
		} else {
			pl.rank = -1
		}
		return pl
	}
	g := int(pl.rank / 2)
	if pl.rank%2 != 0 || g >= len(gs) {
		return pl
	}
	class := func(i int) int { return glyphClass(glyphText(para, gs[i])) }
	c := class(g)
	if hi {
		for g+1 < len(gs) && class(g+1) == c {
			g++
		}
	} else {
		for g > 0 && class(g-1) == c {
			g--
		}
	}
	pl.rank = 2 * int32(g)
	return pl
}

// glyphText is the text of cluster g of para.
func glyphText(para []Span, g glyph) string { return para[g.span].Text[g.off : g.off+g.n] }

// glyphClass is the kind of cluster a word is a run of: 0 blanks, 1 letters,
// digits, marks and underscores (and every other cluster that is no
// punctuation), 2 punctuation, so a double click on a.b takes a alone.
func glyphClass(s string) int {
	r, _ := utf8.DecodeRuneInString(s)
	switch {
	case unicode.IsSpace(r):
		return 0
	case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
		return 1
	case unicode.IsPunct(r) || unicode.IsSymbol(r) && r < utf8.RuneSelf:
		return 2
	}
	return 1
}

// textOut collects the lines of SelectedText. glue joins the next line to
// the last one with a space (children of a row): it holds until a line is
// added, through the containers on the way down to the first text of the
// next child; n counts the lines added. With a limit other than 0, size
// is a lower bound of the bytes of the text so far, as SelectedText
// trims each line's trailing spaces at the end: the lines added without
// theirs, and the newlines between them. full is set once it is past
// limit, and nothing is collected after that.
type textOut struct {
	lines []string
	glue  bool
	n     int
	limit int
	size  int
	full  bool
}

func (t *textOut) add(s string) {
	t.n++
	if t.limit > 0 {
		t.size += len(strings.TrimRight(s, " "))
		if len(t.lines) > 0 && !t.glue {
			t.size++
		}
		t.full = t.size > t.limit
	}
	if t.glue && len(t.lines) > 0 {
		t.lines[len(t.lines)-1] += " " + s
		t.glue = false
		return
	}
	t.lines = append(t.lines, s)
}

// collect adds the selected text of box b at path, and below it, to t.
// Items of a scroll view between the ends are laid out when not shown.
func (p *Painter) collect(b *Box, path []int, t *textOut) {
	if t.full {
		return
	}
	lo, hi := p.sel.lo, p.sel.hi
	a, z := cmpSub(path, lo), cmpSub(path, hi)
	if a < 0 || z > 0 {
		return
	}
	e := b.el
	switch {
	case e.isText():
		p.collectText(b, a == 0, z == 0, t)
	case e.Scroll != nil:
		s := e.Scroll
		if s.items == nil {
			return
		}
		i0, i1 := 0, s.items.Len()-1
		if a == 0 && len(lo.path) > len(path) {
			i0 = max(lo.path[len(path)], 0)
		}
		if z == 0 && len(hi.path) > len(path) {
			i1 = min(i1, hi.path[len(path)])
		}
		depth := len(path)
		for i := i0; i <= i1 && !t.full; i++ {
			if c := p.childAt(b, i); c != nil {
				p.collect(c, append(path[:depth], i), t)
			}
		}
	default:
		// a child after one that added lines is glued in a row and not in
		// a column; until one has, the glue this box was given waits for
		// the first line of its children (a column of a message's
		// paragraphs beside its glyph's label starts on the label's line)
		depth := len(path)
		before, pending := t.n, t.glue
		for i, k := range b.kids {
			t.glue = pending
			if t.n > before {
				t.glue = e.Dir == Row
			}
			p.collect(k.b, append(path[:depth], i), t)
		}
		t.glue = false
	}
}

// collectText adds the selected clusters of text box b to t, a line per
// paragraph; loIn and hiIn tell whether the ends lie in it.
func (p *Painter) collectText(b *Box, loIn, hiIn bool, t *textOut) {
	lo, hi := p.sel.lo, p.sel.hi
	paras := textParas(b.el)
	last := int32(-1)
	var gs []glyph
	var sb strings.Builder
	for _, ln := range b.lines {
		pi := ln.para
		if t.full {
			return
		}
		if pi == last || int(pi) >= len(paras) {
			continue
		}
		last = pi
		if (loIn && pi < lo.para) || (hiIn && pi > hi.para) {
			continue
		}
		para := paras[pi]
		gs = appendGlyphs(gs[:0], para)
		// the ends are kept inside the text by clampEnd; an item laid
		// out again for the copy can still be newer than the frame they
		// were found in, so the range is bounded by this paragraph too
		from, to := 0, len(gs)-1
		if loIn && pi == lo.para {
			from = min(int((lo.rank+1)/2), len(gs))
		}
		if hiIn && pi == hi.para {
			to = min(int((hi.rank+2)/2)-1, len(gs)-1)
		}
		if len(gs) == 0 {
			// an empty line is in when its caret is
			if !(loIn && pi == lo.para && lo.rank > -1) {
				t.add("")
			}
			continue
		}
		if from > to {
			continue
		}
		sb.Reset()
		// past the limit the line is cut: its bytes up to its last
		// cluster other than a space already make the text full
		room, kept := t.limit-t.size, 0
		if len(t.lines) > 0 && !t.glue {
			room--
		}
		for _, g := range gs[from : to+1] {
			gt := glyphText(para, g)
			sb.WriteString(gt)
			if gt != " " {
				kept = sb.Len()
			}
			if t.limit > 0 && kept > room {
				break
			}
		}
		t.add(sb.String())
	}
}

// textStyle is what paints clusters of a text box in another style than
// their span's: the part of the selection in it and its marks.
type textStyle struct {
	sel, all   bool // some of the box is selected; all of it
	loIn, hiIn bool // the low (high) end lies in the box
	lo, hi     place
	marks      []glyphMark
	selSt      screen.Style
	matchSt    screen.Style
	currentSt  screen.Style
}

// textStyles fills ts for text box b, painted at p.path, and reports
// whether it is needed: false when no selection touches the box and it has
// no marks, so it is drawn as it is. ts is the caller's, so the common
// case allocates nothing.
func (p *Painter) textStyles(b *Box, ts *textStyle) bool {
	*ts = textStyle{}
	if p.sel.ok {
		a, z := cmpSub(p.path, p.sel.lo), cmpSub(p.path, p.sel.hi)
		if a >= 0 && z <= 0 {
			ts.sel, ts.loIn, ts.hiIn = true, a == 0, z == 0
			ts.all = !ts.loIn && !ts.hiIn
			ts.lo, ts.hi = p.sel.lo, p.sel.hi
			ts.selSt = RoleStyle(p.Theme, ui.RoleInk, ui.GroundSelection)
		}
	}
	if !ts.sel && len(b.marks) == 0 {
		return false
	}
	if len(b.marks) > 0 {
		ts.marks = b.marks
		ts.matchSt, ts.currentSt = MatchStyles(p.Theme)
	}
	return true
}

// MatchStyles are the styles marks are painted in, in theme t: a match in
// reverse video of the warning colour, the current one in reverse video of
// the accent colour and bold. Reverse video draws in both tiers without a
// background colour of its own, on every ground.
func MatchStyles(t ui.Theme) (match, current screen.Style) {
	match = RoleStyle(t, ui.RoleWarning, ui.GroundNone)
	match.Attrs = screen.Reverse
	current = RoleStyle(t, ui.RoleAccent, ui.GroundNone)
	current.Attrs = screen.Reverse | screen.Bold
	return match, current
}

// over is cell style st under the colours and attributes of o (a
// selection or a mark): the cell keeps its bold, its underline and its
// link.
func over(st, o screen.Style) screen.Style {
	return screen.Style{
		Fg: o.Fg, Bg: o.Bg, Ul: st.Ul,
		Attrs:     o.Attrs | st.Attrs&screen.Bold,
		Underline: st.Underline, Link: st.Link,
	}
}

// selected reports whether cluster g of paragraph para is selected.
func (ts *textStyle) selected(para, g int32) bool {
	if !ts.sel {
		return false
	}
	if ts.all {
		return true
	}
	r := 2 * g
	if ts.loIn && (para < ts.lo.para || (para == ts.lo.para && r < ts.lo.rank)) {
		return false
	}
	if ts.hiIn && (para > ts.hi.para || (para == ts.hi.para && r > ts.hi.rank)) {
		return false
	}
	return true
}

// markAt reports whether cluster g of paragraph para is marked (1) or in
// the current mark (2); 0 none. *from is where the search starts and moves
// on past marks that ended, the clusters being asked in order.
func (ts *textStyle) markAt(para, g int32, from *int) int {
	ms := ts.marks
	for *from < len(ms) && (ms[*from].para < para || (ms[*from].para == para && ms[*from].g1 <= g)) {
		*from++
	}
	got := 0
	for i := *from; i < len(ms) && ms[i].para == para && ms[i].g0 <= g; i++ {
		if g < ms[i].g1 {
			if ms[i].current {
				return 2
			}
			got = 1
		}
	}
	return got
}

// drawStyledLine draws line ln as drawLine does, each cluster in the style
// of the selection or a mark where it is in one.
func (p *Painter) drawStyledLine(c *screen.Canvas, x, y, maxX int, ln line, g screen.Style, ts *textStyle) int {
	if cw, _ := c.Size(); maxX > cw {
		maxX = cw
	}
	gi := ln.start
	from := 0
	if len(ts.marks) > 0 {
		from, _ = slices.BinarySearchFunc(ts.marks, ln.para, func(m glyphMark, para int32) int { return cmp.Compare(m.para, para) })
	}
	for _, r := range ln.runs {
		st := inherit(g, r.st)
		if r.mark {
			x = DrawText(c, x, y, maxX, r.text, st, p.Mode2027)
			continue
		}
		for s := r.text; len(s) > 0; {
			cl, w := screen.FirstCluster(s)
			s = s[len(cl):]
			if w == 0 {
				gi++
				continue
			}
			if x+w > maxX {
				return x
			}
			cs := st
			if len(ts.marks) > 0 {
				switch ts.markAt(ln.para, gi, &from) {
				case 1:
					cs = over(cs, ts.matchSt)
				case 2:
					cs = over(cs, ts.currentSt)
				}
			}
			if ts.selected(ln.para, gi) {
				cs = over(cs, ts.selSt)
			}
			drawCluster(c, x, y, cl, w, cs, p.Mode2027)
			x += w
			gi++
		}
	}
	return x
}

// SelectResult is what a mouse event did to the selection.
type SelectResult struct {
	// Changed is set when the selection changed: the caller draws.
	Changed bool
	// Scroll asks to scroll View by that many lines (up when negative): a
	// drag went past its top or bottom edge, by as many rows. The caller
	// scrolls, draws, and sends the motion again while the button is held,
	// so the selection follows the text that comes into view.
	Scroll int
	// View is the scroll view the drag started in; nil when none.
	View *Scroll
	// Done is set when the button was let go over a selection: the
	// caller copies SelectedText.
	Done bool
}

// drag is the state of a press that selects.
type drag struct {
	held, moved bool
	anchor      selEnd
	region      screen.Rect // the view the drag started in, on the screen
	view        *Scroll
	x, y        int // the cell of the last press
	at          time.Time
	clicks      int // 1, 2 or 3: the mode of the press
}

// SelectMouse selects with the left button: a press starts a selection
// (a double click selects the word there and a triple click the
// paragraph, and dragging then extends by words or paragraphs), motion
// while it is held extends it, and the release ends it. A single click
// without motion selects nothing and clears what was selected. A drag past
// the edge of the scroll view it started in (or of its layer) extends the
// selection to the edge and asks to scroll. now is the time of the event,
// for the double click. The caller sends here the presses it does not take
// as clicks on a control, and every motion and release while one is held.
func (p *Painter) SelectMouse(ev Mouse, now time.Time) SelectResult {
	d := &p.drag
	switch {
	case ev.Action == Press && ev.Button == ButtonLeft:
		if d.clicks > 0 && ev.X == d.x && ev.Y == d.y && !now.Before(d.at) && now.Sub(d.at) <= DoubleClick {
			d.clicks = d.clicks%3 + 1
		} else {
			d.clicks = 1
		}
		d.x, d.y, d.at = ev.X, ev.Y, now
		end, ok := p.endAtCell(ev.X, ev.Y, -1)
		if !ok {
			d.held = false
			return SelectResult{}
		}
		d.held, d.moved, d.anchor = true, false, end
		d.region, d.view = p.dragRegion(ev.X, ev.Y, end.layer)
		had := p.sel.on
		if d.clicks == 1 {
			p.ClearSelection()
			return SelectResult{Changed: had}
		}
		p.sel = selection{on: true, a: end, b: end, mode: SelectMode(d.clicks - 1)}
		p.resolveSelection()
		return SelectResult{Changed: true}
	case ev.Action == Motion && d.held:
		rg := d.region
		x := min(max(ev.X, rg.X), rg.X+rg.W-1)
		y := min(max(ev.Y, rg.Y), rg.Y+rg.H-1)
		n := 0
		switch {
		case ev.Y < rg.Y:
			n = ev.Y - rg.Y
		case ev.Y >= rg.Y+rg.H:
			n = ev.Y - (rg.Y + rg.H - 1)
		}
		if !d.moved && x == d.x && y == d.y && n == 0 {
			return SelectResult{}
		}
		d.moved = true
		end, ok := p.endAtCell(x, y, d.anchor.layer)
		if !ok {
			return SelectResult{Scroll: n, View: d.view}
		}
		p.sel = selection{on: true, a: d.anchor, b: end, mode: SelectMode(d.clicks - 1)}
		p.resolveSelection()
		return SelectResult{Changed: true, Scroll: n, View: d.view}
	case ev.Action == Release && d.held:
		d.held = false
		return SelectResult{Done: p.sel.on && p.sel.ok}
	}
	return SelectResult{}
}

// ForgetClicks ends the run of clicks a double or a triple click counts:
// the next press is a first click wherever and whenever it comes. A
// caller that took a click as one on a control of its own (a card's
// disclosure) calls it, so that clicking the control again soon after
// is not a double click on text.
func (p *Painter) ForgetClicks() { p.drag.clicks = 0 }

// dragRegion is the rectangle a drag from x, y in layer stays in, and its
// scroll view: the innermost scroll view there as shown, else the layer.
func (p *Painter) dragRegion(x, y, layer int) (screen.Rect, *Scroll) {
	for i := len(p.hits) - 1; i >= 0; i-- {
		h := &p.hits[i]
		if h.layer == layer && h.scroll != nil && h.vis.Contains(x, y) {
			return h.vis, h.scroll
		}
	}
	for _, fr := range p.roots {
		if fr.layer == layer {
			return fr.r, nil
		}
	}
	return screen.Rect{X: x, Y: y, W: 1, H: 1}, nil
}
