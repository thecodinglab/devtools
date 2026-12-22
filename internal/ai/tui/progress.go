package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// What the view tells of a turn while it runs and after, and of the
// conversation's end.
//
// Progress. The status bar says working while a turn runs and while an
// agent does (barStatus); the agents that run are listed over the
// composer (agentstrip.go), and the cards of the transcript show what
// runs. Nothing else over the composer tells the turn.
//
// Jump to the bottom. While the reader is scrolled up, the rows that come
// below are counted on a pill at the right end of a line over the
// composer; a click on it, or end in an empty composer, goes to the
// bottom and follows it again, and home in an empty composer goes to the
// top. In a composer with text home and end move the cursor, as before.
//
// Failures stay. A turn that failed gets a row in the error colour at its
// end, after the last item of the turn, on its rail; the toast of the
// failure comes too, as before. Both say what to do instead of the
// harness's words when the driver placed the failure (harness.Turn.Class:
// log in again, wait for the usage limit or the API, compact; limit.go).
// The view no longer quits when the conversation ends: the transcript
// stays, with a last row that says what happened, the composer says that
// nothing more can be sent, and ctrl+c (a draft first cleared) or ctrl+d
// quit. The row tells three ends apart: the harness exited unexpectedly
// (the exited notice of its driver, with the reason the driver gave, else
// the error of the turn the exit cut short), the conversation ended (the
// host said so: its status ended came before the end of the events), or,
// for a view over a connection, the connection was lost (the events ended
// without that status, or the conversation says that it lost its
// connection: Lost, whatever its status). A turn the driver ended because
// its harness exited (Turn.Exited) gets neither the row nor the toast of
// a failed turn: the last row tells it, or, when the host starts the
// harness again, the row of the restart (recover.go), which puts the
// messages the exit cut short back into the composer.

// activityMax bounds the title of a running agent over the composer, in
// cells (agentstrip.go).
const activityMax = 40

// noticeExited is the code of the error notice both drivers send when
// their harness ended unexpectedly (claude.NoticeExited,
// codex.NoticeExited), which the view does not import.
var noticeExited = "exited"

// maxFails bounds the rows of failed turns the transcript keeps; the
// oldest goes first.
const maxFails = 32

// forgetExit forgets the exit of a harness the conversation went on
// after: a turn that started since, or the session of a switch.
func (m *Model) forgetExit() {
	m.crashed, m.crashText, m.crashToast, m.exitErr = false, "", "", ""
}

// itemActivity is what an item that runs does: thinking for reasoning,
// writing for a message of the agent, the header of a card; ok is false
// for an item that does not run, or says nothing.
func itemActivity(it harness.Item) (a string, ok bool) {
	if it.State != harness.ItemRunning {
		return "", false
	}
	switch {
	case it.Type == harness.ItemReasoning:
		return ui.AI("activity-thinking"), true
	case it.Type == harness.ItemAgent:
		return ui.AI("activity-writing"), true
	case isCard(it.Type):
		tool, arg := cardTitle(it)
		if a := strings.TrimSpace(tool + " " + arg); a != "" {
			return a, true
		}
	}
	return "", false
}

// newRows is the number of rows that came below while the reader is
// scrolled up: 0 while the transcript follows its bottom.
func (m *Model) newRows() int {
	if m.scroll.Following() {
		return 0
	}
	return max(m.tr.reach()-m.seenRows, 0)
}

// pillElement is the line over the composer while the reader is scrolled
// up: at its right end the pill that counts the rows that came below, the
// pointer and the count in the accent colour; end, or a click on it, goes
// down there. nil while nothing came below.
func (m *Model) pillElement() *widget.Element {
	n := m.newRows()
	if n == 0 {
		return nil
	}
	st := m.styles
	text := st.theme.Glyph(ui.GlyphDown) + " " + ui.AI("new-below", itoa(n))
	pw := ui.Width(text)
	pill := &widget.Element{Key: keyJump, Spans: []widget.Span{{Text: text, Style: st.accent}}, W: widget.Fixed(pw), H: widget.Fixed(1), Truncate: true}
	row := widget.RowOf(&widget.Element{W: widget.Fill(1), H: widget.Fixed(1)}, pill)
	row.Key, row.H = keyPill, widget.Fixed(1)
	row.Pad = widget.Insets{Left: 1, Right: 2}
	return row
}

