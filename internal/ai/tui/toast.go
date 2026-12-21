package tui

import (
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The toasts (section 8, Toasts): the notices in the top right corner,
// newest last, at most maxToasts of them. Each has a kind, which gives
// its glyph, its colour role and how long it stays:
//
//   - a notice (the view's own words, a harness's notice) leaves by itself
//     after ui.NoticeLife;
//   - a retry (harness.NoticeRetry: a request to the model's API failed and
//     the harness tries it again by itself) leaves after ui.NoticeLife
//     too, and a new one replaces the one before instead of stacking, so
//     a harness that retries ten times shows one toast that counts;
//   - an error (a call that failed, a turn that failed) stays until it is
//     clicked, as a notice the user has to have seen;
//   - a wait (a child or one of the conversation's agents started to wait
//     on the user: childWaitToasts, agentWaitToasts) leaves after
//     ui.NoticeLife as a notice does, marked with the glyph of the status
//     that needs you. It goes to the view on screen, a child or an agent's
//     view shown in place included (toastShown), so that a question asked
//     off screen is seen; an agent's request is told only then, since the
//     card of the view shows it otherwise.
//
// A click on any toast dismisses it. When more than maxToasts would show,
// the oldest one that leaves by itself goes first, and only when every
// toast is an error the oldest error: the stack stays bounded whatever a
// harness sends.

// maxToasts bounds the toasts shown at once.
const maxToasts = 3

// toastKind is what a toast tells.
type toastKind uint8

const (
	toastNotice toastKind = iota
	toastRetry
	toastError
	toastWaits
)

// toast is one notice in the top right corner. until is when it leaves by
// itself; zero for an error, which stays until it is clicked.
type toast struct {
	kind  toastKind
	text  string
	until time.Time
}

// toast shows text as a toast of kind k: a retry replaces the retry shown
// before, an error stays until clicked, and every other toast leaves after
// ui.NoticeLife.
func (m *Model) toast(text string, k toastKind) {
	t := toast{kind: k, text: text}
	if k != toastError {
		t.until = m.now().Add(ui.NoticeLife)
	}
	if k == toastRetry {
		m.toasts = slices.DeleteFunc(m.toasts, func(o toast) bool { return o.kind == toastRetry })
	}
	m.toasts = append(m.toasts, t)
	for len(m.toasts) > maxToasts {
		i := slices.IndexFunc(m.toasts, func(o toast) bool { return o.kind != toastError })
		m.toasts = slices.Delete(m.toasts, max(i, 0), max(i, 0)+1)
	}
	m.dirty = true
}

// expireToasts drops the toasts whose time is up at now, and reports
// whether any went.
func (m *Model) expireToasts(now time.Time) bool {
	n := len(m.toasts)
	m.toasts = slices.DeleteFunc(m.toasts, func(t toast) bool { return !t.until.IsZero() && !now.Before(t.until) })
	return len(m.toasts) != n
}

// toastsLeave reports whether a toast shown leaves by itself, which the
// tick has to run for; an error alone needs none.
func (m *Model) toastsLeave() bool {
	return slices.ContainsFunc(m.toasts, func(t toast) bool { return !t.until.IsZero() })
}

// dismissToast takes toast i away, as a click on it does.
func (m *Model) dismissToast(i int) {
	if i >= 0 && i < len(m.toasts) {
		m.toasts = slices.Delete(m.toasts, i, i+1)
		m.dirty = true
	}
}

// dropToast takes away the toasts of text, "" none: those of a warning
// that no longer holds.
func (m *Model) dropToast(text string) {
	if text == "" {
		return
	}
	n := len(m.toasts)
	m.toasts = slices.DeleteFunc(m.toasts, func(t toast) bool { return t.text == text })
	if len(m.toasts) != n {
		m.dirty = true
	}
}

// toastOf returns the index of the toast a key of the hit map names.
func toastOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyToastRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// toastLook is the glyph and the style of a toast of kind k: a notice in
// the accent colour with ink text, a retry and an error in the warning and
// the error colour, their text too.
func toastLook(k toastKind, st *styles) (glyph string, mark, text screen.Style) {
	switch k {
	case toastRetry:
		return st.theme.Glyph(ui.GlyphEllipsis), st.warning, st.warning
	case toastError:
		return st.theme.Glyph(ui.GlyphFailed), st.err, st.err
	case toastWaits:
		return st.theme.Glyph(ui.GlyphBlocked), st.warning, st.ink
	}
	return st.theme.Glyph(ui.GlyphRight), st.accent, st.ink
}

// retryText is the words of a retry toast: the harness, the attempt of
// how many when the harness numbers them, and its own words for the
// failure.
func retryText(h string, attempt, most int, text string) string {
	n, of := "", ""
	if attempt > 0 {
		n = strconv.Itoa(attempt)
		if most > 0 {
			of = strconv.Itoa(most)
		}
	}
	return ui.AI("retrying", h, n, of, text)
}

// toastElement is the toasts, newest last, in one box, each a row of its
// glyph and its text with a key of its own, so a click finds it; nil when
// there are none.
func (m *Model) toastElement() *widget.Element {
	if len(m.toasts) == 0 {
		return nil
	}
	st := m.styles
	col := widget.Col()
	width := 0
	for i, t := range m.toasts {
		glyph, mark, style := toastLook(t.kind, st)
		text := widget.Text(widget.Span{Text: t.text, Style: style})
		text.W = widget.Fill(1)
		row := widget.RowOf(gutter(glyph, mark), text)
		row.Key = keyToastRow + strconv.Itoa(i)
		col.Children = append(col.Children, row)
		width = max(width, ui.Width(t.text)+2)
	}
	col.Key = keyToasts
	col.Border = widget.BorderRounded
	col.BorderStyle = st.comment
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(min(width+4, max(m.w/2, 24), m.w))
	return col
}

// toastShown shows text as a toast of kind k in the view on screen: this
// one, or the child or agent's view shown in place below it, at any depth,
// whose frame is the one drawn (frame). It returns the command that keeps
// the time of the toast running in a view below, whose messages come back
// to it through each view above (wrapChild); this view's own tick is
// started after every update.
func (m *Model) toastShown(text string, k toastKind) tea.Cmd {
	cv := m.child
	if cv == nil {
		m.toast(text, k)
		return nil
	}
	return m.wrapChild(cv.gen, tea.Batch(cv.m.toastShown(text, k), cv.m.ensureTick()))
}

// childWaitToasts tells, in the view on screen, of every child listed
// that started to wait on the user since the poll before, whose children
// was holds: a question asked in a child's conversation is seen wherever
// the user is. A child shown in place, whose own card shows its question,
// is not told of.
func (m *Model) childWaitToasts(was []Child) tea.Cmd {
	var cmds []tea.Cmd
	for _, c := range m.children {
		if c.Status != conv.Blocked || m.child != nil && m.child.id == c.ID {
			continue
		}
		if slices.ContainsFunc(was, func(o Child) bool { return o.ID == c.ID && o.Status == conv.Blocked }) {
			continue
		}
		cmds = append(cmds, m.toastShown(ui.AI("child-waits", oneLine(c.Title)), toastWaits))
	}
	return tea.Batch(cmds...)
}

// agentWaitToasts tells, in the view on screen, of every request of one of
// the conversation's agents that came since before, the requests the state
// held then, while a child or an agent's view is shown in place of this
// one: otherwise this view's card shows the request, and names its agent.
func (m *Model) agentWaitToasts(before []harness.Request) tea.Cmd {
	if m.child == nil {
		return nil
	}
	var cmds []tea.Cmd
	for _, r := range m.st.Requests {
		if !r.Subagent || slices.ContainsFunc(before, func(o harness.Request) bool { return o.ID == r.ID }) {
			continue
		}
		title := ""
		if it, ok := m.st.Find(r.Agent); ok && r.Agent != "" && it.Type == harness.ItemSubagent {
			title = agentTitle(it)
		}
		cmds = append(cmds, m.toastShown(ui.AI("agent-waits", title), toastWaits))
	}
	return tea.Batch(cmds...)
}
