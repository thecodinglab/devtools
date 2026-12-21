package tui

import (
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/store"
)

// The draft: what the composer holds and has not sent. It is kept through
// what would otherwise lose it.
//
// A send that fails gives its message back (putBack): the text and the
// chips go back into the composer when it is still empty, or, when
// something was typed since, in front of what was typed, a blank line
// between the two, so that neither is lost and the cursor stays where it
// was in what was typed. A command line of : typed meanwhile has the
// message put in front of the draft it set aside. A send that a second
// ctrl+c dropped while a switch held it gives nothing back: dropping it
// was asked for. A send that has not started when the view closes, one
// held behind a switch say, is never made then: its message goes into the
// draft written as the view closes (flushDraft), as a failure would have
// put it back.
//
// The draft of each conversation is written to a file of its own
// (Options.Drafts, store.Draft), so that it outlives the view: a second
// after its last change (draftDebounce), at once when the composer has been
// emptied (a send, ctrl+c), which removes the file, and when the view
// closes. The view reads it as it opens the conversation; a draft handed
// in by a fork (Options.Draft) takes precedence, and is written in its
// place. What is written is the draft as the user left it: the one a
// command line of : set aside, or the one in progress while earlier
// messages are recalled (history.go), not the command or the message
// shown. Two views of one conversation each write their own draft over
// the other's, the last change winning; neither reads the other's until
// it opens the conversation again. A write that fails, or a draft past
// store.MaxDraft, is not said: the draft stays in the composer.

// draftDebounce is how long after the last change of the draft it is
// written (Model.draftDelay, which the tests shorten).
const draftDebounce = time.Second

// DraftStore keeps the composers' drafts by conversation id; store.Dir is
// one.
type DraftStore interface {
	ReadDraft(id string) (store.Draft, error)
	WriteDraft(id string, d store.Draft) error
}

// draftState is the persistence of the draft: the text of the draft as
// last written or due to be (its chips stand in it as runes), the number
// of its last change, and the writer the writes go through.
type draftState struct {
	last string
	gen  uint64
	w    *draftWriter
}

// draftDueMsg comes Model.draftDelay after change gen of the draft.
type draftDueMsg struct{ gen uint64 }

// draftWriter makes the writes of one view's drafts, on the goroutines of
// commands and at Close, one at a time and never one older than the last:
// a write of change n after the one of change n+1 would bring back an
// older draft.
type draftWriter struct {
	mu   sync.Mutex
	done uint64 // the change last written
}

// write writes d as change gen of the draft of id, unless a later change
// has been written.
func (w *draftWriter) write(s DraftStore, id string, gen uint64, d store.Draft) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if gen <= w.done {
		return
	}
	w.done = gen
	s.WriteDraft(id, d) // a failure keeps the draft in the composer only
}

// keepsDrafts reports whether the view writes its drafts: a view of a
// conversation with an id and a store, but no agent's read-only view.
func (m *Model) keepsDrafts() bool { return m.o.Drafts != nil && m.id != "" && m.ro == nil }

// loadDraft puts the draft written for the conversation into the empty
// composer, as the view opens it.
func (m *Model) loadDraft() {
	if !m.keepsDrafts() {
		return
	}
	d, err := m.o.Drafts.ReadDraft(m.id)
	if err != nil {
		return
	}
	m.comp.fromDraft(d, m.chipLabel)
	m.draft.last = m.comp.s
}

// fromDraft puts d into the composer at its cursor: its text as typed
// text (clean takes out what no typing makes, the runes of chips among
// it), and its images as chips, but those whose file is no regular file
// any more, and those past harness.MaxImages.
func (c *composer) fromDraft(d store.Draft, label func(string) string) {
	for _, p := range d.Parts {
		switch {
		case p.Image != "":
			if fi, err := os.Stat(p.Image); err == nil && fi.Mode().IsRegular() {
				c.InsertChip(p.Image, label(p.Image))
			}
		case p.Text != "":
			c.Insert(p.Text)
		}
	}
}

// toDraft is the draft d as a store keeps it: its text in runs, each chip
// whose image it still holds as the image's path.
func (d draftSnap) toDraft() store.Draft {
	var out store.Draft
	start := 0
	for i, r := range d.s {
		if !isChip(r) {
			continue
		}
		if i > start {
			out.Parts = append(out.Parts, store.DraftPart{Text: d.s[start:i]})
		}
		if ch, ok := d.chips[r]; ok {
			out.Parts = append(out.Parts, store.DraftPart{Image: ch.path})
		}
		start = i + utf8.RuneLen(r)
	}
	if start < len(d.s) {
		out.Parts = append(out.Parts, store.DraftPart{Text: d.s[start:]})
	}
	return out
}

// draftNow is the draft as the user left it: the one a command line of :
// set aside, the one in progress while earlier messages are recalled, or
// the composer's.
func (m *Model) draftNow() draftSnap {
	switch {
	case m.vim.stash != nil:
		return *m.vim.stash
	case m.hist.on:
		return m.hist.saved
	}
	return m.comp.snap()
}

