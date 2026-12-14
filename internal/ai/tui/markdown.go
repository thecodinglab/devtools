package tui

import (
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// A small markdown renderer of its own, for the messages of an agent:
// headings, lists, quotes, tables, rules and fenced code blocks, with
// inline code, emphasis, strikethrough and links inside them. It is not
// CommonMark: it reads what models write, line by line, and draws anything
// it does not know as text.
//
// It is built for streaming. A message is split into blocks, and a block
// is final once nothing that may still arrive can change it: a heading or
// a rule whose line has ended, a fence that has closed, anything else once
// a blank line follows it. Final blocks are parsed once and keep their
// elements, keys and versions, so the layout cache of widget lays them out
// once per width; a delta parses again only from the end of the last final
// block, and only the block it grows is laid out again (section 8, "laid
// out per paragraph"). A fenced code block that is still open keeps a
// syntax.Doc and appends what arrives to it, so a streaming block is
// parsed incrementally and highlighted on every frame.

// mdKind is the kind of a block.
type mdKind uint8

const (
	mdPara mdKind = iota
	mdHeading
	mdRule
	mdQuote
	mdList
	mdTable
	mdFence
)

// mdBlock is one block of a message.
type mdBlock struct {
	kind  mdKind
	src   string // the block's lines as they are in the message
	level int    // a heading's level, 1 to 6

	lines []string   // a paragraph's or a quote's lines, markers removed
	items []mdItem   // a list's items
	rows  [][]string // a table's rows, the header first, without the delimiter row

	lang   string // a fence's info string
	code   string // a fence's content
	closed bool   // the fence has its closing line

	final bool   // nothing that may still arrive changes the block
	ver   uint64 // a hash of kind and src, never 0
}

// mdItem is one item of a list: its nesting depth, its marker ("" for a
// bullet, "3." for an ordered item) and its text.
type mdItem struct {
	depth  int
	marker string
	text   string
}

// mdDoc is the parse of one message as it grows.
type mdDoc struct {
	src    string    // the text parsed
	blocks []mdBlock // every block, the final ones first
	nfinal int       // the blocks known final, a prefix of blocks
	end    int       // where the final blocks end in src (after their blank line)

	// the open fence that streams: where it starts in src, its language
	// and its Doc
	open     int
	openLang string
	openDoc  *syntax.Doc
}

// update parses text, which usually extends the text parsed before; done
// says that the message is finished, so its last line has ended even
// without a newline (a fence closed at the very end is closed).
func (d *mdDoc) update(text string, done bool) {
	if done && text != "" && !complete(text) {
		text += "\n"
	}
	if text == d.src {
		return
	}
	if !strings.HasPrefix(text, d.src[:d.end]) {
		d.close()
		*d = mdDoc{}
	}
	d.src = text
	d.blocks = d.blocks[:d.nfinal]
	rest, ends := parseBlocks(text[d.end:])
	base := d.end
	for i, b := range rest {
		d.blocks = append(d.blocks, b)
		if b.final && len(d.blocks) == d.nfinal+1 {
			d.nfinal++
			d.end = base + ends[i]
		}
	}
	d.stream(base, rest, ends)
}

// stream keeps the Doc of the last block when it is an open fence, and
// closes it when that fence has closed or gone.
func (d *mdDoc) stream(base int, rest []mdBlock, ends []int) {
	if len(d.blocks) == 0 {
		d.close()
		return
	}
	last := &d.blocks[len(d.blocks)-1]
	start := base
	if n := len(rest); n > 1 {
		start = base + ends[n-2]
	}
	if last.kind != mdFence || last.closed {
		d.close()
		return
	}
	if d.openDoc != nil && (d.open != start || d.openLang != last.lang || d.openDoc.Len() > len(last.code)) {
		d.close()
	}
	if d.openDoc == nil {
		d.open, d.openLang, d.openDoc = start, last.lang, syntax.NewDoc(last.lang)
	}
	if n := d.openDoc.Len(); n < len(last.code) {
		d.openDoc.Append([]byte(last.code[n:]))
	}
}

// spansOf returns the highlighting of fence block b: from the streaming
// Doc while b is the open fence, else from syntax.Highlight, whose cache
// keeps the result of a closed block.
func (d *mdDoc) spansOf(b *mdBlock) []syntax.Span {
	if !b.closed && d.openDoc != nil && d.openDoc.Len() == len(b.code) {
		return d.openDoc.Spans()
	}
	return syntax.Highlight(b.lang, []byte(b.code))
}

// close frees the Doc of the open fence.
func (d *mdDoc) close() {
	if d.openDoc != nil {
		d.openDoc.Close()
		d.openDoc = nil
	}
}

// parseBlocks splits src into blocks and returns, for each, where it ends
// in src: after its last line and, for a final block, after the blank
// lines that follow it.
func parseBlocks(src string) ([]mdBlock, []int) {
	lines := strings.SplitAfter(src, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var blocks []mdBlock
	var ends []int
	off := 0
	for i := 0; i < len(lines); {
		if isBlank(lines[i]) {
			if n := len(blocks); n > 0 && complete(lines[i]) && blocks[n-1].kind != mdFence {
				blocks[n-1].final = true
				ends[n-1] = off + len(lines[i])
			} else if n > 0 && complete(lines[i]) {
				ends[n-1] = off + len(lines[i])
			}
			off += len(lines[i])
			i++
			continue
		}
		b, n := parseBlock(lines[i:])
		end := off
		for _, l := range lines[i : i+n] {
			end += len(l)
		}
		// one copy, not a slice of src: a final block outlives the
		// text it was parsed from, which the next delta replaces
		b.src = strings.Clone(src[off:end])
		b.ver = blockVersion(b.kind, b.src)
		off = end
		i += n
		blocks = append(blocks, b)
		ends = append(ends, off)
	}
	return blocks, ends
}

// complete reports whether a line has its newline.
func complete(line string) bool { return strings.HasSuffix(line, "\n") }

// isBlank reports whether a line holds only white space.
func isBlank(line string) bool { return strings.TrimSpace(line) == "" }

// blockVersion is a hash of a block, never 0.
func blockVersion(k mdKind, src string) uint64 {
	h := fnv.New64a()
	h.Write([]byte{byte(k)})
	h.Write([]byte(src))
	return h.Sum64() | 1
}

// parseBlock parses the block that starts at lines[0], which is not blank,
// and returns it with the number of lines it takes.
func parseBlock(lines []string) (mdBlock, int) {
	first := strings.TrimRight(lines[0], "\n")
	switch {
	case fenceOf(first) != "":
		return parseFence(lines)
	case headingLevel(first) > 0:
		lv := headingLevel(first)
		text := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(first), "#"))
		text = strings.TrimSpace(strings.TrimRight(text, "#"))
		return mdBlock{kind: mdHeading, level: lv, lines: []string{text}, final: complete(lines[0])}, 1
	case isRule(first):
		return mdBlock{kind: mdRule, final: complete(lines[0])}, 1
	case len(lines) > 1 && strings.Contains(first, "|") && isDelimiterRow(strings.TrimRight(lines[1], "\n")) && complete(lines[1]):
		return parseTable(lines)
	case quoteText(first) != nil:
		b := mdBlock{kind: mdQuote}
		n := 0
		for n < len(lines) && !isBlank(lines[n]) {
			t := quoteText(strings.TrimRight(lines[n], "\n"))
			if t == nil {
				break
			}
			b.lines = append(b.lines, *t)
			n++
		}
		return b, n
	case listMarker(first) != nil:
		return parseList(lines)
	}
	b := mdBlock{kind: mdPara}
	n := 0
	for n < len(lines) && !isBlank(lines[n]) {
		l := strings.TrimRight(lines[n], "\n")
		if n > 0 && startsBlock(l, lines[n:]) {
			break
		}
		b.lines = append(b.lines, strings.TrimSpace(l))
		n++
	}
	return b, n
}

