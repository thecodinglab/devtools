package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The composer: a multi-line editor of its own. Text is kept as a string
// with the cursor at a byte offset on a grapheme cluster boundary, and is
// laid out by the canvas's own measurement (screen.FirstCluster): a
// newline starts a line, and a line wider than the composer breaks after
// its last word that fits (layout), between clusters only within a word
// wider than the line, so the cursor's cell is always known. It grows with its text
// up to a third of the screen and scrolls inside beyond that, keeping the
// cursor in view. Enter is the model's (it sends); shift+enter and
// alt+enter insert a newline; ctrl+j is the pane navigation of devtools and
// is never bound.

// The slash commands the view takes for itself. A message that starts
// with one, followed by the end or a space, is the view's to run, never
// sent; every other slash text goes to the harness as typed, and runText
// is the one place that decides which. The palette (palette.go) lists
// them first, then the harness's own commands, and runs a command chosen
// there through runText too, so that it does exactly what typing it does.
// /rewind and /fork rewind and fork the conversation (rewind.go).

// cmdHarness switches harness (section 5, "Switching harness"): alone it
// opens the picker, with a harness's name and optionally a model it
// switches at once.
var cmdHarness = "/harness"

// cmdResume opens the conversation picker (section 8, the command
// palette) when alone; with arguments it is refused with a notice.
var cmdResume = "/resume"

// cmdCopyRef copies the reference of the conversation, to paste into a
// message to another one (Model.copyRef).
var cmdCopyRef = "/copy-ref"

// cmdModel sets the model and the effort through the conversation: alone
// it opens the model picker, with a model and optionally an effort it
// sets them at once (modelpicker.go). cmdCompact compacts the harness's
// context (Model.compact).
var cmdModel, cmdCompact = "/model", "/compact"

// cmdTitle renames the conversation (Model.slashTitle): with a title it
// sets it, alone it says the title the conversation has.
var cmdTitle = "/title"

// cmdKeys opens the list of every key (keys.go), as f1 does; cmdQuit
// quits, as ctrl+d on an empty draft does (:q in normal mode).
var cmdKeys, cmdQuit = "/keys", "/q"

// viewCommand is one of the view's own commands as the palette lists it:
// its name as typed, with the slash, what it does, and the arguments it
// takes ("" when none); all of them may be run without arguments.
type viewCommand struct {
	name, desc, args string
}

// viewCommands are the view's own commands, in the order of the palette.
func viewCommands() []viewCommand {
	return []viewCommand{
		{name: cmdHarness, desc: ui.AI("palette-harness"), args: ui.AI("palette-harness-args")},
		{name: cmdModel, desc: ui.AI("palette-model"), args: ui.AI("palette-model-args")},
		{name: cmdCompact, desc: ui.AI("palette-compact")},
		{name: cmdRewind, desc: ui.AI("palette-rewind")},
		{name: cmdFork, desc: ui.AI("palette-fork")},
		{name: cmdTitle, desc: ui.AI("palette-title"), args: ui.AI("palette-title-args")},
		{name: cmdResume, desc: ui.AI("palette-resume")},
		{name: cmdCopyRef, desc: ui.AI("palette-copy-ref")},
		{name: cmdKeys, desc: ui.AI("palette-keys")},
		{name: cmdQuit, desc: ui.AI("palette-quit")},
	}
}

