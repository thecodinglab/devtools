package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The model of a view: the conversation's state as the events have it,
// the transcript's entries, the composer, the card of a waiting request,
// the toasts, and the painter and canvas of the frames. Everything here
// runs on bubbletea's goroutine; calls into the conversation (send, answer,
// interrupt) run as commands on goroutines of their own, so a host or a
// harness that is slow to answer never stalls the screen. bubbletea starts
// each command on a goroutine of its own, in no particular order, so every
// call waits for the one made before it (Model.call): they reach the
// conversation in the order of the keys that made them, and an esc that
// drops the queue comes after the message sent before it.
//
// A switch of harness is such a call too, and it may wait for a whole
// turn. While it runs, answers and interrupts take a lane beside it: they
// wait for the calls made before the switch and for each other, not for
// the switch, so the approval a turn asks for can be answered and the
// turn interrupted while the switch waits for its end (the host lets them
// reach the outgoing harness until it is being closed). A message sent
// meanwhile waits for the switch and goes to the new harness, unless a
// second esc drops the queue before the switch has returned: the view holds
// that message, the host does not, so the esc drops it in the view.

// escWindow is how long after an esc that interrupted a second esc also
// drops the queued messages (section 8, Interrupt).
const escWindow = 2 * time.Second

// maxToasts bounds the toasts shown at once; the oldest goes first.
const maxToasts = 3

// harnessesWait bounds the listing of the harnesses' models
// (Options.Harnesses); past it the picker shows them without models.
const harnessesWait = 30 * time.Second

// envDebug is the variable that shows the debug notices of a harness.
var envDebug = "DEVTOOLS_AI_DEBUG"

// action is what a key does.
type action uint8

const (
	actNone action = iota
	actSend
	actNewline
	actInterrupt
	actExpand
	actQuit
	actEOF
	actLeft
	actRight
	actUp
	actDown
	actHome
	actEnd
	actBackspace
	actDelete
	actKillToStart
	actKillWord
	actKillLine
	actPageUp
	actPageDown
	actTab
	actBackTab
	actSpace
	actChildren
)

// bindings are the keys of the view, by bubbletea's names. ctrl+j, and
// ctrl+h, ctrl+k and ctrl+l with it, move the focus between the panes of
// devtools and are never bound; ctrl+s, steering, is P4. ctrl+t gives the
// keys to the children sidebar and back (sidebar.go).
var bindings = map[string]action{
	"enter": actSend, "shift+enter": actNewline, "alt+enter": actNewline,
	"esc": actInterrupt, "ctrl+o": actExpand, "ctrl+c": actQuit, "ctrl+d": actEOF,
	"left": actLeft, "ctrl+b": actLeft, "right": actRight, "ctrl+f": actRight,
	"up": actUp, "ctrl+p": actUp, "down": actDown, "ctrl+n": actDown,
	"home": actHome, "ctrl+a": actHome, "end": actEnd, "ctrl+e": actEnd,
	"backspace": actBackspace, "delete": actDelete, "ctrl+u": actKillToStart,
	"ctrl+w": actKillWord, "alt+backspace": actKillWord, "alt+d": actKillLine,
	"pgup": actPageUp, "pgdown": actPageDown, "tab": actTab, "shift+tab": actBackTab, "space": actSpace,
	"ctrl+t": actChildren,
}

// op names a call into the conversation whose result comes back as a
// doneMsg.
type op uint8

const (
	opSend op = iota
	opAnswer
	opInterrupt
	opSwitch
)

// doneMsg is the result of a call into the conversation.
type doneMsg struct {
	op      op
	err     error
	cancel  bool         // an interrupt that dropped the queue
	dropped bool         // a send held behind a switch that a second esc dropped; never shown
	to      harness.Name // the harness of a switch
}

// heldSends are the sends made while a switch is on its way, which wait
// for it in Model.call. A second esc drops them: those that have not
// started then are never made, and its interrupt waits for those that have
// before it drops the host's queue, so no message of the batch reaches
// the incoming harness after the notice that the queue was dropped. Once
// dropped, no send of the batch starts, so the WaitGroup gains no count
// after its Wait has begun.
type heldSends struct {
	mu      sync.Mutex
	dropped bool
	started sync.WaitGroup
}

// start reports whether a held send may be made, counting it as started
// when it may; the caller then calls started.Done when it has returned.
func (h *heldSends) start() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dropped {
		return false
	}
	h.started.Add(1)
	return true
}

// drop keeps every held send that has not started from starting.
func (h *heldSends) drop() {
	h.mu.Lock()
	h.dropped = true
	h.mu.Unlock()
}

// infosMsg is the result of Options.Harnesses: the harnesses' models, and
// why some or all of them could not be listed.
type infosMsg struct {
	infos map[harness.Name]harness.Info
	err   error
}

// The states of the listing of the harnesses' models.
const (
	infosNone    = iota // not listed, or the last listing failed
	infosListing        // the listing runs
	infosListed         // the listing succeeded; it is not made again
)

// toast is a notice in the top right corner until it leaves by itself.
type toast struct {
	text  string
	style screen.Style
	until time.Time
}

