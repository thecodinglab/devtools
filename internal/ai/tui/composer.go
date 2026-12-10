package tui

import (
	"strings"
	"unicode"

	"devtools/internal/screen"
	"devtools/internal/widget"
)

// The composer: a multi-line editor of its own. Text is kept as a string
// with the cursor at a byte offset on a grapheme cluster boundary, and is
// laid out by the canvas's own measurement (screen.FirstCluster): a
// newline starts a line, and a line wider than the composer breaks between
// clusters, so the cursor's cell is always known. It grows with its text
// up to a third of the screen and scrolls inside beyond that, keeping the
// cursor in view. Enter is the model's (it sends); shift+enter and
// alt+enter insert a newline; ctrl+j is the pane navigation of devtools and
// is never bound.

// cmdHarness is a slash command the view takes for itself (section 5,
// "Switching harness"): a message that starts with it, followed by the
// end or a space, switches harness instead of being sent. Every slash
// text but it and cmdResume goes to the harness as typed; the palette of
// section 8 is P4.
var cmdHarness = "/harness"

// cmdResume is the other slash command the view takes for itself
// (section 8, the command palette): alone, it opens the conversation
// picker; with arguments it is refused with a notice, never sent.
var cmdResume = "/resume"

// resumeCommand reports whether text is the /resume command and returns
// its arguments.
func resumeCommand(text string) ([]string, bool) {
	return slashCommand(cmdResume, text)
}

// harnessCommand reports whether text is the /harness command and returns
// its arguments: none opens the picker, a harness's name and optionally a
// model switch at once.
func harnessCommand(text string) ([]string, bool) {
	return slashCommand(cmdHarness, text)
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
}

// secretMask is the cell drawn for each cell of a secret text.
const secretMask = "*"

// vline is one visual line: the bytes of s it shows, from start to end
// (a newline that ends it is not included), and its width in cells.
type vline struct{ start, end, w int }

// clean makes typed or pasted text safe for the editor: CR LF and CR
// become a newline (or a space in a single-line field), a tab four
// spaces, and other control characters are dropped.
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
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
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

// Reset empties the editor.
func (c *composer) Reset() { c.s, c.cur, c.top, c.want = "", 0, 0, -1 }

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
		cl, _ := screen.FirstCluster(c.s[at:])
		if at+len(cl) >= i {
			return at
		}
		at += len(cl)
	}
	return at
}

// next is the end of the cluster at byte offset i.
func (c *composer) next(i int) int {
	if i >= len(c.s) {
		return len(c.s)
	}
	cl, _ := screen.FirstCluster(c.s[i:])
	return i + len(cl)
}

// Backspace deletes the cluster before the cursor.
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
	if to < 0 || to >= len(lines) {
		return false
	}
	l := lines[to]
	at, x := l.start, 0
	for at < l.end {
		cl, cw := screen.FirstCluster(c.s[at:])
		if x+cw > c.want {
			break
		}
		x += cw
		at += len(cl)
	}
	c.cur = at
	return true
}

// layout breaks the text into visual lines of at most w cells.
func (c *composer) layout(w int) []vline {
	w = max(w, 1)
	var lines []vline
	cur := vline{}
	for at := 0; at < len(c.s); {
		if c.s[at] == '\n' {
			lines = append(lines, cur)
			at++
			cur = vline{start: at, end: at}
			continue
		}
		cl, cw := screen.FirstCluster(c.s[at:])
		if cur.w+cw > w && cur.end > cur.start {
			lines = append(lines, cur)
			cur = vline{start: at, end: at}
		}
		at += len(cl)
		cur.end, cur.w = at, cur.w+cw
	}
	return append(lines, cur)
}

// cursorAt is the visual line and the column of the cursor. A cursor at
// the end of a full line that the next one continues is at the start of
// the next.
func (c *composer) cursorAt(lines []vline) (row, col int) {
	for i, l := range lines {
		last := i == len(lines)-1
		if c.cur < l.start || c.cur > l.end {
			continue
		}
		if c.cur == l.end && !last && lines[i+1].start == l.end {
			continue
		}
		return i, textCells(c.s[l.start:c.cur])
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
// text is drawn as the painter draws spans (widget.DrawText). A secret
// text is drawn as masks, as wide as the text, so the cursor stays where
// the layout puts it.
func (c *composer) element(key string, w, h int, placeholder string, text, hint screen.Style, mode2027 bool) *widget.Element {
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
			for y := 0; y < ch && top+y < len(lines); y++ {
				l := lines[top+y]
				line := s[l.start:l.end]
				if secret {
					line = strings.Repeat(secretMask, l.w)
				}
				widget.DrawText(cv, 0, y, cw, line, text, mode2027)
			}
		},
	}
}

// cursor is the cell of the cursor inside the editor's text area as the
// last element drew it.
func (c *composer) cursor(w int) (x, y int) {
	lines := c.layout(w)
	row, col := c.cursorAt(lines)
	return col, row - c.top
}
