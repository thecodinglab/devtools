package tui

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The completion of paths (section 8, Composer): an @ at the start of a
// word of the composer (the text's start, or after a space or a newline)
// begins a mention, and the word after it, up to the cursor, is the prefix
// the harness completes (Conversation.Complete). A mention whose path holds
// a space is written @"path", and its prefix is what follows the quote.
//
// Every change of the prefix starts a new generation of the completion.
// The call waits completeDebounce without another change, then runs on a
// goroutine of its own, so a slow harness never stalls the screen, and
// its answer comes back as a completedMsg tagged with the generation it
// was asked for: an answer of an older generation is dropped. A new
// generation cancels the call of the one before. The call does not wait
// for the calls of the ordered lane (Model.call) and none of them waits
// for it: it changes nothing, so its order among sends does not matter,
// and a send must not wait on a completion that hangs; a switch of harness
// that runs meanwhile is waited for by the host, as for every call.
//
// The paths show in a popup at the cursor, right above the composer (at
// the bottom of the screen there is no room below it), each cut in the
// middle to fit. Up and down move, tab or enter inserts the highlighted path,
// quoted when it holds a space, and esc closes the popup until the cursor
// leaves the mention. A directory is inserted without the space after it,
// so the completion goes on inside it; a quoted one keeps its closing
// quote with the cursor before it, so that the next prefix ends at the
// quote and never takes in the text after the mention. A harness that does
// not complete paths (errors.ErrUnsupported) is said so once, and not asked
// again while the conversation runs on it.
//
// The popup shows only the paths answered for the prefix as it is now: a
// change of the prefix takes the paths of the one before away, so that tab
// and enter never insert a path asked for another prefix. It is shown, and
// takes keys, only while the composer has them (no search bar, line cursor
// or sidebar has taken them) and while at least one path fits above the
// composer; else the keys are the view's as without it.

// completeDebounce is how long after the last change of the prefix the
// completion is asked for.
const completeDebounce = 80 * time.Millisecond

// completeRows is the most paths the popup shows at once; it scrolls to
// keep the highlighted one in view.
const completeRows = 8

// completeMaxWidth bounds the width of the popup.
const completeMaxWidth = 72

// maxMentionScan bounds how far before the cursor an @ is looked for: a
// prefix longer than a path may be is no mention.
const maxMentionScan = conv.MaxCompletionPath + 2

// completedMsg is the answer of the completion of generation gen, asked
// of harness h.
type completedMsg struct {
	gen   uint64
	h     harness.Name
	paths []string
	err   error
}

// completion is the state of the completion of the mention the cursor is
// in.
type completion struct {
	gen       uint64 // bumped by every change of the mention
	on        bool   // the cursor is in a mention
	start     int    // the byte offset of its @ in the composer's text
	prefix    string // the word after the @ (and after the quote of a quoted one)
	quoted    bool
	dismissed bool               // esc closed the popup of this mention
	paths     []string           // the answer for prefix; nil until it came
	sel, top  int                // the highlighted path and the first shown
	cancel    context.CancelFunc // cancels the call of the current generation; nil when none runs
	failed    bool               // the last call failed, and said so

	// unsupported holds the harnesses that answered that they do not
	// complete paths, which were told once.
	unsupported map[harness.Name]bool
}

// visible reports whether the popup is shown.
func (c *completion) visible() bool { return c.on && !c.dismissed && len(c.paths) > 0 }

// stop ends the completion of the mention: its call is canceled, and an
// answer still on its way is of an older generation.
func (c *completion) stop() {
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.gen++
	c.on, c.dismissed, c.paths, c.sel, c.top = false, false, nil, 0, 0
}

