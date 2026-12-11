package tui

import (
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/proto"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Selection and copy (section 8 of docs/ai-plan.md, "Text selection"). The
// alternate screen takes the terminal's own selection away, so the
// transcript has one of its own, the painter's (widget), anchored to items
// by key: it survives scrolling, a resize and a re-layout, and it is
// cleared when the items it anchors on are dropped (conv.MaxItems).
//
// With the mouse: a press in the transcript starts a selection and a drag
// extends it; a drag past the top or bottom edge scrolls the transcript,
// at most one step a frame (dragFrame), while the button is held there.
// The release keeps the selection and copies it. A double click selects a
// word, a triple click a paragraph, and a press elsewhere clears it. A
// press and release on a card's header without motion between them is a
// click, which opens or closes the card, and selects nothing; a click there
// again soon after is another such click, not a double click.
//
// With the keyboard: alt+up puts a line cursor in the transcript, on the
// last row shown (lineMode). up and down, pgup and pgdown move it over the
// rows with text; shift+up and shift+down, or v and then the arrows,
// extend a selection from where the extension began; y or enter copies,
// and esc leaves.
//
// A copy is what the selection covers in the items' text as the
// transcript shows it (markdown as drawn, code without its highlighting;
// widget.Painter.SelectedText), never the cells: a cluster drawn as U+FFFD
// is copied as itself. It goes out as OSC 52 (tea.SetClipboard), at most
// proto.MaxClip bytes, cut on a rune's boundary with a notice when it is
// longer; the text past that is never gathered, nor are the items under
// it laid out for the copy. Inside a devtools pane the pane's terminal
// engine takes the OSC 52 (OnClipboard) and the window writes its own
// clipboard (event.clipboard), so the view does the same everywhere. A
// child shown in place copies through its parent (clipMsg): only the top
// view's commands reach the program unwrapped.

// dragFrame is the shortest time between two scroll steps of a drag held
// past the transcript's edge: one frame.
const dragFrame = time.Second / widget.MaxFPS

// lineEnd is a column past the end of every row: a point there is the end
// of the row's text.
const lineEnd = 1 << 20

// maxSkip bounds the rows without text the line cursor passes over in one
// move.
const maxSkip = 4096

// lineKeys are the letters the line cursor takes: y copies, v starts or
// ends the extension of a selection. They are typed, never shown.
var lineKeys = struct{ copy, extend string }{copy: "y", extend: "v"}

// dragMsg asks for the next scroll step of a drag held past an edge.
type dragMsg struct{}

// dragState is a left press in the transcript, held.
type dragState struct {
	held   bool
	moved  bool   // the selection followed a motion: the press is no click
	header string // the item whose card header the press was on, "" none
	last   widget.Mouse
	edge   int       // rows past the edge at the last motion; 0 inside
	stepAt time.Time // the last scroll step
	ticks  bool      // a dragMsg is on its way
	resend bool      // a step scrolled: the next frame extends the selection again
}

// inTranscript reports whether a press at ev, which the painter routed to
// res, lies in the transcript and on no overlay.
func (m *Model) inTranscript(ev widget.Mouse, res widget.Result) bool {
	r, ok := m.p.Rect(keyTranscript)
	return ok && r.Contains(ev.X, ev.Y) && !strings.HasPrefix(res.Target, keyToasts)
}

// pressTranscript starts a selection, or a click on a card's header.
func (m *Model) pressTranscript(ev widget.Mouse, res widget.Result) tea.Cmd {
	m.leaveLines()
	r := m.p.SelectMouse(ev, m.now())
	m.drag = dragState{held: true, last: ev, stepAt: m.drag.stepAt, ticks: m.drag.ticks}
	if r.Changed {
		m.dirty = true
	}
	if _, sel := m.p.Selection(); !sel {
		if id, ok := strings.CutSuffix(res.Target, keyHeader); ok {
			m.drag.header = id
		}
	}
	return nil
}

// dragMouse takes the motion and the release of a press held in the
// transcript.
func (m *Model) dragMouse(ev widget.Mouse) tea.Cmd {
	now := m.now()
	switch ev.Action {
	case widget.Motion:
		r := m.p.SelectMouse(ev, now)
		if r.Changed {
			m.drag.moved, m.dirty = true, true
		}
		m.drag.last, m.drag.edge = ev, r.Scroll
		if r.Scroll != 0 {
			return m.dragStep(now)
		}
	case widget.Release:
		r := m.p.SelectMouse(ev, now)
		d := m.drag
		m.drag = dragState{stepAt: d.stepAt, ticks: d.ticks}
		if r.Done {
			m.dirty = true
			return m.copySelection()
		}
		if !d.moved && d.header != "" {
			// the click was on the card's control, not on text: a second
			// click there soon after toggles again and selects no word
			m.p.ForgetClicks()
			m.selected = d.header
			if m.tr.toggle(d.header) {
				m.dirty = true
			}
		}
	}
	return nil
}

// dragStep scrolls the transcript one step towards the edge the held drag
// is past, unless a step was made less than a frame ago, and asks for the
// next one: the terminal sends no motion while the pointer rests there.
// A step is as many lines as the pointer is rows past the edge, at most
// widget.WheelLines.
func (m *Model) dragStep(now time.Time) tea.Cmd {
	d := &m.drag
	if !d.held || d.edge == 0 {
		return nil
	}
	if d.stepAt.IsZero() || now.Sub(d.stepAt) >= dragFrame || now.Before(d.stepAt) {
		m.scroll.ScrollBy(max(min(d.edge, widget.WheelLines), -widget.WheelLines))
		d.stepAt, d.resend, m.dirty = now, true, true
	}
	if d.ticks {
		return nil
	}
	d.ticks = true
	return tea.Tick(dragFrame, func(time.Time) tea.Msg { return dragMsg{} })
}

// dragTick is the next step of a drag held past an edge.
func (m *Model) dragTick() tea.Cmd {
	m.drag.ticks = false
	return m.dragStep(m.now())
}

// afterFrame does what needs the frame just laid out: a drag that
// scrolled extends its selection over the rows the step brought in, the
// search shows its current match, and a selection whose items were
// dropped is cleared. It reports whether the frame is to be painted again.
func (m *Model) afterFrame() bool {
	again := false
	if m.drag.resend {
		m.drag.resend = false
		if m.drag.held {
			r := m.p.SelectMouse(m.drag.last, m.now())
			m.drag.edge = r.Scroll
			again = again || r.Changed
		}
	}
	if m.find != nil && m.find.reveal {
		m.find.reveal = false
		again = m.revealMatch() || again
	}
	if _, ok := m.p.Selection(); !ok {
		m.p.ClearSelection()
	}
	return again
}

// clearSelection drops the selection, as a press outside the transcript
// does.
func (m *Model) clearSelection() {
	if _, ok := m.p.Selection(); ok {
		m.p.ClearSelection()
		m.dirty = true
	}
}

// copySelection copies the selection's text: no more of it is gathered,
// nor are items laid out for it, than the clipboard takes.
func (m *Model) copySelection() tea.Cmd { return m.copyText(m.p.SelectedTextUpTo(proto.MaxClip)) }

// copyText puts text on the clipboard over OSC 52: at most proto.MaxClip
// bytes, cut on a rune's boundary with a notice when it is longer, and a
// notice of the lines copied.
func (m *Model) copyText(text string) tea.Cmd {
	if strings.TrimSpace(text) == "" {
		m.toast(ui.AI("nothing-selected"), toastNotice)
		return nil
	}
	cut := len(text) > proto.MaxClip
	if cut {
		n := proto.MaxClip
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n]
		m.toast(ui.AI("copy-cut"), toastNotice)
	}
	m.toast(ui.AI("copied", itoa(strings.Count(text, "\n")+1)), toastNotice)
	return m.setClipboard(text)
}

