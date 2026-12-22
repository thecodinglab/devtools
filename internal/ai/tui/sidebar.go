package tui

import (
	"context"
	"devtools/internal/screen"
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
// with its harness, its status and its title. Those that work or wait on a
// question are listed over the composer too, among the running agents, and
// the card of the call that spawned one opens it (spawned.go). The list comes from Options.Children:
// the view takes it once as it starts and again whenever that says that it
// changed, on a goroutine, at most once per childrenEvery, each poll bounded
// by childrenWait; the sidebar shows while the last
// poll listed at least one child and the screen is at least
// sidebarMinScreen wide, on the right of the transcript, the card and the
// composer, above the status bar.
//
// ctrl+t gives the sidebar the keys: j and k (and up and down) choose, gg
// and G the first and the last row, enter and l open the child chosen,
// esc and h give the keys back to the composer, and ctrl+t again hides the
// sidebar and gives them back; ctrl+t on a hidden sidebar shows
// it again with the keys. Hidden is the user's choice and stays across
// polls, resizes and children coming and going, apart from the keys. A
// click on a row opens that child at once.
//
// Above the children the sidebar lists the agents of the conversation, its
// subagents and workflows (agentview.go), those that run first; ctrl+t
// shows it for them even while no child is listed, and enter on one opens
// its view. On a screen too narrow for the sidebar ctrl+t opens the same
// list as an overlay in the middle of the screen instead.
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
// never takes the view over after the user has backed out. esc in its
// composer's normal mode, and a quit of the child (ctrl+c or ctrl+d on an
// empty draft, :q), go back to the parent and close the child's
// connection; the child goes on. Back in the parent, the keys are where
// they were when the child was opened (backFromChild): the sidebar or the
// overlay with the child's row chosen, or the line cursor of the
// transcript. A child that ends
// while it is shown says so (its status bar and composer say ended, and
// a question it asked is gone) and stays shown until esc. An attach that
// fails is a notice in the parent's view.
//
// A child shown in place has the sidebar of its own children, listed
// with the same Options.Children for its id and opened with the same
// Attach, so a grandchild's question is answered from the child's view;
// esc goes back one level at a time: it closes what the innermost view
// has open (a dialog, the sidebar's keys, a pending attach, a child of
// its own) and takes its composer out of insert mode before it leaves
// that view; back in the parent the keys are where they were
// (focusBack).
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

// childrenEvery is the shortest time between two polls of
// Options.Children, however often the children change, and the wait before
// a poll that failed is made again. childrenSettle is the wait after a
// change: one often comes with others (a record and a run file).
const (
	childrenEvery  = time.Second
	childrenSettle = 30 * time.Millisecond
)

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
// which no limit allows, is cut, never held whole, and the line under the
// list counts the children cut too.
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
}

// ChildrenFunc watches the live children of the conversation parent until
// ctx is done: the view's own, or that of a child shown in place. It
// returns at once.
type ChildrenFunc func(ctx context.Context, parent string) Children

// Children are the live children of one conversation. List lists them now
// and heeds ctx, which bounds one poll; Changed gets a value when they may
// have changed since the last List, or since the watch began.
type Children struct {
	List    func(ctx context.Context) ([]Child, error)
	Changed <-chan struct{}
}

// AttachFunc opens the conversation of the child with this id, for the
// view to show in place, whether a host runs it or its host has ended;
// ctx bounds the opening, not the conversation. A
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
	swap bool // an agent's view that replaces the one shown (agentview.go)
	// card is the item of the transcript a child was opened from, "" when
	// it was opened from a list.
	card string
	// place is where a child works, as Options.PlaceOf names it.
	place string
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
	// wanted: ctrl+t showed the sidebar, which lists the agents too
	// (agentview.go) and shows by itself only while children are
	// listed; overlay: the list is the overlay of a narrow screen
	// instead, which has the keys while it is open.
	wanted, overlay bool
}

// childView is the child shown in place of the parent's conversation.
type childView struct {
	gen  uint64
	id   string
	conv conv.Conversation
	m    *Model
	back focusBack
}

