package tui

import (
	"slices"
	"strings"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// The history of the composer: the messages sent in this conversation,
// the user items of its state and the messages on their way, oldest first, notes of devtools's own
// (conv.IsNote) and messages of nothing but blanks left out, and a message
// sent twice in a row listed once. In insert mode, up on the first line
// of an empty composer puts the latest of them into it, and up again
// walks back through the earlier ones; down walks forward, and past the
// latest gives back the draft in progress, which was empty when the walk
// began. While a recalled message is shown, up and down move between its
// lines first, as they do in any draft, and walk on from its first and
// its last line: walking back puts the cursor at the end of its first
// line of text, walking forward at its end, so that a walk through
// messages of one line each needs no other key. Editing a recalled
// message makes it a draft like any other, and the walk ends with it.
//
// Normal mode has no such walk: k on the first line goes up into the
// transcript, as it does without a history, where { and } move between
// the messages and y copies them. The menus of the composer (the palette,
// the completion of a mention) take up and down while they are open, so
// they never walk. A recalled message brings back the text only: the
// images a message had are not attached again. Of a message the wire cut
// in a view attached to another process's host, the text as the view
// holds it is recalled, as /rewind puts it back.

// history is the walk through the conversation's messages: whether one
// runs, the index of the message shown among prompts, its text as the
// composer holds it, to tell an edit, and the draft in progress before
// the walk began.
type history struct {
	on    bool
	at    int
	shown string
	saved draftSnap
}

// prompts are the texts of the messages the history walks, oldest first.
func (m *Model) prompts() []string {
	var out []string
	for _, it := range slices.Concat(m.st.Items, m.tr.echoes) {
		if it.Type != harness.ItemUser || strings.TrimSpace(it.Text) == "" || conv.IsNote(it) {
			continue
		}
		if n := len(out); n > 0 && out[n-1] == it.Text {
			continue
		}
		out = append(out, it.Text)
	}
	return out
}

// recall walks the history by d, -1 back or 1 forward, and reports
// whether it did: back from the oldest message, or forward with no walk
// running, it does nothing.
func (m *Model) recall(d int) bool {
	ps := m.prompts()
	h := &m.hist
	if !h.on {
		if d > 0 || len(ps) == 0 {
			return false
		}
		*h = history{on: true, at: len(ps), saved: m.comp.snap()}
	}
	at := min(h.at, len(ps)) + d
	if at < 0 {
		return false
	}
	m.closeMenus()
	if at >= len(ps) {
		m.comp.restore(h.saved)
		m.comp.cur = len(m.comp.s)
		*h = history{}
		return true
	}
	h.at = at
	m.comp.Replace(ps[at])
	if d < 0 {
		if i := strings.IndexByte(m.comp.s, '\n'); i >= 0 {
			m.comp.cur = i
		}
	}
	m.comp.want = -1
	h.shown = m.comp.s
	return true
}

// syncHistory ends the walk once the message it shows was edited, or the
// composer changed some other way (a send, ctrl+c, a draft put back).
func (m *Model) syncHistory() {
	if m.hist.on && m.comp.s != m.hist.shown {
		m.hist = history{}
	}
}
