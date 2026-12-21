package tui

import (
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// The keys as vim has them (section 8 of docs/ai-plan.md, "Keys"). The
// composer has two modes: insert, where keys type, the mode at the start
// and after a message was sent, and normal, where they move and edit. esc
// goes from insert to normal; i, a, I, A, o and O, and the commands that
// change text (c, s, S, C), go back to insert. The status bar names the
// mode at its left, and the terminal's cursor is a bar in insert and a
// block in normal. The transcript has a normal mode of its own, the line
// cursor (select.go): k on the draft's first line goes up into it, and j
// past its last line, h or esc come back down.
//
// In normal mode the cursor stands on a character of the draft, never
// past the end of a line that has one. h and l move within a line, j and
// k between the lines the composer shows, w, b and e by words (letters,
// digits and _, or a run of other characters), W, B and E by runs
// between blanks, 0, ^ and $ to the line's start, its text and its end,
// gg and G to the first and the last line. x and X delete a character, d,
// c and y take a motion (dw, de, db, d$, cw, cc, yy, y$ and the others;
// dd, cc and yy take whole lines, as do j, k, gg and G after them), D, C,
// s and S are d$, c$, cl and cc, and r replaces the character under the
// cursor with the next one typed. A count before a command, or before its
// motion, repeats it (3w, 2dd, d2w). What d, c, x and y take goes to the
// register, which p puts after the cursor and P before it (after or
// before the line, for whole lines); a copy of the transcript's lines
// (y there) is put by p too. u undoes a change and ctrl+r redoes it: every
// command that changed the draft is one, and so is all that was typed
// between entering insert and leaving it. enter sends the draft as it
// does in insert, : opens the palette as / does on an empty draft, with
// the draft put aside until the command has run or been given up, / opens
// the search, and ? the list of every key.

// undoMax bounds the changes undo keeps.
const undoMax = 100

// vimPutMax bounds the bytes a put of a count adds to the draft (3p puts
// the register three times); one put of the register is never refused.
const vimPutMax = 1 << 20

// quitGuard is how long after an interrupt a ctrl+c on an empty draft
// does not quit: the second of a pair meant to drop the queue too, typed
// a moment late, must not end the view.
const quitGuard = 2 * time.Second

// vimState is the state of the keys of the composer: its mode, the keys
// of a command typed so far, the changes undo and redo go through, the
// draft as insert began (which leaving insert makes one change of), the
// register, and the draft put aside while a command line of : is typed.
type vimState struct {
	normal     bool
	keys       string
	undo, redo []draftSnap
	from       *draftSnap
	reg        string
	regLines   bool
	stash      *draftSnap
}

// draftSnap is a draft as it was: its text, its cursor and its chips.
type draftSnap struct {
	s     string
	cur   int
	chips map[rune]chip
}

// snap is the draft as it is.
func (c *composer) snap() draftSnap {
	return draftSnap{s: c.s, cur: c.cur, chips: maps.Clone(c.chips)}
}

// restore makes the draft d again.
func (c *composer) restore(d draftSnap) {
	c.s, c.cur, c.chips, c.want = d.s, min(d.cur, len(d.s)), maps.Clone(d.chips), -1
}

// pushUndo keeps d as the draft before a change, and forgets what redo
// had.
func (v *vimState) pushUndo(d draftSnap) {
	v.undo = append(v.undo, d)
	if len(v.undo) > undoMax {
		v.undo = v.undo[len(v.undo)-undoMax:]
	}
	v.redo = v.redo[:0]
}

// forget drops the changes undo and redo go through: a new draft begins.
func (v *vimState) forget() {
	v.undo, v.redo, v.from = nil, nil, nil
}

// The classes of a character for the motions by words: a blank, a
// letter, a digit or _ (a word), or any other character (punctuation, a
// chip).
const (
	clsBlank = iota
	clsWord
	clsPunct
)

// class is the class of the cluster at byte i of the draft, for words or,
// when big, for runs between blanks; clsBlank past the end.
func (c *composer) class(i int, big bool) int {
	if i >= len(c.s) {
		return clsBlank
	}
	r, _ := utf8.DecodeRuneInString(c.s[i:])
	switch {
	case r == ' ' || r == '\t' || r == '\n':
		return clsBlank
	case big:
		return clsWord
	case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
		return clsWord
	}
	return clsPunct
}

// lineStart and lineEnd are the start of the line of text byte i is on,
// and its end (its newline, or the end of the text).
func (c *composer) lineStart(i int) int { return strings.LastIndexByte(c.s[:i], '\n') + 1 }

func (c *composer) lineEnd(i int) int {
	if j := strings.IndexByte(c.s[i:], '\n'); j >= 0 {
		return i + j
	}
	return len(c.s)
}

// lineOf is the number of the line byte i is on, from 0; lines the
// number of lines.
func (c *composer) lineOf(i int) int { return strings.Count(c.s[:i], "\n") }

func (c *composer) lines() int { return strings.Count(c.s, "\n") + 1 }

// lineAt is the start of line n, within the lines.
func (c *composer) lineAt(n int) int {
	at := 0
	for ; n > 0; n-- {
		j := strings.IndexByte(c.s[at:], '\n')
		if j < 0 {
			break
		}
		at += j + 1
	}
	return at
}

// textStart is the first character of the line that starts at i that is
// no blank, or its end.
func (c *composer) textStart(i int) int {
	end := c.lineEnd(i)
	for i < end && (c.s[i] == ' ' || c.s[i] == '\t') {
		i++
	}
	return i
}

// lastOf is the last character of the line that starts at i, or i when
// the line is empty.
func (c *composer) lastOf(i int) int {
	if end := c.lineEnd(i); end > i {
		return c.prev(end)
	}
	return i
}

// settle keeps the cursor of normal mode on a character: never past the
// end of a line that has one.
func (c *composer) settle() {
	c.cur = min(c.cur, len(c.s))
	if start := c.lineStart(c.cur); c.cur == c.lineEnd(c.cur) && c.cur > start {
		c.cur = c.prev(c.cur)
	}
}

// wordFwd is where w (W when big) goes from i: the start of the next word,
// an empty line, or the end of the text.
func (c *composer) wordFwd(i int, big bool) int {
	n := len(c.s)
	if i >= n {
		return n
	}
	if k := c.class(i, big); k != clsBlank {
		for i < n && c.class(i, big) == k {
			i = c.next(i)
		}
	}
	for i < n && c.class(i, big) == clsBlank {
		if c.s[i] == '\n' && i+1 < n && c.s[i+1] == '\n' {
			return i + 1
		}
		i = c.next(i)
	}
	return i
}

// wordEnd is where e (E) goes from i: the last character of the word
// after it, or of the one it is in.
func (c *composer) wordEnd(i int, big bool) int {
	n := len(c.s)
	i = c.next(i)
	for i < n && c.class(i, big) == clsBlank {
		i = c.next(i)
	}
	if i >= n {
		return c.prev(n)
	}
	k := c.class(i, big)
	for {
		j := c.next(i)
		if j >= n || c.class(j, big) != k {
			return i
		}
		i = j
	}
}

// wordBack is where b (B) goes from i: the start of the word before it,
// or of the one it is in, or an empty line.
func (c *composer) wordBack(i int, big bool) int {
	if i <= 0 {
		return 0
	}
	i = c.prev(i)
	for i > 0 && c.class(i, big) == clsBlank {
		if c.s[i] == '\n' && c.s[i-1] == '\n' {
			return i
		}
		i = c.prev(i)
	}
	k := c.class(i, big)
	for i > 0 {
		j := c.prev(i)
		if c.class(j, big) != k {
			break
		}
		i = j
	}
	return i
}

// The kinds of a motion's range for an operator: up to the place it goes,
// through it, or the whole lines from the cursor's to its.
const (
	rangeExclusive = iota
	rangeInclusive
	rangeLines
)

// vimCmd is a command of normal mode as typed: the count before it (0
// for none), the operator (d, c or y; 0 for none) and the count after it,
// and the command or motion, with the character r takes.
type vimCmd struct {
	count, count2 int
	op            byte
	key, arg      string
}

// vimCountMax bounds a count typed in normal mode, and two of them
// multiplied: a count of more would only keep the view busy, or overflow.
const vimCountMax = 9999

// countOf is the count the digits s spell, at most vimCountMax; 0 for
// none. (Atoi gives the largest int for digits that overflow it.)
func countOf(s string) int {
	n, _ := strconv.Atoi(s)
	return min(n, vimCountMax)
}

// n is how many times the command runs: both counts multiplied, at most
// vimCountMax.
func (v vimCmd) n() int { return min(max(v.count, 1)*max(v.count2, 1), vimCountMax) }

// counted reports whether a count was typed.
func (v vimCmd) counted() bool { return v.count > 0 || v.count2 > 0 }

// vimMotions are the motions of normal mode, gg the one of two keys.
const vimMotions = "hjklwbeWBE0^$G"

// vimArrows are the keys of normal mode the arrows, home, end, backspace,
// delete and space stand for.
var vimArrows = map[action]string{actLeft: "h", actBackspace: "h", actRight: "l", actSpace: "l", actUp: "k", actDown: "j",
	actHome: "0", actEnd: "$", actDelete: "x"}

// vimChangeWord is the motion cw and cW change over on a word: to its
// end, as ce and cE do.
var vimChangeWord = map[string]string{"w": "e", "W": "E"}

// parseVim reads the keys typed: a command when they make one (done), or
// whether they may still make one (more).
func parseVim(keys string) (cmd vimCmd, done, more bool) {
	rest := keys
	count := func() int {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' && !(i == 0 && rest[i] == '0') {
			i++
		}
		n := countOf(rest[:i])
		rest = rest[i:]
		return n
	}
	cmd.count = count()
	if rest == "" {
		return cmd, false, true
	}
	switch k := rest[0]; k {
	case 'd', 'c', 'y':
		cmd.op = k
		rest = rest[1:]
		cmd.count2 = count()
		switch {
		case rest == "":
			return cmd, false, true
		case rest[0] == k:
			cmd.key = rest[:1]
			return cmd, len(rest) == 1, false
		}
		return motionOf(cmd, rest)
	case 'r':
		if len(rest) == 1 {
			return cmd, false, true
		}
		cmd.key, cmd.arg = rest[:1], rest[1:]
		_, size := utf8.DecodeRuneInString(cmd.arg)
		return cmd, len(cmd.arg) == size, false
	}
	return motionOf(cmd, rest)
}