// startsBlock reports whether line, the first of rest, starts a block other
// than a paragraph.
func startsBlock(line string, rest []string) bool {
	return fenceOf(line) != "" || headingLevel(line) > 0 || isRule(line) || quoteText(line) != nil ||
		listMarker(line) != nil ||
		(len(rest) > 1 && strings.Contains(line, "|") && isDelimiterRow(strings.TrimRight(rest[1], "\n")) && complete(rest[1]))
}

// fenceOf returns the fence a line opens (``` or ~~~, or longer), "" when
// it opens none. Up to three spaces may come first.
func fenceOf(line string) string {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return ""
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 || (t[0] == '`' && strings.Contains(t[n:], "`")) {
		return ""
	}
	return t[:n]
}

// parseFence parses a fenced code block, open until a line of the same
// fence character at least as long closes it.
func parseFence(lines []string) (mdBlock, int) {
	first := strings.TrimRight(lines[0], "\n")
	fence := fenceOf(first)
	b := mdBlock{kind: mdFence, lang: strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(first), fence[:1]))}
	var code strings.Builder
	n := 1
	for ; n < len(lines); n++ {
		l := strings.TrimRight(lines[n], "\n")
		t := strings.TrimSpace(l)
		if complete(lines[n]) && len(t) >= len(fence) && strings.Trim(t, fence[:1]) == "" {
			b.closed, b.final = true, true
			n++
			break
		}
		code.WriteString(lines[n])
	}
	b.code = strings.TrimSuffix(code.String(), "\n")
	if !complete(lines[0]) {
		b.lang = ""
	}
	return b, n
}

