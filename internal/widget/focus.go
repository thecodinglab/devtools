package widget

import "slices"

// The focus ring: the focusable elements with a key, in the order the last
// frame painted them (the tree, then each overlay). Tab moves forward,
// shift+tab back, both around the ring. While a modal overlay is open the
// ring is only its elements: on the frame it appears the focus moves to
// its first focusable element (or to the overlay itself when it has none),
// and on the frame it is gone the focus returns to what had it before, if
// that is still there. Modal overlays stack: one opened over another
// returns the focus to the one below.

// ringEntry is one focusable element and its layer.
type ringEntry struct {
	key   string
	layer int
}

// modalSave is an open modal overlay and the focus before it opened.
type modalSave struct {
	key   string
	saved string
}

// Focused is the key of the element with the focus, or "".
func (p *Painter) Focused() string { return p.focus }

// Focus gives the focus to key. Under a modal overlay a key outside it is
// refused, and Focus reports whether the focus moved.
func (p *Painter) Focus(key string) bool {
	if m := p.topModal(); m != nil && key != m.key && !slices.Contains(p.ringKeys(), key) {
		return false
	}
	p.focus = key
	return true
}

// FocusNext moves the focus to the next element of the ring.
func (p *Painter) FocusNext() { p.step(1) }

// FocusPrev moves the focus to the previous element of the ring.
func (p *Painter) FocusPrev() { p.step(-1) }

func (p *Painter) step(d int) {
	ring := p.ringKeys()
	if len(ring) == 0 {
		return
	}
	i := slices.Index(ring, p.focus)
	switch {
	case i < 0 && d > 0:
		i = 0
	case i < 0:
		i = len(ring) - 1
	default:
		i = (i + d + len(ring)) % len(ring)
	}
	p.focus = ring[i]
}

// ringKeys is the ring as it stands: the focusable elements of the topmost
// modal overlay when one is open, else all of them.
func (p *Painter) ringKeys() []string {
	lo := -1
	if m := p.topModal(); m != nil {
		lo = m.n
	}
	var out []string
	for _, f := range p.ring {
		if lo < 0 || f.layer == lo {
			out = append(out, f.key)
		}
	}
	return out
}

// settleFocus follows the modal overlays of the frame just painted: it
// restores the focus of those that closed and traps it in the one on top.
func (p *Painter) settleFocus() {
	open := func(key string) bool {
		for _, l := range p.layers {
			if l.modal && l.key == key {
				return true
			}
		}
		return false
	}
	for len(p.modals) > 0 && !open(p.modals[len(p.modals)-1].key) {
		p.focus = p.modals[len(p.modals)-1].saved
		p.modals = p.modals[:len(p.modals)-1]
	}
	for _, l := range p.layers {
		if !l.modal || slices.ContainsFunc(p.modals, func(m modalSave) bool { return m.key == l.key }) {
			continue
		}
		p.modals = append(p.modals, modalSave{key: l.key, saved: p.focus})
	}
	m := p.topModal()
	if m == nil {
		return
	}
	ring := p.ringKeys()
	if p.focus != m.key && !slices.Contains(ring, p.focus) {
		p.focus = m.key
		if len(ring) > 0 {
			p.focus = ring[0]
		}
	}
}