// Model is the bubbletea model of a view of one conversation.
type Model struct {
	o      Options
	conv   conv.Conversation
	sub    *conv.Sub
	ctx    context.Context
	cancel context.CancelFunc
	pace   *pacer
	now    func() time.Time
	term   *terminal

	st     conv.State
	look   ui.ThemeOptions
	theme  ui.Theme
	styles *styles
	gen    uint64
	p      *widget.Painter
	canvas *screen.Canvas
	w, h   int
	scroll *widget.Scroll
	tr     *transcript
	comp   composer
	card   *card
	toasts []toast
	debug  bool

	escAt    time.Time     // when an esc interrupted; zero once a second esc came or the window passed
	lastCall chan struct{} // closed when the call into the conversation made last has returned
	// The lane beside a switch: beforeSwitch is closed when the call made
	// before the running switch has returned, lastSide when the answer or
	// interrupt made last beside a switch has.
	beforeSwitch, lastSide chan struct{}
	switching              bool       // a switch of harness is on its way
	held                   *heldSends // the sends made since the switch began; nil when none or no switch

	picker     *harnessPicker // the harness picker, nil when closed
	ask        *switchAsk     // the dialog of a switch while a turn runs, nil when closed
	resume     *convPicker    // the conversation picker of /resume, nil when closed
	searches   *searchGroup   // the searches of every /resume, which Close waits for
	picked     *index.Result  // the conversation /resume chose, which ends the view
	infos      map[harness.Name]harness.Info
	infosState int
	selected   string // the card clicked last, which ctrl+o opens
	pending    int    // sends on their way

	// The children sidebar (sidebar.go). bg is the group of the polls of
	// Options.Children and of the attaches, which Close waits for; conns
	// holds the conversations the attaches opened until they are closed.
	// A nested Model shares both with the top view.
	bg             *searchGroup
	conns          *connSet
	id             string // the conversation's id, whose children the polls list
	children       []Child
	childrenListed int  // the children the last poll listed, those cut to maxChildren too
	childrenFailed bool // the last poll failed, and said so
	side           sidebar
	child          *childView         // the child shown in place, nil for the parent
	childGen       uint64             // the generation of the last child shown
	attachSeq      uint64             // the number of the last attach
	attachCancel   context.CancelFunc // cancels the attach pending; nil when none is
	// nested marks the Model of a child shown in place of its parent's
	// conversation: it draws a header naming parent, the title of the
	// parent's conversation, and the conversation's end does not end the
	// program.
	nested bool
	parent string

	dirty    bool
	cached   string
	cursor   *tea.Cursor
	renders  int // frames painted, for the tests
	ticking  bool
	mode2027 bool

	ended, gone, quitting bool
}

// New returns the model of a view of o.Conv in theme t, built from look.
// It subscribes before it takes the snapshot, so no event falls between
// the two; the events the snapshot holds already are skipped.
func New(o Options, look ui.ThemeOptions, t ui.Theme) *Model {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	ctx := o.Context
	if ctx == nil {
		ctx = context.Background()
	}
	m := &Model{o: o, conv: o.Conv, now: now, look: look, theme: t, scroll: widget.NewScroll(), comp: composer{multi: true, want: -1}}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.searches = &searchGroup{}
	m.bg = &searchGroup{}
	m.conns = &connSet{}
	m.pace = newPacer(now)
	m.styles = newStyles(t, 0)
	m.p = widget.NewPainter(t)
	m.tr = newTranscript(m.styles, now)
	for _, kv := range o.Env {
		if v, ok := strings.CutPrefix(kv, envDebug+"="); ok && v != "" {
			m.debug = true
		}
	}
	if m.conv != nil {
		m.sub = m.conv.Subscribe()
		m.st = m.conv.Snapshot()
	}
	m.id = m.st.ID
	m.ended = m.st.Status == conv.Ended
	m.tr.sync(&m.st)
	m.syncCard()
	m.tellMCPFailed("")
	m.dirty = true
	return m
}

// Close ends the model's subscription and the calls in flight, and frees
// the Docs of streaming code blocks; it closes the child shown, and its
// connection. The top view then closes every connection an attach of any
// level opened, and waits up to attachWait for the polls of the children
// and the attaches to return (each is bounded by its own context, which
// Close has cancelled), then up to searchCleanupWait for the searches of
// /resume. A nested Model leaves those to the top view, whose group and
// set it shares, so that leaving a child never waits on the screen's
// goroutine.
func (m *Model) Close() {
	m.closeResume()
	m.cancel()
	m.cancelAttach()
	m.leaveChild()
	if m.sub != nil {
		m.sub.Close()
	}
	m.tr.close()
	if m.nested {
		return
	}
	m.conns.close()
	m.bg.wait(attachWait)
	m.searches.wait(searchCleanupWait)
}

// Init starts the batches of events, the watch of the terminal and the
// first message, and asks the terminal for its background colour.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitEvents(), tea.RequestBackgroundColor, m.pollChildren(0)}
	if m.term != nil {
		cmds = append(cmds, m.term.wait(m.ctx))
	}
	if t := strings.TrimSpace(m.o.Prompt); t != "" {
		cmds = append(cmds, m.sendText(m.o.Prompt))
	}
	return tea.Batch(cmds...)
}