// motionOf reads the motion or the command of one key that rest starts
// with.
func motionOf(cmd vimCmd, rest string) (vimCmd, bool, bool) {
	switch {
	case rest == "g":
		return cmd, false, true
	case rest == "gg":
		cmd.key = rest
		return cmd, true, false
	case len(rest) != 1:
		return cmd, false, false
	case strings.Contains(vimMotions, rest):
		cmd.key = rest
		return cmd, true, false
	case cmd.op == 0:
		cmd.key = rest
		return cmd, true, false
	}
	return cmd, false, false
}

// vimToken is the key of normal mode a press stands for: the text it
// types, or what an arrow, home, end, backspace or delete stand for.
func vimToken(act action, msg tea.KeyPressMsg) string {
	if k, ok := vimArrows[act]; ok {
		return k
	}
	return typed(msg)
}

// normalKey handles a key of the composer in normal mode.
func (m *Model) normalKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	v := &m.vim
	c := &m.comp
	switch act {
	case actInterrupt:
		v.keys = ""
		return nil
	case actSend, actSteer:
		v.keys = ""
		return m.composerKey(act, msg)
	case actSearch:
		// ctrl+r redoes, as u undoes.
		return m.vimRun(vimCmd{key: "\x12"}, c)
	case actKillToStart, actEOF:
		// ctrl+u and ctrl+d scroll the transcript by half a page.
		n := max(m.h/2, 1)
		if act == actKillToStart {
			n = -n
		}
		m.scroll.ScrollBy(n)
		m.dirty = true
		return nil
	case actImage:
		return m.pasteClipboard()
	}
	tok := vimToken(act, msg)
	if tok == "" {
		return nil
	}
	if v.keys == "" {
		switch tok {
		case ":":
			return m.commandLine()
		case "?":
			m.openKeys()
			return nil
		case "/":
			return m.openSearch()
		}
	}
	cmd, done, more := parseVim(v.keys + tok)
	if !done {
		if more {
			v.keys += tok
		} else {
			v.keys = ""
		}
		m.dirty = true
		return nil
	}
	v.keys = ""
	return m.vimRun(cmd, c)
}

