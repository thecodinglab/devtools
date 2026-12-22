package tui

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The running agents over the composer. While subagents or workflows of
// the conversation run, whether in the turn, in the background or after
// the turn that started them has ended, they are listed above the
// composer, one line each: the mark of a running agent, its title, what
// it does now, and how long it has run; at most maxStripRows rows, the
// last of them a count of the rest when more run. The conversations this
// one spawned are listed with them while they work or wait on a question
// (spawned.go): those that wait first, since they need the user, those
// that work last, each with its harness. An agent leaves the list when it
// ends, a spawned conversation once it is idle; the agents' list of the
// sidebar (ctrl+t) keeps them. The list is the main view's: an agent's view has its own bar
// and no composer, and a conversation that has ended shows none.
//
// ctrl+g gives the list the keys, and so does k on the first line of the
// composer in normal mode, which chooses the last row, the one next to
// the composer (goUp). j and k (up and down, tab and shift+tab) choose, gg
// and G the first and the last, enter and l open the view of the agent
// chosen (agentview.go), x pressed twice stops it (agentstop.go), esc, h
// and ctrl+g give the keys back to the composer. k on the first row goes
// on up into the transcript, and j on the last down into the composer, in
// normal mode. Going back from the agent's view gives the keys to the list
// again, its row chosen while it still runs. A click on a row opens
// its agent at once. An agent whose view cannot be opened (one no harness
// reads) is scrolled to instead, its card in the transcript.
//
// While an agent runs or a spawned conversation works the conversation
// works, whatever the harness says of its own turn: the status bar says
// working (barStatus).

// maxStripRows bounds the rows of the list, the count of the rest among
// them.
const maxStripRows = 4

// agentStrip is the state of the list: whether it has the keys, and the
// agent chosen, by index among the rows and by id, so that an agent
// starting or ending keeps the choice on its row.
type agentStrip struct {
	focused bool
	sel     int
	selID   string
}

// runningAgents are the agents of the conversation that run, the newest
// first: the head of m.agents, which lists those that run first.
func (m *Model) runningAgents() []harness.Item {
	n := 0
	for n < len(m.agents) && m.agents[n].State == harness.ItemRunning {
		n++
	}
	return m.agents[:n]
}

// stripAgent is one row of the list: an agent of the conversation, by its
// item, or a conversation it spawned.
type stripAgent struct {
	id    string // the item's, or the child's conversation id
	item  harness.Item
	child *Child // nil for an agent of the harness
}

// stripAgents are the rows of the list: the children that wait on a
// question, the running agents, and the children that work.
func (m *Model) stripAgents() []stripAgent {
	var out []stripAgent
	kids := func(blocked bool) {
		for _, c := range m.childActive(blocked) {
			out = append(out, stripAgent{id: c.ID, child: &c})
		}
	}
	kids(true)
	for _, it := range m.runningAgents() {
		out = append(out, stripAgent{id: it.ID, item: it})
	}
	kids(false)
	return out
}

// ran is how long the agent of a row has run.
func (m *Model) ran(a stripAgent) time.Duration {
	if a.child == nil {
		return m.elapsed(a.item)
	}
	if since := m.tr.kids[a.id].since; !since.IsZero() {
		return m.now().Sub(since)
	}
	return 0
}

// barStatus is the status the status bar says: working while an agent of
// the conversation runs, or one it spawned works, or a message is on its
// way to it, and the conversation is idle otherwise; working too once
// every request that blocks it was answered; its own status else.
func (m *Model) barStatus() conv.Status {
	switch {
	case m.ended:
	case m.st.Status == conv.Idle && (len(m.echoes) > 0 || len(m.runningAgents()) > 0 || len(m.childActive(false)) > 0):
		return conv.Working
	case m.st.Status == conv.Blocked && len(m.st.Requests) > 0 && len(m.openRequests()) == 0:
		return conv.Working
	}
	return m.st.Status
}

// stripShown reports whether the frame has the list: in the main view of
// a conversation that goes on, while it has a row.
func (m *Model) stripShown() bool {
	return m.ro == nil && !m.ended && len(m.stripAgents()) > 0
}

