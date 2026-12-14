package tui

import (
	"strconv"
	"strings"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The status bar, the last line of the screen: on the left the mode of
// the keys (insert, normal, transcript or visual; vim.go), the status of
// the conversation (working, needs you, idle), while a turn works on for
// how long and what it does now (progress.go), "compacting" while a
// compaction was asked for or runs, the harness, the model and its
// effort, which follow a switch of harness at once (sessionLook) and a
// /model once the session reports it; on the right the context meter, the
// tokens, the cost where the harness reports one (Claude Code), the
// messages queued (listed above the composer, queue.go), and the worktree
// or directory. When the line is too narrow for all of them the least
// important part goes first (the place, the word of insert mode, the effort,
// the tokens, the activity of the turn, the cost, the model, the gauge,
// the harness, compacting), so any other mode, the status, with the time of
// the turn, and the count of queued messages stay as long as anything
// does; what still does not fit is cut with the ellipsis. The activity is
// the first of the parts that tell the conversation rather than its
// setting to go: the reading column of a wide screen still has room for
// it, a narrow one does not.

// gaugeCells is the width of the context gauge.
const gaugeCells = 8

// gaugeWarn is the share of the context window from which the gauge is
// drawn in the warning colour.
const gaugeWarn = 80

// barPart is one part of the status bar: its spans, on which side, and how
// late it goes when the line is too narrow (higher stays longer).
type barPart struct {
	spans []widget.Span
	right bool
	keep  int
}

// barProgress is what the status bar shows of the turn that runs: for how
// long, and what it does; "" for what it does not show.
type barProgress struct {
	elapsed, activity string
}

// statusBar builds the status bar of s at width w; mode is the word of
// the mode of the keys, in bold strong but for insert; place names the
// worktree or the directory, compacting says that a compaction was asked
// for or runs (compactState), which the bar says after the status, and
// prog is the progress of the turn that runs, whose time goes with the
// status and whose activity right after it.
func statusBar(s *conv.State, place, mode string, w int, compacting bool, prog barProgress, st *styles) *widget.Element {
	var parts []barPart
	add := func(right bool, keep int, spans ...widget.Span) {
		if len(spans) == 0 || spans[0].Text == "" {
			return
		}
		parts = append(parts, barPart{spans: spans, right: right, keep: keep})
	}
	// insert is the mode the view starts in and mostly is in: its word is
	// quiet, and goes as early as the effort.
	ms, keep := st.muted, 2
	if mode != ui.AI("mode", "insert") {
		ms, keep = st.strong, 10
		ms.Attrs |= screen.Bold
	}
	add(false, keep, widget.Span{Text: mode, Style: ms})
	glyph, word, style := statusLook(s.Status, st)
	status := []widget.Span{{Text: glyph + " " + word, Style: style}}
	if prog.elapsed != "" {
		status = append(status, widget.Span{Text: " " + prog.elapsed, Style: st.muted})
	}
	add(false, 9, status...)
	add(false, 4, widget.Span{Text: prog.activity, Style: st.muted})
	if compacting {
		add(false, 8, widget.Span{Text: ui.AI("status-compacting"), Style: st.accent})
	}
	h, model, effort := sessionLook(s)
	add(false, 7, widget.Span{Text: ui.AI("harness", string(h)), Style: st.strong})
	add(false, 5, widget.Span{Text: model, Style: st.muted})
	if effort != "" {
		add(false, 2, widget.Span{Text: ui.AI("effort", effort), Style: st.comment})
	}
	if u := s.Usage; u != nil {
		if u.ContextMax > 0 {
			add(true, 6, gauge(u.ContextUsed, u.ContextMax, st)...)
		}
		if n := u.In + u.Out; n > 0 {
			add(true, 3, widget.Span{Text: ui.AITokens(n), Style: st.comment})
		}
		if u.CostUSD != nil && h == harness.Claude {
			add(true, 4, widget.Span{Text: ui.AICost(*u.CostUSD), Style: st.muted})
		}
	}
	if n := len(s.Queue); n > 0 {
		add(true, 8, widget.Span{Text: ui.AI("queued", strconv.Itoa(n)), Style: st.warning})
	}
	add(true, 1, widget.Span{Text: place, Style: st.comment})

	// Parts stand two cells apart: their roles, not a separator, tell
	// one from the next.
	sep := widget.Span{Text: "  ", Style: st.comment}
	width := func() int {
		n, sides := 0, [2]int{}
		for _, p := range parts {
			for _, sp := range p.spans {
				n += ui.Width(sp.Text)
			}
			if p.right {
				sides[1]++
			} else {
				sides[0]++
			}
		}
		for _, c := range sides {
			n += max(c-1, 0) * ui.Width(sep.Text)
		}
		return n + 2 // the gap between the halves
	}
	for len(parts) > 1 && width() > w-2 {
		low := 0
		for i, p := range parts {
			if p.keep < parts[low].keep {
				low = i
			}
		}
		parts = append(parts[:low], parts[low+1:]...)
	}

	var left, right []widget.Span
	for _, p := range parts {
		side := &left
		if p.right {
			side = &right
		}
		if len(*side) > 0 {
			*side = append(*side, sep)
		}
		*side = append(*side, p.spans...)
	}
	l := &widget.Element{Spans: left, Truncate: true}
	r := &widget.Element{Spans: right, Truncate: true}
	gap := &widget.Element{W: widget.Fill(1), MinW: 2}
	row := widget.RowOf(l, gap, r)
	row.Key = keyStatus
	row.H = widget.Fixed(1)
	row.Pad = widget.PadXY(1, 0)
	return row
}

// sessionLook is the harness, the model and the effort the status bar
// shows: the session's, unless the session is of another harness than the
// conversation runs on, which is the outgoing one's until the harness a
// switch started reports its own; then the harness and the model of the
// latest segment, and no effort.
func sessionLook(s *conv.State) (harness.Name, string, string) {
	switch h := s.Session.Harness; {
	case h == "":
		return s.Harness, s.Session.Model, s.Session.Effort
	case s.Harness != "" && h != s.Harness:
		model := ""
		if n := len(s.Segments); n > 0 && s.Segments[n-1].Harness == s.Harness {
			model = s.Segments[n-1].Model
		}
		return s.Harness, model, ""
	}
	return s.Session.Harness, s.Session.Model, s.Session.Effort
}

// statusLook is the mark, the word and the style of a status.
func statusLook(s conv.Status, st *styles) (string, string, screen.Style) {
	switch s {
	case conv.Working:
		return st.theme.Glyph(ui.GlyphWorking), ui.AgentWord(string(s)), st.accent
	case conv.Blocked:
		return st.theme.Glyph(ui.GlyphBlocked), ui.AgentWord(string(s)), st.warning
	case conv.Ended:
		return st.theme.Glyph(ui.GlyphIdle), ui.AI("status-ended"), st.comment
	}
	return st.theme.Glyph(ui.GlyphIdle), ui.AgentWord(string(conv.Idle)), st.comment
}

// gauge draws the share of the context window used as a meter of
// gaugeCells cells: the used part heavy (GlyphMeter) in the accent colour
// (the warning colour from gaugeWarn percent), the rest the light divider
// in comment, then the percentage.
func gauge(used, total int64, st *styles) []widget.Span {
	pct := int(min(max(used*100/max(total, 1), 0), 100))
	filled := (pct*gaugeCells + 50) / 100
	if used > 0 {
		filled = max(filled, 1)
	}
	style := st.accent
	if pct >= gaugeWarn {
		style = st.warning
	}
	return []widget.Span{
		{Text: strings.Repeat(st.theme.Glyph(ui.GlyphMeter), filled), Style: style},
		{Text: strings.Repeat(st.theme.Glyph(ui.GlyphDividerH), gaugeCells-filled), Style: st.comment},
		{Text: " " + ui.AI("context", strconv.Itoa(pct)), Style: st.muted},
	}
}