// runText does what sending text does: a command of the view runs, and
// anything else, other slash text among it, is sent to the harness as
// typed, with the delivery d of the key that sent it. The composer has
// been emptied before.
func (m *Model) runText(text string, d harness.Delivery) tea.Cmd {
	if args, ok := slashCommand(cmdHarness, text); ok {
		return m.slash(args)
	}
	if args, ok := slashCommand(cmdResume, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("resume-usage"), toastNotice)
			return nil
		}
		return m.openResume()
	}
	if args, ok := slashCommand(cmdCopyRef, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("copy-ref-usage"), toastNotice)
			return nil
		}
		return m.copyRef()
	}
	if args, ok := slashCommand(cmdRewind, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("rewind-usage"), toastNotice)
			return nil
		}
		return m.slashRewind()
	}
	if args, ok := slashCommand(cmdFork, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("fork-usage"), toastNotice)
			return nil
		}
		return m.slashFork()
	}
	if _, ok := slashCommand(cmdTitle, text); ok {
		return m.slashTitle(strings.TrimSpace(strings.TrimPrefix(text, cmdTitle)))
	}
	if args, ok := slashCommand(cmdModel, text); ok {
		return m.slashModel(args)
	}
	if args, ok := slashCommand(cmdKeys, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("keys-usage"), toastNotice)
			return nil
		}
		m.openKeys()
		return nil
	}
	if _, ok := slashCommand(cmdQuit, text); ok {
		return m.quit()
	}
	if args, ok := slashCommand(cmdCompact, text); ok {
		if len(args) > 0 {
			m.toast(ui.AI("compact-usage"), toastNotice)
			return nil
		}
		return m.compact()
	}
	m.scroll.ScrollToBottom()
	return m.sendText(text, nil, d)
}

// copyRef is /copy-ref: it puts the reference of the conversation shown,
// "devtools:<id>", on the clipboard. Pasted into a message to another
// conversation of this machine it tells that one's agent which
// conversation is meant: the instructions of the devtools tools say how to
// read it (conversation_read). devtools ai read takes it too.
func (m *Model) copyRef() tea.Cmd {
	ref := index.Ref{Source: index.SourceDevtools, ID: m.st.ID}.String()
	m.toast(ui.AI("ref-copied", ref), toastNotice)
	return m.setClipboard(ref)
}

// compact asks the harness to compact its context, through the
// conversation in the order of the calls. While a turn runs, Claude Code's
// driver holds the /compact as it holds a queued message, and runs it
// once the turn ends; Codex compacts only between turns, so it is refused
// with a notice until the turn has ended. From the ask on the status bar
// says compacting (compactState), and the compaction's divider shows in
// the transcript once the harness reports it.
func (m *Model) compact() tea.Cmd {
	h, _, _ := sessionLook(&m.st)
	switch {
	case m.switching:
		m.toast(ui.AI("switching-already"), toastNotice)
		return nil
	case h == harness.Codex && (m.turnRuns() || m.pending > 0):
		m.toast(ui.AI("compact-busy", string(h)), toastNotice)
		return nil
	}
	m.compacting, m.compactBefore, m.compactSends, m.dirty = true, m.st.Turn, m.sends, true
	m.compactAhead = m.compactAhead[:0]
	m.compactQueued()
	c := m.conv
	return m.call(opCompact, func(ctx context.Context) doneMsg {
		return doneMsg{op: opCompact, err: c.Compact(ctx)}
	})
}

// slashTitle is /title: alone it says the conversation's title (none
// before a first message gave one); with a title it renames the
// conversation through the host, in the order of the calls, which takes
// the title's first line, cut as a first message's is, and tells every
// view (an event of kind title): the window title, the header of a view
// shown in place and the picker of /resume follow it. This view shows the
// title at once (guess). A host older than /title says so.
func (m *Model) slashTitle(title string) tea.Cmd {
	if title == "" {
		if t := strings.TrimSpace(oneLine(m.titleShown())); t != "" {
			m.toast(ui.AI("title-is", t), toastNotice)
		} else {
			m.toast(ui.AI("title-none"), toastNotice)
		}
		return nil
	}
	c, n := m.conv, m.guessTitle(title)
	return m.call(opTitle, func(ctx context.Context) doneMsg {
		return doneMsg{op: opTitle, guess: n, err: c.SetTitle(ctx, title)}
	})
}

// titled takes the end of a /title: a notice of the new title, which the
// event of kind title brings to the state, or of what failed.
func (m *Model) titled(msg doneMsg) {
	m.guessDone(msg.guess, msg.err)
	switch {
	case errors.Is(msg.err, errors.ErrUnsupported):
		m.toast(ui.AI("title-unsupported"), toastError)
	case msg.err != nil:
		m.toast(ui.AI("not-titled", msg.err.Error()), toastError)
	default:
		m.toast(ui.AI("titled"), toastNotice)
	}
}