// Update handles one message.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	return m, tea.Batch(cmd, m.ensureTick())
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.dirty = true
		m.syncSidebar()
		if m.child != nil {
			return m.toChild(msg)
		}
	case tea.ColorProfileMsg:
		m.look.Colors = profileColors(msg.Profile)
		m.retheme()
		if m.child != nil {
			return m.toChild(msg)
		}
	case tea.BackgroundColorMsg:
		m.look.Known, m.look.Dark = true, msg.IsDark()
		m.retheme()
		if m.child != nil {
			return m.toChild(msg)
		}
	case tea.ModeReportMsg:
		if reports2027(msg) && !m.mode2027 {
			m.mode2027, m.p.Mode2027, m.styles.mode2027, m.dirty = true, true, true, true
		}
		if m.child != nil {
			return m.toChild(msg)
		}
	case childrenMsg:
		return m.listedChildren(msg)
	case attachedMsg:
		return m.attached(msg)
	case childMsg:
		return m.childMessage(msg)
	case eventsMsg:
		return m.events(msg)
	case tickMsg:
		m.ticking = false
		m.tick()
	case goneMsg:
		m.gone, m.quitting = true, true
		return tea.Quit
	case doneMsg:
		m.done(msg)
	case infosMsg:
		m.listed(msg)
	case pickDueMsg:
		if m.resume != nil && msg.p == m.resume {
			return m.resume.due(msg)
		}
	case pickResultsMsg:
		if m.resume != nil && msg.p == m.resume && m.resume.results(msg) {
			m.dirty = true
		}
	case tea.KeyPressMsg:
		return m.key(msg)
	case tea.PasteMsg:
		switch {
		case m.child != nil:
			return m.toChild(msg)
		case m.resume != nil:
			m.resume.query.Insert(msg.Content)
			m.dirty = true
			return m.resume.changed()
		case m.picker != nil || m.ask != nil:
			// The picker and the dialog are modal: a paste reaches
			// neither the composer nor a question under them.
			return nil
		case m.card != nil && m.card.isQuestion() && m.card.hasField():
			if !m.card.sent {
				m.card.sel = m.card.fieldIndex()
				m.card.other.Insert(msg.Content)
			}
		case !m.ended:
			m.comp.Insert(msg.Content)
		}
		m.dirty = true
	case tea.MouseMsg:
		if m.child != nil {
			return m.toChild(msg)
		}
		return m.mouse(msg)
	}
	return nil
}

// View returns the frame; it paints only when something changed since the
// last one.
//
// While a child is shown in place, the frame is the child's, under the
// header that names the parent; the window title and the status reported
// to the pane stay the parent's.
func (m *Model) View() tea.View {
	cached, cursor := m.frame()
	v := tea.NewView(cached)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = m.title()
	v.ProgramStatus = m.programStatus()
	v.Cursor = cursor
	return v
}

// frame paints what changed and returns the frame and its cursor: the
// parent's, or that of the child shown in place, which is in turn its
// own or its child's.
func (m *Model) frame() (string, *tea.Cursor) {
	if cv := m.child; cv != nil {
		if cv.m.parent != m.st.Title {
			cv.m.parent, cv.m.dirty = m.st.Title, true
		}
		return cv.m.frame()
	}
	if m.dirty {
		m.render()
	}
	return m.cached, m.cursor
}

// title is the window title (OSC 2): the conversation's title, without
// its control characters.
func (m *Model) title() string {
	t := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, m.st.Title)
	if strings.TrimSpace(t) == "" {
		return ui.AI("title")
	}
	return t
}

// programStatus is the OSC 7501 report of the conversation's status:
// working, blocked on a question, or idle; idle again once the view quits,
// so a pane does not keep a status nobody updates.
func (m *Model) programStatus() *tea.ProgramStatus {
	s := &tea.ProgramStatus{State: tea.ProgramStateIdle}
	if m.quitting {
		return s
	}
	switch m.st.Status {
	case conv.Working:
		s.State = tea.ProgramStateWorking
	case conv.Blocked:
		s.State, s.Kind = tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion
	}
	return s
}

// retheme builds the theme anew; a theme that changed gets a new painter
// and new styles, and every entry is built again.
func (m *Model) retheme() {
	t, err := ui.NewTheme(m.look)
	if err != nil || t == m.theme {
		return
	}
	m.theme = t
	m.gen++
	m.styles = newStyles(t, m.gen)
	m.styles.mode2027 = m.mode2027
	m.p = widget.NewPainter(t)
	m.p.Mode2027 = m.mode2027
	m.tr.restyle(m.styles)
	m.dirty = true
}

// events applies one batch of events and asks for the next.
func (m *Model) events(msg eventsMsg) tea.Cmd {
	resync, segments := false, false
	touched := map[string]bool{}
	for _, ev := range msg.events {
		if ev.Kind == conv.KindResync {
			resync = true
			continue
		}
		if ev.Seq != 0 && ev.Seq <= m.st.Seq {
			continue
		}
		if ev.Seq != 0 {
			m.st.Seq = ev.Seq
		}
		switch ev.Kind {
		case conv.KindHarness:
			if ev.Harness != nil {
				before := lastModel(&m.st)
				m.st.Apply(*ev.Harness)
				m.harnessEvent(*ev.Harness, touched)
				// A session that reports its model names it in the
				// divider of its segment.
				segments = segments || lastModel(&m.st) != before
			}
		case conv.KindStatus:
			m.st.Status = ev.Status
		case conv.KindTitle:
			m.st.Title = ev.Title
		case conv.KindQueue:
			m.st.Queue = slices.Clone(ev.Queue)
		case conv.KindSegment:
			if ev.Segment != nil {
				m.segment(*ev.Segment)
				segments = true
			}
		}
	}
	if resync && m.conv != nil {
		before := m.st.MCPFailed
		m.st = m.conv.Snapshot()
		m.tr.sync(&m.st)
		m.tellMCPFailed(before)
	} else if segments || m.st.Omitted != m.tr.omitted || len(m.st.Items) != len(m.tr.items) {
		m.tr.sync(&m.st)
	} else {
		m.tr.items = m.st.Items
		for id := range touched {
			if it, ok := m.st.Find(id); ok {
				m.tr.put(it)
			}
		}
	}
	m.syncCard()
	m.dirty = true
	if msg.ended {
		m.ended = true
		m.st.Status = conv.Ended
		// A request of an ended conversation can no longer be answered:
		// its card goes, so no key or click reaches it.
		m.card = nil
		m.picker, m.ask = nil, nil
		m.closeResume()
		if m.nested {
			// A child that ends stays shown, saying so, until esc.
			return nil
		}
		m.quitting = true
		return tea.Quit
	}
	return m.waitEvents()
}