// clipMsg is a copy a child shown in place made: its parent, which gets
// it wrapped in a childMsg, checks that the child is still the one shown
// and hands it on up, and the top view puts it on the clipboard. The
// program takes tea.SetClipboard's message only unwrapped.
type clipMsg string

// setClipboard puts text on the clipboard: over OSC 52 from the top view,
// through the parent (clipMsg) from a child shown in place.
func (m *Model) setClipboard(text string) tea.Cmd {
	if m.nested {
		return func() tea.Msg { return clipMsg(text) }
	}
	return tea.SetClipboard(text)
}

// lineMode is the line cursor of the keyboard in the transcript: the item
// it is on and the row of the item's box, and, while a selection is being
// extended, the row it began on.
type lineMode struct {
	on     bool
	key    string
	line   int
	extend bool
	akey   string
	aline  int
}

// transcriptView returns the width of the transcript's items and the rows
// of the view, from the last frame; ok false when it was not painted.
func (m *Model) transcriptView() (w, h int, ok bool) {
	r, ok := m.p.Rect(keyTranscript)
	if !ok || r.W <= 2 || r.H <= 0 {
		return 0, 0, false
	}
	return r.W - 2, r.H, true
}

// enterLines puts the line cursor on the last row with text the
// transcript shows.
func (m *Model) enterLines() tea.Cmd {
	m.closeSearch()
	if m.dirty {
		m.render()
	}
	_, h, ok := m.transcriptView()
	vis := m.scroll.Visible()
	if !ok || len(vis) == 0 {
		return nil
	}
	key, line := vis[len(vis)-1].Key, vis[len(vis)-1].H-1
	for _, v := range vis {
		if v.Y <= h-1 && h-1 < v.Y+v.H {
			key, line = v.Key, h-1-v.Y
			break
		}
	}
	m.p.ClearSelection()
	m.lines = lineMode{on: true, key: key, line: line}
	m.moveLines(0, -1)
	m.dirty = true
	return nil
}