// compactState: the status bar says compacting from a /compact until the
// harness has compacted. That is the end of a compaction item, the
// compaction the harness reports (an automatic one ends it too: the
// context was compacted), or else the end of the turn the /compact ran
// as, since a harness that has nothing to compact may report no item; a
// /compact that failed, and one a second ctrl+c dropped with the queue
// before it ran, end it as well. A compaction item that runs keeps it
// said whatever started it.
//
// The /compact's turn has no ref the view knows (Conversation.Compact
// returns none), so it is told by the turns it is not: the one that ran
// when it was asked for, and those of the messages ahead of it, which
// Claude Code's driver holds and runs first. Those are the messages the
// host's queue lists while it waits (compactQueued), and the view's own
// sends made before it, whose ref comes back with their call
// (compactSent): a message queued from another view that the view has not
// seen listed yet is not known, and its turn ends the wait early. A
// message queued after the /compact runs after it, so the refs collected
// later do no harm. At most maxCompactAhead refs are kept; past them the
// first other turn ends it, as it would with none.

// maxCompactAhead bounds the refs of the messages ahead of a /compact
// that the view keeps.
const maxCompactAhead = 256

// compaction follows a compaction item: while one runs the status bar
// says compacting, and its end ends a /compact asked for.
func (m *Model) compaction(it harness.Item) {
	if it.State == harness.ItemRunning {
		m.compactItem = it.ID
		return
	}
	if m.compactItem == it.ID {
		m.compactItem = ""
	}
	m.endCompact()
}

// compactTurnEnded ends a /compact asked for at the end of turn t, unless
// t is the turn that ran when it was asked for or the turn of a message
// ahead of it.
func (m *Model) compactTurnEnded(t *harness.Turn) {
	if !m.compacting || m.compactBefore != "" && t.ID == m.compactBefore {
		return
	}
	if t.Ref != "" && slices.Contains(m.compactAhead, t.Ref) {
		return
	}
	m.endCompact()
}

// compactQueued notes the messages the host's queue lists while a
// /compact waits as ahead of it.
func (m *Model) compactQueued() {
	if !m.compacting {
		return
	}
	for _, q := range m.st.Queue {
		m.aheadOfCompact(q.Ref)
	}
}

// compactSent notes the ref of the view's send number n as ahead of a
// /compact that waits, when the send was made before it.
func (m *Model) compactSent(n uint64, ref harness.TurnRef) {
	if m.compacting && n != 0 && n <= m.compactSends {
		m.aheadOfCompact(ref)
	}
}

// aheadOfCompact adds ref to the messages ahead of the /compact, within
// maxCompactAhead.
func (m *Model) aheadOfCompact(ref harness.TurnRef) {
	if ref != "" && len(m.compactAhead) < maxCompactAhead && !slices.Contains(m.compactAhead, ref) {
		m.compactAhead = append(m.compactAhead, ref)
	}
}

// endCompact ends the /compact asked for: the status bar no longer says
// compacting, unless a compaction item runs.
func (m *Model) endCompact() {
	m.compacting, m.compactBefore, m.compactAhead = false, "", nil
}

// runningCompaction is the id of the compaction item of s that runs, ""
// when none does: a snapshot's, after a resync.
func runningCompaction(s *conv.State) string {
	for i := len(s.Items) - 1; i >= 0; i-- {
		if it := s.Items[i]; it.Type == harness.ItemCompaction && it.State == harness.ItemRunning {
			return it.ID
		}
	}
	return ""
}

// slashCommand reports whether text is the command cmd, followed by its
// end or a space, and returns its arguments.
func slashCommand(cmd, text string) ([]string, bool) {
	rest, ok := strings.CutPrefix(text, cmd)
	if !ok || (rest != "" && !unicode.IsSpace(rune(rest[0]))) {
		return nil, false
	}
	return strings.Fields(rest), true
}

