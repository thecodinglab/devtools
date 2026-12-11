// Package widget is the layout and widget layer of devtools ai (section 8
// of docs/ai-plan.md): an element tree the caller builds every frame, laid
// out by a subset of flexbox, painted on a screen.Canvas, with text that
// wraps by the canvas's own grapheme measurement, virtualized scroll views,
// capped panels that scroll inside, overlays, a hit map, a focus ring, a
// text selection of its own and marks for a caller's search.
//
// The package is generic: text spans, boxes, scroll views and overlays.
// Markdown, code blocks and the conversation's widgets live in ai/tui,
// which draws them with these elements or through the Draw hook. widget
// imports no devtools package but screen, ui and syntax (import rule 6),
// and no bubbletea (rule 3): input arrives as its own event types (Key,
// Mouse, Paste, Resize) and frames leave as canvas cells.
//
// Everything here runs on the one goroutine of the UI; nothing is safe for
// concurrent use.
package widget

import (
	"strings"

	"devtools/internal/screen"
)

// Sizing is how an element's size along one axis is found.
type Sizing uint8

const (
	// SizeFit is the size of the content: the widest paragraph of a text,
	// the sum or the largest of the children, plus padding and border.
	SizeFit Sizing = iota
	// SizeFixed is N cells.
	SizeFixed
	// SizeFill takes a share of what the fixed and fitting siblings leave,
	// in proportion to the weight N against the other fills.
	SizeFill
)

// Size is the sizing of one axis. The zero value is Fit.
type Size struct {
	Kind Sizing
	N    int // cells for SizeFixed, the weight for SizeFill
}

// Fit sizes an axis to its content.
func Fit() Size { return Size{} }

// Fixed sizes an axis to n cells; a negative n is 0.
func Fixed(n int) Size { return Size{Kind: SizeFixed, N: max(n, 0)} }

// Fill gives an axis a share of the rest of weight w; a weight below 1 is 1.
func Fill(w int) Size { return Size{Kind: SizeFill, N: max(w, 1)} }

// Dir is the main axis of a container.
type Dir uint8

const (
	Column Dir = iota // children one below the other
	Row               // children side by side
)

// Align places children on an axis where they do not take all of it.
type Align uint8

const (
	// AlignStretch gives a fitting child the whole cross axis. On the main
	// axis (Justify) it is AlignStart.
	AlignStretch Align = iota
	AlignStart
	AlignCenter
	AlignEnd
)

// Insets are the cells between a border (or the edge) and the content.
type Insets struct{ Top, Right, Bottom, Left int }

// Pad is n cells on every side.
func Pad(n int) Insets { return Insets{n, n, n, n} }

// PadXY is x cells left and right and y cells above and below.
func PadXY(x, y int) Insets { return Insets{y, x, y, x} }

// Border is the line drawn around an element. A border takes one cell on
// every side; with a Title it shows the title in its top line.
type Border uint8

const (
	BorderNone Border = iota
	BorderRounded
	BorderThin
	BorderThick
)

// Span is a piece of text in one style. A link is the style's Link. Text
// is foreign: control characters are stripped before it is measured
// (sanitize), a newline starts a new paragraph and a tab is four spaces.
type Span struct {
	Text  string
	Style screen.Style
}