// lastModel is the model of the last segment of s, "" without one.
func lastModel(s *conv.State) string {
	if n := len(s.Segments); n > 0 {
		return s.Segments[n-1].Model
	}
	return ""
}

// segment folds in the start of a harness session: the conversation runs
// on seg's harness from here on. The session the state holds is the
// outgoing one's, so until the new harness reports its own the status bar
// shows seg's harness and model, and no effort.
func (m *Model) segment(seg conv.Segment) {
	m.st.AddSegment(seg)
	m.st.Session = harness.SessionInfo{Harness: seg.Harness, Model: seg.Model, Cwd: m.st.Session.Cwd}
	if m.picker != nil {
		m.picker.fill(&m.st, m.infos, m.infosState == infosListing)
	}
}

// harnessEvent does what an event of the harness means beyond the state:
// it marks the items it changed and turns notices and the end of a turn
// that went wrong into toasts.
func (m *Model) harnessEvent(ev harness.Event, touched map[string]bool) {
	h := string(m.st.Harness)
	switch {
	case ev.Item != nil:
		touched[ev.Item.ID] = true
	case ev.Delta != nil:
		touched[ev.Delta.Item] = true
	case ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded:
		switch ev.Turn.Status {
		case harness.TurnInterrupted:
			m.toast(ui.AI("interrupted-turn"), m.styles.warning)
		case harness.TurnFailed:
			m.toast(ui.AI("turn-failed", ev.Turn.Err), m.styles.err)
		}
	case ev.Notice != nil:
		n := ev.Notice
		if n.Level == harness.NoticeDebug && !m.debug {
			return
		}
		style := m.styles.muted
		switch n.Level {
		case harness.NoticeWarn:
			style = m.styles.warning
		case harness.NoticeError:
			style = m.styles.err
		}
		switch n.Code {
		case harness.NoticeProvisional:
			m.toast(ui.AI("provisional", h), style)
		case harness.NoticeLineTooLong, harness.NoticeBadFrame, harness.NoticeInvalidEvent:
			m.toast(ui.AI("unreadable", h), style)
		case harness.NoticeMCPFailed:
			m.toast(ui.AI("mcp-failed", h, n.Text), style)
		default:
			m.toast(ui.AI("harness-notice", h, n.Text), style)
		}
	}
}

// tellMCPFailed tells the failure of the devtools tools that a snapshot
// holds, unless it is before, the failure the view held already: the
// notice itself may have come before the view subscribed, or among the
// events a resync dropped. A notice the view reads as an event is told by
// harnessEvent.
func (m *Model) tellMCPFailed(before string) {
	if f := m.st.MCPFailed; f != "" && f != before {
		m.toast(ui.AI("mcp-failed", string(m.st.Harness), f), m.styles.warning)
	}
}

// syncCard shows the card of the oldest waiting request, keeping the
// state of a card whose request still waits; an ended conversation has
// none, whatever requests its last state still holds.
func (m *Model) syncCard() {
	if len(m.st.Requests) == 0 || m.ended {
		if m.card != nil {
			m.card, m.dirty = nil, true
		}
		return
	}
	r := m.st.Requests[0]
	if m.card != nil && m.card.req.ID == r.ID {
		m.card.req = r
		return
	}
	m.card = newCard(r, m.st.Harness)
	m.dirty = true
}

// toast shows a notice for ui.NoticeLife.
func (m *Model) toast(text string, style screen.Style) {
	m.toasts = append(m.toasts, toast{text: text, style: style, until: m.now().Add(ui.NoticeLife)})
	if len(m.toasts) > maxToasts {
		m.toasts = m.toasts[len(m.toasts)-maxToasts:]
	}
	m.dirty = true
}

// tick moves the animation on: the spinners and elapsed times of running
// cards, and the toasts whose time is up.
func (m *Model) tick() {
	now := m.now()
	n := len(m.toasts)
	m.toasts = slices.DeleteFunc(m.toasts, func(t toast) bool { return !now.Before(t.until) })
	if len(m.toasts) != n {
		m.dirty = true
	}
	if m.tr.tick() {
		m.dirty = true
	}
}

// done takes the result of a call into the conversation.
func (m *Model) done(msg doneMsg) {
	switch msg.op {
	case opSend:
		m.pending = max(m.pending-1, 0)
		if msg.err != nil {
			m.toast(ui.AI("not-sent", msg.err.Error()), m.styles.err)
		}
	case opAnswer:
		if msg.err != nil {
			if m.card != nil {
				m.card.sent = false
			}
			m.toast(ui.AI("not-answered", msg.err.Error()), m.styles.err)
		}
	case opInterrupt:
		switch {
		case msg.err != nil:
			m.toast(ui.AI("not-interrupted", msg.err.Error()), m.styles.err)
		case msg.cancel:
			m.toast(ui.AI("queue-dropped"), m.styles.warning)
		}
	case opSwitch:
		m.switching, m.held = false, nil
		if msg.err != nil {
			m.toast(switchError(msg.err, msg.to), m.styles.err)
		}
	}
	m.dirty = true
}