// syncStrip keeps the list's choice on the agent chosen, by id, else
// within the rows, and takes the keys from a list that is not shown.
func (m *Model) syncStrip() {
	run := m.stripAgents()
	if !m.stripShown() || m.child != nil {
		if m.strip.focused {
			m.strip.focused, m.dirty = false, true
		}
		return
	}
	sel := min(max(m.strip.sel, 0), len(run)-1)
	for i, a := range run {
		if a.id == m.strip.selID {
			sel = i
			break
		}
	}
	if sel != m.strip.sel {
		m.dirty = true
	}
	m.strip.sel, m.strip.selID = sel, run[sel].id
}

// focusStrip gives the keys to the list, the newest agent chosen unless
// one already is; it does nothing while the list is not shown.
func (m *Model) focusStrip() {
	if !m.stripShown() {
		return
	}
	m.vim.keys = ""
	m.leaveLines()
	m.side.focused, m.side.overlay = false, false
	m.strip.focused = true
	m.syncStrip()
	m.dirty = true
}

// goUp is k on the first line of the composer: to the last of the running
// agents over it while they are listed, else into the transcript.
func (m *Model) goUp() tea.Cmd {
	if !m.stripShown() {
		return m.enterLines()
	}
	run := m.stripAgents()
	m.strip.sel, m.strip.selID = len(run)-1, run[len(run)-1].id
	m.focusStrip()
	return nil
}

// stripKey handles a key while the list has the keys (the package's doc).
// ctrl+c and ctrl+d are the view's, and handled reports false for them;
// every other key does nothing.
func (m *Model) stripKey(act action, msg tea.KeyPressMsg) (cmd tea.Cmd, handled bool) {
	run := m.stripAgents()
	if act == actNone {
		keys := m.vim.keys + typed(msg)
		m.vim.keys = ""
		switch keys {
		case "g":
			m.vim.keys = keys
			return nil, true
		case "gg":
			m.strip.sel = 0
		case "G":
			m.strip.sel = len(run) - 1
		case "h":
			act = actInterrupt
		case "l":
			act = actSend
		case "x":
			if m.strip.sel >= 0 && m.strip.sel < len(run) {
				if run[m.strip.sel].child != nil {
					// A spawned conversation is no agent of the harness:
					// x has nothing to stop there.
					m.toast(ui.AI("agent-stop-child"), toastNotice)
					return nil, true
				}
				return m.stopAgentKey(run[m.strip.sel].id), true
			}
			return nil, true
		default:
			act = pickAct(act, msg)
		}
	}
	switch {
	case act == actUp && m.strip.sel <= 0:
		// Up from the first row: into the transcript.
		cmd = m.enterLines()
		m.strip.focused = !m.lines.on
		return cmd, true
	case act == actDown && m.strip.sel >= len(run)-1:
		// Down from the last row: into the composer.
		m.strip.focused = false
		m.toComposer(false)
		return nil, true
	}
	switch act {
	case actInterrupt, actAgents:
		m.cancelAttach()
		m.strip.focused = false
	case actUp, actBackTab:
		m.strip.sel = max(m.strip.sel-1, 0)
	case actDown, actTab:
		m.strip.sel = min(m.strip.sel+1, len(run)-1)
	case actSend:
		return m.openStripAgent(m.strip.sel), true
	case actQuit, actEOF:
		return nil, false
	case actNone:
	default:
		return nil, true
	}
	if m.strip.sel >= 0 && m.strip.sel < len(run) {
		m.strip.selID = run[m.strip.sel].id
	}
	m.syncStrip()
	m.dirty = true
	return nil, true
}

// openStripAgent opens the view of the agent of row i, or the spawned
// conversation; an agent the view cannot open is scrolled to instead, its
// card in the transcript, and the list gives the keys back.
func (m *Model) openStripAgent(i int) tea.Cmd {
	run := m.stripAgents()
	if i < 0 || i >= len(run) || m.child != nil {
		return nil
	}
	id := run[i].id
	m.strip.sel, m.strip.selID = i, id
	m.dirty = true
	if run[i].child != nil {
		return m.attachChild(id, "")
	}
	if m.openable(id) {
		return m.openAgent(id, false)
	}
	m.strip.focused = false
	m.scroll.ScrollTo(id)
	return nil
}

