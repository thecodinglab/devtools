package tui

import (
	"context"
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The queue and the steer (section 8, Composer; docs/ai-p0-results.md,
// sections 1 and 3). Enter while a turn runs sends with delivery Queue:
// the harness's driver holds the message until the turn ends, and the
// host lists it in the queue the views see (conv.State.Queue). ctrl+s
// sends the composer's text with delivery Steer instead: Claude Code gets
// it as a plain message written mid-turn, which it takes in after the
// next tool result, Codex as turn/steer. Nothing is queued by the view or
// the host for either; the view holds only the sends made while a switch
// of harness is on its way (heldSends), and a ctrl+s then sends as enter
// does, since the harness it would steer is being replaced. With no turn
// running and no send on its way ctrl+s is enter.
//
// The queued messages and the steered ones are listed above the
// composer from the key on (a message on its way to the queue is an echo,
// optimistic.go), their text on one line and cut, at most maxQueueRows rows
// with a count of the rest. A steered message is the view's to list: the
// host does not queue it. It is listed as steered from the key until the
// turn it went into covers it: the end of a turn whose Ref or Covers
// names it. When it runs as a turn of its own instead (a Claude Code
// steer that no tool result took in starts the next turn, with its own
// ref), the start of that turn takes it off the list: the view follows the
// Turn events, not the delivery it asked for. Claude Code's driver ends
// every steer with such an event, its own turn's start, the result that
// covers it, or the end of its ref as an interrupted turn when claude
// cancels it, while the conversation may go idle between the result
// that ended the turn before and the start of the steer's own; so a
// Claude Code steer stays listed through idle. For Codex, whose steer
// joins the running turn or fails, the conversation going idle takes the
// steers whose send returned off the list too. Because a send's ref comes
// back after the events of its turn may have, the view keeps the refs of
// the last maxTurnLog turn events, and a steer whose ref one of them
// named after it was sent is not listed once its send returns. A switch
// of harness and the end of the conversation clear the list; at most
// maxSteered are kept.
//
// alt+e pulls the message queued last back into the composer to be edited
// and sent again, and alt+x drops it; pressed again, each takes the one
// queued before it. The message is taken back from the harness
// (conv.Unqueuer: the host withdraws it from the driver, as a switch of
// harness takes the queue), so it never runs as well. The composer gets
// it as a draft that could not be sent gets it back (putBack): into an
// empty composer, or in front of what was typed since, its images as
// chips. A message whose turn started meanwhile is no longer queued and
// stays as it is, which a notice says. A steered message is the harness's
// already, within the running turn, and cannot be taken back: with only
// steered messages listed the keys say so and take nothing. A conversation
// whose host is older than this says that it cannot.

// The bounds of the queue's list.
const (
	maxQueueRows = 3   // rows of the list, the count of the rest among them
	maxSteered   = 16  // steered messages the view keeps listed
	maxTurnLog   = 64  // turn events remembered for the sends still on their way
	queueTextMax = 512 // bytes of a message's text a row keeps before it is cut
)

// steeredMsg is a message sent with delivery Steer while a turn ran: the
// view's number of the send, the ref its send returned ("" while on its
// way), its text, and the number of turn events seen when it was sent.
type steeredMsg struct {
	id    uint64
	ref   harness.TurnRef
	text  string
	epoch uint64
}

// turnSeen is a ref a turn event named, after how many turn events.
type turnSeen struct {
	ref   harness.TurnRef
	epoch uint64
	ended bool // the event ended the turn, or said that none comes
	exit  bool // its harness exited in it
}

// noteTurn follows a turn's start or end for the steered messages: the
// start of a turn of its own, or the end of the turn that covers it,
// takes a message off the list, and the refs are remembered for the
// steers whose send has not returned yet.
func (m *Model) noteTurn(t *harness.Turn) {
	m.turnEpoch++
	refs := append([]harness.TurnRef{t.Ref}, t.Covers...)
	if t.Phase == harness.TurnStarted {
		refs = refs[:1]
	}
	for _, r := range refs {
		if r == "" {
			continue
		}
		m.turnLog = append(m.turnLog, turnSeen{ref: r, epoch: m.turnEpoch, ended: t.Phase == harness.TurnEnded, exit: t.Exited})
		m.unsteer(r)
	}
	m.trimTurnLog()
}

// noteGone remembers that no turn comes of the message of ref, for a send
// that has not returned yet.
func (m *Model) noteGone(ref harness.TurnRef) {
	m.turnEpoch++
	m.turnLog = append(m.turnLog, turnSeen{ref: ref, epoch: m.turnEpoch, ended: true})
	m.trimTurnLog()
}

func (m *Model) trimTurnLog() {
	if n := len(m.turnLog); n > maxTurnLog {
		m.turnLog = slices.Delete(m.turnLog, 0, n-maxTurnLog)
	}
}

// unsteer takes the steered message of ref off the list.
func (m *Model) unsteer(ref harness.TurnRef) {
	n := len(m.steered)
	m.steered = slices.DeleteFunc(m.steered, func(s steeredMsg) bool { return s.ref == ref })
	if len(m.steered) != n {
		m.dirty = true
	}
}

// steer lists text as steered, as the send of number id.
func (m *Model) steer(id uint64, text string) {
	m.steered = append(m.steered, steeredMsg{id: id, text: text, epoch: m.turnEpoch})
	if n := len(m.steered); n > maxSteered {
		m.steered = slices.Delete(m.steered, 0, n-maxSteered)
	}
	m.dirty = true
}

// steerSent takes the outcome of the send of steered message id: a
// failure takes it off the list, and so does a ref a turn event named
// since it was sent; otherwise it is listed under its ref until its turn
// covers it.
func (m *Model) steerSent(id uint64, ref harness.TurnRef, err error) {
	i := slices.IndexFunc(m.steered, func(s steeredMsg) bool { return s.id == id })
	if i < 0 {
		return
	}
	s := &m.steered[i]
	seen := slices.ContainsFunc(m.turnLog, func(t turnSeen) bool { return t.ref == ref && t.epoch > s.epoch })
	if err != nil || ref == "" || seen || m.idleRetires() && m.st.Status == conv.Idle && !m.turnRuns() {
		m.steered = slices.Delete(m.steered, i, i+1)
	} else {
		s.ref = ref
	}
	m.dirty = true
}

// idleSteers takes the steered messages whose send returned off the list
// once the conversation is idle: no turn runs that could still cover
// them. A Claude Code steer is kept (idleRetires).
func (m *Model) idleSteers() {
	if !m.idleRetires() {
		return
	}
	n := len(m.steered)
	m.steered = slices.DeleteFunc(m.steered, func(s steeredMsg) bool { return s.ref != "" })
	if len(m.steered) != n {
		m.dirty = true
	}
}

// idleRetires reports whether the conversation going idle ends the
// steers of the harness that runs: not Claude Code's, which may start a
// turn of their own after it, and whose every end the driver reports.
func (m *Model) idleRetires() bool {
	h, _, _ := sessionLook(&m.st)
	return h != harness.Claude
}

// queueRow is one row of the list: steered or queued, and its text.
type queueRow struct {
	steered bool
	text    string
}

// queueElement is the list above the composer: the steered messages, then
// the queued ones, each with its mark, its word and its text on one line;
// nil when there are none.
func (m *Model) queueElement() *widget.Element {
	var rows []queueRow
	for _, s := range m.steered {
		rows = append(rows, queueRow{steered: true, text: s.text})
	}
	for _, q := range m.queueShown() {
		rows = append(rows, queueRow{text: q.Text})
	}
	if len(rows) == 0 {
		return nil
	}
	st := m.styles
	words := [2]string{ui.AI("queue-queued"), ui.AI("queue-steered")}
	wordW := max(ui.Width(words[0]), ui.Width(words[1])) + 1
	shown, more := rows, 0
	if len(rows) > maxQueueRows {
		shown, more = rows[:maxQueueRows-1], len(rows)-(maxQueueRows-1)
	}
	col := widget.Col()
	for _, r := range shown {
		glyph, mark, k := ui.GlyphIdle, st.muted, 0
		if r.steered {
			glyph, mark, k = ui.GlyphRight, st.accent, 1
		}
		word := widget.Label(words[k], mark)
		word.W = widget.Fixed(wordW)
		text := widget.Label(oneLineText(r.text), st.muted)
		text.W = widget.Fill(1)
		col.Children = append(col.Children, line(widget.RowOf(gutter(st.theme.Glyph(glyph), mark), word, text)))
	}
	if more > 0 {
		col.Children = append(col.Children, line(widget.Label(ui.AI("queue-more", itoa(more)), st.muted)))
	}
	col.Key = keyQueue
	col.Pad = widget.Insets{Left: 2, Right: 2}
	col.H = widget.Fixed(len(col.Children))
	return col
}

// oneLineText is a message's text for one row: its lines joined with a
// space, cut to queueTextMax bytes, without control characters; the row
// cuts what does not fit with the ellipsis.
func oneLineText(s string) string {
	s = strings.Join(strings.Fields(harness.CutUTF8(s, queueTextMax)), " ")
	return foreignText(s, queueTextMax)
}

// unqueue takes the message queued last back from the harness, one no
// call is taking back already: into the composer when edit is set, else
// dropped (alt+e and alt+x). It leaves the list at once, and comes back
// into it should the call fail. One still on its way to the queue (an
// echo) whose send has not started, behind a switch say, is never sent.
// One whose send has is taken back under the ref it returns, which has
// returned by the time this call is made (Model.call); a send that failed
// has put the message back itself.
func (m *Model) unqueue(edit bool) tea.Cmd {
	var on *echo
	for _, e := range slices.Backward(m.echoes) {
		if e.queued && e.shown() {
			on = e
			break
		}
	}
	ref := harness.TurnRef("")
	for i := len(m.st.Queue) - 1; i >= 0 && on == nil; i-- {
		if r := m.st.Queue[i].Ref; !m.hiddenRef(r) {
			ref = r
			break
		}
	}
	if ref == "" && on == nil {
		switch {
		case len(m.unqueuing) > 0 || slices.ContainsFunc(m.echoes, func(e *echo) bool { return e.hidden }):
		case len(m.steered) > 0:
			m.toast(ui.AI("queue-steered-kept"), toastNotice)
		default:
			m.toast(ui.AI("queue-empty"), toastNotice)
		}
		return nil
	}
	if on != nil && on.gate.CompareAndSwap(0, gateTaken) {
		m.takeUnsent(on, edit)
		return nil
	}
	uq, ok := m.conv.(conv.Unqueuer)
	if !ok {
		m.toast(ui.AI("not-unqueued", ui.AI("unqueue-unsupported")), toastError)
		return nil
	}
	var send uint64
	if on != nil {
		on.hidden, send = true, on.send
	} else {
		m.hideQueued(ref)
	}
	m.dirty = true
	return m.call(opUnqueue, func(ctx context.Context) doneMsg {
		ref := ref
		if on != nil {
			ref = on.got
		}
		done := doneMsg{op: opUnqueue, ref: ref, send: send, edit: edit}
		if ref == "" {
			return done
		}
		in, err := uq.Unqueue(ctx, ref)
		if done.err = err; err == nil {
			done.in = &in
		}
		return done
	})
}

// takeUnsent takes back the message of echo e, whose send has not started
// and now never does: into the composer as it was when edit is set, else
// dropped.
func (m *Model) takeUnsent(e *echo, edit bool) {
	un := m.unsent[e.send]
	delete(m.unsent, e.send)
	m.dropEchoes(func(o *echo) bool { return o == e })
	m.syncEchoes()
	if !edit {
		m.toast(ui.AI("queue-dropped-one"), toastNotice)
		return
	}
	if un != nil {
		m.putBack(un.back)
	} else {
		in := harness.Input{Text: e.item.Text}
		for _, p := range e.item.ImagePaths {
			in.Images = append(in.Images, harness.Image{Path: p})
		}
		m.putBack(m.draftOf(in))
	}
	m.toast(ui.AI("queue-edit"), toastNotice)
}

// unqueued takes the outcome of an unqueue: the message taken back goes
// into the composer or is dropped, each with a notice; one that was no
// longer queued is said to have gone to the harness.
func (m *Model) unqueued(msg doneMsg) {
	delete(m.unqueuing, msg.ref)
	mine := func(e *echo) bool { return msg.send != 0 && e.send == msg.send }
	if msg.in != nil {
		m.leaveQueue(func(ref harness.TurnRef) bool { return ref == msg.ref })
		m.dropEchoes(mine)
	} else if i := slices.IndexFunc(m.echoes, mine); i >= 0 && msg.err != nil {
		m.echoes[i].hidden = false
	}
	switch {
	case errors.Is(msg.err, conv.ErrNotQueued):
		m.toast(ui.AI("queue-gone"), toastNotice)
	case errors.Is(msg.err, errors.ErrUnsupported):
		m.toast(ui.AI("not-unqueued", ui.AI("unqueue-unsupported")), toastError)
	case msg.err != nil:
		m.toast(ui.AI("not-unqueued", msg.err.Error()), toastError)
	case msg.in == nil:
	case msg.edit:
		m.putBack(m.draftOf(*msg.in))
		m.toast(ui.AI("queue-edit"), toastNotice)
	default:
		m.toast(ui.AI("queue-dropped-one"), toastNotice)
	}
}

// draftOf is the message in as a draft of the composer: a chip for each of
// its images, then its text. The runes of the chips are taken after those
// the composer has used, so that the draft joins what the composer holds
// without the chips of the two meeting (joinDrafts).
func (m *Model) draftOf(in harness.Input) draftSnap {
	c := composer{multi: true, want: -1, nextChip: m.comp.nextChip}
	for _, im := range in.Images {
		if im.Path != "" && c.InsertChip(im.Path, m.chipLabel(im.Path)) {
			c.Insert(" ")
		}
	}
	c.Insert(in.Text)
	m.comp.nextChip = c.nextChip
	return c.snap()
}