// switchError is the notice of a switch that failed.
func switchError(err error, to harness.Name) string {
	switch {
	case errors.Is(err, conv.ErrSameHarness):
		return ui.AI("same-harness", string(to))
	case errors.Is(err, conv.ErrSwitching):
		return ui.AI("switching-already")
	case errors.Is(err, conv.ErrNoHarness):
		return ui.AI("no-harness", string(to))
	}
	return ui.AI("not-switched", err.Error())
}

// listed takes the harnesses' models. A failure is a notice, and the next
// opening of the picker lists them again; the harnesses that were listed
// keep their models.
func (m *Model) listed(msg infosMsg) {
	m.infosState = infosListed
	if msg.infos != nil {
		m.infos = msg.infos
	}
	if msg.err != nil {
		m.infosState = infosNone
		m.toast(ui.AI("no-models", msg.err.Error()), m.styles.err)
	}
	if m.picker != nil {
		m.picker.fill(&m.st, m.infos, false)
	}
	m.dirty = true
}

// listInfos is the command that lists the harnesses' models, nil when
// there is nothing to list with or a listing runs or has succeeded. It is
// bounded by harnessesWait even when Options.Harnesses does not heed its
// context: the goroutine it runs on is then left to end by itself.
func (m *Model) listInfos() tea.Cmd {
	f := m.o.Harnesses
	if f == nil || m.infosState != infosNone {
		return nil
	}
	m.infosState = infosListing
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, harnessesWait)
		defer cancel()
		got := make(chan infosMsg, 1)
		go func() {
			infos, err := f(ctx)
			got <- infosMsg{infos: infos, err: err}
		}()
		select {
		case msg := <-got:
			return msg
		case <-ctx.Done():
			return infosMsg{err: ctx.Err()}
		}
	}
}

// openPicker opens the harness picker and lists the models when they are
// not listed yet.
func (m *Model) openPicker() tea.Cmd {
	cmd := m.listInfos()
	m.picker = newPicker(&m.st, m.infos, m.infosState == infosListing)
	m.dirty = true
	return cmd
}

// turnRuns reports whether a turn runs, which a switch waits for or
// interrupts.
func (m *Model) turnRuns() bool {
	return m.st.Status == conv.Working || m.st.Status == conv.Blocked || m.st.Turn != ""
}

// requestSwitch asks for a switch: refused at once when one is on its way
// or the harness runs already, asked about when a turn runs, else made. A
// send still on its way counts as a turn that runs: the switch waits for
// it in Model.call, and by the time the switch reaches the host the send
// may have started a turn that the events have not shown yet, which the
// host would then wait for without the user having chosen to.
func (m *Model) requestSwitch(to conv.SwitchTo) tea.Cmd {
	switch {
	case m.switching:
		m.toast(ui.AI("switching-already"), m.styles.warning)
		return nil
	case to.Harness == m.st.Harness:
		m.toast(ui.AI("same-harness", string(to.Harness)), m.styles.warning)
		return nil
	case m.turnRuns() || m.pending > 0:
		m.ask = &switchAsk{to: to}
		m.dirty = true
		return nil
	}
	return m.switchTo(to)
}

// switchTo makes the switch through the conversation. Its result is a
// notice only when it failed: the divider and the status bar show one that
// worked.
func (m *Model) switchTo(to conv.SwitchTo) tea.Cmd {
	m.switching = true
	m.toast(ui.AI("switching", string(to.Harness)), m.styles.muted)
	c := m.conv
	return m.call(opSwitch, func(ctx context.Context) doneMsg {
		return doneMsg{op: opSwitch, err: c.Switch(ctx, to), to: to.Harness}
	})
}

// slash runs the /harness command with its arguments: none opens the
// picker, a harness's name and optionally a model switch.
func (m *Model) slash(args []string) tea.Cmd {
	switch {
	case len(args) == 0:
		return m.openPicker()
	case len(args) > 2:
		m.toast(ui.AI("harness-usage"), m.styles.warning)
		return nil
	case !harness.Name(args[0]).Valid():
		m.toast(ui.AI("no-harness", args[0]), m.styles.err)
		return nil
	}
	to := conv.SwitchTo{Harness: harness.Name(args[0])}
	if len(args) == 2 {
		to.Model = args[1]
	}
	return m.requestSwitch(to)
}

// openResume opens the conversation picker of /resume over the view, and
// starts its first search; without a Search it is a notice instead.
func (m *Model) openResume() tea.Cmd {
	if m.o.Search == nil {
		m.toast(ui.AI("no-search"), m.styles.warning)
		return nil
	}
	m.picker, m.ask = nil, nil
	m.resume = newConvPicker(m.ctx, m.o.Search, m.searches, m.o.Scopes, m.o.DefaultScope, m.o.Home, m.now)
	m.dirty = true
	return m.resume.start()
}

// closeResume closes the conversation picker and cancels its search.
func (m *Model) closeResume() {
	if m.resume != nil {
		m.resume.close()
		m.resume, m.dirty = nil, true
	}
}

// resumeOutcome does what a key or a click did to the conversation
// picker: a choice ends the view with it, a cancel closes the picker.
func (m *Model) resumeOutcome(cmd tea.Cmd, out pickOutcome) tea.Cmd {
	m.dirty = true
	switch out {
	case pickChosen:
		r, ok := m.resume.chosen()
		if !ok {
			return nil
		}
		m.picked = &r
		m.closeResume()
		m.quitting = true
		return tea.Quit
	case pickCanceled:
		m.closeResume()
		return nil
	}
	return cmd
}

// busy reports whether a turn runs or messages wait: what an esc
// interrupts.
func (m *Model) busy() bool {
	return m.st.Status == conv.Working || m.st.Status == conv.Blocked || m.st.Turn != "" || len(m.st.Queue) > 0 || m.pending > 0
}