// headingLevel returns the level of an ATX heading line, 0 when it is none.
func headingLevel(line string) int {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 {
		return 0
	}
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(t) && t[n] != ' ' && t[n] != '\t') {
		return 0
	}
	return n
}

// isRule reports whether a line is a thematic break: three or more of the
// same of - * _, with spaces between them allowed.
func isRule(line string) bool {
	t := strings.ReplaceAll(strings.TrimSpace(line), " ", "")
	return len(t) >= 3 && (strings.Trim(t, "-") == "" || strings.Trim(t, "*") == "" || strings.Trim(t, "_") == "")
}

// quoteText returns the text of a quote line without its marker, nil when
// the line is no quote.
func quoteText(line string) *string {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || !strings.HasPrefix(t, ">") {
		return nil
	}
	t = strings.TrimPrefix(t[1:], " ")
	return &t
}

// listMarker parses a list item line: its indent in spaces, its marker
// ("" for a bullet) and its text; nil when the line is no list item.
func listMarker(line string) *mdItem {
	t := strings.TrimLeft(line, " \t")
	indent := len(line) - len(t)
	if len(t) >= 2 && (t[0] == '-' || t[0] == '*' || t[0] == '+') && t[1] == ' ' {
		if isRule(line) {
			return nil
		}
		return &mdItem{depth: indent, text: strings.TrimSpace(t[2:])}
	}
	n := 0
	for n < len(t) && n < 9 && t[n] >= '0' && t[n] <= '9' {
		n++
	}
	if n > 0 && n+1 < len(t) && (t[n] == '.' || t[n] == ')') && t[n+1] == ' ' {
		return &mdItem{depth: indent, marker: t[:n] + ".", text: strings.TrimSpace(t[n+2:])}
	}
	if n > 0 && n+1 == len(t) && (t[n] == '.' || t[n] == ')') {
		return &mdItem{depth: indent, marker: t[:n] + "."}
	}
	return nil
}

