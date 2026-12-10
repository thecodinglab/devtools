package widget

import "devtools/internal/screen"

// Overlays: dialogs, menus, toasts and tooltips. They are painted after the
// tree, in the order given, each over what is under it, and they come first
// in the hit map. A modal overlay (a dialog, a menu) traps focus and
// clicks: the focus ring holds only its elements, a click outside it goes
// to it as Outside (to close it, say), and when it goes away the focus
// returns to where it was. A toast or a tooltip is not modal.

// Place is where an overlay goes on the canvas.
type Place uint8

const (
	PlaceCenter      Place = iota
	PlaceAt                // hanging below the cell X, Y; above it when there is no room below
	PlaceTop               // centred at the top
	PlaceBottom            // centred at the bottom
	PlaceTopRight          // in the top right corner
	PlaceBottomRight       // in the bottom right corner
)

// Overlay is an element painted over the tree.
//
// Its size comes from the element: a Fixed axis is N cells, Fill the whole
// canvas, Fit its content (Fit width is the natural width); either is cut
// to the canvas.
type Overlay struct {
	El    *Element
	Place Place
	X, Y  int // the anchor of PlaceAt
	Modal bool
}

// layer is an overlay of the last frame: its key, its rectangle, whether
// it is modal, and its layer number in the hit map (from 1; 0 is the tree).
type layer struct {
	key   string
	r     screen.Rect
	modal bool
	n     int
}

// placeOverlay sizes and places o on a canvas w by h and lays it out.
func (p *Painter) placeOverlay(o Overlay, w, h int) (screen.Rect, *Box) {
	e := o.El
	var ow int
	switch e.W.Kind {
	case SizeFixed:
		ow = clamp(e.W.N, e.MinW, e.MaxW)
	case SizeFill:
		ow = w
	default:
		ow = p.natural(e)
	}
	ow = min(ow, w)
	var b *Box
	switch e.H.Kind {
	case SizeFixed:
		b = p.layout(e, ow, min(clamp(e.H.N, e.MinH, e.MaxH), h))
	case SizeFill:
		b = p.layout(e, ow, h)
	default:
		b = p.layout(e, ow, -1)
		if b.h > h {
			b = p.layout(e, ow, h)
		}
	}
	oh := b.h
	var x, y int
	switch o.Place {
	case PlaceAt:
		x, y = o.X, o.Y+1
		if y+oh > h {
			y = o.Y - oh
		}
	case PlaceTop:
		x = (w - ow) / 2
	case PlaceBottom:
		x, y = (w-ow)/2, h-oh
	case PlaceTopRight:
		x = w - ow
	case PlaceBottomRight:
		x, y = w-ow, h-oh
	default:
		x, y = (w-ow)/2, (h-oh)/2
	}
	x = max(min(x, w-ow), 0)
	y = max(min(y, h-oh), 0)
	return screen.Rect{X: x, Y: y, W: ow, H: oh}, b
}

// topModal returns the topmost modal overlay of the last frame, or nil.
func (p *Painter) topModal() *layer {
	for i := len(p.layers) - 1; i >= 0; i-- {
		if p.layers[i].modal {
			return &p.layers[i]
		}
	}
	return nil
}