// sendText sends text as a message. Typed while a turn runs it is queued
// by the harness's driver until the turn ends; the host counts it in the
// queue, which the status bar shows. Typed while a switch is on its way it
// is held in the view until the switch returns, one of m.held, which a
// second esc drops.
func (m *Model) sendText(text string) tea.Cmd {
	m.pending++
	c := m.conv
	var held *heldSends
	if m.switching {
		if m.held == nil {
			m.held = &heldSends{}
		}
		held = m.held
	}
	return m.call(opSend, func(ctx context.Context) doneMsg {
		if held != nil {
			if !held.start() {
				return doneMsg{op: opSend, dropped: true}
			}
			defer held.started.Done()
		}
		_, err := c.Send(ctx, harness.Input{Text: text})
		return doneMsg{op: opSend, err: err}
	})
}

// call returns the command of a call into the conversation: it waits until
// the call made before it has returned, then makes its own. While a switch
// is on its way an answer or an interrupt waits instead for the call made
// before the switch and the one made last beside it; every other call
// waits for the one made last beside a switch too. The view's end ends
// the wait, and the call is not made then.
func (m *Model) call(o op, f func(ctx context.Context) doneMsg) tea.Cmd {
	done, ctx := make(chan struct{}), m.ctx
	var waits [2]chan struct{}
	if m.switching && (o == opAnswer || o == opInterrupt) {
		waits = [2]chan struct{}{m.beforeSwitch, m.lastSide}
		m.lastSide = done
	} else {
		waits = [2]chan struct{}{m.lastCall, m.lastSide}
		if o == opSwitch {
			m.beforeSwitch = m.lastCall
		}
		m.lastCall = done
	}
	return func() tea.Msg {
		defer close(done)
		for _, prev := range waits {
			if prev == nil {
				continue
			}
			select {
			case <-prev:
			case <-ctx.Done():
				return doneMsg{op: o, err: ctx.Err()}
			}
		}
		return f(ctx)
	}
}

// interrupt is esc: the first interrupts the running turn, a second within
// escWindow also drops the queued messages, those the view holds behind a
// switch among them: it waits for the held sends that have started, so
// that the host's queue it drops holds them.
func (m *Model) interrupt() tea.Cmd {
	now := m.now()
	second := !m.escAt.IsZero() && now.Sub(m.escAt) <= escWindow
	if !second && !m.busy() {
		return nil
	}
	if second {
		m.escAt = time.Time{}
	} else {
		m.escAt = now
	}
	var held *heldSends
	if second && m.held != nil {
		held, m.held = m.held, nil
		held.drop()
	}
	c := m.conv
	return m.call(opInterrupt, func(ctx context.Context) doneMsg {
		if held != nil {
			held.started.Wait()
		}
		err := c.Interrupt(ctx, second)
		return doneMsg{op: opInterrupt, err: err, cancel: second}
	})
}

// answer sends the answer of the card's request.
func (m *Model) answer(a harness.Answer) tea.Cmd {
	if m.card == nil || m.card.sent {
		return nil
	}
	m.card.sent = true
	m.dirty = true
	c, id := m.conv, m.card.req.ID
	return m.call(opAnswer, func(ctx context.Context) doneMsg {
		return doneMsg{op: opAnswer, err: c.Answer(ctx, id, a)}
	})
}

// expand opens or closes a card: the one clicked last while it is there,
// else the last card of the transcript.
func (m *Model) expand() {
	id := m.selected
	if _, ok := m.tr.entries[id]; !ok || id == "" {
		id = m.tr.lastCard()
	}
	if id != "" && m.tr.toggle(id) {
		m.selected = id
		m.dirty = true
	}
}

// key handles a key press: an open picker or dialog takes every key;
// else the keys of the whole view first, then those of the card while a
// request waits, then the composer's.
func (m *Model) key(msg tea.KeyPressMsg) tea.Cmd {
	act := bindings[msg.String()]
	if m.child != nil {
		return m.childKey(msg)
	}
	if act == actInterrupt && m.attachCancel != nil && m.resume == nil && m.picker == nil && m.ask == nil {
		// esc while an attach is pending backs out of it, and does
		// nothing else: the child never takes the view over later.
		m.cancelAttach()
		m.side.focused, m.dirty = false, true
		return nil
	}
	switch {
	case m.resume != nil:
		return m.resumeOutcome(m.resume.key(act, msg, rowsFit(m.h-2)))
	case m.picker != nil:
		return m.pickerKey(act)
	case m.ask != nil:
		return m.askKey(act)
	case m.side.focused:
		if cmd, ok := m.sidebarKey(act); ok {
			return cmd
		}
	case act == actChildren:
		if m.sidebarAvailable() {
			m.side.hidden, m.side.focused, m.dirty = false, true, true
			m.syncSidebar()
		}
		return nil
	}
	switch act {
	case actInterrupt:
		return m.interrupt()
	case actExpand:
		m.expand()
		return nil
	case actQuit:
		if !m.comp.Empty() {
			m.comp.Reset()
			m.dirty = true
			return nil
		}
		m.quitting = true
		return tea.Quit
	case actEOF:
		if m.comp.Empty() {
			m.quitting = true
			return tea.Quit
		}
	case actPageUp, actPageDown:
		n := max(m.h/2, 1)
		if act == actPageUp {
			n = -n
		}
		m.scroll.ScrollBy(n)
		m.dirty = true
		return nil
	}
	if m.card != nil {
		return m.cardKey(act, msg)
	}
	if m.ended {
		return nil
	}
	before := m.comp
	defer func() {
		if m.comp.s != before.s || m.comp.cur != before.cur {
			m.dirty = true
		}
	}()
	w := m.composerWidth()
	switch act {
	case actSend:
		text := m.comp.Text()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		m.comp.Reset()
		if args, ok := harnessCommand(text); ok {
			return m.slash(args)
		}
		if args, ok := resumeCommand(text); ok {
			if len(args) > 0 {
				m.toast(ui.AI("resume-usage"), m.styles.warning)
				return nil
			}
			return m.openResume()
		}
		m.scroll.ScrollToBottom()
		return m.sendText(text)
	case actNewline:
		m.comp.Newline()
	case actLeft:
		m.comp.Left()
	case actRight:
		m.comp.Right()
	case actUp:
		m.comp.Up(w)
	case actDown:
		m.comp.Down(w)
	case actHome:
		m.comp.Home()
	case actEnd:
		m.comp.End()
	case actBackspace:
		m.comp.Backspace()
	case actDelete:
		m.comp.Delete()
	case actKillToStart:
		m.comp.KillToStart()
	case actKillWord:
		m.comp.KillWord()
	case actKillLine:
		m.comp.KillLine()
	case actSpace:
		m.comp.Insert(" ")
	default:
		if t := typed(msg); t != "" {
			m.comp.Insert(t)
		}
	}
	return nil
}