// parseList parses a list: items and the lines that continue them, until
// a blank line or a line that starts another block.
func parseList(lines []string) (mdBlock, int) {
	b := mdBlock{kind: mdList}
	var indents []int // the indents of the open nesting levels
	n := 0
	for n < len(lines) && !isBlank(lines[n]) {
		l := strings.TrimRight(lines[n], "\n")
		if it := listMarker(l); it != nil {
			for len(indents) > 0 && it.depth < indents[len(indents)-1] {
				indents = indents[:len(indents)-1]
			}
			if len(indents) == 0 || it.depth > indents[len(indents)-1]+1 {
				indents = append(indents, it.depth)
			}
			it.depth = len(indents) - 1
			b.items = append(b.items, *it)
			n++
			continue
		}
		if startsBlock(l, lines[n:]) {
			break
		}
		last := &b.items[len(b.items)-1]
		last.text = strings.TrimSpace(last.text + " " + strings.TrimSpace(l))
		n++
	}
	return b, n
}

// isDelimiterRow reports whether a line is the delimiter row of a table:
// cells of dashes with optional colons, between pipes.
func isDelimiterRow(line string) bool {
	if !strings.Contains(line, "-") {
		return false
	}
	cells := splitRow(line)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		c = strings.Trim(c, ":")
		if c == "" || strings.Trim(c, "-") != "" {
			return false
		}
	}
	return true
}

// splitRow splits a table row into its trimmed cells. A pipe after a
// backslash is text.
func splitRow(line string) []string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "|")
	if strings.HasSuffix(t, "|") && !strings.HasSuffix(t, "\\|") {
		t = t[:len(t)-1]
	}
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(t); i++ {
		switch {
		case t[i] == '\\' && i+1 < len(t) && t[i+1] == '|':
			cur.WriteByte('|')
			i++
		case t[i] == '|':
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(t[i])
		}
	}
	return append(cells, strings.TrimSpace(cur.String()))
}

// parseTable parses a table: the header, the delimiter row, and the rows
// that follow while they hold a pipe.
func parseTable(lines []string) (mdBlock, int) {
	b := mdBlock{kind: mdTable, rows: [][]string{splitRow(strings.TrimRight(lines[0], "\n"))}}
	n := 2
	for n < len(lines) && !isBlank(lines[n]) && strings.Contains(lines[n], "|") {
		b.rows = append(b.rows, splitRow(strings.TrimRight(lines[n], "\n")))
		n++
	}
	return b, n
}

// Inline markdown.

// inline turns the text of a block into spans: `code`, **strong**,
// *emphasis* and _emphasis_, ~~strikethrough~~, [links](url) and <url>,
// with backslash escapes. Markers that do not close are text. base is the
// style of plain text.
func inline(s string, base screen.Style, st *styles) []widget.Span {
	var out []widget.Span
	var buf strings.Builder
	cur := base
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		out = appendSpan(out, widget.Span{Text: buf.String(), Style: cur})
		buf.Reset()
	}
	var bold, italic, strike bool
	restyle := func() {
		flush()
		cur = base
		if bold {
			cur.Attrs |= screen.Bold
		}
		if italic {
			cur.Attrs |= screen.Italic
		}
		if strike {
			cur.Attrs |= screen.Strike
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			buf.WriteByte(s[i+1])
			i += 2
			continue
		case c == '`':
			n := run(s, i, '`')
			if j := strings.Index(s[i+n:], s[i:i+n]); j >= 0 {
				flush()
				code := s[i+n : i+n+j]
				if t := strings.TrimSpace(code); t != "" {
					code = t
				}
				out = appendSpan(out, widget.Span{Text: code, Style: st.inlineCode(cur)})
				i += 2*n + j
				continue
			}
			buf.WriteString(s[i : i+n])
			i += n
			continue
		case c == '*' || c == '_':
			n := run(s, i, c)
			// An underscore after a letter opens nothing, and one between
			// two letters closes nothing either: snake_case is text.
			if c == '_' && i > 0 && isWord(s[i-1]) && (!bold && !italic || i+n < len(s) && isWord(s[i+n])) {
				buf.WriteString(s[i : i+n])
				i += n
				continue
			}
			switch {
			case n >= 2 && (bold || closes(s[i+2:], s[i:i+2])):
				bold = !bold
				restyle()
				i += 2
				continue
			case n == 1 && (italic || closes(s[i+1:], s[i:i+1])):
				italic = !italic
				restyle()
				i++
				continue
			}
			buf.WriteString(s[i : i+n])
			i += n
			continue
		case c == '~' && strings.HasPrefix(s[i:], "~~") && (strike || closes(s[i+2:], "~~")):
			strike = !strike
			restyle()
			i += 2
			continue
		case c == '[':
			if text, url, n, ok := link(s[i:]); ok {
				flush()
				for _, sp := range inline(text, st.link(cur, url), st) {
					out = appendSpan(out, sp)
				}
				i += n
				continue
			}
		case c == '<':
			if j := strings.IndexByte(s[i:], '>'); j > 0 && isURL(s[i+1:i+j]) {
				flush()
				url := s[i+1 : i+j]
				out = appendSpan(out, widget.Span{Text: url, Style: st.link(cur, url)})
				i += j + 1
				continue
			}
		}
		buf.WriteByte(c)
		i++
	}
	flush()
	return out
}