// jumpBottom goes to the bottom of the transcript and follows it again.
func (m *Model) jumpBottom() {
	m.scroll.ScrollToBottom()
	m.dirty = true
}

// jumpKey handles home and end as the keys of the transcript: end goes to
// the bottom, home to the top, when they edit nothing: the composer is
// empty, or takes no text (the conversation has ended, an agent's view),
// and no free-text answer of a card has the keys. ctrl+a and ctrl+e, which
// share their actions, stay the composer's.
func (m *Model) jumpKey(act action, msg tea.KeyPressMsg) bool {
	if msg.Mod != 0 || msg.Code != tea.KeyHome && msg.Code != tea.KeyEnd {
		return false
	}
	if !m.ended && m.ro == nil && (!m.comp.Empty() || m.card != nil && m.card.onField()) {
		return false
	}
	if act == actEnd {
		m.jumpBottom()
	} else {
		m.scroll.ScrollToTop()
		m.dirty = true
	}
	return true
}

// turnEnded does what the end of a turn means for the view beyond the
// state: a turn that failed gets its toast and its row; one that the
// driver ended because its harness exited keeps its error for the last
// row of the conversation instead.
func (m *Model) turnEnded(t *harness.Turn) {
	// An interrupt that did not stop the turn is moot once it has ended.
	m.dropToast(m.stuckToast)
	m.stuckToast = ""
	if m.st.Turn == "" {
		// Not the end of a message steered in that never ran, which
		// leaves the turn running.
		m.interrupting = false
	}
	if t.Exited {
		m.exits.waits = true
		m.exitErr = t.Err
		m.cutBack = m.cutMessages(t)
		return
	}
	switch t.Status {
	case harness.TurnInterrupted:
		m.toast(ui.AI("interrupted-turn"), toastNotice)
	case harness.TurnFailed:
		// A failure the driver placed says what to do; the harness's own
		// words stay in its error item or notice (limit.go).
		text := ui.AI("turn-failed", t.Err)
		if hint := failHint(t.Class, m.st.Harness, m.st.Limit, m.now()); hint != "" {
			text = ui.AI("turn-failed-hint", hint)
		}
		m.toast(text, toastError)
		m.tr.addFail(failAnchor(&m.st, t.ID), text, t.ID)
	}
}

// failAnchor is the item the row of failed turn id goes after: the last
// item of the turn, else the last item of all ("" when there is none,
// which puts the row first).
func failAnchor(s *conv.State, id string) string {
	for i := len(s.Items) - 1; i >= 0 && id != ""; i-- {
		if s.Items[i].Turn == id {
			return s.Items[i].ID
		}
	}
	if n := len(s.Items); n > 0 {
		return s.Items[n-1].ID
	}
	return ""
}

// exitedNotice notes the notice of a harness that exited unexpectedly,
// and the text of its toast, which the last row replaces if the
// conversation ends with it.
func (m *Model) exitedNotice(n *harness.Notice, toast string) {
	m.crashed, m.crashText, m.crashToast = true, n.Text, toast
}

// endRow sets the last row of the transcript of a conversation that has
// ended, as its events said; lost says that they ended without the
// status ended. The toast of the exit goes: the row says it.
func (m *Model) endRow(lost bool) {
	m.lost = lost && !m.crashed
	text, failed := ui.AI("ended-clean"), false
	switch {
	case m.crashed:
		reason := m.crashText
		if strings.TrimSpace(reason) == "" {
			reason = m.exitErr
		}
		text, failed = ui.AI("ended-crash", string(m.st.Harness), reason), true
		if m.crashToast != "" {
			for i := len(m.toasts) - 1; i >= 0; i-- {
				if m.toasts[i].text == m.crashToast {
					m.dismissToast(i)
				}
			}
		}
	case m.lost:
		text, failed = ui.AI("ended-lost"), true
	}
	m.tr.setEnd(text, failed)
}

// connLost reports whether the events of c, whose last status was status,
// ended because the connection to the conversation was lost. A
// conversation that knows (a remote conversation's Lost) says so,
// whatever its last status said: not lost once the host said it ended, nor
// once the view closed it itself. Of any other, events that end before
// the host said that the conversation ended (its status ended) lost their
// way.
func connLost(c conv.Conversation, status conv.Status) bool {
	if l, ok := c.(interface{ Lost() bool }); ok {
		return l.Lost()
	}
	return status != conv.Ended
}