// vimRun runs a command of normal mode on the draft c: a change it made is
// one to undo; a command that goes into insert makes what is typed there
// part of it.
func (m *Model) vimRun(cmd vimCmd, c *composer) tea.Cmd {
	v := &m.vim
	before := c.snap()
	cmdOut := m.vimDo(cmd, c)
	if !v.normal {
		v.from = &before
	} else {
		c.settle()
		if c.s != before.s && cmd.key != "u" && cmd.key != "\x12" {
			v.pushUndo(before)
		}
	}
	m.dirty = true
	if c.s != before.s {
		m.edited()
		return tea.Batch(cmdOut, m.composerChanged())
	}
	return cmdOut
}

// vimDo does what cmd says to the draft c.
func (m *Model) vimDo(cmd vimCmd, c *composer) tea.Cmd {
	v := &m.vim
	n := cmd.n()
	w := m.composerWidth()
	if cmd.op != 0 {
		m.operate(cmd, c)
		return nil
	}
	switch cmd.key {
	case "k":
		moved := false
		for range n {
			if !c.Up(w) {
				break
			}
			moved = true
		}
		if !moved {
			// Up from the first line: to the running agents, or into
			// the transcript when none run.
			return m.goUp()
		}
		return nil
	case "j":
		for range n {
			if !c.Down(w) {
				break
			}
		}
		return nil
	case "x", "X", "s":
		start, end := c.cur, c.cur
		le, ls := c.lineEnd(c.cur), c.lineStart(c.cur)
		for range n {
			if cmd.key == "X" {
				if start > ls {
					start = c.prev(start)
				}
			} else if end < le {
				end = c.next(end)
			}
		}
		m.cut(c, start, end, false)
		if cmd.key == "s" {
			v.normal = false
		}
		return nil
	case "D", "C":
		end := c.lineEnd(c.lineAt(c.lineOf(c.cur) + n - 1))
		m.cut(c, c.cur, end, false)
		if cmd.key == "C" {
			v.normal = false
		}
		return nil
	case "S":
		m.operate(vimCmd{op: 'c', key: string(rune('c')), count: cmd.count}, c)
		return nil
	case "r":
		end := c.cur
		for range n {
			if end >= c.lineEnd(c.cur) {
				return nil
			}
			end = c.next(end)
		}
		rep := strings.Repeat(c.clean(cmd.arg), n)
		if rep == "" || strings.Contains(rep, "\n") {
			return nil
		}
		c.s = c.s[:c.cur] + rep + c.s[end:]
		c.cur += len(rep) - len(c.clean(cmd.arg))
		return nil
	case "p", "P":
		m.put(c, cmd.key == "P", n)
		return nil
	case "u", "\x12":
		from, to := &v.undo, &v.redo
		if cmd.key == "\x12" {
			from, to = to, from
		}
		for range n {
			if len(*from) == 0 {
				break
			}
			d := (*from)[len(*from)-1]
			*from = (*from)[:len(*from)-1]
			*to = append(*to, c.snap())
			c.restore(d)
		}
		return nil
	case "i":
		v.normal = false
	case "a":
		if c.cur < c.lineEnd(c.cur) {
			c.cur = c.next(c.cur)
		}
		v.normal = false
	case "I":
		c.cur = c.textStart(c.lineStart(c.cur))
		v.normal = false
	case "A":
		c.cur = c.lineEnd(c.cur)
		v.normal = false
	case "o":
		c.cur = c.lineEnd(c.cur)
		c.Newline()
		v.normal = false
	case "O":
		c.cur = c.lineStart(c.cur)
		c.Newline()
		c.cur = c.prev(c.cur)
		v.normal = false
	default:
		if to, _, ok := m.motion(c, cmd, false); ok {
			c.cur, c.want = to, -1
		}
	}
	return nil
}

