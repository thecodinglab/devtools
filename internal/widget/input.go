package widget

// Input. The caller turns its terminal's input into these events (ai/tui
// from bubbletea's messages; widget itself has no bubbletea, import rule 3)
// and hands them to Painter.Handle, which routes them by the last frame:
// keys and pastes to the focused element, mouse events through the hit map
// to the innermost element under the pointer.

// Event is one input event: Key, Mouse, Paste or Resize.
type Event interface{ isEvent() }

// KeyCode names a key; KeyRune is a key that types text.
type KeyCode uint8

const (
	KeyRune KeyCode = iota
	KeyEnter
	KeyTab
	KeyEsc
	KeyBackspace
	KeyDelete
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPageUp
	KeyPageDown
)

// Mod is a set of modifier keys.
type Mod uint8

const (
	ModShift Mod = 1 << iota
	ModAlt
	ModCtrl
)

// Key is a key press. Text is what it types, for KeyRune.
type Key struct {
	Code KeyCode
	Text string
	Mod  Mod
}

// Button is the mouse button of an event; the wheel is two buttons.
type Button uint8

const (
	ButtonNone Button = iota
	ButtonLeft
	ButtonMiddle
	ButtonRight
	WheelUp
	WheelDown
)

// MouseAction is what the mouse did.
type MouseAction uint8

const (
	Press MouseAction = iota
	Release
	Motion
)

// Mouse is a mouse event at the cell X, Y of the screen.
type Mouse struct {
	X, Y   int
	Button Button
	Action MouseAction
	Mod    Mod
}

// Paste is text pasted as a whole (bracketed paste).
type Paste struct{ Text string }

// Resize is a new size of the screen. Handle does nothing with it: the
// caller resizes its canvas and draws the next frame, which lays out at the
// new size.
type Resize struct{ W, H int }

func (Key) isEvent()    {}
func (Mouse) isEvent()  {}
func (Paste) isEvent()  {}
func (Resize) isEvent() {}

// Result is where an event went.
type Result struct {
	// Target is the key of the element the event is for; "" for none.
	Target string
	// X and Y are the cell of a mouse event inside Target's rectangle.
	X, Y int
	// Outside is a click outside the topmost modal overlay; Target is the
	// overlay. Nothing under the overlay gets it.
	Outside bool
	// Handled means the widget layer acted on the event itself: tab moved
	// the focus, the wheel scrolled a view. Target is then where it went.
	Handled bool
}

// Handle routes ev by the hit map and the focus ring of the last frame.
//
//   - Tab and shift+tab move the focus around the ring.
//   - Esc under a modal overlay goes to the overlay.
//   - Other keys and pastes go to the focused element.
//   - A press goes to the innermost element under the pointer and gives
//     the focus to the innermost focusable element there (under a modal
//     overlay, only to one of the overlay's own); a release goes to
//     the innermost element too; motion sets the hovered element.
//   - The wheel scrolls the innermost capped panel or scroll view under
//     the pointer by WheelLines: a panel while it can move that way (it is
//     not at that edge and its content does not fit), else the next one
//     out, so a panel at its edge hands the wheel to the transcript.
//
// An overlay hides the layers under it: a mouse event on it goes to its
// innermost element with a key, or nowhere. Under a modal overlay only the
// overlay and what lies above it take mouse events; a press anywhere else
// goes to the overlay as Outside, other mouse events there go nowhere.
func (p *Painter) Handle(ev Event) Result {
	m := p.topModal()
	switch ev := ev.(type) {
	case Key:
		switch {
		case ev.Code == KeyTab && ev.Mod&ModShift != 0:
			p.FocusPrev()
			return Result{Target: p.focus, Handled: true}
		case ev.Code == KeyTab && ev.Mod == 0:
			p.FocusNext()
			return Result{Target: p.focus, Handled: true}
		case ev.Code == KeyEsc && m != nil:
			return Result{Target: m.key}
		}
		return Result{Target: p.focus}
	case Paste:
		return Result{Target: p.focus}
	case Mouse:
		return p.mouse(ev, m)
	}
	return Result{}
}

func (p *Painter) mouse(ev Mouse, m *layer) Result {
	lo := 0
	if m != nil {
		lo = m.n
		if !p.overLayer(ev.X, ev.Y, lo) {
			if ev.Action == Press && ev.Button != WheelUp && ev.Button != WheelDown {
				return Result{Target: m.key, Outside: true}
			}
			if ev.Action == Motion {
				p.hover = ""
			}
			return Result{}
		}
	}
	// the overlay on top at the cell hides the layers under it, whether
	// or not it has a key
	lo = p.layerAt(ev.X, ev.Y, lo)
	if ev.Button == WheelUp || ev.Button == WheelDown {
		n := WheelLines
		if ev.Button == WheelUp {
			n = -n
		}
		// innermost first: a parent is in the map before its children
		for i := len(p.hits) - 1; i >= 0; i-- {
			h := &p.hits[i]
			if h.layer < lo || !h.vis.Contains(ev.X, ev.Y) {
				continue
			}
			switch {
			case h.panel != nil && h.panel.canScroll(n):
				h.panel.ScrollBy(n)
			case h.scroll != nil:
				h.scroll.ScrollBy(n)
			default:
				continue
			}
			return Result{Target: h.key, X: ev.X - h.r.X, Y: ev.Y - h.r.Y, Handled: true}
		}
		return Result{}
	}
	h := p.hitAt(ev.X, ev.Y, lo, false)
	var res Result
	if h != nil {
		res = Result{Target: h.key, X: ev.X - h.r.X, Y: ev.Y - h.r.Y}
	}
	switch ev.Action {
	case Motion:
		p.hover = res.Target
	case Press:
		// under a modal overlay the focus stays in it: a click on a
		// toast above it reaches the toast but does not focus it
		if f := p.focusableAt(ev.X, ev.Y, lo); f != "" && (m == nil || lo == m.n) {
			p.focus = f
		}
	}
	return res
}

// overLayer reports whether x, y lies on an overlay of layer lo or above.
func (p *Painter) overLayer(x, y, lo int) bool {
	for _, l := range p.layers {
		if l.n >= lo && l.r.Contains(x, y) {
			return true
		}
	}
	return false
}
