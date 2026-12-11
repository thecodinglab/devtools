package tui

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/config"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The children sidebar (section 2 of docs/ai-plan.md, "The children
// sidebar"): a parent's view lists the live conversations it spawned, each
// with its harness, its status and its title, however it was launched (a
// pane of devtools or headless). The list comes from Options.Children,
// which the view polls on a goroutine every childrenEvery while it runs,
// each poll bounded by childrenWait; the sidebar shows while the last
// poll listed at least one child and the screen is at least
// sidebarMinScreen wide, on the right of the transcript, the card and the
// composer, above the status bar.
//
// ctrl+t gives the sidebar the keys: up and down choose, enter opens the
// child chosen, esc gives the keys back to the composer, and ctrl+t again
// hides the sidebar and gives them back; ctrl+t on a hidden sidebar shows
// it again with the keys. Hidden is the user's choice and stays across
// polls, resizes and children coming and going, apart from the keys. A
// click on a row opens that child at once.
//
// Opening a child attaches to it through Options.Attach, which the CLI
// makes a remote conversation over the child's endpoint, so that tui
// itself never imports the endpoint's package, and shows it in place: a
// Model of its own, nested, with the same transcript, cards, question
// card and composer, under a header that names the child and its parent.
// A question the child asks is answered there, through the child's
// conversation. One attach is pending at a time: a second one, esc and
// ctrl+t cancel it (esc does nothing else then), and its answer, a
// conversation included, is dropped and closed when it comes, so a child
// never takes the view over after the user has backed out. esc, and
// ctrl+c or ctrl+d with an empty composer, go back to the parent and
// close the child's connection; the child goes on. A child that ends
// while it is shown says so (its status bar and composer say ended, and
// a question it asked is gone) and stays shown until esc. An attach that
// fails is a notice in the parent's view.
//
// A child shown in place has the sidebar of its own children, listed
// with the same Options.Children for its id and opened with the same
// Attach, so a grandchild's question is answered from the child's view;
// esc goes back one level at a time: it closes what the innermost view
// has open (a dialog, the sidebar's keys, a pending attach, a child of
// its own) before it leaves that view.
//
// The nested Model runs on bubbletea's goroutine like the parent's: the
// commands it returns are wrapped so that their messages come back as
// childMsg, tagged with the generation of the child they belong to, and a
// message of a child that is no longer shown is dropped, a conversation
// an attach of that child opened closed with it. The polls and attaches
// of every level run in the top view's background group, and every
// conversation an attach returns is held in the top view's connSet until
// its child is left, so that the end of the view closes a connection
// whose attach answered too late to be shown, and none outlives Run.

// childrenEvery is the interval of the polls of Options.Children.
const childrenEvery = time.Second

// childrenWait bounds one poll of Options.Children: a list that comes
// later is not taken, and the poll counts as failed. A variable for the
// tests.
var childrenWait = 5 * time.Second

// attachWait bounds an attach to a child (Options.Attach): the
// connection, the hello, ai.watch and the snapshot, which a live host
// answers at once.
const attachWait = 10 * time.Second

// maxChildren bounds the children the sidebar holds: the most spawned
// conversations live that an ai-spawn line may allow one conversation
// (config.MaxAISpawnChildren; 16 by default), so that every child a
// supported limit lets live is listed and can be chosen. A longer list,
// which no limit allows, is cut, never held whole, and the hint counts
// the children cut too.
const maxChildren = config.MaxAISpawnChildren

// sidebarMinScreen is the narrowest screen that shows the sidebar: below
// it the conversation keeps the whole width.
const sidebarMinScreen = 100

// sidebarWidth is the width of the sidebar on a screen w wide: a quarter
// of it, from 28 to 40 cells, which leaves the conversation at least 72.
func sidebarWidth(w int) int { return min(max(w/4, 28), 40) }