// motion is where the motion of cmd goes from the cursor of c, and the
// kind of its range; op says that an operator takes it, for which l and $
// go past the last character of the line. ok is false for no motion.
func (m *Model) motion(c *composer, cmd vimCmd, op bool) (to, kind int, ok bool) {
	n, at := cmd.n(), c.cur
	switch cmd.key {
	case "h":
		ls := c.lineStart(at)
		for range n {
			if at > ls {
				at = c.prev(at)
			}
		}
		return at, rangeExclusive, true
	case "l":
		le := c.lineEnd(at)
		for range n {
			if at < le {
				at = c.next(at)
			}
		}
		if !op && at == le && at > c.lineStart(at) {
			at = c.prev(at)
		}
		return at, rangeExclusive, true
	case "j", "k":
		line := c.lineOf(at) + n
		if cmd.key == "k" {
			line = c.lineOf(at) - n
		}
		if line < 0 || line >= c.lines() {
			return at, rangeLines, false
		}
		return c.lineAt(line), rangeLines, true
	case "w", "W":
		for range n {
			at = c.wordFwd(at, cmd.key == "W")
		}
		return at, rangeExclusive, true
	case "b", "B":
		for range n {
			at = c.wordBack(at, cmd.key == "B")
		}
		return at, rangeExclusive, true
	case "e", "E":
		for range n {
			at = c.wordEnd(at, cmd.key == "E")
		}
		return at, rangeInclusive, true
	case "0":
		return c.lineStart(at), rangeExclusive, true
	case "^":
		return c.textStart(c.lineStart(at)), rangeExclusive, true
	case "$":
		end := c.lineEnd(c.lineAt(c.lineOf(at) + n - 1))
		if op {
			return end, rangeExclusive, true
		}
		return c.lastOf(c.lineStart(end)), rangeExclusive, true
	case "gg", "G":
		line := 0
		switch {
		case cmd.counted():
			line = n - 1
		case cmd.key == "G":
			line = c.lines() - 1
		}
		return c.textStart(c.lineAt(min(line, c.lines()-1))), rangeLines, true
	}
	return at, rangeExclusive, false
}

