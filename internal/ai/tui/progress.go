package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// What the view tells of a turn while it runs and after, and of the
// conversation's end.
//
// Progress. While a turn runs the status bar says for how long, and what
// it does now: the title of its newest card that runs (the tool and its
// argument, as the card's header has them), else thinking, or writing
// while a message of the agent streams. The time counts from when the view
// saw the turn begin; a view that attached while the turn ran never saw
// that, and counts from the earliest start the host stamped on the turn's
// items (Item.Started), which grows earlier as older items of the turn
// come, and says no time at all while no item of the turn has one: a time
// counted from the attach would be wrong by however long the turn ran
// before it. The bar repaints once a second on its own (Model.tick), not
// only when the transcript animates, so a turn that only thinks counts on
// too. The activity is the first part the bar sheds when it is narrow.
//
// Jump to the bottom. While the reader is scrolled up, the rows that come
// below are counted on a pill at the right end of the line over the
// composer; a click on it, or end in an empty composer, goes to the
// bottom and follows it again, and home in an empty composer goes to the
// top. In a composer with text home and end move the cursor, as before.
//
// Failures stay. A turn that failed gets a row in the error colour at its
// end, after the last item of the turn, on its rail; the toast of the
// failure comes too, as before. The view no longer quits when the
// conversation ends: the transcript stays, with a last row that says what
// happened, the composer says that nothing more can be sent, and ctrl+c (a
// draft first cleared) or ctrl+d quit. The row tells three ends apart:
// the harness exited unexpectedly (the exited notice of its driver, with
// the reason the driver gave, else the error of the turn the exit cut
// short), the conversation ended (the host said so: its status ended
// came before the end of the events), or, for a view over a connection,
// the connection was lost (the events ended without that status, or the
// conversation says that it lost its connection: Lost, whatever its
// status). A turn the driver ended because its harness exited
// (Turn.Exited) gets neither the row nor the toast of a failed turn: the
// last row tells it.

// activityMax bounds the activity in the status bar, in cells.
const activityMax = 40

// noticeExited is the code of the error notice both drivers send when
// their harness ended unexpectedly (claude.NoticeExited,
// codex.NoticeExited), which the view does not import.
var noticeExited = "exited"

// maxFails bounds the rows of failed turns the transcript keeps; the
// oldest goes first.
const maxFails = 32

// turnStarted notes the start of turn id, which the view saw. The
// conversation goes on: an exit noted before it was not its end.
func (m *Model) turnStarted(id string) {
	m.turnID, m.turnSince, m.turnSeen = id, m.now(), true
	m.forgetExit()
}

// forgetExit forgets the exit of a harness the conversation went on
// after: a turn that started since, or the session of a switch.
func (m *Model) forgetExit() {
	m.crashed, m.crashText, m.crashToast, m.exitErr = false, "", "", ""
}

// syncTurn follows the turn that runs after a batch of events, a resync or
// the first snapshot: none clears the progress, another than the one
// followed is a turn the view did not see begin, whose start is the
// earliest Started of its items, looked for again after every batch until
// the view has one.
func (m *Model) syncTurn() {
	t := m.st.Turn
	if t == "" {
		m.turnID, m.turnSince, m.turnSeen = "", time.Time{}, false
		return
	}
	if t != m.turnID {
		m.turnID, m.turnSince, m.turnSeen = t, time.Time{}, false
	}
	if m.turnSeen {
		return
	}
	for _, it := range m.st.Items {
		if it.Turn == t && !it.Started.IsZero() && (m.turnSince.IsZero() || it.Started.Before(m.turnSince)) {
			m.turnSince = it.Started
		}
	}
}

// progressShown reports whether the status bar shows the progress of a
// turn: one runs and the conversation works on it.
func (m *Model) progressShown() bool {
	return m.turnID != "" && m.st.Status == conv.Working && !m.ended
}

// elapsedSecs is how many whole seconds the turn has run, -1 when the
// bar shows no time; a start ahead of the view's clock counts as now.
func (m *Model) elapsedSecs() int64 {
	if !m.progressShown() || m.turnSince.IsZero() {
		return -1
	}
	return int64(max(m.now().Sub(m.turnSince), 0) / time.Second)
}

// progress is what the status bar shows of the turn that runs: its time
// and its activity, both "" when it shows none. It notes the seconds it
// shows, which the tick compares.
func (m *Model) progress() barProgress {
	m.barSecs = m.elapsedSecs()
	if !m.progressShown() {
		return barProgress{}
	}
	var p barProgress
	if m.barSecs >= 0 {
		p.elapsed = ui.AIElapsed(time.Duration(m.barSecs) * time.Second)
	}
	p.activity = ui.Truncate(turnActivity(&m.st), activityMax)
	return p
}

// activityScan bounds the items turnActivity looks at, from the newest:
// the items of the turn that runs are the newest ones.
const activityScan = 500

// turnActivity is what the turn that runs does now: the header of its
// newest card that runs, thinking for running reasoning, writing for a
// message of the agent that streams, and thinking while nothing of the
// turn runs, waiting for the model. An item of another turn that still
// runs (an agent in the background) is not the turn's.
func turnActivity(s *conv.State) string {
	for i, n := len(s.Items)-1, 0; i >= 0 && n < activityScan; i, n = i-1, n+1 {
		it := s.Items[i]
		if it.Turn != "" && it.Turn != s.Turn {
			continue
		}
		if a, ok := itemActivity(it); ok {
			return a
		}
	}
	return ui.AI("activity-thinking")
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

// jumpElement is the pill that counts the rows below, at the right end of
// a line of its own over the composer: the pointer and the count in the
// accent colour; end, or a click on it, goes down there. nil while there
// are none.
func (m *Model) jumpElement() *widget.Element {
	n := m.newRows()
	if n == 0 {
		return nil
	}
	st := m.styles
	spans := []widget.Span{{Text: st.theme.Glyph(ui.GlyphDown) + " " + ui.AI("new-below", itoa(n)), Style: st.accent}}
	w := 0
	for _, sp := range spans {
		w += ui.Width(sp.Text)
	}
	pill := &widget.Element{Key: keyJump, Spans: spans, W: widget.Fixed(w), H: widget.Fixed(1), Truncate: true}
	row := widget.RowOf(&widget.Element{W: widget.Fill(1)}, pill)
	row.H = widget.Fixed(1)
	row.Pad = widget.Insets{Left: 2, Right: 2}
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
	if t.Exited {
		m.exitErr = t.Err
		return
	}
	switch t.Status {
	case harness.TurnInterrupted:
		m.toast(ui.AI("interrupted-turn"), toastNotice)
	case harness.TurnFailed:
		m.toast(ui.AI("turn-failed", t.Err), toastError)
		m.tr.addFail(failAnchor(&m.st, t.ID), ui.AI("turn-failed", t.Err), t.ID)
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