// focusBack is where the keys were when a child or an agent's view was
// opened, for going back to it: the sidebar, or its overlay, with the row
// of id chosen; the running agents over the composer (strip), with the
// row of the id run chosen; the line cursor of the transcript, which stays where it
// was while the child is shown; or neither (a click on a card), and then
// the line cursor goes onto the card of the item card.
type focusBack struct {
	side, overlay, strip, lines bool
	sel, run, card              string
}

// focusNow is where the keys are as the agent or the child of the item
// card is opened from them; card is "" for a child opened from a list.
func (m *Model) focusNow(card string) focusBack {
	return focusBack{side: m.side.focused, overlay: m.side.overlay, strip: m.strip.focused, lines: m.lines.on,
		sel: m.side.selID, run: m.strip.selID, card: card}
}

// backFromChild goes back from the child shown to this view (leaveChild),
// and gives the keys back to where they were when it was opened
// (focusBack), so that the next esc does there what it did before.
func (m *Model) backFromChild() {
	cv := m.child
	m.leaveChild()
	if cv == nil {
		return
	}
	b := cv.back
	switch {
	case b.side && m.sideRows() > 0:
		// The sidebar, or its overlay when the screen is too narrow for
		// it now, whichever had the keys before: the screen may have
		// changed its width meanwhile.
		if !m.sidebarAvailable() {
			m.side.overlay = true
		} else {
			m.side.hidden, m.side.wanted = false, true
		}
		m.side.focused = true
		m.side.sel = m.sideIndex(b.sel, m.side.sel)
		m.syncSidebar()
	case b.strip && m.stripShown():
		// The running agents, the agent's row chosen while it still
		// runs, else the row it had.
		m.strip.focused, m.strip.selID = true, b.run
		m.syncStrip()
	case b.lines && m.lines.on:
		if m.rowIndex(m.lines.key) < 0 {
			m.leaveLines()
			m.enterLines()
		}
	case m.rowIndex(b.card) >= 0:
		m.closeSearch()
		m.lines = lineMode{on: true, key: b.card}
		m.vim.keys = ""
		m.selectLines()
		if i := m.rowIndex(b.card); i >= 0 {
			m.showLine(i, 0)
		}
	}
	m.dirty = true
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
	return m.listAfter(func(ctx context.Context) { sleep(ctx, delay) })
}

// awaitChildren is the command of the next poll once Options.Children says
// that the children changed, childrenEvery after the last one at the
// earliest.
func (m *Model) awaitChildren() tea.Cmd {
	last := time.Now()
	return m.listAfter(func(ctx context.Context) {
		select {
		case <-m.kids.Changed:
			sleep(ctx, max(childrenSettle, childrenEvery-time.Since(last)))
		case <-ctx.Done():
		}
	})
}

// listAfter is the command of one poll of Options.Children after until
// returned.
func (m *Model) listAfter(until func(ctx context.Context)) tea.Cmd {
	if m.o.Children == nil {
		return nil
	}
	if m.kids.List == nil {
		m.kids = m.o.Children(m.ctx, m.id)
	}
	ctx, bg, f, wait := m.ctx, m.bg, m.kids.List, childrenWait
	return func() tea.Msg {
		if !bg.enter() {
			return nil
		}
		defer bg.leave()
		until(ctx)
		if ctx.Err() != nil {
			return nil
		}
		pctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		kids, err := f(pctx)
		if ctx.Err() != nil {
			return nil
		}
		if perr := pctx.Err(); perr != nil {
			kids, err = nil, perr
		}
		return childrenMsg{children: kids, err: err}
	}
}

// listedChildren takes a poll's children and asks for the next poll, once
// they change. A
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
	// A child that starts to wait on the user is a toast wherever the
	// user is (childWaitToasts); the first list is no change.
	was := m.children
	if !m.childrenSeen {
		was = kids
	}
	m.childrenSeen = true
	if !sameChildren(kids, m.children) {
		m.children = append([]Child(nil), kids...)
		m.tr.setChildren(m.children)
		m.dirty = true
	}
	m.side.sel = m.sideIndex(m.side.selID, 0)
	m.syncSidebar()
	m.syncStrip()
	return tea.Batch(m.awaitChildren(), m.childWaitToasts(was))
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
	return m.sideRows() > 0 && m.w >= sidebarMinScreen && m.child == nil
}