// Child is one live conversation the view's conversation spawned, as
// Options.Children lists it.
type Child struct {
	// ID is the child's conversation id, which Options.Attach takes.
	ID string
	// Harness is the harness the child runs on now.
	Harness harness.Name
	// Status is the child's last status: working, blocked (a question
	// waits), idle, or ended while its host stops.
	Status conv.Status
	// Title is the child's title, "" before it has one. It is foreign
	// text, drawn without its control characters.
	Title string
	// Pane is the pane of devtools the child runs in, "" when it runs
	// headless or the pane is not known.
	Pane string
}

// ChildrenFunc lists the live children of the conversation parent: the
// view's own, or that of a child shown in place. It heeds ctx, which
// bounds one poll.
type ChildrenFunc func(ctx context.Context, parent string) ([]Child, error)

// AttachFunc opens the conversation of the child with this id, for the
// view to show in place; ctx bounds the opening, not the conversation. A
// conversation it returns that is an io.Closer is closed when the view
// goes back to the parent or ends.
type AttachFunc func(ctx context.Context, id string) (conv.Conversation, error)

// childrenMsg is the result of one poll of Options.Children.
type childrenMsg struct {
	children []Child
	err      error
}

// attachedMsg is the result of an attach: the child's conversation, or
// why it could not be opened. seq tells it from the attaches before it.
type attachedMsg struct {
	seq  uint64
	id   string
	conv conv.Conversation
	err  error
}

// childMsg is a message of the nested Model of the child shown, gen the
// generation of that child.
type childMsg struct {
	gen uint64
	msg tea.Msg
}

// sidebar is the state of the sidebar: whether it has the keys, whether
// the user hid it, and the child chosen, by id, so that a poll that
// reorders the list keeps it.
type sidebar struct {
	focused bool
	hidden  bool
	sel     int
	selID   string
}

// childView is the child shown in place of the parent's conversation.
type childView struct {
	gen  uint64
	id   string
	conv conv.Conversation
	m    *Model
}

// connSet holds the conversations attaches opened that the view has not
// closed yet. Once closed it takes none: an attach that answers after the
// view's end closes its conversation itself.
type connSet struct {
	mu     sync.Mutex
	closed bool
	held   map[conv.Conversation]bool
}

// add holds c and reports true, or reports false once the set is closed.
func (s *connSet) add(c conv.Conversation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.held == nil {
		s.held = map[conv.Conversation]bool{}
	}
	s.held[c] = true
	return true
}

// drop closes c and lets go of it.
func (s *connSet) drop(c conv.Conversation) {
	s.mu.Lock()
	delete(s.held, c)
	s.mu.Unlock()
	closeConv(c)
}

// close closes every conversation held, and every one added later.
func (s *connSet) close() {
	s.mu.Lock()
	s.closed = true
	held := s.held
	s.held = nil
	s.mu.Unlock()
	for c := range held {
		closeConv(c)
	}
}

// closeConv closes c when it is an io.Closer: the connection of a remote
// conversation. The child's host goes on.
func closeConv(c conv.Conversation) {
	if cl, ok := c.(io.Closer); ok && c != nil {
		cl.Close()
	}
}

// pollChildren is the command of one poll of Options.Children after
// delay; nil without Children. It runs in the view's background group,
// which the view's end waits for, and returns nothing once the view has
// ended.
//
// A list that comes after the poll's deadline (childrenWait) is not
// taken: the poll failed with the deadline's error, however its function
// returned, so a slow state volume never shows a list older than the
// bound.
func (m *Model) pollChildren(delay time.Duration) tea.Cmd {
	f := m.o.Children
	if f == nil {
		return nil
	}
	ctx, bg, id, wait := m.ctx, m.bg, m.id, childrenWait
	return func() tea.Msg {
		if !bg.enter() {
			return nil
		}
		defer bg.leave()
		if delay > 0 {
			sleep(ctx, delay)
		}
		if ctx.Err() != nil {
			return nil
		}
		pctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		kids, err := f(pctx, id)
		if ctx.Err() != nil {
			return nil
		}
		if perr := pctx.Err(); perr != nil {
			kids, err = nil, perr
		}
		return childrenMsg{children: kids, err: err}
	}
}

