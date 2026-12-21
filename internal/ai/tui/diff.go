package tui

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Diff views: the diff of every file a file_change item changed (a Codex
// patch, a Claude Edit or Write), in a capped panel of its own under the
// file's name.
//
// The diff is parsed into its files and lines (parseDiff). Each run of
// removed lines is paired with the run of added lines right after it, line
// by line, and the words that changed within a pair are found by a longest
// common subsequence over the pair's tokens (wordDiff). The old and the new
// text of the file, as far as the hunks show them, are put together
// separately and highlighted by the file's extension, so each side parses
// as the code it was: a removed line among added ones never confuses the
// parser of the other side.
//
// Where the view's main column is narrower than sideBySideFrom the diff is
// drawn unified, one line under the other with both numbers; from there on
// side by side, the old file on the left and the new on the right, a
// context line on both sides, a removed line facing the added line it is
// paired with or a blank. A file that only gains or only loses lines (a
// new file, a deleted one) is drawn unified at any width, since its other
// side would be blank. A changed line stands on the removed or added
// ground of the theme, and its changed words on the stronger word ground
// (in the palette tier: no line ground, the words in reverse video); hunk
// headers are dimmed separators.

// sideBySideFrom is the width of the view's main column from which diffs
// are drawn side by side.
const sideBySideFrom = 120

// maxWordTokens bounds the word diff of a pair of lines: the tokens of both
// lines together. A longer pair counts as changed as a whole, so the table
// of the subsequence stays at most 250 by 250.
const maxWordTokens = 500

// maxDiffRows bounds the lines of one file's diff that are drawn; a muted
// line says how many more there are. The panel lays its content out whole,
// so this bounds the cost of a huge diff too.
const maxDiffRows = 2000

// diffPanelRows is the most rows a diff's panel takes, and diffPanelShare
// the share of the screen's height it takes at most (half).
const (
	diffPanelRows  = 20
	diffPanelShare = 2
)

// wordDiff returns the byte ranges of a and of b that the other does not
// have: the tokens outside their longest common subsequence, adjacent ones
// joined, and two ranges with nothing but spaces between them joined over
// the spaces. Over maxWordTokens the whole of both lines is changed.
func wordDiff(a, b string) (ca, cb [][2]int) {
	ta, tb := tokens(a), tokens(b)
	if len(ta)+len(tb) > maxWordTokens {
		return whole(a), whole(b)
	}
	n, m := len(ta), len(tb)
	tok := func(s string, t []int, i int) string { return s[t[i]:end(s, t, i)] }
	// lcs[i*(m+1)+j] is the length of the subsequence of ta[i:] and tb[j:]
	lcs := make([]uint16, (n+1)*(m+1))
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case tok(a, ta, i) == tok(b, tb, j):
				lcs[i*(m+1)+j] = lcs[(i+1)*(m+1)+j+1] + 1
			default:
				lcs[i*(m+1)+j] = max(lcs[(i+1)*(m+1)+j], lcs[i*(m+1)+j+1])
			}
		}
	}
	keptA, keptB := make([]bool, n), make([]bool, m)
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case tok(a, ta, i) == tok(b, tb, j):
			keptA[i], keptB[j] = true, true
			i++
			j++
		case lcs[(i+1)*(m+1)+j] >= lcs[i*(m+1)+j+1]:
			i++
		default:
			j++
		}
	}
	return changedRanges(a, ta, keptA), changedRanges(b, tb, keptB)
}

// whole is the one range of all of s; nil for an empty s.
func whole(s string) [][2]int {
	if s == "" {
		return nil
	}
	return [][2]int{{0, len(s)}}
}

// tokens returns where each token of s starts: a run of letters, digits
// and underscores, a run of spaces, or any other single character.
func tokens(s string) []int {
	var out []int
	class := func(r rune) int {
		switch {
		case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			return 1
		case unicode.IsSpace(r):
			return 2
		}
		return 0
	}
	prev := -1
	for i, r := range s {
		c := class(r)
		if c == 0 || c != prev {
			out = append(out, i)
		}
		prev = c
	}
	return out
}

