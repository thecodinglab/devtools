package tui

import (
	"context"
	"errors"
	"slices"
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

// Entering a subagent or a workflow: the view of what an agent of the
// conversation did, shown in place of the conversation as a child of
// devtools is (sidebar.go), read-only. The card of a subagent item whose
// agent has an id, in a view whose conversation reads agents
// (conv.AgentReader), has an open affordance at the right end of its
// header; a click on it, enter (or l, or o) on the card in the line
// cursor, and enter (or l) on the agent's row of the agents' list
// (ctrl+t) open the agent's view.
// The view reads the agent's transcript on demand (agentconv.go), on a
// goroutine of the top view's background group, bounded by attachWait as
// an attach is, and shows it once the first read has answered: one open
// is pending at a time, and esc cancels it, as it cancels an attach. Going
// back gives the keys to where the view was opened from (backFromChild):
// the agents' list with the agent's row chosen, or the line cursor on
// the agent's card, or, from a view of an agent, on its row there.
//
// The view is a nested Model of the transcript, with the transcript, the
// cards, the line cursor and the search of any conversation, but no
// composer and no status bar: a bar in their place says how the agent
// stands (running, how many tools, how long; how it ended). The view
// opens in the transcript's normal mode, the line cursor on its first
// row (on the first agent of a workflow's overview), so that j, k and
// enter work at once. Nothing typed or pasted there reaches anything: the
// agent takes no message. x pressed twice stops the agent of a view the
// conversation itself opened (agentstop.go), where its harness can stop
// one agent; ctrl+c stops nothing there. Its header is a breadcrumb of the views above it, the
// top's first, then the agent's title; while a view above it waits for an
// answer it says so in the warning colour, since that view's card is not
// on screen. esc and h go back one level, unless the view has something
// open that takes esc first (holdsEsc); left and right show the agent before
// or after it among its siblings (the other agents the view above can
// open, in the order of its transcript) in its place. Leaving closes the
// agent's conversation, never the conversation it was read from.
//
// The view of a workflow is its overview: a row for each phase, with its
// state and how many of its agents ended, and the agents under it, each a
// card with its label, its type and its model, how many tools it called
// and how long it ran; enter on one in the line cursor, or a click on its
// open affordance, opens that agent's transcript in turn, one level
// deeper. So does the card of a subagent in an agent's transcript, whose
// Run.ID names the agent it started, of a kind a harness reads there
// (readable: a codex thread's is not): its view reads the item of the top
// conversation the chain started from again, for that agent, at any
// depth (agentconv.go). The breadcrumb grows with each level, and esc
// takes one off.

// agentView is what the nested Model of an agent's view keeps of it: the
// agent's conversation, the item of the view above it opened from, that
// item's latest snapshot, and its place among its siblings, which the view
// above hands down at every frame (handDown).
type agentView struct {
	ac      *agentConv
	from    string
	card    harness.Item
	pos, of int  // 1-based; of is 0 when the agent has no sibling
	cursor  bool // the line cursor is still to be put on the first row (roCursor)
}

// agentTarget returns what opens the view of the agent of it: the reader
// of the top conversation, the item of that conversation the chain of
// views starts from, and the agent below that item's it names. ok is
// false for an item whose agent no harness reads there (readable), and in
// a view whose conversation reads no agents. In an agent's view, a
// workflow's overview or a transcript, a subagent's card reads the top
// item again, for its agent (harness.AgentTranscripts' sub), at any depth.
func (m *Model) agentTarget(it harness.Item) (r conv.AgentReader, item, sub string, ok bool) {
	if m.conv == nil {
		return nil, "", "", false
	}
	if a, isAgent := m.conv.(*agentConv); isAgent {
		if !readable(it, true) {
			return nil, "", "", false
		}
		return a.r, a.item, it.Run.ID, true
	}
	r, ok = m.conv.(conv.AgentReader)
	if !ok || !readable(it, false) {
		return nil, "", "", false
	}
	return r, it.ID, "", true
}

// readable reports whether a harness reads the agent of the item it: a
// subagent with an agent id, and, below the item a chain of views starts
// from (below), one of the kind a harness reads there as sub: a claude
// agent (harness.AgentTask), a workflow's agent too. A workflow started
// below another agent is not, nor is a codex child thread, since codex
// reads no agent below its thread's (harness.AgentTranscripts): their
// cards open and close, but open no view. The open affordance of a card
// (canOpen), enter in the line cursor, left and right among the siblings
// and the agents' list all ask this.
func readable(it harness.Item, below bool) bool {
	return it.Type == harness.ItemSubagent && it.Run.ID != "" && (!below || it.Run.Kind == harness.AgentTask)
}

// openable reports whether the item id opens the view of its agent, or the
// conversation it spawned.
func (m *Model) openable(id string) bool {
	it, ok := m.st.Find(id)
	if !ok {
		return false
	}
	if spawnedID(it) != "" {
		return m.o.Attach != nil
	}
	_, _, _, ok = m.agentTarget(it)
	return ok
}

// openAgent opens the view of the agent of the item id: its first read
// runs on a goroutine of the background group, bounded by attachWait, and
// its answer comes back as an attachedMsg, the one attach pending. swap
// replaces the agent's view shown (a sibling); otherwise nothing opens
// while a child is shown. The item of a spawn opens the conversation it
// spawned instead (attachChild).
func (m *Model) openAgent(id string, swap bool) tea.Cmd {
	it, ok := m.st.Find(id)
	if !ok || m.child != nil && !swap || m.child == nil && swap {
		return nil
	}
	if child := spawnedID(it); child != "" {
		return m.attachChild(child, id)
	}
	r, item, sub, ok := m.agentTarget(it)
	if !ok {
		return nil
	}
	m.cancelAttach()
	m.attachSeq++
	actx, cancel := context.WithTimeout(m.ctx, attachWait)
	m.attachCancel = cancel
	m.dirty = true
	seq, bg, conns, ctx := m.attachSeq, m.bg, m.conns, m.ctx
	return func() tea.Msg {
		defer cancel()
		if !bg.enter() {
			return nil
		}
		defer bg.leave()
		a := newAgentConv(ctx, r, item, sub, it)
		a.load(actx)
		if !conns.add(a) {
			a.Close()
			return nil
		}
		a.start(bg)
		return attachedMsg{seq: seq, id: id, conv: a, swap: swap}
	}
}

// showAgent shows the agent's conversation a, opened from the item id, in
// place: a nested Model of it, read-only, of the parent's size, look and
// clock, without children of devtools. A sibling's view replaces the one
// shown.
func (m *Model) showAgent(id string, a *agentConv) tea.Cmd {
	back := m.focusNow(id)
	if m.child != nil {
		back = m.child.back
		m.leaveChild()
	}
	o := Options{Conv: a, Env: m.o.Env, Context: m.ctx, Now: m.now, Place: m.o.Place, Clipboard: m.o.Clipboard,
		SaveImage: m.o.SaveImage, InPane: m.o.InPane, PaneGraphics: m.o.PaneGraphics, imgs: m.imgs}
	cm := New(o, m.look, m.theme)
	cm.nested = true
	cm.parent = m.titleShown()
	cm.ro = &agentView{ac: a, from: id, cursor: true}
	cm.tr.agents, cm.tr.below, cm.tr.overview = true, true, a.overview
	cm.tr.sync(&cm.st) // again, as an overview: its agents go under their phases
	cm.bg, cm.conns = m.bg, m.conns
	if m.mode2027 {
		cm.mode2027, cm.p.Mode2027, cm.styles.mode2027 = true, true, true
	}
	if m.pace == nil {
		cm.pace, cm.ticking = nil, true
	}
	cm.w, cm.h = m.w, m.h
	m.handDown(cm, id)
	m.childGen++
	m.child = &childView{gen: m.childGen, id: id, conv: a, m: cm, back: back}
	m.side.focused, m.side.overlay, m.strip.focused = false, false, false
	m.dirty = true
	return m.wrapChild(m.childGen, tea.Batch(cm.waitEvents(), cm.ensureTick()))
}

// settleCard has this agent's view read its transcript once more, after
// its reads stopped, when the agent's view cv left had read the end of
// its agent while the card it was opened from still runs here: an agent
// launched in the background, whose end the last read did not see yet.
func (m *Model) settleCard(cv *childView) {
	pa, ok := m.conv.(*agentConv)
	a, isAgent := cv.conv.(*agentConv)
	if !ok || !isAgent || a.endedState() == "" {
		return
	}
	if it, found := m.st.Find(cv.id); found && it.State == harness.ItemRunning {
		pa.refresh(m.bg)
	}
}

// handDown gives the nested Model c, shown from the item id, what it
// shows of the views above it: their titles, whether one of them waits
// for an answer, and, for an agent's view, the item's latest snapshot and
// its place among its siblings. What changed makes c paint again.
func (m *Model) handDown(c *Model, id string) {
	crumbs := m.crumbsBelow()
	if !slices.Equal(c.crumbs, crumbs) {
		c.crumbs, c.dirty = crumbs, true
	}
	if w := m.waits(); w != c.waiting {
		c.waiting, c.dirty = w, true
	}
	ro := c.ro
	if ro == nil {
		return
	}
	if it, ok := m.st.Find(id); ok && (it.ID != ro.card.ID || !sameItem(it, ro.card)) {
		ro.card, c.dirty = it, true
	}
	if ro.card.ID != "" && ro.card.State != "" && ro.card.State != harness.ItemRunning {
		// The card has ended: the agent writes no more, whatever its
		// storage says; the reads end after one more.
		ro.ac.finish()
	}
	ids := m.siblings()
	pos, of := slices.Index(ids, id)+1, len(ids)
	if pos == 0 || of < 2 {
		pos, of = 0, 0
	}
	if pos != ro.pos || of != ro.of {
		ro.pos, ro.of, c.dirty = pos, of, true
	}
}

// waits reports whether this view or one above it waits for an answer.
func (m *Model) waits() bool {
	return m.waiting || len(m.openRequests()) > 0 && !m.ended
}

// crumbsBelow are the titles a view shown in place of this one has above
// it: those above this one, then its own.
func (m *Model) crumbsBelow() []string {
	title := m.titleShown()
	if strings.TrimSpace(title) == "" {
		title = ui.AI("untitled")
	}
	return append(slices.Clone(m.crumbs), title)
}

// siblings are the ids of the items whose agents the view opens, in the
// order of its transcript: the agents among which left and right move.
func (m *Model) siblings() []string {
	var ids []string
	for _, it := range m.st.Items {
		if _, _, _, ok := m.agentTarget(it); ok {
			ids = append(ids, it.ID)
		}
	}
	return ids
}

// sibling shows the agent dir places after the one shown (before it for a
// negative dir) in its place; nothing past the first or the last.
func (m *Model) sibling(dir int) tea.Cmd {
	ids := m.siblings()
	i := slices.Index(ids, m.child.id)
	if j := i + dir; i >= 0 && j >= 0 && j < len(ids) {
		return m.openAgent(ids[j], true)
	}
	return nil
}

// readOnlyKey handles a key of an agent's view that nothing open took,
// which has no line cursor (it has no row yet, or a click took the cursor
// away): the cursor comes back, on the last row shown, and takes the key.
// Nothing is typed, sent or interrupted there.
func (m *Model) readOnlyKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	if m.lines.on {
		return nil
	}
	m.enterLines()
	if !m.lines.on {
		return nil
	}
	cmd, _ := m.lineKey(act, msg)
	return cmd
}

