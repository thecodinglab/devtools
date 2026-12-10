package tui

import (
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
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

// escWindow is how long after an esc that interrupted a second esc also
// drops the queued messages (section 8, Interrupt).
const escWindow = 2 * time.Second

// maxToasts bounds the toasts shown at once; the oldest goes first.
const maxToasts = 3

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
)

// bindings are the keys of the view, by bubbletea's names. ctrl+j, and
// ctrl+h, ctrl+k and ctrl+l with it, move the focus between the panes of
// devtools and are never bound; ctrl+s, steering, is P4.
var bindings = map[string]action{
	"enter": actSend, "shift+enter": actNewline, "alt+enter": actNewline,
	"esc": actInterrupt, "ctrl+o": actExpand, "ctrl+c": actQuit, "ctrl+d": actEOF,
	"left": actLeft, "ctrl+b": actLeft, "right": actRight, "ctrl+f": actRight,
	"up": actUp, "ctrl+p": actUp, "down": actDown, "ctrl+n": actDown,
	"home": actHome, "ctrl+a": actHome, "end": actEnd, "ctrl+e": actEnd,
	"backspace": actBackspace, "delete": actDelete, "ctrl+u": actKillToStart,
	"ctrl+w": actKillWord, "alt+backspace": actKillWord, "alt+d": actKillLine,
	"pgup": actPageUp, "pgdown": actPageDown, "tab": actTab, "shift+tab": actBackTab, "space": actSpace,
}

// op names a call into the conversation whose result comes back as a
// doneMsg.
type op uint8

const (
	opSend op = iota
	opAnswer
	opInterrupt
)

// doneMsg is the result of a call into the conversation.
type doneMsg struct {
	op     op
	err    error
	cancel bool // an interrupt that dropped the queue
}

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
	selected string        // the card clicked last, which ctrl+o opens
	pending  int           // sends on their way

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
	m.tr.sync(&m.st)
	m.syncCard()
	m.ended = m.st.Status == conv.Ended
	m.dirty = true
	return m
}

// Close ends the model's subscription and the calls in flight, and frees
// the Docs of streaming code blocks.
func (m *Model) Close() {
	m.cancel()
	if m.sub != nil {
		m.sub.Close()
	}
	m.tr.close()
}

// Init starts the batches of events, the watch of the terminal and the
// first message, and asks the terminal for its background colour.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitEvents(), tea.RequestBackgroundColor}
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
	case tea.ColorProfileMsg:
		m.look.Colors = profileColors(msg.Profile)
		m.retheme()
	case tea.BackgroundColorMsg:
		m.look.Known, m.look.Dark = true, msg.IsDark()
		m.retheme()
	case tea.ModeReportMsg:
		if reports2027(msg) && !m.mode2027 {
			m.mode2027, m.p.Mode2027, m.styles.mode2027, m.dirty = true, true, true, true
		}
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
	case tea.KeyPressMsg:
		return m.key(msg)
	case tea.PasteMsg:
		switch {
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
		return m.mouse(msg)
	}
	return nil
}

// View returns the frame; it paints only when something changed since the
// last one.
func (m *Model) View() tea.View {
	if m.dirty {
		m.render()
	}
	v := tea.NewView(m.cached)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = m.title()
	v.ProgramStatus = m.programStatus()
	v.Cursor = m.cursor
	return v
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
	resync := false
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
				m.st.Apply(*ev.Harness)
				m.harnessEvent(*ev.Harness, touched)
			}
		case conv.KindStatus:
			m.st.Status = ev.Status
		case conv.KindTitle:
			m.st.Title = ev.Title
		case conv.KindQueue:
			m.st.Queue = slices.Clone(ev.Queue)
		}
	}
	if resync && m.conv != nil {
		m.st = m.conv.Snapshot()
		m.tr.sync(&m.st)
	} else if m.st.Omitted != m.tr.omitted || len(m.st.Items) != len(m.tr.items) {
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
		m.ended, m.quitting = true, true
		m.st.Status = conv.Ended
		return tea.Quit
	}
	return m.waitEvents()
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
		default:
			m.toast(ui.AI("harness-notice", h, n.Text), style)
		}
	}
}

// syncCard shows the card of the oldest waiting request, keeping the
// state of a card whose request still waits.
func (m *Model) syncCard() {
	if len(m.st.Requests) == 0 {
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
	}
	m.dirty = true
}

// busy reports whether a turn runs or messages wait: what an esc
// interrupts.
func (m *Model) busy() bool {
	return m.st.Status == conv.Working || m.st.Status == conv.Blocked || m.st.Turn != "" || len(m.st.Queue) > 0 || m.pending > 0
}

// sendText sends text as a message. Typed while a turn runs it is queued
// by the harness's driver until the turn ends; the host counts it in the
// queue, which the status bar shows.
func (m *Model) sendText(text string) tea.Cmd {
	m.pending++
	c := m.conv
	return m.call(opSend, func(ctx context.Context) doneMsg {
		_, err := c.Send(ctx, harness.Input{Text: text})
		return doneMsg{op: opSend, err: err}
	})
}

// call returns the command of a call into the conversation: it waits until
// the call made before it has returned, then makes its own. The view's end
// ends the wait, and the call is not made then.
func (m *Model) call(o op, f func(ctx context.Context) doneMsg) tea.Cmd {
	prev, done, ctx := m.lastCall, make(chan struct{}), m.ctx
	m.lastCall = done
	return func() tea.Msg {
		defer close(done)
		if prev != nil {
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
// escWindow also drops the queued messages.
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
	c := m.conv
	return m.call(opInterrupt, func(ctx context.Context) doneMsg {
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

// key handles a key press: the keys of the whole view first, then those of
// the card while a request waits, then the composer's.
func (m *Model) key(msg tea.KeyPressMsg) tea.Cmd {
	act := bindings[msg.String()]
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

// composerWidth is the width of the composer's text: the screen less the
// border, the padding and the prompt mark.
func (m *Model) composerWidth() int { return max(m.w-6, 1) }

// tree builds the element tree of a frame and its overlays: the
// transcript, the card of a waiting request, the composer and the status
// bar, one under the other, and the toasts over them.
func (m *Model) tree() (*widget.Element, []widget.Overlay) {
	st := m.styles
	tr := &widget.Element{Key: keyTranscript, Scroll: m.scroll, Items: m.tr, H: widget.Fill(1), Pad: widget.PadXY(1, 0)}
	kids := []*widget.Element{tr}
	if m.card != nil {
		kids = append(kids, m.card.element(m.w-4, m.h/2, st))
	}
	kids = append(kids, m.composerElement(), statusBar(&m.st, m.o.Place, m.w, st))
	root := widget.Col(kids...)
	root.W, root.H = widget.Fill(1), widget.Fill(1)
	var overlays []widget.Overlay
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