// end is where token i of s ends.
func end(s string, t []int, i int) int {
	if i+1 < len(t) {
		return t[i+1]
	}
	return len(s)
}

// changedRanges joins the tokens of s not kept into ranges: adjacent ones
// into one, and two with only kept spaces between them over the spaces.
func changedRanges(s string, t []int, kept []bool) [][2]int {
	var out [][2]int
	for i := 0; i < len(t); i++ {
		if kept[i] {
			continue
		}
		from, to := t[i], end(s, t, i)
		if n := len(out); n > 0 && strings.TrimSpace(s[out[n-1][1]:from]) == "" {
			out[n-1][1] = to
			continue
		}
		out = append(out, [2]int{from, to})
	}
	return out
}

// pairDiff pairs each run of removed lines with the run of added lines
// right after it, line by line, and marks the changed words of each pair.
// A note between the runs (no newline at the end) does not part them.
func pairDiff(lines []diffLine) {
	for i := 0; i < len(lines); {
		if lines[i].sign != '-' {
			i++
			continue
		}
		rem, add, end := changeRun(lines, i)
		for k := 0; k < min(len(rem), len(add)); k++ {
			a, b := &lines[rem[k]], &lines[add[k]]
			a.changed, b.changed = wordDiff(a.text, b.text)
		}
		i = end
	}
}

// changeRun reads the change that starts at lines[i], a removed or an
// added line: the run of removed lines there and the run of added lines
// right after it, as the indices of their lines, and the index after the
// change. Notes (git's "\ No newline at end of file") are let into the
// change, each after the line it is about, so the note on the old file's
// last line does not part it from the line that replaced it; the word
// marks (pairDiff) and the side-by-side rows (sideRows) read the same
// pairs from here.
func changeRun(lines []diffLine, i int) (rem, add []int, end int) {
	j := i
	for ; j < len(lines) && (lines[j].sign == '-' || lines[j].sign == 0); j++ {
		if lines[j].sign == '-' {
			rem = append(rem, j)
		}
	}
	for ; j < len(lines) && (lines[j].sign == '+' || lines[j].sign == 0); j++ {
		if lines[j].sign == '+' {
			add = append(add, j)
		}
	}
	return rem, add, j
}

// notesAfter is the notes right after lines[i], up to end.
func notesAfter(lines []diffLine, i, end int) []string {
	var out []string
	for i++; i < end && lines[i].sign == 0; i++ {
		out = append(out, lines[i].text)
	}
	return out
}

// highlightDiff highlights the old and the new side of a file's lines by
// the language of path, each side as a text of its own: the context and
// removed lines in order are the old text, the context and added lines the
// new one, a blank line between two hunks. syntax.Highlight bounds the
// parse (MaxSource, ParseBudget); a diff over them, or of a language
// without a grammar, stays plain.
func highlightDiff(path string, lines []diffLine) {
	lang, ok := syntax.LangOfPath(path)
	if !ok {
		return
	}
	var oldSrc, newSrc strings.Builder
	offs := make([][2]int, len(lines)) // per line, its start in the old and the new text
	for i, l := range lines {
		offs[i] = [2]int{oldSrc.Len(), newSrc.Len()}
		switch l.sign {
		case '@':
			if i > 0 {
				oldSrc.WriteByte('\n')
				newSrc.WriteByte('\n')
			}
		case ' ':
			oldSrc.WriteString(l.text)
			oldSrc.WriteByte('\n')
			newSrc.WriteString(l.text)
			newSrc.WriteByte('\n')
		case '-':
			oldSrc.WriteString(l.text)
			oldSrc.WriteByte('\n')
		case '+':
			newSrc.WriteString(l.text)
			newSrc.WriteByte('\n')
		}
	}
	oldHL := spanCursor{hl: syntax.Highlight(lang, []byte(oldSrc.String()))}
	newHL := spanCursor{hl: syntax.Highlight(lang, []byte(newSrc.String()))}
	for i := range lines {
		l := &lines[i]
		switch l.sign {
		case ' ':
			l.hlOld = oldHL.slice(offs[i][0], len(l.text))
			l.hl = newHL.slice(offs[i][1], len(l.text))
		case '-':
			l.hl = oldHL.slice(offs[i][0], len(l.text))
		case '+':
			l.hl = newHL.slice(offs[i][1], len(l.text))
		}
	}
}