// composer is the state of one editor; the question card's free-text
// field is one too, with newlines refused.
type composer struct {
	s      string
	cur    int  // the cursor, a byte offset into s on a cluster boundary
	top    int  // the first visual line shown
	multi  bool // newlines are allowed
	secret bool // the text is drawn masked, a mask cell for every cell of it
	want   int  // the column up and down keep to; -1 when not moving

	// chips are the images attached, by the rune that stands for each in
	// s (chips.go); nextChip is the rune the next chip takes. A chip
	// whose rune has left s is gone, whichever edit took it: its record
	// goes at the next InsertChip, and no rune is taken twice.
	chips    map[rune]chip
	nextChip rune

	// draft counts the drafts: Reset begins a new one. What was asked for
	// one draft and comes back later (ctrl+v's read of the clipboard)
	// goes into that draft only.
	draft uint64
}

// secretMask is the cell drawn for each cell of a secret text.
const secretMask = "*"

// vline is one visual line: the bytes of s it shows, from start to end
// (a newline that ends it is not included), and its width in cells. A
// tail line is the empty line after spaces that hang at the end of the
// text (layout): it holds the cursor after them, and up and down never go
// there.
type vline struct {
	start, end, w int
	tail          bool
}

// clean makes typed or pasted text safe for the editor: CR LF and CR
// become a newline (or a space in a single-line field), a tab four
// spaces, and other control characters are dropped, as are the runes that
// stand for chips, so that no text can make one.
func (c *composer) clean(t string) string {
	t = strings.ReplaceAll(t, "\r\n", "\n")
	t = strings.ReplaceAll(t, "\r", "\n")
	var b strings.Builder
	for _, r := range t {
		switch {
		case r == '\n' && !c.multi:
			b.WriteByte(' ')
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("    ")
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || isChip(r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Text is what was typed.
func (c *composer) Text() string { return c.s }

// Empty reports whether nothing was typed.
func (c *composer) Empty() bool { return c.s == "" }

// Reset empties the editor, its chips with it, and begins a new draft.
func (c *composer) Reset() {
	c.s, c.cur, c.top, c.want, c.chips = "", 0, 0, -1, nil
	c.draft++
}

// Replace puts t in place of the text, the cursor after it, as a
// completion does: the draft stays the same, so that what is on its way
// to it (a paste) still comes, and so do its chips.
func (c *composer) Replace(t string) {
	c.s, c.cur, c.top = "", 0, 0
	c.Insert(t)
}

// Insert inserts t at the cursor and moves the cursor after it.
func (c *composer) Insert(t string) {
	t = c.clean(t)
	c.s = c.s[:c.cur] + t + c.s[c.cur:]
	c.cur += len(t)
	c.want = -1
}

// Newline inserts a newline.
func (c *composer) Newline() {
	if c.multi {
		c.Insert("\n")
	}
}

// prev is the start of the cluster before byte offset i.
func (c *composer) prev(i int) int {
	if i <= 0 {
		return 0
	}
	at := 0
	for at < i {
		n, _ := c.cluster(at)
		if at+n >= i {
			return at
		}
		at += n
	}
	return at
}

// next is the end of the cluster at byte offset i.
func (c *composer) next(i int) int {
	if i >= len(c.s) {
		return len(c.s)
	}
	n, _ := c.cluster(i)
	return i + n
}

// Backspace deletes the cluster before the cursor: a chip is one.
func (c *composer) Backspace() {
	p := c.prev(c.cur)
	c.s = c.s[:p] + c.s[c.cur:]
	c.cur, c.want = p, -1
}

// Delete deletes the cluster at the cursor.
func (c *composer) Delete() {
	n := c.next(c.cur)
	c.s = c.s[:c.cur] + c.s[n:]
	c.want = -1
}

// Left and Right move the cursor by one cluster.
func (c *composer) Left()  { c.cur, c.want = c.prev(c.cur), -1 }
func (c *composer) Right() { c.cur, c.want = c.next(c.cur), -1 }

// Home and End move to the start and the end of the cursor's line of text.
func (c *composer) Home() {
	c.cur = strings.LastIndexByte(c.s[:c.cur], '\n') + 1
	c.want = -1
}

func (c *composer) End() {
	if i := strings.IndexByte(c.s[c.cur:], '\n'); i >= 0 {
		c.cur += i
	} else {
		c.cur = len(c.s)
	}
	c.want = -1
}

// KillLine deletes from the cursor to the end of its line of text, or the
// newline when the cursor is at the end of one.
func (c *composer) KillLine() {
	end := len(c.s)
	if i := strings.IndexByte(c.s[c.cur:], '\n'); i > 0 {
		end = c.cur + i
	} else if i == 0 {
		end = c.cur + 1
	}
	c.s = c.s[:c.cur] + c.s[end:]
	c.want = -1
}

// KillToStart deletes from the start of the cursor's line of text to the
// cursor.
func (c *composer) KillToStart() {
	start := strings.LastIndexByte(c.s[:c.cur], '\n') + 1
	c.s = c.s[:start] + c.s[c.cur:]
	c.cur, c.want = start, -1
}

// KillWord deletes the word before the cursor and the spaces after it.
func (c *composer) KillWord() {
	i := c.cur
	for i > 0 && c.s[i-1] == ' ' {
		i--
	}
	for i > 0 && c.s[i-1] != ' ' && c.s[i-1] != '\n' {
		i = c.prev(i)
	}
	c.s = c.s[:i] + c.s[c.cur:]
	c.cur, c.want = i, -1
}

// Up and Down move the cursor one visual line at width w, keeping its
// column. They report whether it moved: on the first line Up does not.
func (c *composer) Up(w int) bool { return c.vertical(w, -1) }

func (c *composer) Down(w int) bool { return c.vertical(w, 1) }

func (c *composer) vertical(w, d int) bool {
	lines := c.layout(w)
	row, col := c.cursorAt(lines)
	if c.want < 0 {
		c.want = col
	}
	to := row + d
	if to < 0 || to >= len(lines) || lines[to].tail {
		return false
	}
	l := lines[to]
	end := l.end
	if to+1 < len(lines) && lines[to+1].start == l.end && end > l.start {
		// the end of a line the next continues is the next's start
		end = c.prev(end)
	}
	at, x := l.start, 0
	for at < end {
		n, cw := c.cluster(at)
		if x+cw > c.want {
			break
		}
		x += cw
		at += n
	}
	c.cur = at
	return true
}

// layout breaks the text into visual lines for an area w cells wide, of
// at most w-1 cells each: the cursor after a line's last cell keeps a
// cell of its own, since the terminal's never goes past the area. A line
// breaks after the spaces that follow its last word, so a word that does
// not fit starts the next line whole; spaces at the start of a line of
// text (indentation) are no place to break. The spaces a line breaks at
// that do not fit hang past its end: they are on the line, take none of
// its cells (w), and are not drawn, the cursor on any of them in the cell
// after the line; whatever follows them starts the next line, a cluster
// of no width too. When the text ends with such spaces, a tail line
// follows for the cursor after them. A word wider than the line, and
// every text of a secret field (whose spaces would show), breaks between
// clusters.
func (c *composer) layout(w int) []vline {
	w = max(w-1, 1)
	var lines []vline
	cur := vline{}
	// brk is the offset after the spaces that follow a word of cur, -1
	// before one, and brkW the cells of cur up to there; word reports a
	// cluster of cur that is no space, hung spaces hanging past its end.
	brk, brkW, word, hung := -1, 0, false, false
	for at := 0; at < len(c.s); {
		if c.s[at] == '\n' {
			lines = append(lines, cur)
			at++
			cur = vline{start: at, end: at}
			brk, word, hung = -1, false, false
			continue
		}
		n, cw := c.cluster(at)
		space := n == 1 && c.s[at] == ' ' && !c.secret // a space, no mark on it
		if space && word && cur.w+cw > w {
			at += n
			cur.end, brk, brkW, hung = at, at, cur.w, true
			continue
		}
		for (cur.w+cw > w || hung) && cur.end > cur.start {
			if brk > cur.start {
				lines = append(lines, vline{start: cur.start, end: brk, w: brkW})
				cur = vline{start: brk, end: cur.end, w: cur.w - brkW}
			} else {
				lines = append(lines, cur)
				cur = vline{start: at, end: at}
			}
			brk, word, hung = -1, cur.end > cur.start, false
		}
		at += n
		cur.end, cur.w = at, cur.w+cw
		if !space {
			word = true
		} else if word {
			brk, brkW = at, cur.w
		}
	}
	lines = append(lines, cur)
	if hung {
		lines = append(lines, vline{start: cur.end, end: cur.end, tail: true})
	}
	return lines
}

// cursorAt is the visual line and the column of the cursor. A cursor at
// the end of a line that the next one continues is at the start of the
// next; one among the spaces hanging past a line's end is at its end.
func (c *composer) cursorAt(lines []vline) (row, col int) {
	for i, l := range lines {
		last := i == len(lines)-1
		if c.cur < l.start || c.cur > l.end {
			continue
		}
		if c.cur == l.end && !last && lines[i+1].start == l.end {
			continue
		}
		return i, min(c.cells(l.start, c.cur), l.w)
	}
	return len(lines) - 1, lines[len(lines)-1].w
}

// textCells is the cells s takes on the canvas.
func textCells(s string) int {
	w := 0
	for len(s) > 0 {
		cl, cw := screen.FirstCluster(s)
		s = s[len(cl):]
		w += cw
	}
	return w
}

// height is the number of lines the editor shows at width w with at most
// maxH lines: its text's lines, at least one.
func (c *composer) height(w, maxH int) int {
	return min(max(len(c.layout(w)), 1), max(maxH, 1))
}

// element is the editor at width w (its text area), h lines high, with the
// placeholder shown while it is empty. It scrolls so the cursor's line is
// in view. key names it in the hit map. mode2027 is the painter's: the
// text is drawn as the painter draws spans (widget.DrawText), and each
// chip as its label in the style chip. A secret text is drawn as masks,
// as wide as the text, so the cursor stays where the layout puts it.
func (c *composer) element(key string, w, h int, placeholder string, text, hint, chip screen.Style, mode2027 bool) *widget.Element {
	lines := c.layout(w)
	row, _ := c.cursorAt(lines)
	if row < c.top {
		c.top = row
	}
	if row >= c.top+h {
		c.top = row - h + 1
	}
	c.top = max(min(c.top, len(lines)-h), 0)
	s, top, secret := c.s, c.top, c.secret
	segs := make([][]segment, 0, h)
	for y := 0; y < h && top+y < len(lines); y++ {
		segs = append(segs, c.segments(lines[top+y]))
	}
	return &widget.Element{
		Key: key,
		H:   widget.Fixed(h),
		W:   widget.Fill(1),
		Draw: func(cv *screen.Canvas) {
			cw, ch := cv.Size()
			cv.Fill(screen.Rect{W: cw, H: ch}, screen.Cell{S: " ", W: 1, Style: text})
			if s == "" {
				widget.DrawText(cv, 0, 0, cw, placeholder, hint, mode2027)
				return
			}
			for y := 0; y < ch && y < len(segs); y++ {
				if secret {
					widget.DrawText(cv, 0, y, cw, strings.Repeat(secretMask, lines[top+y].w), text, mode2027)
					continue
				}
				x := 0
				for _, sg := range segs[y] {
					st := text
					if sg.chip {
						st = chip
					}
					x = widget.DrawText(cv, x, y, cw, sg.text, st, mode2027)
				}
			}
		},
	}
}

// cursor is the cell of the cursor inside the editor's text area as the
// last element drew it.
func (c *composer) cursor(w int) (x, y int) { return c.cellAt(c.cur, w) }

// cellAt is the cell of byte offset i of the text (a cluster boundary)
// inside the editor's text area as the last element drew it; a row outside
// the area is less than 0 or past its height.
func (c *composer) cellAt(i, w int) (x, y int) {
	cur := c.cur
	c.cur = i
	lines := c.layout(w)
	row, col := c.cursorAt(lines)
	c.cur = cur
	return col, row - c.top
}