// Element is one node of the tree the caller builds every frame. It is a
// description: layout turns it into a Box, which the cache keeps.
//
// The content is one of: Children (a container laid out along Dir),
// Spans (text), Stream (text that grows), Scroll with Items (a virtualized
// list), Draw (a custom painter); an element with none of them is an empty
// box, a spacer. When several are set, Scroll wins, then the text (Stream
// over Spans), then Draw, then Children.
//
// Key names the element across frames: the layout cache, the hit map, the
// focus ring and the anchor of a scroll view use it. Keys are unique within
// a frame. Version is the content version of the element and of everything
// under it: an element with a Key and a Version other than 0 is laid out
// once per size and taken from the cache while both stay the same, so the
// caller bumps Version whenever anything under it changes.
type Element struct {
	Key     string
	Version uint64

	Dir                    Dir
	W, H                   Size
	MinW, MaxW, MinH, MaxH int // a Max of 0 is no maximum
	Gap                    int // cells between two children
	Pad                    Insets
	Align                  Align // the children across the main axis
	Justify                Align // the children along it, when no child fills

	Border      Border
	Title       string // foreign text, cut to fit the top line of the border
	BorderStyle screen.Style
	TitleStyle  screen.Style // the zero style is BorderStyle
	// Style is the ground of the element: every cell no child or text
	// covers is a blank of it, and a span takes the colours it leaves
	// unset from it.
	Style screen.Style

	Children []*Element
	Spans    []Span
	// Truncate draws each paragraph of Spans on one line, cut with the
	// theme's ellipsis when it is wider; without it text wraps.
	Truncate bool
	Stream   *Stream
	Scroll   *Scroll
	Items    Items // the items of Scroll
	// Draw paints the content rectangle itself and must write every cell
	// of the canvas it is given. Measure gives its height for a width
	// (nil: 0, so a Draw element has a Fixed or Fill height).
	Draw    func(c *screen.Canvas)
	Measure func(w int) int

	// Panel caps a text or container element at MaxH (or its Fixed or
	// given height) and scrolls its content inside that window, with the
	// state the caller keeps (panel.go). The content is laid out whole,
	// one column narrower than the element for the scroll indicator.
	// Ignored for a scroll view and a Draw element.
	Panel *Panel
	// Marks are byte ranges of the element's text (as Element.Text gives
	// it) painted in the match style, the Current one in a stronger style.
	// They are part of the content: the caller bumps Version when they
	// change.
	Marks []Mark

	// Focusable puts the element (it needs a Key) in the focus ring.
	Focusable bool
	// Animating asks for ticks: Painter.Animating reports whether a
	// painted element has it, so a spinner ticks only while it is shown.
	Animating bool
}

// Mark is a byte range of an element's text, as Element.Text gives it:
// Start inclusive, End exclusive. A cluster with any byte inside the range
// is marked whole. Current is the mark the reader is at (a search's
// current match), painted stronger than the rest.
type Mark struct {
	Start, End int
	Current    bool
}

// Text is the text of a text element as it is drawn and selected: its
// spans (or its stream) sanitized, the paragraphs joined by newlines. For
// spans without control characters or tabs it is their texts joined. Marks
// are byte ranges of it, so a caller searches it. An element without text
// gives "".
func (e *Element) Text() string {
	var b strings.Builder
	for i, para := range textParas(e) {
		if i > 0 {
			b.WriteByte('\n')
		}
		for _, sp := range para {
			b.WriteString(sp.Text)
		}
	}
	return b.String()
}

// textParas is the text of e as paragraphs of sanitized spans: those of
// its stream, or of its spans; nil for an element without text.
func textParas(e *Element) [][]Span {
	switch {
	case e.Scroll != nil:
		return nil
	case e.Stream != nil:
		return e.Stream.paras
	case len(e.Spans) > 0:
		return paragraphs(e.Spans)
	}
	return nil
}

// capped reports whether e is a capped panel: it has a Panel and content
// a panel can scroll, text or children.
func (e *Element) capped() bool {
	return e.Panel != nil && e.Scroll == nil && (e.Stream != nil || len(e.Spans) > 0 || e.Draw == nil)
}

// isText reports whether e draws text: it has spans or a stream and is no
// scroll view.
func (e *Element) isText() bool { return e.Scroll == nil && (e.Stream != nil || len(e.Spans) > 0) }

// cacheable reports whether layout results of e are kept between frames.
func (e *Element) cacheable() bool { return e.Key != "" && e.Version != 0 }

// Text is a wrapping text element of spans.
func Text(spans ...Span) *Element { return &Element{Spans: spans} }

// Label is one line of text in one style, cut with an ellipsis.
func Label(s string, st screen.Style) *Element {
	return &Element{Spans: []Span{{Text: s, Style: st}}, Truncate: true}
}

// Col is a column of children.
func Col(children ...*Element) *Element { return &Element{Dir: Column, Children: children} }

// RowOf is a row of children.
func RowOf(children ...*Element) *Element { return &Element{Dir: Row, Children: children} }

// insets is the border and the padding of e together.
func (e *Element) insets() Insets {
	in := e.Pad
	in.Top, in.Right, in.Bottom, in.Left = max(in.Top, 0), max(in.Right, 0), max(in.Bottom, 0), max(in.Left, 0)
	if e.Border != BorderNone {
		in.Top++
		in.Right++
		in.Bottom++
		in.Left++
	}
	return in
}

// clamp keeps v within lo and hi; hi 0 is no maximum. lo wins over hi.
func clamp(v, lo, hi int) int {
	if hi > 0 && v > hi {
		v = hi
	}
	return max(v, lo, 0)
}