// roCursor puts the line cursor of an agent's view on its first row once
// it has one: on the first agent of a workflow's overview, else on the
// first line with text, the transcript scrolled to its top.
func (m *Model) roCursor() {
	if m.ro == nil || !m.ro.cursor || m.w <= 0 || m.h <= 0 || m.tr.Len() == 0 || len(m.st.Items) == 0 {
		return
	}
	m.ro.cursor = false
	if m.lines.on {
		return
	}
	m.scroll.ScrollToTop()
	m.render()
	w, _, ok := m.transcriptView()
	if !ok {
		return
	}
	at := -1
	if m.tr.overview {
		for i := range m.tr.Len() {
			if r := m.tr.rows[i]; r.kind == rowItem && m.openable(m.tr.items[r.i].ID) {
				at = i
				break
			}
		}
	}
	if at < 0 {
		m.lines = lineMode{on: true, key: m.tr.Key(0)}
		m.moveLines(0, 1)
		m.dirty = true
		return
	}
	m.lines = lineMode{on: true, key: m.tr.Key(at), line: m.firstLine(at, w)}
	m.selectLines()
	m.showLine(at, m.lines.line)
	m.dirty = true
}

// elapsed is how long an item ran, or runs so far: the host's start of a
// running item, else when the view first saw it, and the heartbeat's
// duration when that is longer.
func (m *Model) elapsed(it harness.Item) time.Duration {
	d := it.Duration
	if it.State != harness.ItemRunning {
		return d
	}
	since := it.Started
	if e := m.tr.entries[it.ID]; since.IsZero() && e != nil {
		since = e.since
	}
	if !since.IsZero() {
		d = max(d, m.now().Sub(since))
	}
	return d
}