// spanCursor walks the spans of one text from start to end, cutting out
// those of each line in turn.
type spanCursor struct {
	hl []syntax.Span
	k  int
}

// slice returns the spans within [start, start+n), relative to start.
// Calls come in the order of start.
func (c *spanCursor) slice(start, n int) []syntax.Span {
	end := start + n
	for c.k < len(c.hl) && c.hl[c.k].End <= start {
		c.k++
	}
	var out []syntax.Span
	for j := c.k; j < len(c.hl) && c.hl[j].Start < end; j++ {
		s := c.hl[j]
		s.Start, s.End = max(s.Start, start)-start, min(s.End, end)-start
		if s.Start < s.End {
			out = append(out, s)
		}
	}
	return out
}

// diffView is what an entry keeps of the diff of its files: the elements
// of the card's body, built for one layout, and the panels of the files,
// which keep where the reader scrolled across every build.
type diffView struct {
	files  []harness.File
	side   bool
	rows   int
	gen    uint64
	els    []*widget.Element
	panels map[string]*widget.Panel
	// mirrors are the text elements of els that repeat another: the
	// right-hand copy of a context line side by side. The search marks
	// them but counts the line once, as the diff has it once.
	mirrors map[*widget.Element]bool
}

// diffElements are the parts of the body of a file_change card: per file
// its name and its diff in a panel, no higher than diffRows and with no
// more than maxDiffRows of its lines but on a card shown whole, built
// again only when the files, the layout, the panel's cap or the styles
// changed.
func (t *transcript) diffElements(e *entry) []*widget.Element {
	d := e.diff
	if d == nil {
		d = &diffView{panels: map[string]*widget.Panel{}}
		e.diff = d
	}
	files := e.item.Files
	rows := t.diffRows
	if e.whole {
		rows = 0 // no cap
	}
	if d.els != nil && d.side == t.side && d.rows == rows && d.gen == t.st.gen &&
		len(d.files) == len(files) && filesEqual(d.files, files) {
		return d.els
	}
	t.vers++
	ver := t.vers
	d.files, d.side, d.rows, d.gen = append(d.files[:0], files...), t.side, rows, t.st.gen
	d.els = d.els[:0]
	clear(d.mirrors)
	st := t.st
	for i, f := range files {
		name := f.Path
		if f.MovePath != "" {
			name += " " + st.theme.Glyph(ui.GlyphRight) + " " + f.MovePath
		}
		// The header of the card names a single file already.
		if len(files) > 1 || f.MovePath != "" {
			d.els = append(d.els, widget.Label(name, st.strong))
		}
		if f.Diff == "" {
			continue
		}
		parsed := parseDiff(f.Diff)
		for j, df := range parsed {
			path := df.path
			if path == "" {
				path = f.Path
			}
			if len(parsed) > 1 || df.path != "" && df.path != f.Path {
				d.els = append(d.els, widget.Label(path, st.strong))
			}
			key := e.item.ID + keyDiff + itoa(i) + "/" + itoa(j)
			pn := d.panels[key]
			if pn == nil {
				// a diff is read from its top, unlike output, which
				// follows its end
				pn = &widget.Panel{}
				pn.ScrollToLine(0)
				d.panels[key] = pn
			}
			panel, more, mirrors := diffPanel(df, path, t.side, rows == 0, st)
			for _, el := range mirrors {
				if d.mirrors == nil {
					d.mirrors = map[*widget.Element]bool{}
				}
				d.mirrors[el] = true
			}
			panel.Key, panel.Version, panel.Panel, panel.MaxH = key, ver^st.gen, pn, rows
			d.els = append(d.els, panel)
			if more != nil {
				more.Key = e.item.ID + keyMore + keyMoreDiff + itoa(i) + "/" + itoa(j)
				d.els = append(d.els, more)
			}
		}
	}
	return d.els
}

