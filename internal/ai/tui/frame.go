package tui

import (
	"context"
	"errors"
	"io"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/screen"
	"devtools/internal/widget"
)

// The output stage (section 8 of docs/ai-plan.md, verified in P0):
// bubbletea calls View after every message, not once per frame, so the
// events of the conversation reach the model in batches, one message per
// frame at most, and View returns the string of the last frame unless
// something changed since. Batching cut the CPU of a stream by about 40 %
// in P0; frames are coalesced to widget.MaxFPS (60), since 120 doubled the
// writes for nothing.
//
// A frame is the model's element tree laid out and painted by widget onto
// a screen.Canvas, which renders it into the string of a tea.View; the
// cells are overwritten in place, never cleared first.

// The keys of the elements the model looks up in the hit map or keeps
// across frames. They are names, never shown.
const (
	keyTranscript    = "transcript"
	keyComposer      = "composer"
	keyComposerText  = "composer/text"
	keyStatus        = "status"
	keyCard          = "card"
	keyButton        = "/b/"
	keyField         = "card/field"
	keyReason        = "card/reason"
	keyHeader        = "/h"
	keyDiff          = "/diff/" // after the item's id: the panel of a file's diff, then its index and the index of its part
	keyOutput        = "/out"   // after the item's id: the panel of its output
	keyMore          = "/more/" // after the item's id: a line of its card that says what the card leaves out, then which; a click shows the card whole
	keyMoreCut       = "cut"    // after keyMore: the line of a card whose item the connection cut
	keyMoreCmd       = "cmd"    // after keyMore: the line under a command that says how many of its lines are left out
	keyMoreDiff      = "diff/"  // after keyMore: the line under the diff of a file, then its index and the index of its part
	keyOmitted       = "omitted"
	keyToasts        = "toasts"
	keyToastRow      = "toasts/" // and the toast's index
	keyQueue         = "queue"
	keyModels        = "models"
	keyModelRow      = "models/row/" // and the row's index, then keyModelEffort and the effort's
	keyModelEffort   = "/e/"
	keyDivider       = "segment/" // and the item it goes before, "/", its place among the dividers there
	keyPicker        = "picker"
	keyPickerRow     = "picker/row/" // and the row's index
	keyAsk           = "ask"
	keyAskButton     = "ask/b/" // and the button's index
	keyResume        = "resume"
	keyResumeQuery   = "resume/query"
	keyResumeRow     = "resume/row/"   // and the result's index
	keyResumeScope   = "resume/scope/" // and the scope's index
	keySidebar       = "sidebar"
	keySideRow       = "sidebar/row/" // and the child's index
	keyChildHeader   = "child/header"
	keyOpen          = "/open"          // after the item's id: the affordance that opens the view of its agent
	keyPhase         = "phase/"         // and the phase's index: the row of a phase in a workflow's overview
	keyWorkflowAgent = "agent/"         // and the agent's index: the row of a workflow's agent without an id
	keySideAgentRow  = "sidebar/agent/" // and the agent's index among the sidebar's agents
	keyAgents        = "agents"         // the overlay of the agents and the children on a narrow screen
	keyAgentBar      = "agent/bar"      // the bar of an agent's view, in place of the composer
	keyStrip         = "strip"          // the running agents over the composer (agentstrip.go)
	keyStripRow      = "strip/row/"     // and the agent's index among those that run
	keySearch        = "search"
	keySearchField   = "search/field"
	keyLines         = "lines"
	keyKeys          = "keys"
	keyMatch         = "/match" // after the item's id: the text holding the search's current match
	keyPalette       = "palette"
	keyPaletteRow    = "palette/row/" // and the row's index
	keyComplete      = "complete"
	keyCompleteRow   = "complete/row/" // and the path's index
	keyJump          = "jump/bottom"   // the pill that counts the rows below and goes to them
	keyPill          = "pill"          // the line over the composer that holds the pill
	keyEcho          = "echo/"         // and the number of a send: the message on its way to the harness
	keyTurnFail      = "turn/failed/"  // and the row's number: the row of a failed turn
	keyEnded         = "ended"         // the last row of a conversation that has ended
	keyFold          = "turn/fold/"    // and the turn's key: the fold line of a turn
)

// tickEvery is the interval of the animation: the spinner of a running
// card, its elapsed time, the time of the running turn in the status bar
// (progress.go), and the toasts that leave. Ticks run only while
// something animates.
const tickEvery = 125 * time.Millisecond

// eventsMsg is one frame's batch of the conversation's events. ended says
// that the conversation ended after them.
type eventsMsg struct {
	events []conv.Event
	ended  bool
}

// tickMsg is one tick of the animation.
type tickMsg struct{}

// pacer turns the conversation's queue into one message per frame: it
// waits for an event, then for the rest of the frame since the last batch,
// and takes everything queued by then. Only one wait runs at a time: the
// model asks for the next batch when it has taken the last, so the pacer's
// state belongs to whichever command runs it.
type pacer struct {
	co   *widget.Coalescer
	now  func() time.Time
	wait func(ctx context.Context, d time.Duration)
}

