package tui

import (
	"strconv"
	"strings"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The harness picker and the dialog of a switch while a turn runs (section
// 5, "Switching harness"; section 8, Pickers and Overlays). Both are modal
// overlays in the middle of the screen: while one is open it has every
// key, esc closes it, and a click outside the picker closes the picker.
//
// The picker lists every harness of harness.Names with, under each other
// than the one that runs, the models its probe reported
// (Options.Harnesses). The harness's own row switches with no model, which
// the host takes as the model the conversation last used with it, else its
// default (host carryFor), so the row says "its default model" only for a
// harness the conversation has not run on, and "the model it used last"
// for one it has; a model's row switches to that model. The harness that
// runs is shown but cannot be chosen: a switch to it is refused
// (conv.ErrSameHarness), and changing the model within a harness is
// /model, whose picker (modelpicker.go) lists the same probe's models of
// the harness that runs. While the models are being listed the picker
// says so; a probe that failed leaves the harnesses without models.
//
// The dialog asks whether a switch waits for the running turn to end or
// interrupts it first; its two buttons are in a row, and enter takes the
// highlighted one.

// pickRow is one row of the picker: a harness (model "") or one of its
// models.
type pickRow struct {
	harness harness.Name
	model   string
	current bool // the harness that runs: shown, never chosen
	used    bool // a harness's row: the conversation has run on it, so it switches to the model used last
}

// harnessPicker is the state of the open picker.
type harnessPicker struct {
	rows    []pickRow
	sel     int  // the highlighted row; always one that can be chosen when any can
	top     int  // the first row shown when not all fit
	listing bool // the models are being listed
}

// newPicker returns the picker of the conversation of st, with the models
// of infos; listing says that they are still being listed.
func newPicker(st *conv.State, infos map[harness.Name]harness.Info, listing bool) *harnessPicker {
	p := &harnessPicker{}
	p.fill(st, infos, listing)
	p.sel = p.next(-1, 1)
	return p
}

// fill builds the rows anew from the conversation of st, keeping the
// highlight on the row it was on when that row is still there.
func (p *harnessPicker) fill(st *conv.State, infos map[harness.Name]harness.Info, listing bool) {
	var was pickRow
	if p.sel >= 0 && p.sel < len(p.rows) {
		was = p.rows[p.sel]
	}
	cur := st.Harness
	used := map[harness.Name]bool{}
	for _, seg := range st.Segments {
		used[seg.Harness] = true
	}
	p.rows, p.listing = p.rows[:0], listing
	for _, name := range harness.Names {
		p.rows = append(p.rows, pickRow{harness: name, current: name == cur, used: used[name]})
		if name == cur {
			continue
		}
		for _, md := range infos[name].Models {
			if md.ID != "" {
				p.rows = append(p.rows, pickRow{harness: name, model: md.ID})
			}
		}
	}
	p.sel = -1
	for i, r := range p.rows {
		if r == was && !r.current {
			p.sel = i
		}
	}
	if p.sel < 0 {
		p.sel = p.next(-1, 1)
	}
}

// next returns the first row after from, going by d and around the ends,
// that can be chosen; from when there is none.
func (p *harnessPicker) next(from, d int) int {
	n := len(p.rows)
	for k := 1; k <= n; k++ {
		i := ((from+d*k)%n + n) % n
		if !p.rows[i].current {
			return i
		}
	}
	return from
}

// move moves the highlight by one row in direction d.
func (p *harnessPicker) move(d int) { p.sel = p.next(p.sel, d) }

// choose returns the switch row i stands for; none for the harness
// that runs.
func (p *harnessPicker) choose(i int) (conv.SwitchTo, bool) {
	if i < 0 || i >= len(p.rows) || p.rows[i].current {
		return conv.SwitchTo{}, false
	}
	return conv.SwitchTo{Harness: p.rows[i].harness, Model: p.rows[i].model}, true
}

// element builds the picker at most w wide and h high.
func (p *harnessPicker) element(w, h int, st *styles) *widget.Element {
	col := widget.Col()
	col.Key = keyPicker
	col.Border = widget.BorderRounded
	col.BorderStyle = st.accent
	col.Title = ui.AI("picker-title")
	col.TitleStyle = st.strong
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(min(w, max(w*2/3, 48), 72))

	// the rows that fit inside the border over the hint and the listing
	// line, a window around the highlight when not all do
	fixed := 2 + 1 // the border and the hint
	if p.listing {
		fixed++
	}
	var first, n, hidden int
	first, n, hidden, p.top = rowWindow(len(p.rows), p.sel, p.top, h-fixed)
	for k, r := range p.rows[first : first+n] {
		col.Children = append(col.Children, line(p.rowElement(first+k, r, st)))
	}
	if hidden > 0 {
		col.Children = append(col.Children, line(moreLines(hidden, st)))
	}
	if p.listing {
		col.Children = append(col.Children, line(widget.Label(ui.AI("picker-listing"), st.muted)))
	}
	col.Children = append(col.Children, line(widget.Label(ui.AI("hint-picker"), st.muted)))
	return col
}

// rowElement is one row: the highlight bar, then a harness with what its
// row switches to, or one of its models, indented under it.
func (p *harnessPicker) rowElement(i int, r pickRow, st *styles) *widget.Element {
	on := i == p.sel
	bar, label, mark := " ", st.ink, st.muted
	if on {
		bar, label, mark = st.theme.Glyph(ui.GlyphSelected), st.strong, st.accent
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	var kids []*widget.Element
	if r.model == "" {
		glyph, desc := ui.GlyphIdle, ui.AI("picker-default")
		if r.used {
			desc = ui.AI("picker-last")
		}
		if r.current {
			glyph, desc, label, mark = ui.GlyphWorking, ui.AI("picker-current"), st.muted, st.accent
		}
		d := widget.Label(desc, st.muted)
		d.W = widget.Fill(1)
		d.Pad = widget.Insets{Left: 2}
		kids = []*widget.Element{lead, gutter(st.theme.Glyph(glyph), mark), widget.Label(ui.AI("harness", string(r.harness)), label), d}
	} else {
		m := widget.Label(r.model, label)
		m.W = widget.Fill(1)
		m.Pad = widget.Insets{Left: 4}
		kids = []*widget.Element{lead, m}
	}
	row := widget.RowOf(kids...)
	row.Key = keyPickerRow + strconv.Itoa(i)
	return row
}

// rowWindow is the window of a picker's n rows that fit lines show around
// the highlighted row sel, at least two: all of them when they fit, else
// fit-1 rows and a line that counts the rest, the window moved from top
// only as far as it takes to show sel. It returns the first row shown,
// how many are, how many are not, and the top to keep for the next frame.
func rowWindow(n, sel, top, fit int) (first, count, hidden, nextTop int) {
	fit = max(fit, 2)
	if n <= fit {
		return 0, n, 0, 0
	}
	count = max(fit-1, 1)
	top = max(min(top, sel, n-count), sel-count+1, 0)
	return top, count, n - count, top
}

// pickerRowOf returns the index of the row a key of the hit map names.
func pickerRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyPickerRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// switchAsk is the dialog of a switch asked for while a turn runs: to is
// the switch, sel the highlighted button (askWait or askInterrupt).
type switchAsk struct {
	to  conv.SwitchTo
	sel int
}

// The buttons of the dialog, in their order.
const (
	askWait = iota
	askInterrupt
	askButtons
)

// choose returns the switch button i stands for.
func (a *switchAsk) choose(i int) (conv.SwitchTo, bool) {
	if i < 0 || i >= askButtons {
		return conv.SwitchTo{}, false
	}
	to := a.to
	to.Interrupt = i == askInterrupt
	return to, true
}

// element builds the dialog at most w wide.
func (a *switchAsk) element(w int, st *styles) *widget.Element {
	buttons := widget.RowOf()
	buttons.Gap = 1
	for i, word := range []string{ui.AI("ask-wait"), ui.AI("ask-interrupt")} {
		b := widget.Label(" "+word+" ", buttonStyle(i == a.sel, st))
		b.Key = keyAskButton + strconv.Itoa(i)
		buttons.Children = append(buttons.Children, b)
	}
	text := widget.Text(widget.Span{Text: ui.AI("ask-text"), Style: st.ink})
	col := widget.Col(text, line(buttons), line(widget.Label(ui.AI("hint-ask"), st.muted)))
	col.Key = keyAsk
	col.Border = widget.BorderRounded
	col.BorderStyle = st.warning
	col.Title = ui.AI("ask-title", string(a.to.Harness))
	col.TitleStyle = st.warning
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(min(w, 60))
	return col
}

// buttonStyle is the style of a button of a dialog: muted, or strong and
// reversed (on the raised ground where the theme has one) when it is the
// highlighted one.
func buttonStyle(on bool, st *styles) screen.Style {
	if !on {
		return st.muted
	}
	if st.theme.HasGround(ui.GroundRaised) {
		return widget.RoleStyle(st.theme, ui.RoleStrong, ui.GroundRaised)
	}
	s := st.strong
	s.Attrs |= screen.Reverse
	return s
}

// askButtonOf returns the index of the dialog's button a key of the hit
// map names.
func askButtonOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyAskButton)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}
