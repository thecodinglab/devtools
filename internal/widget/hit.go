package widget

import "devtools/internal/screen"

// The hit map: the rectangles of the last frame's elements with a Key, and
// of its scroll views and capped panels, in the order they were painted. A parent is painted
// before its children and the tree before the overlays, so the last entry
// that holds a cell is the innermost, topmost element there. Only the part
// of an element that was on screen holds cells: an item of a scroll view
// cut by the view's edge takes no clicks beyond it. An overlay hides what
// it covers, with a key or without: a cell of it goes to its own elements
// alone, and to none when it has no key there.

// hit is one element of the hit map.
type hit struct {
	key    string
	r      screen.Rect // the whole rectangle, on the screen
	vis    screen.Rect // the part of it that was shown
	layer  int
	scroll *Scroll
	panel  *Panel // a capped panel
}

// record adds e, painted at r and shown in vis, to the hit map and, when it
// is focusable, to the focus ring.
func (p *Painter) record(e *Element, r, vis screen.Rect, layer int) {
	var pn *Panel
	if e.capped() {
		pn = e.Panel
	}
	if e.Key == "" && e.Scroll == nil && pn == nil {
		return
	}
	p.hits = append(p.hits, hit{key: e.Key, r: r, vis: vis, layer: layer, scroll: e.Scroll, panel: pn})
	if e.Focusable && e.Key != "" {
		p.ring = append(p.ring, ringEntry{key: e.Key, layer: layer})
	}
}

// hitAt returns the innermost element with a key at x, y in layer lo or
// above, or with scroll true the innermost scroll view; nil when none.
func (p *Painter) hitAt(x, y, lo int, scroll bool) *hit {
	for i := len(p.hits) - 1; i >= 0; i-- {
		h := &p.hits[i]
		if h.layer < lo || !h.vis.Contains(x, y) {
			continue
		}
		if (scroll && h.scroll != nil) || (!scroll && h.key != "") {
			return h
		}
	}
	return nil
}

// layerAt is the layer the cell x, y shows: the last overlay of layer lo or
// above painted over it, or lo when none is. Elements of the layers below
// it are hidden there.
func (p *Painter) layerAt(x, y, lo int) int {
	top := lo
	for _, l := range p.layers {
		if l.n >= top && l.r.Contains(x, y) {
			top = l.n
		}
	}
	return top
}

// focusableAt returns the innermost focusable element at x, y in layer lo
// or above, or "".
func (p *Painter) focusableAt(x, y, lo int) string {
	for i := len(p.hits) - 1; i >= 0; i-- {
		h := &p.hits[i]
		if h.layer < lo || h.key == "" || !h.vis.Contains(x, y) {
			continue
		}
		for _, f := range p.ring {
			if f.key == h.key {
				return h.key
			}
		}
	}
	return ""
}

// Rect returns where the element key was painted in the last frame, on the
// screen and whole (an element cut by a scroll view's edge goes beyond
// it), and whether it was.
func (p *Painter) Rect(key string) (screen.Rect, bool) {
	for i := len(p.hits) - 1; i >= 0; i-- {
		if p.hits[i].key == key {
			return p.hits[i].r, true
		}
	}
	return screen.Rect{}, false
}

// Hovered is the key of the element under the mouse, from the last motion.
func (p *Painter) Hovered() string { return p.hover }
