package tui

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// Rewinding and forking from the view (section 8, Keys; section 5 of the
// plan, "Rewinding and forking"). In the line cursor, r on a message of
// the user, or on any row of its turn, rewinds the conversation to before
// that message: pressed twice within rewindWindow, since the message and
// every turn after it leave the conversation; a turn that runs is
// interrupted first. The message's text comes back into an empty
// composer, to be edited and sent again; the view shows both at once, and
// takes them back when the rewind fails (startCut, cutDone). f there forks the conversation
// at that message: a new conversation of the turns before it, which the
// view ends with (Result.Forked) for its caller to show next, the message
// in its composer. /rewind puts the line cursor on the last message for
// r, and /fork forks the whole conversation. An agent's view, and a
// conversation that has ended, do neither; nor does a child's view
// shown in place, whose fork would end its parent's view.

// cmdRewind and cmdFork are the palette's commands of rewinding and
// forking.
var cmdRewind, cmdFork = "/rewind", "/fork"

// rewindWindow is how long after a first r on a message a second one
// rewinds to before it.
const rewindWindow = 2 * time.Second

// Forked is the conversation a fork made, which the view ended with: its
// id, and the text of the message it was cut before, for the composer of
// its view ("" for a fork of the whole conversation).
type Forked struct {
	ID    string
	Draft string
}

// promptAt returns the message of the user of the turn of transcript row
// i: the row itself when it is one, else the nearest one above it. A
// message on its way to the harness is none yet, nor is one above it its
// turn's.
func (m *Model) promptAt(i int) (harness.Item, bool) {
	if i >= 0 && i < m.tr.Len() && m.tr.rows[i].kind == rowEcho {
		return harness.Item{}, false
	}
	for j := min(i, m.tr.Len()-1); j >= 0; j-- {
		if isPromptRow(m.tr, j) {
			return m.tr.items[m.tr.rows[j].i], true
		}
	}
	return harness.Item{}, false
}

// cutRefused is the notice of a rewind or a fork the view cannot make
// here, "" where it can.
func (m *Model) cutRefused() string {
	switch {
	case m.ro != nil:
		return ui.AI("cut-agent")
	case m.ended:
		return ui.AI("cut-ended")
	case m.nested:
		return ui.AI("cut-nested")
	}
	return ""
}

// rewindKey is r in the line cursor: the first arms the rewind to before
// the message of the turn under the cursor and says what a second does;
// a second within rewindWindow on the same message rewinds.
func (m *Model) rewindKey() tea.Cmd {
	if words := m.cutRefused(); words != "" {
		m.toast(words, toastNotice)
		return nil
	}
	it, ok := m.promptAt(m.rowIndex(m.lines.key))
	if !ok {
		m.toast(ui.AI("cut-no-message"), toastNotice)
		return nil
	}
	if m.rewindArm.id != it.ID || m.now().Sub(m.rewindArm.at) > rewindWindow {
		m.rewindArm.id, m.rewindArm.at = it.ID, m.now()
		m.toast(ui.AI("rewind-confirm"), toastNotice)
		return nil
	}
	m.rewindArm.id = ""
	c := m.conv
	m.startCut(it)
	return m.call(opRewind, func(ctx context.Context) doneMsg {
		return doneMsg{op: opRewind, id: it.ID, err: c.Rewind(ctx, conv.RewindTo{Item: it.ID, Interrupt: true})}
	})
}

// forkKey is f in the line cursor: a fork at the message of the turn
// under the cursor.
func (m *Model) forkKey() tea.Cmd {
	if words := m.cutRefused(); words != "" {
		m.toast(words, toastNotice)
		return nil
	}
	it, ok := m.promptAt(m.rowIndex(m.lines.key))
	if !ok {
		m.toast(ui.AI("cut-no-message"), toastNotice)
		return nil
	}
	return m.fork(it.ID, it.Text)
}

// fork forks the conversation before the message item, or whole for "".
func (m *Model) fork(item, text string) tea.Cmd {
	c := m.conv
	return m.call(opFork, func(ctx context.Context) doneMsg {
		id, err := c.Fork(ctx, conv.ForkAt{Item: item})
		return doneMsg{op: opFork, err: err, text: text, fork: id}
	})
}

// slashRewind is /rewind: the line cursor on the last message of the
// user, where r rewinds; slashFork is /fork, a fork of the whole
// conversation.
func (m *Model) slashRewind() tea.Cmd {
	if words := m.cutRefused(); words != "" {
		m.toast(words, toastNotice)
		return nil
	}
	last := -1
	for j := m.tr.Len() - 1; j >= 0 && last < 0; j-- {
		if isPromptRow(m.tr, j) {
			last = j
		}
	}
	if last < 0 {
		m.toast(ui.AI("cut-no-message"), toastNotice)
		return nil
	}
	m.enterLines()
	if !m.lines.on {
		return nil
	}
	w, _, _ := m.transcriptView()
	line := m.firstLine(last, w)
	m.lines.key, m.lines.line = m.tr.Key(last), line
	m.selectLines()
	m.showLine(last, line)
	m.toast(ui.AI("rewind-how"), toastNotice)
	return nil
}

func (m *Model) slashFork() tea.Cmd {
	if words := m.cutRefused(); words != "" {
		m.toast(words, toastNotice)
		return nil
	}
	return m.fork("", "")
}

// rewound takes the end of a rewind, which startCut has shown already: a
// notice that it is done, or of what failed.
func (m *Model) rewound(msg doneMsg) {
	m.cutDone(msg.id, msg.err)
	if msg.err != nil {
		m.toast(cutError(msg.err, ui.AI("not-rewound", msg.err.Error())), toastError)
		return
	}
	m.toast(ui.AI("rewound"), toastNotice)
}

// forked takes the end of a fork: the view ends with it, or says what
// failed.
func (m *Model) forked(msg doneMsg) tea.Cmd {
	if msg.err != nil {
		m.toast(cutError(msg.err, ui.AI("not-forked", msg.err.Error())), toastError)
		m.dirty = true
		return nil
	}
	m.forkedTo = &Forked{ID: msg.fork, Draft: msg.text}
	return m.quit()
}

// cutError is the notice of a rewind or a fork that failed: the words of
// a refusal it knows, else other.
func cutError(err error, other string) string {
	switch {
	case errors.Is(err, conv.ErrBusy):
		return ui.AI("cut-busy")
	case errors.Is(err, conv.ErrSwitching):
		return ui.AI("switching-already")
	case errors.Is(err, conv.ErrNotPrompt):
		return ui.AI("cut-no-message")
	case errors.Is(err, errors.ErrUnsupported):
		return ui.AI("cut-unsupported")
	}
	return other
}