// stripWindow is the first agent shown and how many are: all of them
// when they fit maxStripRows, else one row less, for the count of the
// rest, around the agent chosen while the list has the keys.
func (m *Model) stripWindow(n int) (first, shown int) {
	if n <= maxStripRows {
		return 0, n
	}
	shown = maxStripRows - 1
	if m.strip.focused {
		first = min(max(m.strip.sel-shown+1, 0), n-shown)
	}
	return first, shown
}

// runningSecs is the sum of the whole seconds the running agents have
// run: it changes when a time their rows show does.
func (m *Model) runningSecs() int64 {
	var n int64
	for _, a := range m.stripAgents() {
		n += int64(m.ran(a) / time.Second)
	}
	return n
}

// stripElement is the list above the composer; nil while it is not shown.
func (m *Model) stripElement() *widget.Element {
	if !m.stripShown() {
		return nil
	}
	m.stripSecs = m.runningSecs()
	st := m.styles
	run := m.stripAgents()
	first, shown := m.stripWindow(len(run))
	col := widget.Col()
	for i := first; i < first+shown; i++ {
		col.Children = append(col.Children, m.stripRow(i, run[i], m.strip.focused && i == m.strip.sel))
	}
	if more := len(run) - shown; more > 0 {
		col.Children = append(col.Children, line(widget.Label(ui.AI("queue-more", itoa(more)), st.muted)))
	}
	col.Key = keyStrip
	col.Pad = widget.Insets{Left: 2, Right: 2}
	col.H = widget.Fixed(len(col.Children))
	return col
}

// stripRow is the row of agent i: its mark, its title, what it does now (a
// spawned conversation's harness, after what it needs the user for), and
// on the right how long it has run; the chosen one on the raised ground,
// its title strong.
func (m *Model) stripRow(i int, a stripAgent, on bool) *widget.Element {
	st := m.styles
	var glyph, name string
	var style screen.Style
	var what []widget.Span
	if c := a.child; c != nil {
		var word string
		glyph, word, style = statusLook(c.Status, st)
		if name = c.Title; strings.TrimSpace(name) == "" {
			name = ui.AI("untitled")
		}
		if c.Status == conv.Blocked {
			what = append(what, widget.Span{Text: "  " + word, Style: style})
		}
		what = append(what, widget.Span{Text: "  " + ui.AI("harness", string(c.Harness)), Style: st.comment})
	} else {
		glyph, style, _ = agentLook(a.item.State, st)
		name = agentTitle(a.item)
		if m.agentStops(a.item) {
			what = append(what, widget.Span{Text: "  " + ui.AI("agent-stops"), Style: st.warning})
		} else if last := oneLineText(firstLine(a.item.Run.Last)); last != "" {
			what = append(what, widget.Span{Text: "  " + last, Style: st.comment})
		}
	}
	if on {
		glyph = st.theme.Glyph(ui.GlyphSelected)
	}
	title := st.ink
	if on {
		title = st.strong
	}
	spans := append([]widget.Span{{Text: ui.Truncate(oneLineText(name), activityMax), Style: title}}, what...)
	text := &widget.Element{Spans: spans, Truncate: true, W: widget.Fill(1)}
	kids := []*widget.Element{gutter(glyph, style), text}
	if d := m.ran(a).Truncate(time.Second); d > 0 {
		e := widget.Label(ui.AIElapsed(d), st.comment)
		e.Pad = widget.Insets{Left: 2}
		kids = append(kids, e)
	}
	row := line(widget.RowOf(kids...))
	st.selectRow(row, on)
	row.Key = keyStripRow + strconv.Itoa(i)
	return row
}

// stripRowOf returns the index of the running agent a key of the hit map
// names.
func stripRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyStripRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}