// leaveLines leaves the line cursor, and clears its selection.
func (m *Model) leaveLines() {
	if !m.lines.on {
		return
	}
	m.lines = lineMode{}
	m.p.ClearSelection()
	m.dirty = true
}

// lineKey handles a key while the line cursor is in the transcript; ok
// false hands it on to the view's keys (ctrl+c, ctrl+d, ctrl+r, ctrl+t).
func (m *Model) lineKey(act action, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if m.dirty {
		m.render()
	}
	_, h, _ := m.transcriptView()
	page := max(h/2, 1)
	l := &m.lines
	switch act {
	case actInterrupt:
		m.leaveLines()
	case actUp, actDown, actPageUp, actPageDown:
		n := map[action]int{actUp: -1, actDown: 1, actPageUp: -page, actPageDown: page}[act]
		m.moveLines(n, sign(n))
	case actSelectUp, actSelectDown:
		if !l.extend {
			l.extend, l.akey, l.aline = true, l.key, l.line
		}
		n := -1
		if act == actSelectDown {
			n = 1
		}
		m.moveLines(n, n)
	case actSend:
		return m.copyLines(), true
	case actQuit, actEOF, actSearch, actChildren:
		return nil, false
	default:
		switch typed(msg) {
		case lineKeys.copy:
			return m.copyLines(), true
		case lineKeys.extend:
			if l.extend {
				l.extend = false
			} else {
				l.extend, l.akey, l.aline = true, l.key, l.line
			}
			m.selectLines()
		}
	}
	m.dirty = true
	return nil, true
}

// sign is -1, 0 or 1 by the sign of n.
func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// copyLines copies what the line cursor selected, its row when nothing
// was extended, and leaves the cursor.
func (m *Model) copyLines() tea.Cmd {
	text := m.p.SelectedTextUpTo(proto.MaxClip)
	m.leaveLines()
	return m.copyText(text)
}

// rowIndex is the index of the transcript's row key, -1 when it is gone.
func (m *Model) rowIndex(key string) int {
	for _, v := range m.scroll.Visible() {
		if v.Index < m.tr.Len() && m.tr.Key(v.Index) == key {
			return v.Index
		}
	}
	for i := m.tr.Len() - 1; i >= 0; i-- {
		if m.tr.Key(i) == key {
			return i
		}
	}
	return -1
}

// rowHeight is the height of row i of the transcript at width w, from the
// layout cache the scroll view shares.
func (m *Model) rowHeight(i, w int) int {
	_, h := m.p.Layout(m.tr.Element(i), w, -1).Size()
	return h
}

