package tui

import (
	"errors"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// What the view tells of the account's usage limit and of failures it
// knows advice for.
//
// The usage limit. The state holds the limit the harness last reported
// (conv.State.Limit). The status bar tells it while it matters: "limited
// until 14:30" in bold in the error colour while it is reached, which a turn
// that failed for the limit makes it too, and "usage 85%" in the warning
// colour while it is high (harness.Limit.High). No harness says when its
// limit resets by itself, so the view sets a timer for the reset it was
// told (checkLimit): when it comes, the limit leaves the state, and one
// that was reached is told with a notice that it has reset. A limit whose
// reset has passed already when the view gets it, from a snapshot say,
// leaves without a notice: the view never told it.
//
// Advice. A turn that failed for a reason the driver could place
// (harness.Turn.Class) ends with a row and a notice that say what to do
// rather than the harness's words, which its error item or notice shows
// anyway: log in again, wait for the limit or the API, compact. A
// harness that could not be started at all, because it is not installed
// or is too old, is told the same way by HarnessProblem.

// limitMsg is the timer of a usage limit's reset (checkLimit).
type limitMsg struct{}

// checkLimit drops a limit whose reset has passed from the state, with
// the notice of a reached one the view told before, and sets the timer
// for the reset of one the status bar tells, unless it is set for that
// reset already. It runs after every batch of events, every snapshot and
// every tick, and when the timer fires.
func (m *Model) checkLimit() tea.Cmd {
	l := m.st.Limit
	if l == nil {
		m.limitAt = time.Time{}
		return nil
	}
	now := m.now()
	if l.Expired(now) {
		if l.Reached && m.limitAt.Equal(l.ResetsAt) {
			m.toast(ui.AI("limit-reset", string(m.st.Harness)), toastNotice)
		}
		m.st.Limit, m.limitAt, m.dirty = nil, time.Time{}, true
		return nil
	}
	if l.ResetsAt.IsZero() || !l.High() || m.limitAt.Equal(l.ResetsAt) {
		return nil
	}
	m.limitAt = l.ResetsAt
	// A second past the reset, so that the timer never fires an instant
	// before it by the clock the check reads.
	return tea.Tick(l.ResetsAt.Sub(now)+time.Second, func(time.Time) tea.Msg { return limitMsg{} })
}

// limitPart is the part of the status bar that tells the usage limit, its
// spans and how late it goes when the bar is too narrow; no spans while
// the limit is neither reached nor high. A reached limit stays as long as
// the status does, being why nothing runs; a high one goes with the
// tokens.
func limitPart(l *harness.Limit, now time.Time, st *styles) ([]widget.Span, int) {
	switch {
	case l == nil:
		return nil, 0
	case l.Reached:
		style := st.err
		style.Attrs |= screen.Bold
		return []widget.Span{{Text: ui.AI("limit-until", ui.AIClock(l.ResetsAt, now)), Style: style}}, 9
	case l.High():
		pct := ""
		if l.UsedPercent > 0 {
			pct = strconv.Itoa(l.UsedPercent)
		}
		return []widget.Span{{Text: ui.AI("limit-used", pct), Style: st.warning}}, 3
	}
	return nil, 0
}

// failHint is the advice for a turn that failed for the reason class, of
// harness h, while the state says l of the usage limit; "" for a reason
// the view has no advice for, whose row tells the harness's words.
func failHint(class harness.ErrClass, h harness.Name, l *harness.Limit, now time.Time) string {
	switch class {
	case harness.ErrAuth:
		return ui.AI("hint-auth", string(h))
	case harness.ErrLimit:
		clock := ""
		if l != nil && !l.Expired(now) {
			clock = ui.AIClock(l.ResetsAt, now)
		}
		return ui.AI("hint-limit", clock)
	case harness.ErrOverloaded:
		return ui.AI("hint-overloaded")
	case harness.ErrContext:
		return ui.AI("hint-context")
	case harness.ErrNetwork:
		return ui.AI("hint-network")
	}
	return ""
}

// HarnessProblem words err, the error of a harness h that did not start,
// when the advice is known: a harness that is not installed
// (harness.ErrNotInstalled) or too old (harness.ErrTooOld, with the
// versions when the error carries them, a *harness.VersionError); ""
// otherwise, and the caller tells err as it is. A view tells a switch
// that failed with it, and devtools ai a start or a resume.
func HarnessProblem(err error, h harness.Name) string {
	var ve *harness.VersionError
	switch {
	case errors.Is(err, harness.ErrNotInstalled):
		return ui.AI("not-installed", string(h))
	case errors.As(err, &ve):
		return ui.AI("too-old", string(ve.Harness), ve.Got.String(), ve.Min.String())
	case errors.Is(err, harness.ErrTooOld):
		return ui.AI("too-old", string(h), "", "")
	}
	return ""
}