func newPacer(now func() time.Time) *pacer {
	return &pacer{co: widget.NewCoalescer(widget.MaxFPS), now: now, wait: sleep}
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// next returns the next batch of sub's events, or nil once ctx ended.
func (p *pacer) next(ctx context.Context, sub *conv.Sub) tea.Msg {
	ev, err := sub.Next(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return eventsMsg{ended: true}
	}
	if d, ok := p.co.Want(p.now()); ok && d > 0 {
		p.wait(ctx, d)
	}
	evs, ended := drain(sub, []conv.Event{ev})
	p.co.Drawn(p.now())
	return eventsMsg{events: evs, ended: ended}
}

// drain appends what sub holds to evs without waiting, at most a queue's
// worth, and reports whether sub has ended.
func drain(sub *conv.Sub, evs []conv.Event) ([]conv.Event, bool) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for len(evs) < conv.QueueSize {
		ev, err := sub.Next(done)
		if err != nil {
			return evs, errors.Is(err, io.EOF)
		}
		evs = append(evs, ev)
	}
	return evs, false
}

// waitEvents is the command that delivers the next batch; nil without a
// subscription or a pacer (a test that hands the model its events).
func (m *Model) waitEvents() tea.Cmd {
	if m.sub == nil || m.pace == nil {
		return nil
	}
	pace, ctx, sub := m.pace, m.ctx, m.sub
	return func() tea.Msg { return pace.next(ctx, sub) }
}

// ensureTick starts the tick when something animates and none runs.
func (m *Model) ensureTick() tea.Cmd {
	if m.ticking || !m.animating() {
		return nil
	}
	m.ticking = true
	return tea.Tick(tickEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

// animating reports whether anything on screen changes with time: what
// runs in the transcript, the toasts that leave, the values shown ahead of
// the host that end (guess), and the times of the running agents over the
// composer.
func (m *Model) animating() bool {
	if m.ended {
		// nothing runs on in a conversation that has ended, however its
		// last items were left
		return m.toastsLeave()
	}
	return m.guessesLeave() || m.tr.running() || m.toastsLeave() || m.agentRuns() || m.stripShown()
}

// render lays the frame out, paints it and keeps its string. It is the
// only place that paints.
func (m *Model) render() {
	m.dirty = false
	m.imgs.frame++
	if m.w <= 0 || m.h <= 0 {
		m.cached, m.cursor = "", nil
		return
	}
	if m.canvas == nil {
		m.canvas = screen.New(m.w, m.h)
	} else if w, h := m.canvas.Size(); w != m.w || h != m.h {
		m.canvas.Resize(m.w, m.h)
	}
	root, overlays := m.tree()
	pill := m.newRows() > 0
	m.p.Frame(m.canvas, root, overlays...)
	again := m.afterFrame()
	// The rows of a transcript that follows its bottom have been seen; one
	// that reached the bottom in this layout no longer shows the pill.
	if m.scroll.Following() {
		m.seenRows = m.tr.reach()
		if pill {
			root, overlays = m.tree()
			again = true
		}
	}
	// A menu over the composer hangs from where the frame before put the
	// composer; when this frame moved it (the first frame, a composer
	// that grew), the menu is placed again.
	if o, ok := m.menuOverlay(); ok && (o.X != m.menuAt[0] || o.Y != m.menuAt[1]) {
		root, overlays = m.tree()
		again = true
	}
	if again {
		m.p.Frame(m.canvas, root, overlays...)
	}
	m.paintCursorRow()
	m.cached = m.canvas.Render()
	m.renders++
	m.cursor = m.cursorCell()
}

// cursorCell is where the terminal's cursor goes: in the composer, a bar
// in insert mode and a block in normal mode (vim.go), in the query of the
// search while it is typed, or in the free-text field of the card when it
// has the keys; nil elsewhere, in the transcript's line cursor, and while
// the picker or the dialog of a switch is open.
func (m *Model) cursorCell() *tea.Cursor {
	key, ed := keyComposerText, &m.comp
	shape := tea.CursorBar
	switch {
	case m.resume != nil:
		return m.resume.cursorIn(m.p)
	case m.picker != nil || m.models != nil || m.ask != nil || m.side.overlay:
		return nil
	case m.find != nil && m.find.typing:
		key, ed = keySearchField, &m.find.field
	case m.lines.on || m.find != nil:
		return nil
	case m.card != nil && m.card.onField():
		key, ed = keyField, &m.card.other
	case m.card != nil && m.card.declining && m.card.gone == "" && m.card.takesReason():
		key, ed = keyReason, &m.card.reason
	case m.card != nil || m.ended || m.ro != nil:
		return nil
	case m.vim.normal:
		shape = tea.CursorBlock
	}
	r, ok := m.p.Rect(key)
	if !ok || r.W <= 0 {
		return nil
	}
	x, y := ed.cursor(r.W)
	if y < 0 || y >= r.H {
		return nil
	}
	c := tea.NewCursor(r.X+min(x, r.W-1), r.Y+y)
	c.Shape = shape
	c.Blink = false
	return c
}

// mouseEvent turns a mouse message of bubbletea into one of widget.
func mouseEvent(msg tea.MouseMsg) (widget.Mouse, bool) {
	mm := msg.Mouse()
	ev := widget.Mouse{X: mm.X, Y: mm.Y}
	switch mm.Button {
	case tea.MouseLeft:
		ev.Button = widget.ButtonLeft
	case tea.MouseMiddle:
		ev.Button = widget.ButtonMiddle
	case tea.MouseRight:
		ev.Button = widget.ButtonRight
	case tea.MouseWheelUp:
		ev.Button = widget.WheelUp
	case tea.MouseWheelDown:
		ev.Button = widget.WheelDown
	}
	switch msg.(type) {
	case tea.MouseClickMsg, tea.MouseWheelMsg:
		ev.Action = widget.Press
	case tea.MouseReleaseMsg:
		ev.Action = widget.Release
	case tea.MouseMotionMsg:
		ev.Action = widget.Motion
	default:
		return ev, false
	}
	return ev, true
}