// moveLines moves the line cursor n rows (up when negative), then on in
// direction dir past rows that hold no text (a blank between items, a
// rule), back the other way when the end is such a row, selects what it
// covers and scrolls it into view.
func (m *Model) moveLines(n, dir int) {
	w, _, ok := m.transcriptView()
	l := &m.lines
	i := m.rowIndex(l.key)
	if !ok || i < 0 {
		m.leaveLines()
		return
	}
	i, line := m.stepRows(i, l.line, n, w)
	for _, d := range []int{dir, -dir} {
		if d == 0 {
			continue
		}
		j, ln := i, line
		for k := 0; k < maxSkip && m.rowText(j, ln) == ""; k++ {
			nj, nl := m.stepRows(j, ln, d, w)
			if nj == j && nl == ln {
				break
			}
			j, ln = nj, nl
		}
		if m.rowText(j, ln) != "" {
			i, line = j, ln
			break
		}
	}
	l.key, l.line = m.tr.Key(i), line
	m.selectLines()
	m.showLine(i, line)
}

// stepRows moves n rows from row line of transcript row i, within the
// transcript's rows.
func (m *Model) stepRows(i, line, n, w int) (int, int) {
	last := m.tr.Len() - 1
	line += n
	for line < 0 && i > 0 {
		i--
		line += m.rowHeight(i, w)
	}
	for i < last {
		h := m.rowHeight(i, w)
		if line < h {
			break
		}
		line -= h
		i++
	}
	return i, max(min(line, m.rowHeight(i, w)-1), 0)
}

// rowText is the text row line of transcript row i shows.
func (m *Model) rowText(i, line int) string {
	key := m.tr.Key(i)
	m.p.Select(widget.Point{Key: key, Line: line}, widget.Point{Key: key, Line: line, Col: lineEnd})
	return strings.TrimSpace(m.p.SelectedText())
}

// selectLines selects the cursor's row, or the rows from where the
// extension began to the cursor's.
func (m *Model) selectLines() {
	l := &m.lines
	a, al := l.key, l.line
	if l.extend {
		a, al = l.akey, l.aline
	}
	ai, ci := m.rowIndex(a), m.rowIndex(l.key)
	if ai < 0 {
		a, al, ai = l.key, l.line, ci
		l.extend = false
	}
	from, fl, to, tl := a, al, l.key, l.line
	if ai > ci || ai == ci && al > l.line {
		from, fl, to, tl = to, tl, from, fl
	}
	m.p.Select(widget.Point{Key: from, Line: fl}, widget.Point{Key: to, Line: tl, Col: lineEnd})
}

// showLine scrolls row line of transcript row i into view: the view moves
// only when the row is outside it, to put the row at its top or bottom
// edge.
func (m *Model) showLine(i, line int) {
	_, h, _ := m.transcriptView()
	key := m.tr.Key(i)
	vis := m.scroll.Visible()
	for _, v := range vis {
		if v.Key != key {
			continue
		}
		y := v.Y + line
		switch {
		case y < 0:
			m.scroll.ScrollToLine(key, line)
		case y >= h:
			m.scroll.ScrollBy(y - h + 1)
		}
		return
	}
	m.scroll.ScrollToLine(key, line)
	if len(vis) > 0 && i > vis[len(vis)-1].Index {
		// below the view: the row goes to its bottom edge
		m.scroll.ScrollBy(-(h - 1))
	}
}

// linesElement is the bar of the line cursor, above the composer: what
// the keys do.
func (m *Model) linesElement() *widget.Element {
	st := m.styles
	label := st.strong
	label.Attrs |= screen.Bold
	name := widget.Label(ui.AI("transcript-label"), label)
	name.Pad = widget.Insets{Right: 2}
	hint := widget.Label(ui.AI("hint-transcript"), st.muted)
	hint.W = widget.Fill(1)
	row := widget.RowOf(name, hint)
	row.Key = keyLines
	row.Pad = widget.PadXY(2, 0)
	row.H = widget.Fixed(1)
	return row
}