// sidebarShown reports whether the frame has the sidebar: it can, and the
// user has not hidden it.
func (m *Model) sidebarShown() bool {
	return m.sidebarAvailable() && !m.side.hidden && (len(m.children) > 0 || m.side.wanted)
}

// syncSidebar keeps the sidebar's choice within its rows, and takes the
// keys from a sidebar that is not shown. The overlay of a narrow screen
// that has grown wide enough for the sidebar moves into it, with its
// choice and the keys: the reading column beside the sidebar is no
// longer the middle of the screen the overlay is set in.
func (m *Model) syncSidebar() {
	if m.side.overlay && (m.sideRows() == 0 || m.child != nil) {
		m.side.overlay, m.dirty = false, true
	}
	if m.side.overlay && m.sidebarAvailable() {
		m.side.overlay, m.side.hidden, m.side.wanted, m.dirty = false, false, true, true
	}
	if !m.sidebarShown() && !m.side.overlay {
		if m.side.focused {
			m.side.focused, m.dirty = false, true
		}
		return
	}
	m.side.sel = min(max(m.side.sel, 0), m.sideRows()-1)
	m.side.selID = m.sideRowID(m.side.sel)
}

// areaWidth is the width of the area of the conversation beside the
// sidebar: the screen less the sidebar when it is shown.
func (m *Model) areaWidth() int {
	if m.sidebarShown() {
		return max(m.w-sidebarWidth(m.w), 1)
	}
	return m.w
}

// mainWidth is the width of the reading column: the transcript, the card
// of a request, the queue and the composer, the whole area beside the
// sidebar.
func (m *Model) mainWidth() int { return m.areaWidth() }

// sidebarKey handles a key while the sidebar has the keys: j and k, up
// and down (tab and shift+tab too) choose, gg and G the first and the
// last row, enter and l open the child chosen, x pressed twice on an
// agent's row stops its agent (agentstop.go), esc and h give the keys
// back, and ctrl+t hides the sidebar and gives them back; both cancel an
// attach still pending. ctrl+c and ctrl+d are the view's, and handled
// reports false for them; every other key does nothing.
func (m *Model) sidebarKey(act action, msg tea.KeyPressMsg) (cmd tea.Cmd, handled bool) {
	if act == actNone {
		keys := m.vim.keys + typed(msg)
		m.vim.keys = ""
		switch keys {
		case "g":
			m.vim.keys = keys
			return nil, true
		case "gg", "G":
			m.side.sel = 0
			if keys == "G" {
				m.side.sel = m.sideRows() - 1
			}
			m.syncSidebar()
			m.dirty = true
			return nil, true
		case "h":
			act = actInterrupt
		case "l":
			act = actSend
		case "x":
			// An agent's row: x pressed twice stops its agent
			// (agentstop.go); a child's row is no agent.
			if m.side.sel >= 0 && m.side.sel < len(m.agents) {
				return m.stopAgentKey(m.agents[m.side.sel].ID), true
			}
			return nil, true
		default:
			act = pickAct(act, msg)
		}
	}
	switch act {
	case actInterrupt:
		m.cancelAttach()
		m.side.focused, m.side.overlay = false, false
	case actChildren:
		m.cancelAttach()
		if !m.side.overlay {
			m.side.hidden, m.side.wanted = true, false
		}
		m.side.focused, m.side.overlay = false, false
	case actAgents:
		// The running agents over the composer take the keys, when any
		// run.
		if m.stripShown() {
			m.cancelAttach()
			m.focusStrip()
		}
		return nil, true
	case actUp, actBackTab:
		m.side.sel = max(m.side.sel-1, 0)
	case actDown, actTab:
		m.side.sel = min(m.side.sel+1, m.sideRows()-1)
	case actSend:
		return m.openSideRow(m.side.sel), true
	case actQuit, actEOF:
		return nil, false
	default:
		return nil, true
	}
	m.syncSidebar()
	m.dirty = true
	return nil, true
}