// appendSpan adds sp to spans, joined to the last span when the styles are
// the same.
func appendSpan(spans []widget.Span, sp widget.Span) []widget.Span {
	if sp.Text == "" {
		return spans
	}
	if n := len(spans); n > 0 && spans[n-1].Style == sp.Style {
		spans[n-1].Text += sp.Text
		return spans
	}
	return append(spans, sp)
}

// run is the number of bytes c repeats from s[i] on.
func run(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// closes reports whether marker appears again in rest after some text, so
// that an opening marker has its closing one.
func closes(rest, marker string) bool {
	j := strings.Index(rest, marker)
	return j > 0 && rest[0] != ' '
}

// link parses [text](url) at the start of s: the text, the url and the
// bytes it takes.
func link(s string) (text, url string, n int, ok bool) {
	j := strings.Index(s, "](")
	if j < 1 {
		return "", "", 0, false
	}
	k := strings.IndexByte(s[j+2:], ')')
	if k < 0 || strings.ContainsAny(s[1:j], "[]") {
		return "", "", 0, false
	}
	url = strings.TrimSpace(s[j+2 : j+2+k])
	if url == "" || strings.ContainsAny(url, " \t") {
		return "", "", 0, false
	}
	return s[1:j], url, j + 3 + k, true
}

// isURL reports whether s looks like an absolute URL: a scheme of letters,
// a colon, and no space.
func isURL(s string) bool {
	i := strings.IndexByte(s, ':')
	if i < 2 || strings.ContainsAny(s, " \t<>") {
		return false
	}
	for _, r := range s[:i] {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

// isPunct reports whether an ASCII byte may be escaped with a backslash.
func isPunct(c byte) bool {
	return c < utf8.RuneSelf && (unicode.IsPunct(rune(c)) || unicode.IsSymbol(rune(c)))
}

// isWord reports whether an ASCII byte is a letter or digit: an underscore
// inside a word (snake_case) is no emphasis.
func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Elements.

// mdElements returns the elements of the blocks of d for the message with
// key; every block element has a key and a version of its own, so the
// layout cache keeps the final blocks.
func (d *mdDoc) mdElements(key string, st *styles) []*widget.Element {
	out := make([]*widget.Element, 0, len(d.blocks))
	for i := range d.blocks {
		b := &d.blocks[i]
		el := d.blockElement(b, st)
		el.Key = key + "/" + strconv.Itoa(i)
		el.Version = (b.ver ^ st.gen) | 1
		out = append(out, el)
	}
	return out
}

// blockElement builds the element of one block.
func (d *mdDoc) blockElement(b *mdBlock, st *styles) *widget.Element {
	switch b.kind {
	case mdHeading:
		return widget.Text(inline(b.lines[0], st.heading(b.level), st)...)
	case mdRule:
		return ruleElement(st)
	case mdQuote:
		var spans []widget.Span
		for i, l := range b.lines {
			if i > 0 {
				spans = appendSpan(spans, widget.Span{Text: "\n", Style: st.quote})
			}
			spans = append(spans, inline(l, st.quote, st)...)
		}
		bar := st.markCol(st.theme.Glyph(ui.GlyphHere), st.quote, screen.Style{})
		text := widget.Text(spans...)
		text.W = widget.Fill(1)
		return widget.RowOf(bar, text)
	case mdList:
		col := widget.Col()
		for _, it := range b.items {
			marker := it.marker
			if marker == "" {
				marker = st.theme.Glyph(ui.GlyphBullet)
			}
			indent := 2 * it.depth
			m := widget.Label(strings.Repeat(" ", indent)+marker, st.comment)
			m.W = widget.Fixed(indent + ui.Width(marker) + 1)
			text := widget.Text(inline(it.text, st.ink, st)...)
			text.W = widget.Fill(1)
			col.Children = append(col.Children, widget.RowOf(m, text))
		}
		return col
	case mdTable:
		return tableElement(b.rows, st)
	case mdFence:
		return codeElement(b.lang, b.code, d.spansOf(b), st)
	}
	var spans []widget.Span
	for i, l := range b.lines {
		if i > 0 {
			spans = appendSpan(spans, widget.Span{Text: " ", Style: st.ink})
		}
		spans = append(spans, inline(l, st.ink, st)...)
	}
	return widget.Text(spans...)
}

// ruleElement is a thematic break: a line of the horizontal divider.
func ruleElement(st *styles) *widget.Element { return ruleOf(st, st.comment) }

// ruleOf is a horizontal rule in style.
func ruleOf(st *styles, style screen.Style) *widget.Element {
	glyph := st.theme.Glyph(ui.GlyphDividerH)
	return &widget.Element{
		H: widget.Fixed(1),
		Draw: func(c *screen.Canvas) {
			w, _ := c.Size()
			for x := range w {
				c.Set(x, 0, screen.Cell{S: glyph, W: 1, Style: style})
			}
		},
	}
}

// tableElement draws a table: the header in bold, a rule under it, the
// columns separated by the vertical divider. Columns take their natural
// width; when the row is too wide the widest columns give way first
// (fitColumns), and a cell wider than its column wraps at its words
// within it (widget.WrapSpans), its row as high as its highest cell.
func tableElement(rows [][]string, st *styles) *widget.Element {
	ncol := 0
	cells := make([][][]widget.Span, len(rows))
	for r, row := range rows {
		ncol = max(ncol, len(row))
		base := st.ink
		if r == 0 {
			base.Attrs |= screen.Bold
		}
		for _, c := range row {
			cells[r] = append(cells[r], inline(c, base, st))
		}
	}
	natural, words := make([]int, ncol), make([]int, ncol)
	for _, row := range cells {
		for c, spans := range row {
			// measured as the wrap draws it: sanitized, tabs as spaces, a
			// cluster that spans two styles as one
			var b strings.Builder
			for _, l := range widget.WrapSpans(spans, math.MaxInt32) {
				for _, sp := range l {
					b.WriteString(sp.Text)
				}
			}
			natural[c] = max(natural[c], textCells(b.String()))
			words[c] = max(words[c], longestWord(b.String()))
		}
	}
	// lay is the widths of the columns at width w and how much of each is
	// on the canvas (a column the minimum widths push past its edge is cut
	// there, or not drawn at all), every cell wrapped to what is shown of
	// its column, and the lines the table takes.
	lay := func(w int) (widths, shown []int, wrapped [][][][]widget.Span, h int) {
		widths = fitColumns(natural, words, w-3*(ncol-1))
		shown = make([]int, ncol)
		x := 0
		for c := range ncol {
			if c > 0 {
				x += 3
			}
			shown[c] = max(min(widths[c], w-x), 0)
			x += widths[c]
		}
		wrapped = make([][][][]widget.Span, len(cells))
		for r, row := range cells {
			rh := 1
			for c, spans := range row {
				var ls [][]widget.Span
				if shown[c] > 0 {
					ls = widget.WrapSpans(spans, shown[c])
				}
				wrapped[r] = append(wrapped[r], ls)
				rh = max(rh, len(ls))
			}
			h += rh
		}
		return widths, shown, wrapped, h + 1
	}
	dv, dh := st.theme.Glyph(ui.GlyphDividerV), st.theme.Glyph(ui.GlyphDividerH)
	return &widget.Element{
		Measure: func(w int) int { _, _, _, h := lay(w); return h },
		Draw: func(c *screen.Canvas) {
			w, h := c.Size()
			widths, shown, wrapped, _ := lay(w)
			blank := screen.Cell{S: " ", W: 1, Style: st.ink}
			c.Fill(screen.Rect{W: w, H: h}, blank)
			y := 0
			for r, row := range wrapped {
				if y >= h {
					break
				}
				rh := 1
				for _, ls := range row {
					rh = max(rh, len(ls))
				}
				x := 0
				for col := range ncol {
					if col > 0 {
						for i := range rh {
							if y+i >= h {
								break
							}
							widget.DrawText(c, x+1, y+i, x+2, dv, st.comment, st.mode2027)
						}
						x += 3
					}
					if col < len(row) {
						for i, l := range row[col] {
							if y+i >= h {
								break
							}
							drawSpans(c, x, y+i, shown[col], l, st)
						}
					}
					x += widths[col]
				}
				y += rh
				if r == 0 && y < h {
					for i := range min(x, w) {
						c.Set(i, y, screen.Cell{S: dh, W: 1, Style: st.comment})
					}
					y++
				}
			}
		},
	}
}

// fitColumns shrinks natural column widths to avail cells in all, the
// widest column giving a cell first: none below its longest word (words)
// while that is enough, so that its cells wrap between words, and then
// none below three cells (or its width when that is less), its longest
// words breaking.
func fitColumns(natural, words []int, avail int) []int {
	widths := append([]int(nil), natural...)
	sum := 0
	for _, w := range widths {
		sum += w
	}
	for _, floor := range []func(int) int{
		func(i int) int { return max(words[i], 1) },
		func(int) int { return 3 },
	} {
		for sum > avail {
			widest := -1
			for i, w := range widths {
				if w > floor(i) && (widest < 0 || w > widths[widest]) {
					widest = i
				}
			}
			if widest < 0 {
				break
			}
			widths[widest]--
			sum--
		}
	}
	return widths
}

// longestWord is the cells of the widest word of s, the text between two
// spaces.
func longestWord(s string) int {
	best := 0
	for _, f := range strings.Split(s, " ") {
		best = max(best, textCells(f))
	}
	return best
}

// spansWidth is the cells spans take on one line.
func spansWidth(spans []widget.Span) int {
	w := 0
	for _, sp := range spans {
		w += ui.Width(sp.Text)
	}
	return w
}

// drawSpans draws spans on row y from column x, in at most w cells; spans
// that do not fit are cut, the theme's ellipsis after the cut. They are
// drawn as the painter draws spans (widget.DrawText).
func drawSpans(c *screen.Canvas, x, y, w int, spans []widget.Span, st *styles) {
	mark := ""
	if spansWidth(spans) > w {
		mark = st.theme.Glyph(ui.GlyphEllipsis)
		if ui.Width(mark) >= w {
			mark = ""
		}
	}
	avail := w - ui.Width(mark)
	var last screen.Style
	for _, sp := range spans {
		if avail <= 0 {
			break
		}
		n := widget.DrawText(c, x, y, x+avail, sp.Text, sp.Style, st.mode2027) - x
		x += n
		avail -= n
		last = sp.Style
	}
	if mark != "" {
		widget.DrawText(c, x, y, x+ui.Width(mark), mark, last, st.mode2027)
	}
}