// diffPanel draws the diff of one file: its rows in one column, the panel
// (its Key, Version, Panel and MaxH are the caller's), the muted line to
// go after it when the file has more than maxDiffRows lines and its card
// is not shown whole (whole), else nil, and the text elements that repeat
// another (diffView.mirrors).
func diffPanel(df diffFile, path string, side, whole bool, st *styles) (panel, more *widget.Element, mirrors []*widget.Element) {
	lines := df.lines
	if len(lines) > maxDiffRows && !whole {
		more = moreLines(len(lines)-maxDiffRows, st)
		lines = lines[:maxDiffRows]
	}
	pairDiff(lines)
	highlightDiff(path, lines)
	dr := diffDraw{st: st, numW: numWidth(lines)}
	if side && !oneSided(lines) {
		dr.sideRows(lines)
	} else {
		dr.unifiedRows(lines)
	}
	return widget.Col(dr.rows...), more, dr.mirrors
}

// oneSided reports whether the lines only add or only remove: no context
// line, and not both signs.
func oneSided(lines []diffLine) bool {
	var add, rem bool
	for _, l := range lines {
		switch l.sign {
		case ' ':
			return false
		case '+':
			add = true
		case '-':
			rem = true
		}
	}
	return !(add && rem)
}

// numWidth is the digits of the largest line number, 0 when no line has
// one.
func numWidth(lines []diffLine) int {
	n := 0
	for _, l := range lines {
		n = max(n, l.old, l.new)
	}
	if n == 0 {
		return 0
	}
	return len(strconv.Itoa(n))
}

// diffDraw builds the rows of one file's diff.
type diffDraw struct {
	st      *styles
	numW    int
	rows    []*widget.Element
	mirrors []*widget.Element // the text of each right-hand copy of a context line
}

// lineGround is the ground of a line with sign s, and the ground of its
// changed words.
func lineGround(s byte) (line, word ui.Ground) {
	switch s {
	case '-':
		return ui.GroundRemoved, ui.GroundRemovedWord
	case '+':
		return ui.GroundAdded, ui.GroundAddedWord
	}
	return ui.GroundNone, ui.GroundNone
}

// unifiedRows draws the lines one under the other: both numbers, the sign
// and the text.
func (d *diffDraw) unifiedRows(lines []diffLine) {
	for i := range lines {
		l := &lines[i]
		switch l.sign {
		case '@':
			d.rows = append(d.rows, d.hunkRow(l.text))
		case 0:
			d.rows = append(d.rows, d.noteRow(l.text, 2*d.numCells()))
		default:
			row := widget.RowOf()
			line, _ := lineGround(l.sign)
			if d.numW > 0 {
				row.Children = append(row.Children, d.numCell(l.old, line), d.numCell(l.new, line))
			}
			row.Children = append(row.Children, d.signCell(l.sign, line), d.textCell(l, l.hl, l.sign))
			row.Style = widget.RoleStyle(d.st.theme, ui.RoleInk, line)
			d.rows = append(d.rows, row)
		}
	}
}