// pickerKey handles a key while the picker is open: up and down (tab and
// shift+tab too) move, enter switches to the highlighted row, esc and
// ctrl+c close it.
func (m *Model) pickerKey(act action) tea.Cmd {
	p := m.picker
	switch act {
	case actInterrupt, actQuit:
		m.picker = nil
	case actUp, actBackTab:
		p.move(-1)
	case actDown, actTab:
		p.move(1)
	case actSend:
		to, ok := p.choose(p.sel)
		if !ok {
			return nil
		}
		m.picker = nil
		m.dirty = true
		return m.requestSwitch(to)
	default:
		return nil
	}
	m.dirty = true
	return nil
}

// askKey handles a key while the dialog of a switch is open: left and
// right (tab and shift+tab too) move, enter takes the highlighted button,
// esc and ctrl+c cancel the switch.
func (m *Model) askKey(act action) tea.Cmd {
	a := m.ask
	switch act {
	case actInterrupt, actQuit:
		m.ask = nil
	case actLeft, actBackTab, actUp:
		a.sel = (a.sel + askButtons - 1) % askButtons
	case actRight, actTab, actDown:
		a.sel = (a.sel + 1) % askButtons
	case actSend:
		return m.askChoose(a.sel)
	default:
		return nil
	}
	m.dirty = true
	return nil
}

// askChoose takes button i of the dialog: the switch is made, waiting for
// the turn or interrupting it.
func (m *Model) askChoose(i int) tea.Cmd {
	to, ok := m.ask.choose(i)
	if !ok {
		return nil
	}
	m.ask = nil
	m.dirty = true
	return m.switchTo(to)
}

// typed is the text a key types: its text when no ctrl or alt is held.
func typed(msg tea.KeyPressMsg) string {
	if msg.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) != 0 {
		return ""
	}
	return msg.Text
}

// cardKey handles a key while the card of a request has the keys. While
// its answer is on its way the card takes none: the answer sent stays the
// one shown.
func (m *Model) cardKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	c := m.card
	if c.sent || (act == actNone && typed(msg) == "") {
		return nil
	}
	m.dirty = true
	if c.onField() {
		switch act {
		case actSend:
			if a, ok := c.enter(); ok {
				return m.answer(a)
			}
			return nil
		case actUp, actBackTab:
			c.move(-1)
		case actDown, actTab:
			c.move(1)
		case actLeft:
			c.other.Left()
		case actRight:
			c.other.Right()
		case actHome:
			c.other.Home()
		case actEnd:
			c.other.End()
		case actBackspace:
			c.other.Backspace()
		case actDelete:
			c.other.Delete()
		case actKillToStart:
			c.other.KillToStart()
		case actKillWord:
			c.other.KillWord()
		case actSpace:
			c.other.Insert(" ")
		default:
			if t := typed(msg); t != "" {
				c.other.Insert(t)
			}
		}
		return nil
	}
	switch act {
	case actSend:
		if a, ok := c.enter(); ok {
			return m.answer(a)
		}
	case actUp, actLeft, actBackTab:
		c.move(-1)
	case actDown, actRight, actTab:
		c.move(1)
	case actSpace:
		if c.isQuestion() && c.question().Multi && c.sel < len(c.question().Options) {
			c.toggle(c.sel)
		} else if a, ok := c.choose(c.sel); ok {
			return m.answer(a)
		}
	default:
		if t := typed(msg); t != "" && c.isQuestion() && c.hasField() {
			c.sel = c.fieldIndex()
			c.other.Insert(t)
		}
	}
	return nil
}