// operate applies the operator of cmd (d deletes, c deletes and goes into
// insert, y copies) to the range of its motion, or to whole lines for dd,
// cc and yy.
func (m *Model) operate(cmd vimCmd, c *composer) {
	v := &m.vim
	var to, kind int
	if cmd.key == string(cmd.op) {
		line := min(c.lineOf(c.cur)+cmd.n()-1, c.lines()-1)
		to, kind = c.lineAt(line), rangeLines
	} else {
		ok := true
		mc := cmd
		atEnd := false
		if big := cmd.key == "W"; cmd.op == 'c' && (cmd.key == "w" || big) && c.class(c.cur, big) != clsBlank {
			// cw changes to the end of the word, as ce does; on the
			// word's last character that end is the cursor, the first of
			// the ends a count goes to.
			mc.key = vimChangeWord[cmd.key]
			if c.class(c.next(c.cur), big) != c.class(c.cur, big) {
				atEnd = true
				mc.count, mc.count2 = cmd.n()-1, 0
			}
		}
		if atEnd && mc.count == 0 {
			to, kind = c.cur, rangeInclusive
		} else {
			to, kind, ok = m.motion(c, mc, true)
		}
		if !ok {
			return
		}
		if (mc.key == "w" || mc.key == "W") && to > c.cur {
			// dw on the last word of a line stops at the line's end.
			if j := strings.IndexByte(c.s[c.cur:to], '\n'); j >= 0 && c.cur < c.lineEnd(c.cur) {
				to = c.cur + j
			}
		}
	}
	from := c.cur
	if to < from {
		from, to = to, from
	}
	switch kind {
	case rangeInclusive:
		to = c.next(to)
	case rangeLines:
		from, to = c.lineStart(from), c.lineEnd(to)
	}
	if kind != rangeLines {
		switch cmd.op {
		case 'y':
			v.reg, v.regLines = c.s[from:to], false
			c.cur = from
		case 'd', 'c':
			m.cut(c, from, to, false)
			if cmd.op == 'c' {
				v.normal = false
			}
		}
		return
	}
	v.reg, v.regLines = c.s[from:to]+"\n", true
	switch cmd.op {
	case 'y':
		if c.lineOf(from) < c.lineOf(c.cur) {
			c.cur = c.textStart(from)
		}
	case 'c':
		// The lines go, and one empty line stays for what is typed.
		c.s = c.s[:from] + c.s[to:]
		c.cur, c.want = from, -1
		v.normal = false
	case 'd':
		switch {
		case to < len(c.s):
			to++
		case from > 0:
			from--
		}
		c.s = c.s[:from] + c.s[to:]
		// the cursor goes to the line after them, or the one above when
		// the last line went
		c.cur, c.want = c.textStart(c.lineStart(min(from, len(c.s)))), -1
	}
}