// listedChildren takes a poll's children and asks for the next poll. A
// poll that failed keeps the list before it and is a notice, once until a
// poll succeeds again.
func (m *Model) listedChildren(msg childrenMsg) tea.Cmd {
	if msg.err != nil {
		if !m.childrenFailed {
			m.childrenFailed = true
			m.toast(ui.AI("children-failed", msg.err.Error()), toastError)
		}
		return m.pollChildren(childrenEvery)
	}
	m.childrenFailed = false
	kids := msg.children
	if len(kids) != m.childrenListed {
		m.childrenListed, m.dirty = len(kids), true
	}
	if len(kids) > maxChildren {
		kids = kids[:maxChildren]
	}
	if !sameChildren(kids, m.children) {
		m.children = append([]Child(nil), kids...)
		m.dirty = true
	}
	m.side.sel = 0
	for i, c := range m.children {
		if c.ID == m.side.selID {
			m.side.sel = i
		}
	}
	m.syncSidebar()
	return m.pollChildren(childrenEvery)
}

// sameChildren reports whether two lists show the same.
func sameChildren(a, b []Child) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sidebarAvailable reports whether the frame can have the sidebar: some
// child is listed, the screen is wide enough, and no child is shown in
// place.
func (m *Model) sidebarAvailable() bool {
	return len(m.children) > 0 && m.w >= sidebarMinScreen && m.child == nil
}

// sidebarShown reports whether the frame has the sidebar: it can, and the
// user has not hidden it.
func (m *Model) sidebarShown() bool {
	return m.sidebarAvailable() && !m.side.hidden
}

// syncSidebar keeps the sidebar's choice within its rows, and takes the
// keys from a sidebar that is not shown.
func (m *Model) syncSidebar() {
	if !m.sidebarShown() {
		if m.side.focused {
			m.side.focused, m.dirty = false, true
		}
		return
	}
	m.side.sel = min(max(m.side.sel, 0), len(m.children)-1)
	m.side.selID = m.children[m.side.sel].ID
}

// mainWidth is the width of the conversation beside the sidebar: the
// screen less the sidebar when it is shown.
func (m *Model) mainWidth() int {
	if m.sidebarShown() {
		return max(m.w-sidebarWidth(m.w), 1)
	}
	return m.w
}

// sidebarKey handles a key while the sidebar has the keys: up and down
// (tab and shift+tab too) choose, enter opens the child chosen, esc gives
// the keys back, and ctrl+t hides the sidebar and gives them back; both
// cancel an attach still pending. ctrl+c and ctrl+d are the view's, and
// handled reports false for them; every other key does nothing.
func (m *Model) sidebarKey(act action) (cmd tea.Cmd, handled bool) {
	switch act {
	case actInterrupt:
		m.cancelAttach()
		m.side.focused = false
	case actChildren:
		m.cancelAttach()
		m.side.focused, m.side.hidden = false, true
	case actUp, actBackTab:
		m.side.sel = max(m.side.sel-1, 0)
	case actDown, actTab:
		m.side.sel = min(m.side.sel+1, len(m.children)-1)
	case actSend:
		return m.openChild(m.side.sel), true
	case actQuit, actEOF:
		return nil, false
	default:
		return nil, true
	}
	m.syncSidebar()
	m.dirty = true
	return nil, true
}