// agentLook is the mark of an agent's state, its style and its word.
func agentLook(s harness.ItemState, st *styles) (string, screen.Style, string) {
	switch s {
	case harness.ItemRunning:
		return st.theme.Glyph(ui.GlyphWorking), st.accent, ui.AI("agent-running")
	case harness.ItemDone:
		return st.theme.Glyph(ui.GlyphDone), st.accent, ui.AI("agent-done")
	case harness.ItemFailed:
		return st.theme.Glyph(ui.GlyphFailed), st.err, ui.AI("agent-failed")
	}
	return st.theme.Glyph(ui.GlyphIdle), st.warning, ui.AI("agent-interrupted")
}

// agentCard is the card an agent's view was opened from as its bar tells
// it: the item's latest snapshot, but ended as the agent's own transcript
// tells once that says it ended while the card still runs. The view above
// may have read its transcript for the last time while the agent ran (one
// launched in the background by an agent that has ended), and its card
// would run on there after this view's reads have stopped.
func (m *Model) agentCard() harness.Item {
	card := m.ro.card
	if card.State == harness.ItemRunning {
		if s := m.ro.ac.endedState(); s != "" {
			card.State = s
		}
	}
	return card
}

// agentRuns reports whether this is an agent's view whose agent runs, as
// its bar tells it (agentCard).
func (m *Model) agentRuns() bool {
	return m.ro != nil && m.agentCard().State == harness.ItemRunning
}