// sideRows draws the lines side by side: a context line on both sides, a
// run of removed lines on the left facing the run of added lines after it
// on the right, a line without a pair facing a blank.
func (d *diffDraw) sideRows(lines []diffLine) {
	for i := 0; i < len(lines); {
		l := &lines[i]
		switch l.sign {
		case '@':
			d.rows = append(d.rows, d.hunkRow(l.text))
			i++
		case 0:
			d.rows = append(d.rows, d.noteRow(l.text, d.numCells()))
			i++
		case ' ':
			right := d.half(l, l.new, l.hl, ' ')
			d.mirrors = append(d.mirrors, right.Children[len(right.Children)-1]) // its textCell
			d.rows = append(d.rows, d.sideRow(d.half(l, l.old, l.hlOld, ' '), right))
			i++
		default:
			rem, add, end := changeRun(lines, i)
			for k := range max(len(rem), len(add)) {
				left, right := d.blank(), d.blank()
				var leftNotes, rightNotes []string
				if k < len(rem) {
					r := &lines[rem[k]]
					left = d.half(r, r.old, r.hl, '-')
					leftNotes = notesAfter(lines, rem[k], end)
				}
				if k < len(add) {
					a := &lines[add[k]]
					right = d.half(a, a.new, a.hl, '+')
					rightNotes = notesAfter(lines, add[k], end)
				}
				d.rows = append(d.rows, d.sideRow(left, right))
				// a note goes under its line, on that line's side
				for n := range max(len(leftNotes), len(rightNotes)) {
					left, right := d.blank(), d.blank()
					if n < len(leftNotes) {
						left = d.noteHalf(leftNotes[n])
					}
					if n < len(rightNotes) {
						right = d.noteHalf(rightNotes[n])
					}
					d.rows = append(d.rows, d.sideRow(left, right))
				}
			}
			i = end
		}
	}
}

// sideRow is one row of the side-by-side view: two halves of the same
// width with the vertical divider between them.
func (d *diffDraw) sideRow(left, right *widget.Element) *widget.Element {
	glyph, style := d.st.theme.Glyph(ui.GlyphDividerV), d.st.comment
	div := &widget.Element{
		W:       widget.Fixed(1),
		Measure: func(int) int { return 1 },
		Draw: func(c *screen.Canvas) {
			_, h := c.Size()
			for y := range h {
				c.Set(0, y, screen.Cell{S: glyph, W: 1, Style: style})
			}
		},
	}
	left.Pad.Right = 1
	return widget.RowOf(left, div, right)
}

// half is one side of a row of the side-by-side view: the line's number on
// its side, its sign and its text with the highlighting of that side.
func (d *diffDraw) half(l *diffLine, n int, hl []syntax.Span, sign byte) *widget.Element {
	line, _ := lineGround(sign)
	row := widget.RowOf()
	if d.numW > 0 {
		row.Children = append(row.Children, d.numCell(n, line))
	}
	row.Children = append(row.Children, d.signCell(sign, line), d.textCell(l, hl, sign))
	row.W = widget.Fill(1)
	row.Style = widget.RoleStyle(d.st.theme, ui.RoleInk, line)
	return row
}

// blank is the side of a row that has no line.
func (d *diffDraw) blank() *widget.Element {
	return &widget.Element{W: widget.Fill(1)}
}

// numCells is the cells of one number column: the digits and a space.
func (d *diffDraw) numCells() int {
	if d.numW == 0 {
		return 0
	}
	return d.numW + 1
}

// numCell is a line number, right-aligned in its column, blank for 0.
func (d *diffDraw) numCell(n int, g ui.Ground) *widget.Element {
	s := ""
	if n > 0 {
		s = strconv.Itoa(n)
	}
	l := widget.Label(strings.Repeat(" ", d.numW-len(s))+s+" ", widget.RoleStyle(d.st.theme, ui.RoleComment, g))
	l.W = widget.Fixed(d.numCells())
	return l
}