// afterUpdate follows what a message did to the composer: an edit of a
// recalled message ends the recall (history.go), and a change of the
// draft is written (syncDraft).
func (m *Model) afterUpdate() tea.Cmd {
	m.syncHistory()
	return m.syncDraft()
}

// syncDraft notes a change of the draft and returns the command that
// writes it: at once when it is empty, else Model.draftDelay later, when no
// later change has come meanwhile (draftDue).
func (m *Model) syncDraft() tea.Cmd {
	if !m.keepsDrafts() {
		return nil
	}
	d := m.draftNow()
	if d.s == m.draft.last {
		return nil
	}
	m.draft.last = d.s
	m.draft.gen++
	if d.s == "" {
		return m.writeDraft()
	}
	gen := m.draft.gen
	return tea.Tick(m.draftDelay, func(time.Time) tea.Msg { return draftDueMsg{gen: gen} })
}

// draftDue writes the draft when no change has come since the one msg
// was due for.
func (m *Model) draftDue(msg draftDueMsg) tea.Cmd {
	if msg.gen != m.draft.gen || !m.keepsDrafts() {
		return nil
	}
	return m.writeDraft()
}

// writeDraft returns the command that writes the draft as it is now, as
// its last change.
func (m *Model) writeDraft() tea.Cmd { return m.writeDraftOf(m.draftNow()) }

// writeDraftOf returns the command that writes d as the last change of the
// draft.
func (m *Model) writeDraftOf(d draftSnap) tea.Cmd {
	if m.draft.w == nil {
		m.draft.w = &draftWriter{}
	}
	w, s, id, gen, dr := m.draft.w, m.o.Drafts, m.id, m.draft.gen, d.toDraft()
	return func() tea.Msg {
		w.write(s, id, gen, dr)
		return nil
	}
}

// flushDraft writes a change of the draft not written yet, as the view
// closes. The sends of a draft that have not started yet (Model.unsent),
// one held behind a switch say, never will once the view has closed:
// they are kept from starting, and their drafts go in front of the draft
// written, the oldest first, as a failure would have put them back. A send
// that has started is the host's, whether or not it has returned.
func (m *Model) flushDraft() {
	if !m.keepsDrafts() {
		return
	}
	m.syncHistory()
	d := m.draftNow()
	sends := slices.Sorted(maps.Keys(m.unsent))
	for _, n := range slices.Backward(sends) {
		if un := m.unsent[n]; un.abandon() {
			if d.s == "" {
				d = un.back
				d.cur = len(d.s)
			} else {
				d = joinDrafts(un.back, d)
			}
		}
	}
	if d.s != m.draft.last {
		m.draft.last = d.s
		m.draft.gen++
	}
	if m.draft.gen == 0 {
		return
	}
	m.writeDraftOf(d)()
}

// unsentSend is a send of a draft on its way (Model.unsent): the draft,
// which the view's close keeps should the send not have started, and the
// batch of sends held behind a switch it is one of, nil when none.
type unsentSend struct {
	back draftSnap
	held *heldSends

	mu        sync.Mutex
	started   bool // the send went to the conversation
	abandoned bool // the view closed first, and kept the draft
}

// start reports whether the send may go to the conversation: it may unless
// the view has closed before.
func (u *unsentSend) start() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.abandoned {
		return false
	}
	u.started = true
	return true
}

// abandon keeps the send from starting, as the view closes, and reports
// whether it did: false when the send has started already.
func (u *unsentSend) abandon() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.started {
		return false
	}
	u.abandoned = true
	return true
}

// putBack gives the composer back the draft d of a send that failed: into
// the empty composer, the cursor at its end; in front of what was typed
// since, a blank line between them, the cursor where it was; or in front
// of the draft a command line of : set aside. Messages recalled from the
// history make way for the draft they stood in for first. In normal mode
// putting it back is a change undo takes back.
func (m *Model) putBack(d draftSnap) {
	if d.s == "" {
		return
	}
	m.dirty = true
	if v := &m.vim; v.stash != nil {
		j := joinDrafts(d, *v.stash)
		v.stash = &j
		return
	}
	if m.hist.on {
		m.comp.restore(m.hist.saved)
		m.hist = history{}
	}
	if m.vim.normal {
		m.vim.pushUndo(m.comp.snap())
	}
	if m.comp.Empty() {
		m.comp.restore(d)
		m.comp.cur = len(m.comp.s)
	} else {
		m.closeMenus()
		m.comp.restore(joinDrafts(d, m.comp.snap()))
	}
	if m.vim.normal {
		m.comp.settle()
	}
}

// draftGap is what stands between a draft given back and the text typed
// after it.
const draftGap = "\n\n"

// joinDrafts is the draft first in front of the draft then, draftGap
// between them, with the chips of both, and the cursor where it was in
// then. The runes of chips are never taken twice in one composer, so the
// chips of the two never meet.
func joinDrafts(first, then draftSnap) draftSnap {
	chips := maps.Clone(first.chips)
	if chips == nil && len(then.chips) > 0 {
		chips = map[rune]chip{}
	}
	maps.Copy(chips, then.chips)
	head := strings.TrimRight(first.s, "\n") + draftGap
	return draftSnap{s: head + then.s, cur: len(head) + then.cur, chips: chips}
}