// openChild attaches to the child of row i, through Options.Attach on a
// goroutine of the view's background group, bounded by attachWait. Its
// answer comes back as an attachedMsg. It is the one attach pending: one
// pending before it is cancelled, and cancelAttach cancels it, which
// makes its answer stale.
func (m *Model) openChild(i int) tea.Cmd {
	f := m.o.Attach
	if i < 0 || i >= len(m.children) || m.child != nil {
		return nil
	}
	m.side.sel = i
	m.syncSidebar()
	m.dirty = true
	if f == nil {
		m.toast(ui.AI("not-attached", ui.AI("no-attach")), toastNotice)
		return nil
	}
	m.cancelAttach()
	m.attachSeq++
	actx, cancel := context.WithTimeout(m.ctx, attachWait)
	m.attachCancel = cancel
	seq, id, bg, conns := m.attachSeq, m.children[i].ID, m.bg, m.conns
	return func() tea.Msg {
		defer cancel()
		if !bg.enter() {
			return nil
		}
		defer bg.leave()
		c, err := f(actx, id)
		if err != nil || c == nil {
			if err == nil {
				err = errors.New(ui.AI("no-attach"))
			}
			return attachedMsg{seq: seq, id: id, err: err}
		}
		if !conns.add(c) {
			closeConv(c)
			return nil
		}
		return attachedMsg{seq: seq, id: id, conv: c}
	}
}

// cancelAttach cancels the attach pending, if one is: its context is
// done, and its answer, whenever it comes, is stale.
func (m *Model) cancelAttach() {
	if m.attachCancel == nil {
		return
	}
	m.attachCancel()
	m.attachCancel = nil
	m.attachSeq++
}

// attached takes the answer of an attach: the child is shown in place,
// unless the answer is stale (a later attach, an attach cancelled, a
// child shown already, the view ending), whose conversation is closed
// then; a failure is a notice.
func (m *Model) attached(msg attachedMsg) tea.Cmd {
	if msg.seq != m.attachSeq || m.attachCancel == nil || m.child != nil || m.quitting {
		if msg.conv != nil {
			m.conns.drop(msg.conv)
		}
		return nil
	}
	m.attachCancel()
	m.attachCancel = nil
	if msg.err != nil {
		m.toast(ui.AI("not-attached", msg.err.Error()), toastError)
		return nil
	}
	return m.showChild(msg.id, msg.conv)
}

// showChild shows the conversation c of the child id in place: a nested
// Model of it, of the parent's size, look and clock, with the harness
// picker of the parent, no /resume, and the sidebar of its own children
// (the parent's Children for id, and its Attach). Its polls and attaches
// run in the parent's background group and its connections are held in
// the parent's set, which the top view's end waits for and closes. A view
// paced by hand (the tests, which hand it its events and its lists)
// paces its child by hand too.
func (m *Model) showChild(id string, c conv.Conversation) tea.Cmd {
	o := Options{Conv: c, Env: m.o.Env, Context: m.ctx, Now: m.now, Harnesses: m.o.Harnesses, Place: m.o.Place,
		Children: m.o.Children, Attach: m.o.Attach, Clipboard: m.o.Clipboard, SaveImage: m.o.SaveImage,
		InPane: m.o.InPane, PaneGraphics: m.o.PaneGraphics, imgs: m.imgs}
	cm := New(o, m.look, m.theme)
	cm.nested = true
	cm.id = id
	cm.parent = m.st.Title
	cm.bg, cm.conns = m.bg, m.conns
	if m.mode2027 {
		cm.mode2027, cm.p.Mode2027, cm.styles.mode2027 = true, true, true
	}
	poll := cm.pollChildren(0)
	if m.pace == nil {
		cm.pace, cm.ticking, poll = nil, true, nil
	}
	cm.w, cm.h = m.w, m.h
	m.childGen++
	m.child = &childView{gen: m.childGen, id: id, conv: c, m: cm}
	m.side.focused = false
	m.dirty = true
	return m.wrapChild(m.childGen, tea.Batch(cm.waitEvents(), cm.ensureTick(), poll))
}

// leaveChild goes back to the parent's conversation: the child's Model
// ends and its connection is closed.
func (m *Model) leaveChild() {
	if m.child == nil {
		return
	}
	cv := m.child
	m.child = nil
	cv.m.Close()
	m.conns.drop(cv.conv)
	m.syncSidebar()
	m.dirty = true
}

// toChild hands msg to the child shown and returns its commands wrapped.
func (m *Model) toChild(msg tea.Msg) tea.Cmd {
	cv := m.child
	cmd := cv.m.update(msg)
	return m.wrapChild(cv.gen, tea.Batch(cmd, cv.m.ensureTick()))
}