// signCell is the sign of a line and a space: a removed line's in the
// error colour, an added line's in the accent colour.
func (d *diffDraw) signCell(sign byte, g ui.Ground) *widget.Element {
	role := ui.RoleInk
	switch sign {
	case '-':
		role = ui.RoleError
	case '+':
		role = ui.RoleAccent
	}
	l := widget.Label(string(sign)+" ", widget.RoleStyle(d.st.theme, role, g))
	l.W = widget.Fixed(2)
	return l
}

// textCell is the text of a line, wrapping in the rest of its row.
func (d *diffDraw) textCell(l *diffLine, hl []syntax.Span, sign byte) *widget.Element {
	line, word := lineGround(sign)
	var changed [][2]int
	if sign != ' ' {
		changed = l.changed
	}
	el := widget.Text(diffSpans(l.text, hl, changed, line, word, d.st)...)
	el.W = widget.Fill(1)
	return el
}

// hunkRow is a hunk's header as a dimmed separator: a rule, the header,
// and a rule to the end of the row.
func (d *diffDraw) hunkRow(text string) *widget.Element {
	st := d.st
	left, right := ruleOf(st, st.comment), ruleOf(st, st.comment)
	left.W, right.W = widget.Fixed(2), widget.Fill(1)
	label := widget.Label(" "+text+" ", st.comment)
	return widget.RowOf(left, label, right)
}

// noteRow is a line of the diff that is no line of either file, such as
// "\ No newline at end of file", muted, indented past indent cells of
// numbers.
func (d *diffDraw) noteRow(text string, indent int) *widget.Element {
	l := widget.Label(text, d.st.muted)
	l.Pad = widget.Insets{Left: indent + 2}
	return l
}

// noteHalf is a note on one side of a side-by-side row, under the text of
// the line it is about.
func (d *diffDraw) noteHalf(text string) *widget.Element {
	l := d.noteRow(text, d.numCells())
	l.W = widget.Fill(1)
	return l
}

// diffSpans turns the text of one line into spans: the highlighting of its
// side on the line's ground, the changed ranges on the word ground. An
// empty line is one blank cell of the line's ground, so the row keeps its
// height and its ground.
func diffSpans(text string, hl []syntax.Span, changed [][2]int, line, word ui.Ground, st *styles) []widget.Span {
	if text == "" {
		return []widget.Span{{Text: " ", Style: widget.RoleStyle(st.theme, ui.RoleInk, line)}}
	}
	// the boundaries of both, in order
	cuts := []int{0, len(text)}
	for _, s := range hl {
		cuts = append(cuts, s.Start, s.End)
	}
	for _, c := range changed {
		cuts = append(cuts, c[0], c[1])
	}
	slices.Sort(cuts)
	var out []widget.Span
	h, c := 0, 0
	for i := 0; i+1 < len(cuts); i++ {
		from, to := cuts[i], cuts[i+1]
		if from >= to || from < 0 || to > len(text) {
			continue
		}
		for h < len(hl) && hl[h].End <= from {
			h++
		}
		for c < len(changed) && changed[c][1] <= from {
			c++
		}
		g := line
		if c < len(changed) && changed[c][0] <= from {
			g = word
		}
		var s syntax.Style
		if h < len(hl) && hl[h].Start <= from {
			s = hl[h].Style
		}
		out = appendSpan(out, widget.Span{Text: validText(text[from:to]), Style: groundStyle(st, s, g)})
	}
	return out
}

// groundStyle is the style of highlighting s on ground g: the role's face
// there, with the attributes of s.
func groundStyle(st *styles, s syntax.Style, g ui.Ground) screen.Style {
	out := widget.RoleStyle(st.theme, s.Role, g)
	if s.Bold {
		out.Attrs |= screen.Bold
	}
	if s.Italic {
		out.Attrs |= screen.Italic
	}
	if s.Underline {
		out.Underline = 1
	}
	return out
}

// validText is s, which a cut inside a character may have left with half
// a character at an edge, as valid UTF-8.
func validText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}
