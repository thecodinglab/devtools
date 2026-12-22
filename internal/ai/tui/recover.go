package tui

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// What the view tells of a harness that goes wrong while the conversation
// runs, which the host watches (host/recover.go):
//
//   - A stall: the harness has sent nothing for long while a turn runs
//     (harness.NoticeStalled), or has retried a request to its API for long
//     (harness.NoticeRetryStalled). The notice comes as a toast in the
//     warning colour ("No output from Claude Code for 5m; ctrl+c to
//     interrupt"), and the status bar says it ("no output for 5m",
//     "retrying for 15m") for as long as the state holds it
//     (conv.State.Stall), which the host clears as soon as the harness
//     sends again; the toast goes then too.
//   - An interrupt that did not stop the turn (harness.NoticeStuck): a
//     toast that stays until the turn ends says that the next ctrl+c ends
//     the harness. ctrl+c does nothing new for it: it interrupts as it
//     does, and the host ends the harness in place of a second interrupt.
//   - A harness started again: after a crash (harness.NoticeResumed), or
//     after the end the user asked for (harness.NoticeRestarted). A row in
//     the warning colour stays in the transcript where it happened, and a
//     toast says it too. The restart's segment draws no divider. After a
//     crash the messages the exit cut short, the one whose turn ran and
//     those queued behind it, go back into the composer, their text alone,
//     as a send that failed puts its message back: the host sends none of
//     them again, since what the turn did may have happened already. A
//     view attached after the crash puts nothing back.

// restarted tells that the host started the harness again, as n says:
// the row, the toast, and after a crash the messages the exit cut short
// back into the composer of a view that has one.
func (m *Model) restarted(n *harness.Notice) {
	h := string(m.st.Harness)
	text := ui.AI("restarted", h)
	if n.Code == harness.NoticeResumed {
		code, sig := "", ""
		if e := n.Exit; e != nil {
			if e.Signal != "" {
				sig = e.Signal
			} else {
				code = strconv.Itoa(e.Code)
			}
		}
		text = ui.AI("resumed", h, code, sig)
	}
	m.tr.addNote(failAnchor(&m.st, ""), text)
	toast := text
	if n.Code == harness.NoticeResumed && len(m.cutBack) > 0 && m.ro == nil {
		m.putBack(draftSnap{s: strings.Join(m.cutBack, "\n\n")})
		toast = ui.AI("cut-back", text)
	}
	m.cutBack = nil
	m.exits.waits, m.exits.text = false, ""
	if n.Code == harness.NoticeResumed {
		m.exits.epoch, m.exits.text = m.turnEpoch, text
	}
	m.toast(toast, toastNotice)
}

// exitCuts follows the exits of the harness for the messages whose send
// returns only after the exit that cut them short: whether an exit waits
// for the notice of the restart, and the last crash the host started the
// harness again after, by the turn events seen then and its words.
type exitCuts struct {
	waits bool
	epoch uint64
	text  string
}

// cutLate gives back the message of echo e, sent under ref, when the exit
// of the harness cut it short before its send returned and nothing of it
// came: with the others the restart is to put back (cutBack), or, once it
// has, now.
func (m *Model) cutLate(ref harness.TurnRef, e *echo) {
	i := slices.IndexFunc(m.turnLog, func(t turnSeen) bool { return t.exit && t.ref == ref && t.epoch > e.epoch })
	if i < 0 || strings.TrimSpace(e.item.Text) == "" || m.ro != nil {
		return
	}
	came := func(l []conv.Queued) bool {
		return slices.ContainsFunc(l, func(q conv.Queued) bool { return q.Ref == ref })
	}
	if came(m.prevQueue) || came(m.st.Queue) {
		return
	}
	if it, ok := m.st.Find(string(ref)); ok && it.Type == harness.ItemUser {
		return
	}
	if m.begun.Ref == ref && slices.ContainsFunc(m.st.Items, func(it harness.Item) bool {
		return it.Type == harness.ItemUser && it.Turn == m.begun.ID
	}) {
		return
	}
	switch {
	case m.exits.waits:
		m.cutBack = append(m.cutBack, e.item.Text)
	case m.exits.text != "" && m.turnLog[i].epoch <= m.exits.epoch:
		m.putBack(draftSnap{s: e.item.Text})
		m.toast(ui.AI("cut-back", m.exits.text), toastNotice)
	}
}

// cutMessages returns the texts of the messages the exit of the harness
// cut short with the turn t: the user's messages of t (devtools' notes
// left out), and the messages queued behind it, which the driver dropped
// as its harness ended: those t covers, from the queue as it was before
// the host took them out of it, and those the queue still holds, oldest
// first, each once.
func (m *Model) cutMessages(t *harness.Turn) []string {
	var out []string
	if t.ID != "" {
		for _, it := range m.st.Items {
			if it.Type == harness.ItemUser && it.Turn == t.ID && !conv.IsNote(it) && strings.TrimSpace(it.Text) != "" {
				out = append(out, it.Text)
			}
		}
	}
	seen := map[harness.TurnRef]bool{}
	add := func(q conv.Queued) {
		if seen[q.Ref] || strings.HasPrefix(q.Text, conv.NoteMark) || strings.TrimSpace(q.Text) == "" {
			return
		}
		seen[q.Ref] = true
		out = append(out, q.Text)
	}
	for _, q := range m.prevQueue {
		if slices.Contains(t.Covers, q.Ref) {
			add(q)
		}
	}
	for _, q := range m.st.Queue {
		add(q)
	}
	// A message whose turn it was, or that was queued behind it, may not
	// have come as an item or in the queue yet.
	for _, e := range m.echoes {
		if e.ref != "" && (e.ref == t.Ref || slices.Contains(t.Covers, e.ref)) {
			add(conv.Queued{Ref: e.ref, Text: e.item.Text})
		}
	}
	return out
}

// stallText is the words of the toast of a stall the host warns of.
func stallText(n *harness.Notice, h string) string {
	span := ui.AISpan(noticeSpan(n))
	if n.Code == harness.NoticeRetryStalled {
		return ui.AI("retry-stalled", h, span)
	}
	return ui.AI("stalled", h, span)
}

// noticeSpan is the span of time a notice of the host carries in its
// Text, as Go writes a duration; 0 when it carries none.
func noticeSpan(n *harness.Notice) time.Duration {
	d, err := time.ParseDuration(n.Text)
	if err != nil {
		return 0
	}
	return d
}

// stallPart is the part of the status bar of a stall that stands (nil
// for none), in the warning colour, and how long it stays as the bar
// narrows: as long as compacting does, just short of the status.
func stallPart(n *harness.Notice, st *styles) ([]widget.Span, int) {
	if n == nil {
		return nil, 0
	}
	text := ui.AI("status-stalled", ui.AISpan(noticeSpan(n)))
	if n.Code == harness.NoticeRetryStalled {
		text = ui.AI("status-retry-stalled", ui.AISpan(noticeSpan(n)))
	}
	return []widget.Span{{Text: text, Style: st.warning}}, 8
}