// childMessage takes a message of a child's command: dropped when that
// child is no longer shown, the conversation of an attach it made closed;
// a quit of the child (a /resume pick, which a child without Search never
// makes, or ctrl+c in it) goes back to the parent; a copy of the child
// (clipMsg) goes on to the clipboard.
func (m *Model) childMessage(msg childMsg) tea.Cmd {
	if m.child == nil || msg.gen != m.child.gen {
		m.dropStale(msg.msg)
		return nil
	}
	switch c := msg.msg.(type) {
	case tea.QuitMsg:
		m.leaveChild()
		return nil
	case clipMsg:
		return m.setClipboard(string(c))
	}
	return m.toChild(msg.msg)
}

// dropStale closes the conversation a dropped message of a child holds:
// the answer of an attach the child, or a child of it, made before it was
// left. It is held in the set every level shares.
func (m *Model) dropStale(msg tea.Msg) {
	switch msg := msg.(type) {
	case attachedMsg:
		if msg.conv != nil {
			m.conns.drop(msg.conv)
		}
	case childMsg:
		m.dropStale(msg.msg)
	}
}

// wrapChild wraps cmd so that its message, and those of the commands of a
// batch it returns, come back as childMsg of generation gen.
func (m *Model) wrapChild(gen uint64, cmd tea.Cmd) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		switch msg := cmd().(type) {
		case nil:
			return nil
		case tea.BatchMsg:
			out := make(tea.BatchMsg, 0, len(msg))
			for _, c := range msg {
				if w := m.wrapChild(gen, c); w != nil {
					out = append(out, w)
				}
			}
			return out
		default:
			return childMsg{gen: gen, msg: msg}
		}
	}
}

// childKey handles a key while a child is shown: esc, and ctrl+c or
// ctrl+d with an empty composer, go back to the parent unless the child
// has something open that takes them first (holdsEsc), so that each esc
// goes back one level; every other key is the child's.
func (m *Model) childKey(msg tea.KeyPressMsg) tea.Cmd {
	c := m.child.m
	if !c.holdsEsc() {
		switch bindings[msg.String()] {
		case actInterrupt:
			m.leaveChild()
			return nil
		case actQuit, actEOF:
			if c.comp.Empty() {
				m.leaveChild()
				return nil
			}
		}
	}
	return m.toChild(msg)
}

// holdsEsc reports whether the view has something open that esc closes
// before it goes back a level: a picker, a dialog, the palette or a
// completion of the composer (while they have the keys), the search bar, the line cursor of the
// transcript, its sidebar's keys, an attach pending, or a child of its
// own shown.
func (m *Model) holdsEsc() bool {
	return m.resume != nil || m.picker != nil || m.models != nil || m.ask != nil || m.menuOpen() && m.card == nil && !m.ended ||
		m.find != nil || m.lines.on || m.child != nil || m.side.focused || m.attachCancel != nil
}

// sidebarElement builds the sidebar w wide and h high: a row of two lines
// for each child that fits (the title, then the status and the harness),
// the chosen one marked while the sidebar has the keys, a line that counts
// the children it has no room for, and the hints. The rows that fit are
// counted with that line taken off when the list does not fit whole, so a
// row is always drawn with both its lines.
func (m *Model) sidebarElement(w, h int) *widget.Element {
	st := m.styles
	col := widget.Col()
	col.Key = keySidebar
	col.Border = widget.BorderRounded
	col.BorderStyle = st.muted
	col.TitleStyle = st.strong
	if m.side.focused {
		col.BorderStyle = st.accent
	}
	col.Title = ui.AI("children-title")
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(w)
	col.H = widget.Fill(1)
	hints := []string{ui.AI("hint-children")}
	if m.side.focused {
		hints = []string{ui.AI("hint-children-focused"), ui.AI("hint-children-hide")}
	}
	lines := h - 2 - len(hints) // inside the border, less the hints
	fit := max(lines/2, 1)      // two lines a row
	listed := max(m.childrenListed, len(m.children))
	if listed > fit {
		fit = max((lines-1)/2, 1) // and the line of the children left out
	}
	first := 0
	if m.side.focused {
		first = max(m.side.sel-fit+1, 0)
	}
	last := min(first+fit, len(m.children))
	for i := first; i < last; i++ {
		col.Children = append(col.Children, m.childRow(i, st))
	}
	if more := listed - (last - first); more > 0 {
		col.Children = append(col.Children, widget.Label(ui.AI("children-more", strconv.Itoa(more)), st.muted))
	}
	col.Children = append(col.Children, &widget.Element{H: widget.Fill(1)})
	for _, hint := range hints {
		col.Children = append(col.Children, widget.Label(hint, st.muted))
	}
	return col
}