// mention finds the mention the cursor at byte offset cur of s is in: the
// nearest @ before it on its line that starts a word, then either a word
// without spaces or quotes through the cursor, or a quote and text without
// another quote through it. Its prefix is the whole word, also the part
// after the cursor, so that a move of the cursor inside the mention
// changes nothing; end is where the word ends (before a closing quote). It
// looks back at most maxMentionScan bytes.
func mention(s string, cur int) (start, end int, prefix string, quoted, ok bool) {
	lo := max(strings.LastIndexByte(s[:cur], '\n')+1, cur-maxMentionScan)
	for i := cur - 1; i >= lo; i-- {
		if s[i] != '@' || (i > 0 && s[i-1] != ' ' && s[i-1] != '\n') {
			continue
		}
		rest := s[i+1 : cur]
		if q, ok := strings.CutPrefix(rest, `"`); ok {
			if strings.Contains(q, `"`) {
				return 0, 0, "", false, false
			}
			end = cur + max(min(len(s)-cur, maxMentionScan), 0)
			if j := strings.IndexAny(s[cur:end], "\"\n"); j >= 0 {
				end = cur + j
			}
			return i, end, s[i+2 : end], true, true
		}
		word := func(r rune) bool { return unicode.IsSpace(r) || r == '"' }
		if strings.IndexFunc(rest, word) >= 0 {
			return 0, 0, "", false, false
		}
		end = cur + max(min(len(s)-cur, maxMentionScan), 0)
		if j := strings.IndexFunc(s[cur:end], word); j >= 0 {
			end = cur + j
		}
		return i, end, s[i+1 : end], false, true
	}
	return 0, 0, "", false, false
}

// mentionOf is the text that mentions path p, and the offset in it the
// cursor goes to: @p and a space, or @"p" and a space when p holds a
// space, the cursor after them; a directory (ending in /) without the
// space, the cursor inside it so that the completion goes on there, which
// for a quoted one is before its closing quote. The harness's paths hold
// no control characters (conv.CutCompletions); a quote in a quoted path is
// left as it is, which neither harness's syntax can escape.
func mentionOf(p string) (string, int) {
	dir := strings.HasSuffix(p, "/")
	if strings.IndexFunc(p, unicode.IsSpace) >= 0 {
		if dir {
			return `@"` + p + `"`, len(p) + 2
		}
		t := `@"` + p + `" `
		return t, len(t)
	}
	t := "@" + p
	if !dir {
		t += " "
	}
	return t, len(t)
}

// composerChanged keeps the palette and the completion in step with a
// change of the composer's text or cursor, and returns the command of a
// completion to ask for.
func (m *Model) composerChanged() tea.Cmd {
	m.syncPalette()
	return m.syncComplete()
}