// agentState is what the bar of an agent's view says of it, from the card
// it was opened from (agentCard), or the transcript's state before the
// card is known: its state, the tools it called and how long it ran, or
// how it ended.
func (m *Model) agentState() (string, screen.Style, string) {
	st := m.styles
	card := m.agentCard()
	state := card.State
	if card.ID == "" {
		state = harness.ItemDone
		if m.st.Status == conv.Working {
			state = harness.ItemRunning
		}
	}
	glyph, style, word := agentLook(state, st)
	tools := card.Run.Tools
	if tools == 0 && !m.ro.ac.overview {
		for _, it := range m.st.Items {
			if isCard(it.Type) && it.Type != harness.ItemReasoning {
				tools++
			}
		}
	}
	d := m.elapsed(card).Round(time.Second)
	var parts []string
	switch state {
	case harness.ItemRunning:
		parts = append(parts, word)
		if tools > 0 {
			parts = append(parts, ui.AI("agent-tools", strconv.Itoa(tools)))
		}
		if d > 0 {
			parts = append(parts, ui.AIDuration(d))
		}
	case harness.ItemDone:
		if d > 0 {
			word = ui.AI("agent-done-in", ui.AIDuration(d))
		}
		parts = append(parts, word)
		if tools > 0 {
			parts = append(parts, ui.AI("agent-tools", strconv.Itoa(tools)))
		}
	case harness.ItemFailed:
		if e := firstLine(card.Err); e != "" {
			word = ui.AI("agent-failed-with", e)
		}
		parts = append(parts, word)
	default:
		parts = append(parts, word)
	}
	return glyph, style, strings.Join(parts, " "+st.theme.Glyph(ui.GlyphPad)+" ")
}

// agentBar is the bar of an agent's view in place of the composer and the
// status bar: the agent's state on the band of the raised ground, a rule
// over it where the theme has none.
func (m *Model) agentBar() *widget.Element {
	st := m.styles
	band := st.userGround
	band.Link = ""
	on := func(s screen.Style) screen.Style {
		if band.Bg.Kind != 0 {
			s.Bg = band.Bg
		}
		return s
	}
	glyph, style, words := m.agentState()
	state := widget.Label(words, on(style))
	state.W = widget.Fill(1)
	state.Truncate = true
	row := widget.RowOf(gutter(glyph, on(style)), state)
	row.Style = band
	row.H = widget.Fixed(1)
	over := &widget.Element{H: widget.Fixed(1)}
	if band.Bg.Kind == 0 {
		over = ruleElement(st)
		over.Pad = widget.Insets{}
	}
	box := widget.Col(over, row)
	box.Key = keyAgentBar
	box.Pad = widget.PadXY(1, 0)
	box.H = widget.Fixed(2)
	return box
}