// childRow is the row of child i: the mark of the chosen one and the
// title, then the status's glyph and word and the harness, each line cut
// to the sidebar.
func (m *Model) childRow(i int, st *styles) *widget.Element {
	c := m.children[i]
	on := m.side.focused && i == m.side.sel
	bar, title := " ", st.ink
	if on {
		bar, title = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	name := c.Title
	if strings.TrimSpace(name) == "" {
		name = ui.AI("untitled")
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	t := widget.Label(name, title)
	t.W = widget.Fill(1)
	glyph, word, style := statusLook(c.Status, st)
	sep := " " + st.theme.Glyph(ui.GlyphPad) + " "
	status := &widget.Element{Spans: []widget.Span{
		{Text: glyph + " " + word, Style: style},
		{Text: sep + ui.AI("harness", string(c.Harness)), Style: st.muted},
	}, Truncate: true, W: widget.Fill(1)}
	pad := widget.Label(" ", st.muted)
	pad.W = widget.Fixed(2)
	row := widget.Col(widget.RowOf(lead, t), widget.RowOf(pad, status))
	row.Key = keySideRow + strconv.Itoa(i)
	return row
}

// headerBudgets splits avail cells between the child's title, tw cells
// wide, and the parent's attribution, pw wide: each gets its width when
// both fit; else the narrower one up to half keeps its width and the
// other takes the rest, and two that are both wider than half get half
// each. Neither is ever below 0, nor both above avail.
func headerBudgets(tw, pw, avail int) (int, int) {
	avail = max(avail, 0)
	if tw+pw <= avail {
		return tw, pw
	}
	half := avail / 2
	switch {
	case tw <= half:
		return tw, avail - tw
	case pw <= avail-half:
		return avail - pw, pw
	}
	return half, avail - half
}

// sideRowOf returns the index of the sidebar's row a key of the hit map
// names.
func sideRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keySideRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// headerElement is the line over a child shown in place: the child's
// title, the parent's, and how to go back. The child's title and the
// parent's each have a budget of their own (headerBudgets), so a long
// title of one never pushes the other off the line.
func (m *Model) headerElement() *widget.Element {
	st := m.styles
	name := m.st.Title
	if strings.TrimSpace(name) == "" {
		name = ui.AI("untitled")
	}
	parent := m.parent
	if strings.TrimSpace(parent) == "" {
		parent = ui.AI("untitled")
	}
	sep := " " + st.theme.Glyph(ui.GlyphPad) + " "
	hint := ui.AI("hint-child")
	title, of := ui.AI("child-title", name), sep+ui.AI("child-of", parent)
	tw, pw := headerBudgets(ui.Width(title), ui.Width(of), m.w-2-2-ui.Width(hint))
	left := widget.Label(title, st.strong)
	left.W = widget.Fixed(tw)
	mid := widget.Label(of, st.muted)
	mid.W = widget.Fixed(pw)
	fill := &widget.Element{W: widget.Fill(1)}
	right := widget.Label(hint, st.muted)
	gap := &widget.Element{W: widget.Fixed(2)}
	row := widget.RowOf(left, mid, fill, gap, right)
	row.Key = keyChildHeader
	row.H = widget.Fixed(1)
	row.Pad = widget.PadXY(1, 0)
	return row
}
