package tui

import (
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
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
// With the keyboard: k on the first line of the composer in normal mode
// (by way of the running agents while they are listed over it,
// agentstrip.go), or alt+up, puts a line cursor in the transcript, on the last row shown
// (lineMode): the transcript's normal mode, whose keys are vim's
// (lineKey). It moves over the rows with text, the fold lines of the
// turns among them; [ and ] jump to the header of the card, or the fold
// line, before or after it, { and } to the message of the user before or
// after it; V or v, or shift+up and shift+down, extend a selection from
// where the extension began; y copies. enter, l and o open or close the
// card the cursor is on (on its header or in its body), as a click on its
// header does, but on the card of an agent the view opens they enter that
// agent's view (agentview.go); on a fold line, a message of the user or
// the result of a turn they open or close the fold of its turn (fold.go);
// on any other row they do nothing, and enter there never sends the
// composer's text.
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

// dragMsg asks for the next scroll step of a drag held past an edge.
type dragMsg struct{}

// dragState is a left press in the transcript, held.
type dragState struct {
	held   bool
	moved  bool   // the selection followed a motion: the press is no click
	header string // the item whose card header the press was on, "" none
	open   string // the item whose open affordance the press was on, "" none
	more   string // the item one of whose lines that say what its card leaves out (keyMore) the press was on, "" none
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
		if i := strings.LastIndex(res.Target, keyMore); i > 0 {
			m.drag.more = res.Target[:i]
		}
		if id, ok := strings.CutSuffix(res.Target, keyOpen); ok {
			m.drag.open = id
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
		if !d.moved && d.more != "" {
			// a click on a line of a card that says what it leaves out
			m.p.ForgetClicks()
			return m.moreWhole(d.more)
		}
		if !d.moved && d.open != "" {
			// a click on the open affordance of an agent's card
			m.p.ForgetClicks()
			return m.openAgent(d.open, false)
		}
		if !d.moved && d.header != "" {
			// the click was on the card's control, not on text: a second
			// click there soon after toggles again and selects no word
			m.p.ForgetClicks()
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
	again = m.followMatch() || again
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

// lineNames are the keys of the transcript's normal mode that keys of
// other names stand for: the arrows, the pages, home and end, enter and
// space; ctrl+d and ctrl+u (half a page), ctrl+f and ctrl+b (a page) as
// the control characters they type.
var lineNames = map[string]string{"up": "k", "down": "j", "left": "h", "right": "l", "pgup": "\x02", "pgdown": "\x06",
	"ctrl+b": "\x02", "ctrl+f": "\x06", "ctrl+d": "\x04", "ctrl+u": "\x15", "home": "gg", "end": "G", "enter": "\r", "space": " ", "ctrl+o": " "}

// lineKey handles a key while the line cursor is in the transcript, its
// normal mode: j and k (and the arrows) move it, ctrl+d and ctrl+u by half
// a page, ctrl+f, ctrl+b, pgdown and pgup by a page, gg and G to the top
// and the bottom, { and } to the message of the user before and after
// it, [ and ] to the card or the fold line before and after it, a count
// before any of them repeating it. enter, l and o open (toggleLine, or the
// view of an agent), space opens or closes, e shows the card whole or as
// before (wholeLine), zo, zc and za open, close or toggle the fold of
// the turn under the cursor, zR and zM every fold. V
// and v start or end a selection that j and k extend, y copies it (or
// the cursor's line) and puts it in the register of the composer too. /
// searches, n and N go to the next older and newer match of the search.
// i, a, I and A go to the composer in insert mode; h, esc, and j past
// the last line to it in normal mode. In an agent's view, which has no
// composer, the view above takes h and esc (Model.childKey), and j stops
// at the last line. ok false hands a key on to the view's keys (ctrl+c,
// ctrl+r, ctrl+t, ctrl+o, alt+up).
func (m *Model) lineKey(act action, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if m.dirty {
		m.render()
	}
	_, h, _ := m.transcriptView()
	half, page := max(h/2, 1), max(h-1, 1)
	l := &m.lines
	v := &m.vim
	switch act {
	case actQuit, actSearch, actChildren, actTranscript:
		v.keys = ""
		return nil, false
	case actInterrupt:
		switch {
		case v.keys != "":
		case l.extend:
			l.extend = false
			m.selectLines()
		case m.find != nil:
			m.closeSearch()
		default:
			m.toComposer(false)
		}
		v.keys = ""
		m.dirty = true
		return nil, true
	case actSelectUp, actSelectDown:
		v.keys = ""
		if !l.extend {
			l.extend, l.akey, l.aline = true, l.key, l.line
		}
		n := -1
		if act == actSelectDown {
			n = 1
		}
		m.moveLines(n, n)
		m.dirty = true
		return nil, true
	}
	tok := typed(msg)
	if k, ok := lineNames[msg.String()]; ok {
		tok = k
	}
	if tok == "" {
		return nil, true
	}
	keys := v.keys + tok
	i := 0
	for i < len(keys) && keys[i] >= '0' && keys[i] <= '9' && !(i == 0 && keys[i] == '0') {
		i++
	}
	n := countOf(keys[:i])
	n = max(n, 1)
	cmd := keys[i:]
	v.keys = ""
	m.dirty = true
	switch cmd {
	case "", "g", "z":
		v.keys = keys
		return nil, true
	case "j", "k", "\x04", "\x15", "\x06", "\x02":
		step := n
		switch cmd {
		case "k":
			step = -n
		case "\x04", "\x15":
			step = half * n
		case "\x06", "\x02":
			step = page * n
		}
		if cmd == "\x15" || cmd == "\x02" {
			step = -step
		}
		before := *l
		scrolled := m.moveLines(step, sign(step))
		if cmd == "j" && m.lines.on && *l == before && !scrolled && !l.extend && m.ro == nil && !m.ended {
			// j past the last line: down into the composer.
			m.toComposer(false)
		}
	case "gg", "G":
		m.lineEdge(cmd == "G")
	case "[", "]":
		for range n {
			m.jumpLines(isCardRow, cmd == "]")
		}
	case "{", "}":
		for range n {
			m.jumpLines(isPromptRow, cmd == "}")
		}
	case "\r", "l", "o":
		// enter on the card of an agent the view opens enters it; on
		// any other card it opens or closes it, as space does.
		if m.openable(l.key) {
			return m.openAgent(l.key, false), true
		}
		m.toggleLine()
	case " ":
		m.toggleLine()
	case "e":
		return m.wholeLine(), true
	case "zo", "zc", "za", "zR", "zM":
		m.foldKey(cmd)
	case "v", "V":
		if l.extend {
			l.extend = false
		} else {
			l.extend, l.akey, l.aline = true, l.key, l.line
		}
		m.selectLines()
	case "y":
		return m.copyLines(), true
	case "r":
		return m.rewindKey(), true
	case "f":
		return m.forkKey(), true
	case "/":
		return m.openSearch(), true
	case "n", "N":
		if m.find != nil {
			m.find.follow = true
			dir := -1
			if cmd == "N" {
				dir = 1
			}
			var cmds []tea.Cmd
			for range n {
				cmds = append(cmds, m.searchMove(dir))
			}
			return tea.Batch(cmds...), true
		}
	case "i", "a", "I", "A":
		if m.ro == nil && !m.ended && m.card == nil {
			m.toComposer(true)
			c := &m.comp
			switch cmd {
			case "a":
				if c.cur < c.lineEnd(c.cur) {
					c.cur = c.next(c.cur)
				}
			case "I":
				c.cur = 0
			case "A":
				c.cur = len(c.s)
			}
		}
	case "h":
		if m.ro == nil {
			m.toComposer(false)
		}
	case ":":
		if m.ro == nil && !m.ended && m.card == nil {
			m.toComposer(false)
			return m.commandLine(), true
		}
	case "?":
		m.openKeys()
	}
	return nil, true
}

// toComposer leaves the transcript for the composer, in insert mode or in
// normal mode; the search bar closes with it.
func (m *Model) toComposer(insert bool) {
	m.leaveLines()
	m.closeSearch()
	m.vim.keys = ""
	if insert {
		m.toInsert()
	} else if !m.vim.normal {
		m.toNormal()
	}
	m.dirty = true
}

// lineEdge puts the line cursor on the first line with text of the
// transcript, or on its last.
func (m *Model) lineEdge(last bool) {
	w, _, ok := m.transcriptView()
	if !ok || m.tr.Len() == 0 {
		return
	}
	l := &m.lines
	if last {
		i := m.tr.Len() - 1
		l.key, l.line = m.tr.Key(i), max(m.rowHeight(i, w)-1, 0)
		m.moveLines(0, -1)
		return
	}
	l.key, l.line = m.tr.Key(0), 0
	m.moveLines(0, 1)
}

// foldKey opens or closes folds by the keys of vim: zo, zc and za the fold
// of the turn under the cursor, zR every fold, zM none. A cursor whose
// line a fold hid goes to the fold line of its turn.
func (m *Model) foldKey(cmd string) {
	l := &m.lines
	key := m.tr.foldAt(m.rowIndex(l.key))
	switch cmd {
	case "zo", "zc", "za":
		if key == "" || !m.tr.hasFold(key) {
			return
		}
		open := cmd == "zo" || cmd == "za" && !m.tr.foldOpen(key)
		m.tr.setFold(key, open)
	case "zR":
		m.tr.openFolds()
	case "zM":
		m.tr.closeFolds()
	}
	l.extend = false
	if m.rowIndex(l.key) < 0 && key != "" {
		l.key, l.line = keyFold+key, 0
	}
	if i := m.rowIndex(l.key); i >= 0 {
		m.selectLines()
		m.showLine(i, l.line)
	} else {
		m.leaveLines()
		m.enterLines()
	}
}

// toggleLine opens or closes the card the line cursor is on, on its header
// or in its body, as a click on its header does, and puts the cursor on
// the header, which stays where it is while the body comes or goes under
// it. On a row that no fold hides (a message of the user, the result of a
// turn) it opens or closes the fold of the row's turn (fold.go), and the
// cursor stays where it is; on any other row it does nothing. A selection
// being extended stops: its start may lie in what closed.
func (m *Model) toggleLine() {
	l := &m.lines
	switch {
	case m.tr.toggle(l.key):
		l.line = 0
	case m.tr.foldOf(l.key) == "" && m.tr.toggleFoldAt(m.rowIndex(l.key)):
	default:
		return
	}
	l.extend = false
	m.selectLines()
	if i := m.rowIndex(l.key); i >= 0 {
		m.showLine(i, l.line)
	}
}

// wholeLine shows the card the line cursor is on whole, or as before
// (Model.toggleWhole), and puts the cursor on its header, as toggleLine
// does; on any other row it does nothing.
func (m *Model) wholeLine() tea.Cmd {
	l := &m.lines
	if e := m.tr.entries[l.key]; e == nil || !isCard(e.item.Type) {
		return nil
	}
	cmd := m.toggleWhole(l.key)
	l.line, l.extend = 0, false
	m.selectLines()
	if i := m.rowIndex(l.key); i >= 0 {
		m.showLine(i, l.line)
	}
	return cmd
}

// isCardRow reports whether row i of the transcript is a card, whose
// first line is its header, or the fold line of a turn; isPromptRow whether it is a message of the
// user.
func isCardRow(t *transcript, i int) bool {
	r := t.rows[i]
	return r.kind == rowFold || r.kind == rowItem && isCard(t.items[r.i].Type)
}

func isPromptRow(t *transcript, i int) bool {
	r := t.rows[i]
	return r.kind == rowItem && t.items[r.i].Type == harness.ItemUser
}

// jumpLines moves the line cursor to the first line with text of the next
// row after it that is such a row (forward), or of the one before it: the
// row it is in counts as before it while the cursor is below that line,
// so [ in a card's body goes to its header. A selection being extended
// extends to there. With no such row the cursor stays.
func (m *Model) jumpLines(is func(t *transcript, i int) bool, forward bool) {
	w, _, ok := m.transcriptView()
	l := &m.lines
	i := m.rowIndex(l.key)
	if !ok || i < 0 {
		return
	}
	to := -1
	if forward {
		for j := i + 1; j < m.tr.Len() && to < 0; j++ {
			if is(m.tr, j) {
				to = j
			}
		}
	} else {
		if is(m.tr, i) && l.line > m.firstLine(i, w) {
			to = i
		}
		for j := i - 1; j >= 0 && to < 0; j-- {
			if is(m.tr, j) {
				to = j
			}
		}
	}
	if to < 0 {
		m.selectLines()
		return
	}
	line := m.firstLine(to, w)
	l.key, l.line = m.tr.Key(to), line
	m.selectLines()
	m.showLine(to, line)
}

// firstLine is the first line with text of transcript row i at width w:
// a message of the user starts with a blank line over its band.
func (m *Model) firstLine(i, w int) int {
	h := min(m.rowHeight(i, w), maxSkip)
	for line := range h {
		if m.rowText(i, line) != "" {
			return line
		}
	}
	return 0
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
// was extended, and puts it in the register of the composer (vim.go) for
// p, as whole lines, which the line cursor always takes, one row as
// well as more; the cursor stays, back on its line alone.
func (m *Model) copyLines() tea.Cmd {
	text := m.p.SelectedTextUpTo(proto.MaxClip)
	if strings.TrimSpace(text) != "" {
		m.vim.reg = strings.TrimSuffix(m.comp.clean(text), "\n") + "\n"
		m.vim.regLines = true
	}
	m.lines.extend = false
	m.selectLines()
	m.dirty = true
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
// covers and scrolls it into view. It reports whether a panel scrolled
// under the cursor where the cursor did not move (stepLines).
func (m *Model) moveLines(n, dir int) bool {
	w, _, ok := m.transcriptView()
	l := &m.lines
	i := m.rowIndex(l.key)
	if !ok || i < 0 {
		m.leaveLines()
		return false
	}
	i, line, scrolled := m.stepLines(i, l.line, n, w)
	for _, d := range []int{dir, -dir} {
		if d == 0 {
			continue
		}
		j, ln := i, line
		// A blank line of a panel is a line of what it shows: the cursor
		// stops on it, as the panel scrolls under it.
		for k := 0; k < maxSkip && m.rowText(j, ln) == "" && m.panelAt(j, ln, w) == nil; k++ {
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
	return scrolled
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

// keepLines keeps the line cursor on a row once the rows changed under
// it: when its row went (a step that a newer message of the agent folded
// away, an item a resync dropped), it goes onto the fold line of its
// turn, else onto the last row, so the transcript keeps the keys.
func (m *Model) keepLines() {
	l := &m.lines
	if !l.on || m.rowIndex(l.key) >= 0 {
		return
	}
	if f := m.tr.foldOf(l.key); f != "" && m.rowIndex(keyFold+f) >= 0 {
		l.key, l.line = keyFold+f, 0
	} else if n := m.tr.Len(); n > 0 {
		l.key, l.line = m.tr.Key(n-1), 0
	} else {
		m.leaveLines()
		return
	}
	m.selectLines()
	m.dirty = true
}

// rowPanel is a capped panel of a transcript row (the output of a
// command, the diff of a file), and the lines of the row it takes.
type rowPanel struct {
	pn   *widget.Panel
	y, h int
}

// panelsOf are the capped panels of transcript row i laid out w wide.
func (m *Model) panelsOf(i, w int) []rowPanel {
	el := m.tr.Element(i)
	rects := m.p.Layout(el, w, -1).Rects()
	var out []rowPanel
	var walk func(e *widget.Element)
	walk = func(e *widget.Element) {
		if e == nil {
			return
		}
		if e.Panel != nil && e.Key != "" {
			if r, ok := rects[e.Key]; ok && r.H > 0 {
				out = append(out, rowPanel{pn: e.Panel, y: r.Y, h: r.H})
			}
			return
		}
		for _, c := range e.Children {
			walk(c)
		}
	}
	walk(el)
	return out
}

// panelAt is the capped panel that line of transcript row i, laid out w
// wide, lies in; nil for none.
func (m *Model) panelAt(i, line, w int) *rowPanel {
	for _, p := range m.panelsOf(i, w) {
		if line >= p.y && line < p.y+p.h {
			return &p
		}
	}
	return nil
}

// stepLines moves n lines from line of transcript row i as stepRows does,
// but through the capped panels on its way, so that the keys read a panel
// end to end: the panel the cursor is in scrolls before the cursor leaves
// it past its edge, and one it comes into shows its first lines when it
// comes from above, its last from below. scrolled says that a panel
// scrolled under the cursor.
func (m *Model) stepLines(i, line, n, w int) (int, int, bool) {
	scrolled := false
	for ; n != 0; n -= sign(n) {
		d := sign(n)
		p := m.panelAt(i, line, w)
		if p != nil {
			top, total, view := p.pn.Position()
			if d > 0 && line == p.y+p.h-1 && top < total-view || d < 0 && line == p.y && top > 0 {
				p.pn.ScrollBy(d)
				m.dirty, scrolled = true, true
				continue
			}
		}
		ni, nl := m.stepRows(i, line, d, w)
		if ni == i && nl == line {
			break
		}
		if q := m.panelAt(ni, nl, w); q != nil && (p == nil || q.pn != p.pn) {
			_, total, _ := q.pn.Position()
			q.pn.ScrollBy(-d * total)
			m.dirty = true
		}
		i, line = ni, nl
	}
	return i, line, scrolled
}

// paintCursorRow paints the whole row of the line cursor in the selection
// face, from the transcript's left edge to its right, while the cursor
// marks one row and no selection is being extended. The painter's
// selection takes only the text of that row, which on a row of separate
// pieces (a workflow's agent row, a card's header) leaves gaps between
// them; a cursor reads as one bar.
func (m *Model) paintCursorRow() {
	if !m.lines.on || m.lines.extend || m.canvas == nil {
		return
	}
	r, ok := m.p.Rect(keyTranscript)
	if !ok {
		return
	}
	for _, v := range m.scroll.Visible() {
		if v.Key != m.lines.key {
			continue
		}
		y := r.Y + v.Y + m.lines.line
		if y < r.Y || y >= r.Y+r.H {
			return
		}
		face := widget.RoleStyle(m.theme, ui.RoleInk, ui.GroundSelection)
		m.canvas.Restyle(screen.Rect{X: r.X, Y: y, W: r.W, H: 1}, func(s screen.Style) screen.Style {
			if s.Attrs&screen.Reverse != 0 {
				return s // a search's mark, drawn in reverse video, keeps its look
			}
			if face.Bg.Kind != 0 {
				s.Bg = face.Bg
				return s
			}
			// The palette tier's face is reverse video of the ink: a piece
			// drawn in a colour of its own takes the ink too, so the bar is
			// one colour.
			s.Fg = face.Fg
			s.Attrs |= face.Attrs
			return s
		})
		return
	}
}