// agentNote is what an agent's view says in place of a transcript that
// has no item: why none could be read, or that there is none yet; "" when
// it has items or nothing was read yet.
func (m *Model) agentNote() string {
	if len(m.st.Items) > 0 {
		return ""
	}
	err, read := m.ro.ac.status()
	switch {
	case errors.Is(err, harness.ErrNoTranscript):
		return ui.AI("agent-missing")
	case errors.Is(err, errors.ErrUnsupported):
		return ui.AI("agent-unsupported")
	case err != nil && !read:
		return ui.AI("agent-unreadable", err.Error())
	case m.ro.ac.overview:
		return ui.AI("workflow-empty")
	}
	return ui.AI("agent-empty")
}

// noteElement is the transcript's place holding a note alone: the note in
// muted, in the middle of the column, a third of the way down.
func (m *Model) noteElement(note string) *widget.Element {
	l := widget.Label(note, m.styles.muted)
	l.Truncate = true
	row := widget.RowOf(l)
	row.Justify = widget.AlignCenter
	top := &widget.Element{H: widget.Fixed(max(m.h/3-2, 0))}
	el := widget.Col(top, row, &widget.Element{H: widget.Fill(1)})
	el.Key = keyTranscript
	el.H = widget.Fill(1)
	el.Pad = widget.PadXY(1, 0)
	return el
}

// agentHeader is the line over an agent's view: the breadcrumb of the
// views above it, the top's first, muted, and the agent's title, strong,
// the prompt mark between them; past the width the root and the last two
// are kept with an ellipsis between, and the rest is cut. At its right
// end the warning that a view above waits for an answer, and the agent's
// place among its siblings.
func (m *Model) agentHeader() *widget.Element {
	st := m.styles
	name := m.st.Title
	if strings.TrimSpace(name) == "" {
		name = agentTitle(m.ro.card)
	}
	segs := append(slices.Clone(m.crumbs), name)
	var right []widget.Span
	if m.waiting {
		right = append(right, widget.Span{Text: ui.AI("needs-you"), Style: st.warning})
	}
	if m.ro.of > 0 {
		if len(right) > 0 {
			right = append(right, widget.Span{Text: "   ", Style: st.comment})
		}
		right = append(right, widget.Span{Text: ui.AI("agent-of", strconv.Itoa(m.ro.pos), strconv.Itoa(m.ro.of)), Style: st.comment})
	}
	rw := 0
	for _, s := range right {
		rw += ui.Width(s.Text)
	}
	sep := " " + st.theme.Glyph(ui.GlyphPrompt) + " "
	avail := m.w - 2 - rw - min(rw, 2)
	width := func(segs []string) int {
		n := 0
		for i, s := range segs {
			if i > 0 {
				n += ui.Width(sep)
			}
			n += ui.Width(oneLineTitle(s))
		}
		return n
	}
	if len(segs) > 3 && width(segs) > avail {
		segs = []string{segs[0], st.theme.Glyph(ui.GlyphEllipsis), segs[len(segs)-2], segs[len(segs)-1]}
	}
	var spans []widget.Span
	for i, s := range segs {
		if i > 0 {
			spans = append(spans, widget.Span{Text: sep, Style: st.comment})
		}
		style := st.muted
		if i == len(segs)-1 {
			style = st.strong
		}
		spans = append(spans, widget.Span{Text: oneLineTitle(s), Style: style})
	}
	left := &widget.Element{Spans: spans, Truncate: true, W: widget.Fill(1), H: widget.Fixed(1)}
	row := widget.RowOf(left)
	if len(right) > 0 {
		row.Children = append(row.Children, &widget.Element{Spans: right, H: widget.Fixed(1), W: widget.Fixed(rw + 2), Pad: widget.Insets{Left: 2}})
	}
	row.Key = keyChildHeader
	row.H = widget.Fixed(1)
	row.Pad = widget.PadXY(1, 0)
	return row
}