// syncComplete follows the mention the cursor is in: outside one the
// completion stops; a new mention, or a new prefix of the same one, starts
// a generation and asks the harness after the debounce, unless the
// harness said it does not complete paths. The palette's text is a slash
// command, never a mention.
func (m *Model) syncComplete() tea.Cmd {
	c := &m.compl
	start, _, prefix, quoted, ok := mention(m.comp.s, m.comp.cur)
	if !ok || m.pal != nil || m.ended || m.card != nil {
		if c.on {
			c.stop()
			m.dirty = true
		}
		return nil
	}
	if c.on && start == c.start && prefix == c.prefix && quoted == c.quoted {
		return nil
	}
	if !c.on || start != c.start {
		c.stop()
	}
	// The paths answered for the prefix before are not those of this one.
	c.on, c.start, c.prefix, c.quoted = true, start, prefix, quoted
	c.paths, c.sel, c.top = nil, 0, 0
	c.gen++
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	m.dirty = true
	h := m.st.Harness
	if m.conv == nil || c.unsupported[h] {
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	c.cancel = cancel
	gen, d, cv := c.gen, m.completeDelay, m.conv
	return func() tea.Msg {
		// The call's context is released when it returns, so that the
		// view's context does not hold one per completion until it ends;
		// cancel stays the model's, to end the call early.
		defer cancel()
		if d > 0 {
			sleep(ctx, d)
		}
		if err := ctx.Err(); err != nil {
			return completedMsg{gen: gen, h: h, err: err}
		}
		paths, err := cv.Complete(ctx, prefix)
		return completedMsg{gen: gen, h: h, paths: paths, err: err}
	}
}

// completed takes the answer of a completion; one of an older generation
// is dropped. A harness that does not complete paths is said so once; a
// failure is said once until a completion succeeds again.
func (m *Model) completed(msg completedMsg) {
	c := &m.compl
	if msg.gen != c.gen || !c.on {
		return
	}
	c.cancel = nil
	m.dirty = true
	switch {
	case errors.Is(msg.err, errors.ErrUnsupported):
		if c.unsupported == nil {
			c.unsupported = map[harness.Name]bool{}
		}
		if !c.unsupported[msg.h] {
			c.unsupported[msg.h] = true
			m.toast(ui.AI("no-completion", string(msg.h)), toastNotice)
		}
		c.paths = nil
	case errors.Is(msg.err, context.Canceled):
	case msg.err != nil:
		if !c.failed {
			m.toast(ui.AI("not-completed", msg.err.Error()), toastError)
		}
		c.failed, c.paths = true, nil
	default:
		c.failed = false
		c.paths, c.sel, c.top = conv.CutCompletions(msg.paths), 0, 0
	}
}

// completeKey handles a key the popup takes.
func (m *Model) completeKey(act action) tea.Cmd {
	c := &m.compl
	m.dirty = true
	switch act {
	case actUp, actBackTab:
		c.sel = (c.sel - 1 + len(c.paths)) % len(c.paths)
	case actDown:
		c.sel = (c.sel + 1) % len(c.paths)
	case actTab, actSend:
		return m.insertPath(c.sel)
	case actInterrupt, actQuit:
		c.dismissed = true
	}
	return nil
}

// insertPath puts path i in place of the mention, its closing quote too,
// and moves the cursor where mentionOf says. The space after a file is
// not doubled when the text after the mention starts with one: the cursor
// goes after that space instead.
func (m *Model) insertPath(i int) tea.Cmd {
	c := &m.compl
	if i < 0 || i >= len(c.paths) {
		return nil
	}
	s := m.comp.s
	start, end, _, quoted, ok := mention(s, m.comp.cur)
	if !ok || start != c.start {
		return nil
	}
	if quoted && end < len(s) && s[end] == '"' {
		end++
	}
	// The path is the harness's, and the editor takes it as it takes a
	// paste (clean): no control character, and no rune of a chip, which
	// would stand for an image the user never attached here.
	text, cur := mentionOf(m.comp.clean(c.paths[i]))
	if strings.HasSuffix(text, " ") && strings.HasPrefix(s[end:], " ") {
		text = text[:len(text)-1]
	}
	m.comp.s = s[:c.start] + text + s[end:]
	m.comp.cur, m.comp.want = c.start+cur, -1
	m.dirty = true
	return m.composerChanged()
}

// completeRowOf returns the index of the path a key of the hit map names.
func completeRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyCompleteRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// completeOverlay is the popup of the paths, at the column of the
// mention's @ so that the paths line up with what they replace (of the
// composer's cursor when the @ has scrolled out of the composer).
func (m *Model) completeOverlay() widget.Overlay {
	st := m.styles
	c := &m.compl
	n := min(len(c.paths), completeRows, m.completeRoom())
	c.top = max(min(c.top, c.sel), c.sel-n+1, 0)
	c.top = min(c.top, max(len(c.paths)-n, 0))
	hint := ui.AI("hint-complete")
	want := ui.Width(hint)
	for _, p := range c.paths[c.top : c.top+n] {
		want = max(want, ui.Width(p))
	}
	w := max(min(want+5, completeMaxWidth, m.w), 1)
	col := widget.Col()
	for i := c.top; i < c.top+n; i++ {
		col.Children = append(col.Children, m.completeRow(i, w-5))
	}
	col.Children = append(col.Children, line(padded(widget.Label(hint, st.muted))))
	col.Key = keyComplete
	col.Border = widget.BorderRounded
	col.BorderStyle = st.muted
	col.W = widget.Fixed(w)
	col.H = widget.Fixed(n + 3)
	// It hangs from the @, above the composer's box: below the cursor
	// there is the rest of the composer and the status bar, never room.
	x, box := m.mentionColumn(), m.composerBox()
	return widget.Overlay{El: col, Place: widget.PlaceAt, X: x - 2, Y: box.Y - (n + 3) - 1, Modal: true}
}

// completeRow is the row of path i, cut in the middle to w cells.
func (m *Model) completeRow(i, w int) *widget.Element {
	st := m.styles
	bar, style := " ", st.ink
	if i == m.compl.sel {
		bar, style = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	p := widget.Label(st.theme.CutMiddle(m.compl.paths[i], w), style)
	p.W = widget.Fill(1)
	row := widget.RowOf(lead, p)
	row.Key = keyCompleteRow + strconv.Itoa(i)
	return row
}

// mentionColumn is the screen column of the mention's @ as the
// composer's text area was last laid out, or of the cursor when the @ is
// out of the area's rows; before any frame, the column of the composer's
// text.
func (m *Model) mentionColumn() int {
	r, ok := m.p.Rect(keyComposerText)
	if !ok || r.W <= 0 {
		return m.composerBox().X + 4
	}
	cx, cy := m.comp.cellAt(m.compl.start, r.W)
	if cy < 0 || cy >= r.H {
		cx, _ = m.comp.cursor(r.W)
	}
	return r.X + min(cx, r.W-1)
}

// completeRoom is how many paths fit above the composer's box with the
// popup's border and hint, which may be none on a short screen.
func (m *Model) completeRoom() int { return m.composerBox().Y - 3 }

// completeShown reports whether the popup of the completion is shown and
// takes keys: it has paths, the composer has the keys, and a path fits
// above the composer.
func (m *Model) completeShown() bool {
	return m.compl.visible() && m.composerFocused() && m.completeRoom() >= 1
}

// composerFocused reports whether the composer has the keys: no search
// bar, line cursor or focused sidebar has taken them.
func (m *Model) composerFocused() bool { return m.find == nil && !m.lines.on && !m.side.focused }

// composerBox is the rectangle of the composer's box as the last frame
// laid it out; before any frame, where it will go: at the bottom of the
// main column, above the status bar.
func (m *Model) composerBox() screen.Rect {
	if r, ok := m.p.Rect(keyComposer); ok && r.W > 0 {
		return r
	}
	h := m.comp.height(m.composerWidth(), max(m.h/3-2, 1)) + 2
	return screen.Rect{X: 0, Y: max(m.h-1-h, 0), W: m.mainWidth(), H: h}
}

// menuOpen reports whether the palette or the popup of the completion is
// open over the composer.
func (m *Model) menuOpen() bool { return m.pal != nil || m.completeShown() }

// menuKey handles a key while the palette or the popup is open. Each is a
// menu of the composer that traps the keys of the view: the keys that
// edit go on to the composer (it reports false for them), whose text is
// the palette's filter and the completion's prefix; the menu takes the
// rest, and the view's own keys (the transcript's, the search's, the
// sidebar's, ctrl+o, page up and down) do nothing meanwhile.
func (m *Model) menuKey(act action) (tea.Cmd, bool) {
	switch act {
	case actNone, actNewline, actLeft, actRight, actHome, actEnd, actBackspace, actDelete,
		actKillToStart, actKillWord, actKillLine, actSpace, actImage:
		return nil, false
	}
	if m.pal != nil {
		return m.paletteKey(act), true
	}
	return m.completeKey(act), true
}

// closeMenus closes the palette and stops the completion: a card that
// takes the keys, the end of the conversation, or a message sent.
func (m *Model) closeMenus() {
	if m.pal != nil || m.compl.on {
		m.dirty = true
	}
	m.pal = nil
	m.compl.stop()
}

// menuOverlay is the overlay of the open menu, and whether one is open.
func (m *Model) menuOverlay() (widget.Overlay, bool) {
	switch {
	case m.pal != nil:
		return m.paletteOverlay(), true
	case m.completeShown():
		return m.completeOverlay(), true
	}
	return widget.Overlay{}, false
}

// menuClick handles a press while a menu is open: on a row it takes the
// row, outside the menu it closes it (the popup until the cursor leaves
// the mention).
func (m *Model) menuClick(res widget.Result) tea.Cmd {
	m.dirty = true
	if res.Outside {
		if m.pal != nil {
			m.pal = nil
		} else {
			m.compl.dismissed = true
		}
		return nil
	}
	if i, ok := paletteRowOf(res.Target); ok && m.pal != nil {
		return m.paletteChoose(i)
	}
	if i, ok := completeRowOf(res.Target); ok && m.completeShown() {
		return m.insertPath(i)
	}
	return nil
}