// mouse routes a mouse event through the hit map of the last frame: the
// wheel scrolls the transcript, a click on a card's header opens or closes
// it, a click on a button of the request's card chooses it.
func (m *Model) mouse(msg tea.MouseMsg) tea.Cmd {
	ev, ok := mouseEvent(msg)
	if !ok {
		return nil
	}
	res := m.p.Handle(ev)
	if res.Handled {
		m.dirty = true
		return nil
	}
	if ev.Action != widget.Press || ev.Button != widget.ButtonLeft {
		return nil
	}
	if m.picker != nil || m.ask != nil || m.resume != nil {
		return m.overlayClick(res)
	}
	if i, ok := sideRowOf(res.Target); ok {
		return m.openChild(i)
	}
	if id, ok := strings.CutSuffix(res.Target, keyHeader); ok {
		m.selected = id
		if m.tr.toggle(id) {
			m.dirty = true
		}
		return nil
	}
	if m.card != nil && !m.card.sent {
		if res.Target == keyField {
			m.card.sel, m.dirty = m.card.fieldIndex(), true
			return nil
		}
		if i, ok := buttonOf(res.Target); ok {
			m.dirty = true
			if a, ok := m.card.choose(i); ok {
				return m.answer(a)
			}
		}
	}
	return nil
}

// overlayClick handles a click while a picker or the dialog is open: a
// result of the conversation picker is chosen and a scope searched; a row
// of the harness picker switches to it; a click outside either picker
// closes it; a button of the dialog is taken, a click outside it does
// nothing.
func (m *Model) overlayClick(res widget.Result) tea.Cmd {
	if m.resume != nil {
		if res.Outside {
			m.closeResume()
			return nil
		}
		return m.resumeOutcome(m.resume.click(res.Target))
	}
	if p := m.picker; p != nil {
		if res.Outside {
			m.picker, m.dirty = nil, true
			return nil
		}
		if i, ok := pickerRowOf(res.Target); ok {
			if to, ok := p.choose(i); ok {
				m.picker, m.dirty = nil, true
				return m.requestSwitch(to)
			}
		}
		return nil
	}
	if i, ok := askButtonOf(res.Target); ok && !res.Outside {
		return m.askChoose(i)
	}
	return nil
}

// composerWidth is the width of the composer's text: the screen less the
// border, the padding and the prompt mark.
func (m *Model) composerWidth() int { return max(m.mainWidth()-6, 1) }

// tree builds the element tree of a frame and its overlays: the
// transcript, the card of a waiting request, the composer and the status
// bar, one under the other, with the children sidebar on the right of all
// but the status bar while it is shown, and the header over them in the
// view of a child; then the picker or the dialog of a switch in the
// middle, and the toasts over everything.
func (m *Model) tree() (*widget.Element, []widget.Overlay) {
	st := m.styles
	tr := &widget.Element{Key: keyTranscript, Scroll: m.scroll, Items: m.tr, H: widget.Fill(1), Pad: widget.PadXY(1, 0)}
	var kids []*widget.Element
	if m.nested {
		kids = append(kids, m.headerElement())
	}
	kids = append(kids, tr)
	if m.card != nil {
		kids = append(kids, m.card.element(m.mainWidth()-4, m.h/2, st))
	}
	kids = append(kids, m.composerElement())
	if m.sidebarShown() {
		main := widget.Col(kids...)
		main.W, main.H = widget.Fill(1), widget.Fill(1)
		body := widget.RowOf(main, m.sidebarElement(sidebarWidth(m.w), m.h-1))
		body.H = widget.Fill(1)
		kids = []*widget.Element{body}
	}
	kids = append(kids, statusBar(&m.st, m.o.Place, m.w, st))
	root := widget.Col(kids...)
	root.W, root.H = widget.Fill(1), widget.Fill(1)
	var overlays []widget.Overlay
	switch {
	case m.resume != nil:
		overlays = append(overlays, widget.Overlay{El: m.resume.element(max(m.w-4, 1), max(m.h-2, 1), st), Modal: true})
	case m.picker != nil:
		overlays = append(overlays, widget.Overlay{El: m.picker.element(m.w-4, m.h-2, st), Modal: true})
	case m.ask != nil:
		overlays = append(overlays, widget.Overlay{El: m.ask.element(m.w-4, st), Modal: true})
	}
	if t := m.toastElement(); t != nil {
		overlays = append(overlays, widget.Overlay{El: t, Place: widget.PlaceTopRight})
	}
	return root, overlays
}

// composerElement is the composer in its box: the prompt mark and the
// text, at most a third of the screen high with the box.
func (m *Model) composerElement() *widget.Element {
	st := m.styles
	w := m.composerWidth()
	maxLines := max(m.h/3-2, 1)
	lines := m.comp.height(w, maxLines)
	placeholder := ui.AI("placeholder")
	switch {
	case m.ended:
		placeholder = ui.AI("placeholder-ended")
	case m.busy():
		placeholder = ui.AI("placeholder-busy")
	}
	text := m.comp.element(keyComposerText, w, lines, placeholder, st.ink, st.muted, st.mode2027)
	mark := st.accent
	if m.card != nil || m.ended {
		mark = st.muted
	}
	row := widget.RowOf(gutter(st.theme.Glyph(ui.GlyphPrompt), mark), text)
	box := widget.Col(row)
	box.Key = keyComposer
	box.Border = widget.BorderRounded
	box.BorderStyle = st.muted
	box.Pad = widget.PadXY(1, 0)
	box.H = widget.Fixed(lines + 2)
	return box
}

// toastElement is the toasts, newest last, in one box; nil when there are
// none.
func (m *Model) toastElement() *widget.Element {
	if len(m.toasts) == 0 {
		return nil
	}
	st := m.styles
	col := widget.Col()
	width := 0
	for _, t := range m.toasts {
		col.Children = append(col.Children, widget.Text(widget.Span{Text: t.text, Style: t.style}))
		width = max(width, ui.Width(t.text))
	}
	col.Key = keyToasts
	col.Border = widget.BorderRounded
	col.BorderStyle = st.muted
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(min(width+4, max(m.w/2, 24), m.w))
	return col
}