// cut deletes bytes from to to of the draft into the register, and puts
// the cursor where they were.
func (m *Model) cut(c *composer, from, to int, lines bool) {
	if from >= to {
		return
	}
	m.vim.reg, m.vim.regLines = c.s[from:to], lines
	c.s = c.s[:from] + c.s[to:]
	c.cur, c.want = from, -1
}

// put puts the register n times: whole lines under the cursor's line (P:
// over it), with the cursor on the first, else the text after the cursor
// (P: before it), with the cursor on its last character. The chips of the
// register that the draft no longer has are left out. A put that would
// make the draft hold more images than a message takes puts nothing and
// says so, and one of a count that would add more than vimPutMax bytes
// puts nothing: the draft stays as it was.
func (m *Model) put(c *composer, before bool, n int) {
	v := &m.vim
	chips := 0
	text := strings.Map(func(r rune) rune {
		if _, ok := c.chips[r]; isChip(r) {
			if !ok {
				return -1
			}
			chips++
		}
		return r
	}, v.reg)
	if text == "" || n > 1 && len(text)*n > vimPutMax {
		return
	}
	if chips > 0 && c.chipCount()+chips*n > harness.MaxImages {
		m.toast(ui.AI("image-limit", strconv.Itoa(harness.MaxImages)), toastNotice)
		return
	}
	text = strings.Repeat(text, n)
	if v.regLines {
		body := strings.TrimSuffix(text, "\n")
		switch at := c.lineStart(c.cur); {
		case before:
			c.s = c.s[:at] + body + "\n" + c.s[at:]
			c.cur = c.textStart(at)
		default:
			end := c.lineEnd(c.cur)
			c.s = c.s[:end] + "\n" + body + c.s[end:]
			c.cur = c.textStart(end + 1)
		}
		c.want = -1
		return
	}
	at := c.cur
	if !before && at < c.lineEnd(at) {
		at = c.next(at)
	}
	c.s = c.s[:at] + text + c.s[at:]
	c.cur, c.want = c.prev(at+len(text)), -1
}

// toNormal leaves insert: what was typed since it began is one change to
// undo, and the cursor steps back onto the character it was after, as
// vim's does. A command line of : that is left goes, and the draft put
// aside for it comes back.
func (m *Model) toNormal() {
	v := &m.vim
	c := &m.comp
	m.closeMenus()
	if v.stash != nil {
		m.restoreDraft()
		return
	}
	from := draftSnap{}
	if v.from != nil {
		from = *v.from
	}
	if c.s != from.s {
		v.pushUndo(from)
	}
	v.from, v.normal, v.keys = nil, true, ""
	if c.cur > c.lineStart(c.cur) {
		c.cur = c.prev(c.cur)
	}
	c.settle()
	c.want = -1
	m.dirty = true
}

// toInsert goes into insert at the cursor.
func (m *Model) toInsert() {
	v := &m.vim
	if v.normal {
		d := m.comp.snap()
		v.from = &d
	}
	v.normal, v.keys = false, ""
	m.dirty = true
}

// commandLine is : in normal mode: the palette opens as a / typed into an
// empty draft opens it, the draft put aside until the command has run or
// been given up (restoreDraft).
func (m *Model) commandLine() tea.Cmd {
	v := &m.vim
	d := m.comp.snap()
	v.stash = &d
	m.comp.Reset()
	v.normal, v.from, v.keys = false, nil, ""
	m.comp.Insert("/")
	m.pal = &palette{}
	m.dirty = true
	return m.composerChanged()
}

// restoreDraft brings back the draft a command line of : put aside, in
// normal mode, once its command has run or was given up.
func (m *Model) restoreDraft() {
	v := &m.vim
	if v.stash == nil {
		return
	}
	d := *v.stash
	v.stash = nil
	m.closeMenus()
	m.comp.restore(d)
	v.normal, v.from, v.keys = true, nil, ""
	m.comp.settle()
	m.dirty = true
}

// modeWord is the mode the status bar names: the transcript's (visual
// while it extends a selection) while the line cursor is in it, else the
// composer's.
func (m *Model) modeWord() string {
	switch {
	case m.lines.on && m.lines.extend:
		return ui.AI("mode", "visual")
	case m.lines.on:
		return ui.AI("mode", "transcript")
	case m.vim.normal:
		return ui.AI("mode", "normal")
	}
	return ui.AI("mode", "insert")
}