// openChild opens the child of row i of the sidebar (attachChild).
func (m *Model) openChild(i int) tea.Cmd {
	if i < 0 || i >= len(m.children) || m.child != nil {
		return nil
	}
	m.side.sel = len(m.agents) + i
	m.syncSidebar()
	return m.attachChild(m.children[i].ID, "")
}

// attachChild attaches to the child id, through Options.Attach on a
// goroutine of the view's background group, bounded by attachWait; card is
// the item it is opened from, "" from a list. Its answer comes back as an
// attachedMsg. It is the one attach pending: one pending before it is
// cancelled, and cancelAttach cancels it, which makes its answer stale.
func (m *Model) attachChild(id, card string) tea.Cmd {
	f := m.o.Attach
	if m.child != nil {
		return nil
	}
	m.dirty = true
	if f == nil {
		m.toast(ui.AI("not-attached", ui.AI("no-attach")), toastNotice)
		return nil
	}
	m.cancelAttach()
	m.attachSeq++
	actx, cancel := context.WithTimeout(m.ctx, attachWait)
	m.attachCancel = cancel
	seq, bg, conns, placeOf := m.attachSeq, m.bg, m.conns, m.o.PlaceOf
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
		msg := attachedMsg{seq: seq, id: id, conv: c, card: card}
		if placeOf != nil {
			msg.place = placeOf(c.Snapshot().Session.Cwd)
		}
		return msg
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
	if msg.seq != m.attachSeq || m.attachCancel == nil || (m.child != nil) != msg.swap || m.quitting {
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
	if a, ok := msg.conv.(*agentConv); ok {
		return m.showAgent(msg.id, a)
	}
	return m.showChild(msg)
}

// showChild shows the conversation of the child an attach opened, in place:
// a nested
// Model of it, of the parent's size, look and clock, with the harness
// picker of the parent, no /resume, and the sidebar of its own children
// (the parent's Children for id, and its Attach); its draft is kept as
// the parent's is (Options.Drafts). Its polls and attaches run in the
// parent's background group and its connections are held in the
// parent's set, which the top view's end waits for and closes. A view
// paced by hand (the tests, which hand it its events and its lists)
// paces its child by hand too.
func (m *Model) showChild(msg attachedMsg) tea.Cmd {
	id, c := msg.id, msg.conv
	o := Options{Conv: c, Env: m.o.Env, Context: m.ctx, Now: m.now, Harnesses: m.o.Harnesses, Place: msg.place, PlaceOf: m.o.PlaceOf,
		Children: m.o.Children, Attach: m.o.Attach, Clipboard: m.o.Clipboard, SaveImage: m.o.SaveImage,
		Drafts: m.o.Drafts, InPane: m.o.InPane, PaneGraphics: m.o.PaneGraphics, imgs: m.imgs}
	cm := New(o, m.look, m.theme)
	cm.nested = true
	cm.id = id
	cm.parent = m.titleShown()
	cm.bg, cm.conns = m.bg, m.conns
	if m.mode2027 {
		cm.mode2027, cm.p.Mode2027, cm.styles.mode2027 = true, true, true
	}
	m.handDown(cm, id)
	poll := cm.pollChildren(0)
	if m.pace == nil {
		cm.pace, cm.ticking, poll = nil, true, nil
	}
	cm.w, cm.h = m.w, m.h
	m.childGen++
	m.child = &childView{gen: m.childGen, id: id, conv: c, m: cm, back: m.focusNow(msg.card)}
	m.side.focused, m.side.overlay, m.strip.focused = false, false, false
	m.dirty = true
	return m.wrapChild(m.childGen, tea.Batch(cm.waitEvents(), cm.ensureTick(), poll))
}

// leaveChild goes back to the parent's conversation: the child's Model
// ends and its connection is closed, an agent's view its own reads (never
// the conversation it reads from). An agent's view on its way to replace
// it (a sibling) is cancelled. An agent's view that read the end of an
// agent whose card here still runs has this view's transcript read once
// more (settleCard).
func (m *Model) leaveChild() {
	if m.child == nil {
		return
	}
	m.cancelAttach()
	cv := m.child
	m.child = nil
	cv.m.Close()
	m.conns.drop(cv.conv)
	m.settleCard(cv)
	m.syncSidebar()
	m.dirty = true
}

// toChild hands msg to the child shown and returns its commands wrapped.
func (m *Model) toChild(msg tea.Msg) tea.Cmd {
	cv := m.child
	cmd := cv.m.update(msg)
	return m.wrapChild(cv.gen, tea.Batch(cmd, cv.m.ensureTick(), cv.m.afterUpdate()))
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
		m.backFromChild()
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

// childKey handles a key while a child is shown: esc goes back to the
// parent unless the child has something open that takes it first
// (holdsEsc), so that each esc goes back one level; in an agent's view h
// does too, and ctrl+c and ctrl+d, which stop nothing there. Every other
// key is the child's, whose quit goes back as well (childMessage).
func (m *Model) childKey(msg tea.KeyPressMsg) tea.Cmd {
	c := m.child.m
	if !c.holdsEsc() {
		act := bindings[msg.String()]
		if c.ro != nil && act == actNone && typed(msg) == "h" {
			act = actInterrupt
		}
		if c.ro != nil && act == actNone && typed(msg) == "x" && c.child == nil {
			// x stops the agent of the view (agentstop.go): one the
			// conversation itself started, whose item this view holds.
			if m.ro != nil {
				m.toast(ui.AI("agent-stop-nested"), toastNotice)
				return nil
			}
			return m.stopAgentKey(c.ro.from)
		}
		switch act {
		case actInterrupt:
			m.backFromChild()
			return nil
		case actLeft, actRight:
			if k := msg.String(); c.ro != nil && (k == "left" || k == "right") {
				// An agent's view: its sibling before or after it, in
				// its place. ctrl+b and ctrl+f, which move left and right
				// in a field, page its transcript.
				dir := 1
				if k == "left" {
					dir = -1
				}
				return m.sibling(dir)
			}
		case actQuit:
			if c.ro != nil {
				m.backFromChild()
				return nil
			}
		}
	}
	return m.toChild(msg)
}

// holdsEsc reports whether the view has something open that esc closes
// before it goes back a level: the list of every key, a picker, a dialog,
// the palette or a completion of the composer (while they have the keys),
// the search bar, its sidebar's keys or its running agents', an attach pending, a child of its
// own shown, or keys of a command typed so far; and in a view with a
// composer, the line cursor of the transcript, or the composer in insert
// mode while it has the keys, whose esc goes to normal mode, or the field of
// an answer of one's own on a card, or its line of a decline, whose esc goes
// to its choices, or a card whose request is gone, whose esc puts it away. In an
// agent's view the line cursor is where the keys always are, and holds
// esc only while it extends a selection.
func (m *Model) holdsEsc() bool {
	if m.help != nil || m.resume != nil || m.picker != nil || m.models != nil || m.ask != nil || m.menuOpen() && m.card == nil && !m.ended ||
		m.find != nil || m.child != nil || m.side.focused || m.strip.focused || m.attachCancel != nil || m.vim.keys != "" {
		return true
	}
	if m.ro != nil {
		return m.lines.extend
	}
	return m.lines.on || !m.vim.normal && m.card == nil && !m.ended ||
		m.card != nil && (m.card.gone != "" || !m.ended && (m.card.onField() || m.card.declining))
}

// sidebarElement builds the sidebar w wide and h high: a row of two lines
// for each child that fits (the title, then the status and the harness),
// the chosen one marked while the sidebar has the keys, a line that counts
// the children it has no room for. The rows that fit are
// counted with that line taken off when the list does not fit whole, so a
// row is always drawn with both its lines.
func (m *Model) sidebarElement(w, h int) *widget.Element {
	st := m.styles
	col := widget.Col()
	title := st.strong
	title.Attrs |= screen.Bold
	// the title and a blank line take the two lines a border took
	col.Children = append(col.Children, widget.Label(ui.AI("children-title"), title), &widget.Element{H: widget.Fixed(1)})
	col.Pad = widget.Insets{Left: 1, Right: 1}
	col.W = widget.Fill(1)
	col.H = widget.Fill(1)
	if len(m.agents) > 0 {
		// The agents of the conversation and its children, each under a
		// heading of its own (agentview.go).
		rows, _ := m.sideList(h, st)
		col.Children = append(rows, &widget.Element{H: widget.Fill(1)})
		return m.sidebarEdge(w, col)
	}
	lines := h - 2         // under the title
	fit := max(lines/2, 1) // two lines a row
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
		col.Children = append(col.Children, m.childRow(i, m.side.focused && i == m.side.sel, st))
	}
	if more := listed - (last - first); more > 0 {
		col.Children = append(col.Children, widget.Label(ui.AI("children-more", strconv.Itoa(more)), st.comment))
	}
	col.Children = append(col.Children, &widget.Element{H: widget.Fill(1)})
	return m.sidebarEdge(w, col)
}

// sidebarEdge is the sidebar w wide: col, the line down its left edge
// before it.
func (m *Model) sidebarEdge(w int, col *widget.Element) *widget.Element {
	st := m.styles
	// A line down its left edge sets the sidebar off the conversation, in
	// the accent while the sidebar has the keys.
	edge := st.comment
	if m.side.focused {
		edge = st.accent
	}
	glyph := st.theme.Glyph(ui.GlyphDividerV)
	divider := &widget.Element{W: widget.Fixed(1), Draw: func(c *screen.Canvas) {
		_, hh := c.Size()
		for y := range hh {
			c.Set(0, y, screen.Cell{S: glyph, W: 1, Style: edge})
		}
	}}
	out := widget.RowOf(divider, col)
	out.Key = keySidebar
	out.W = widget.Fixed(w)
	out.H = widget.Fill(1)
	return out
}

// childRow is the row of child i: the mark of the chosen one, the
// status's glyph and the title, then the status's word and the harness,
// each line cut to the sidebar; the chosen one on the raised ground.
func (m *Model) childRow(i int, on bool, st *styles) *widget.Element {
	c := m.children[i]
	bar, title := " ", st.ink
	if on {
		bar, title = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	name := c.Title
	if strings.TrimSpace(name) == "" {
		name = ui.AI("untitled")
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(1)
	glyph, word, style := statusLook(c.Status, st)
	// The status's glyph leads the title, as a state leads a card of
	// the transcript: which child wants the reader shows down the column.
	mark := widget.Label(glyph, style)
	mark.W = widget.Fixed(2)
	t := widget.Label(name, title)
	t.W = widget.Fill(1)
	t.Truncate = true
	status := &widget.Element{Spans: []widget.Span{
		{Text: word, Style: style},
		{Text: "  " + ui.AI("harness", string(c.Harness)), Style: st.comment},
	}, Truncate: true, W: widget.Fill(1)}
	pad := widget.Label(" ", st.muted)
	pad.W = widget.Fixed(3)
	row := widget.Col(widget.RowOf(lead, mark, t), widget.RowOf(pad, status))
	st.selectRow(row, on)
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
// title, the parent's, and, while a view above waits for an answer, that
// it does. The child's title and the parent's each have a budget of their
// own (headerBudgets), so a long title of one never pushes the other off
// the line.
func (m *Model) headerElement() *widget.Element {
	st := m.styles
	name := m.titleShown()
	if strings.TrimSpace(name) == "" {
		name = ui.AI("untitled")
	}
	parent := m.parent
	if strings.TrimSpace(parent) == "" {
		parent = ui.AI("untitled")
	}
	sep := "  "
	waits := ""
	if m.waiting {
		// The card of a view above waits for an answer, off screen.
		waits = ui.AI("needs-you")
	}
	title, of := ui.AI("child-title", name), sep+ui.AI("child-of", parent)
	tw, pw := headerBudgets(ui.Width(title), ui.Width(of), m.w-2-2-ui.Width(waits))
	left := widget.Label(title, st.strong)
	left.W = widget.Fixed(tw)
	mid := widget.Label(of, st.muted)
	mid.W = widget.Fixed(pw)
	fill := &widget.Element{W: widget.Fill(1)}
	gap := &widget.Element{W: widget.Fixed(2)}
	row := widget.RowOf(left, mid, fill, gap)
	if waits != "" {
		row.Children = append(row.Children, widget.Label(waits, st.warning))
	}
	row.Key = keyChildHeader
	row.H = widget.Fixed(1)
	row.Pad = widget.PadXY(1, 0)
	return row
}