// oneLineTitle is a title on one line: its control characters and line
// breaks as spaces.
func oneLineTitle(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

// phaseElement is the row of a phase in a workflow's overview: its state
// (a spinner while one of its agents runs), its title in bold strong, and
// how many of its agents ended, of all, in comment.
func (t *transcript) phaseElement(e *entry) *widget.Element {
	st := t.st
	it := e.item
	glyph, style := st.theme.Glyph(ui.GlyphIdle), st.comment
	if it.State != "" {
		glyph, style = t.stateGlyph(it.State)
	}
	title := st.strong
	title.Attrs |= screen.Bold
	name := widget.Label(firstLine(it.Text), title)
	count := widget.Label(it.Result, st.comment)
	count.Pad = widget.Insets{Left: 2}
	if it.Result != "" {
		// A long title is cut, not the count.
		count.W = widget.Fixed(2 + ui.Width(it.Result))
	}
	row := widget.RowOf(st.markCol(glyph, style, screen.Style{}), name, count)
	row.Animating = it.State == harness.ItemRunning
	out := widget.Col(row)
	out.Pad = widget.Insets{Top: 1}
	return out
}

// listAgents takes the subagent items of the state for the agents' list
// of the sidebar: those that run first, then those that ended, the newest
// first in each; the choice of the sidebar stays on its row (by id).
func (m *Model) listAgents() {
	var running, ended []harness.Item
	for i := len(m.st.Items) - 1; i >= 0; i-- {
		it := m.st.Items[i]
		if it.Type != harness.ItemSubagent {
			continue
		}
		if it.State == harness.ItemRunning {
			running = append(running, it)
		} else {
			ended = append(ended, it)
		}
	}
	agents := append(running, ended...)
	if len(agents) != len(m.agents) || !slices.EqualFunc(agents, m.agents, func(a, b harness.Item) bool { return a.ID == b.ID && sameItem(a, b) }) {
		m.agents = agents
		m.dirty = true
	}
	m.side.sel = m.sideIndex(m.side.selID, m.side.sel)
	m.syncSidebar()
	m.syncStrip()
}

// agentRow is the row of agent i of the sidebar's list: the mark of the
// chosen one, the agent's state and its title, then its state's word, what
// it does now (while it runs) or the tools it called, and how long it ran,
// each line cut to the sidebar; the chosen one on the raised ground.
func (m *Model) agentRow(i int, on bool, st *styles) *widget.Element {
	it := m.agents[i]
	bar, title := " ", st.ink
	if on {
		bar, title = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(1)
	glyph, style, word := agentLook(it.State, st)
	mark := widget.Label(glyph, style)
	mark.W = widget.Fixed(2)
	t := widget.Label(agentTitle(it), title)
	t.W = widget.Fill(1)
	t.Truncate = true
	if m.agentStops(it) {
		word, style = ui.AI("agent-stops"), st.warning
	}
	spans := []widget.Span{{Text: word, Style: style}}
	what := ""
	switch {
	case it.State == harness.ItemRunning && firstLine(it.Run.Last) != "":
		what = firstLine(it.Run.Last)
	case it.Run.Tools > 0:
		what = ui.AI("agent-tools", strconv.Itoa(it.Run.Tools))
	}
	if d := m.elapsed(it).Round(time.Second); d > 0 {
		spans = append(spans, widget.Span{Text: "  " + ui.AIDuration(d), Style: st.comment})
	}
	if what != "" {
		spans = append(spans, widget.Span{Text: "  " + what, Style: st.comment})
	}
	status := &widget.Element{Spans: spans, Truncate: true, W: widget.Fill(1)}
	pad := widget.Label(" ", st.muted)
	pad.W = widget.Fixed(3)
	row := widget.Col(widget.RowOf(lead, mark, t), widget.RowOf(pad, status))
	st.selectRow(row, on)
	row.Key = keySideAgentRow + strconv.Itoa(i)
	return row
}

// agentRowOf returns the index of the sidebar's agent a key of the hit
// map names.
func agentRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keySideAgentRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// openSideAgent opens the view of agent i of the sidebar's list; an agent
// the view cannot open is scrolled to instead, its card in the transcript,
// and the list gives the keys back.
func (m *Model) openSideAgent(i int) tea.Cmd {
	if i < 0 || i >= len(m.agents) || m.child != nil {
		return nil
	}
	m.side.sel = i
	m.syncSidebar()
	m.dirty = true
	id := m.agents[i].ID
	if m.openable(id) {
		return m.openAgent(id, false)
	}
	m.side.focused, m.side.overlay = false, false
	m.scroll.ScrollTo(id)
	return nil
}

// sideRows is the number of rows of the sidebar's list: the agents, then
// the children.
func (m *Model) sideRows() int { return len(m.agents) + len(m.children) }

// sideRowID is the id the choice of row i keeps: the agent's item id after
// keySideAgentRow, the child's conversation id.
func (m *Model) sideRowID(i int) string {
	if i < len(m.agents) {
		return keySideAgentRow + m.agents[i].ID
	}
	return m.children[i-len(m.agents)].ID
}

// sideIndex is the row whose id is id, else def kept within the rows.
func (m *Model) sideIndex(id string, def int) int {
	for i := range m.sideRows() {
		if m.sideRowID(i) == id {
			return i
		}
	}
	return min(max(def, 0), max(m.sideRows()-1, 0))
}

// openSideRow opens row i of the sidebar's list: an agent's view or a
// child.
func (m *Model) openSideRow(i int) tea.Cmd {
	if i < len(m.agents) {
		return m.openSideAgent(i)
	}
	return m.openChild(i - len(m.agents))
}

// sideList is the rows of the sidebar's list that fit lines lines, around
// the chosen one while the list has the keys: the agents under their
// heading, then the children under theirs, and a line that counts the
// rows left out. It returns the lines they take.
func (m *Model) sideList(lines int, st *styles) ([]*widget.Element, int) {
	na, nc := len(m.agents), len(m.children)
	heading := st.strong
	heading.Attrs |= screen.Bold
	blank := func() *widget.Element { return &widget.Element{H: widget.Fixed(1)} }
	heads := 2
	if nc > 0 {
		heads += 3
	}
	listed := na + max(m.childrenListed, nc)
	fit := max((lines-heads)/2, 1)
	if listed > fit {
		fit = max((lines-heads-1)/2, 1)
	}
	first := 0
	if m.side.focused {
		first = max(m.side.sel-fit+1, 0)
	}
	last := min(first+fit, na+nc)
	out := []*widget.Element{widget.Label(ui.AI("agents-title"), heading), blank()}
	used := 2
	for i := first; i < min(last, na); i++ {
		out = append(out, m.agentRow(i, m.side.focused && i == m.side.sel, st))
		used += 2
	}
	if nc > 0 {
		out = append(out, blank(), widget.Label(ui.AI("children-title"), heading), blank())
		used += 3
		for i := max(first, na); i < last; i++ {
			out = append(out, m.childRow(i-na, m.side.focused && i == m.side.sel, st))
			used += 2
		}
	}
	if more := listed - (last - first); more > 0 {
		out = append(out, widget.Label(ui.AI("children-more", strconv.Itoa(more)), st.comment))
		used++
	}
	return out, used
}

// agentsOverlay is the list of the agents and the children in the middle
// of a screen too narrow for the sidebar: across the whole reading column,
// so that no line of the transcript shows cut beside it, as high as its
// rows, less than the screen.
func (m *Model) agentsOverlay() widget.Overlay {
	st := m.styles
	width := max(m.mainWidth(), 1)
	rows, used := m.sideList(max(m.h-4-2, 3), st)
	col := widget.Col(rows...)
	col.Key = keyAgents
	col.Border = widget.BorderRounded
	col.BorderStyle = st.comment
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(width)
	col.H = widget.Fixed(used + 2)
	return widget.Overlay{El: col, Modal: true}
}

// agentsClick handles a press while the overlay of the agents is open: a
// row opens, a press outside closes it.
func (m *Model) agentsClick(res widget.Result) tea.Cmd {
	if res.Outside {
		m.side.overlay, m.side.focused, m.dirty = false, false, true
		return nil
	}
	if i, ok := agentRowOf(res.Target); ok {
		return m.openSideAgent(i)
	}
	if i, ok := sideRowOf(res.Target); ok {
		return m.openChild(i)
	}
	return nil
}
