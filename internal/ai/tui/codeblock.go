package tui

import (
	"strconv"
	"strings"

	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Code blocks: a fenced block of a message, and the contents of a file a
// tool wrote or edited. The text is highlighted with internal/syntax, by
// the fence's language or the file's extension; a language without a
// grammar, a parse over its budget and a build without cgo give no spans,
// and the block is drawn plain. Lines wrap at the width of the transcript,
// their indentation kept.

// codeElement is a fenced code block: its language in the comment colour
// over the code. Where the theme has the raised ground both stand on it,
// one slab one cell in from each side; elsewhere both are indented two
// cells, so the block stays apart from the text around it.
func codeElement(lang, code string, spans []syntax.Span, st *styles) *widget.Element {
	pad := widget.Insets{Left: 2}
	if st.codeGround.Bg.Kind != 0 {
		pad = widget.PadXY(1, 0)
	}
	body := widget.Text(codeSpans(code, spans, st.codeGround, st)...)
	body.Style = st.codeGround
	body.Pad = pad
	if lang == "" {
		return body
	}
	head := widget.Label(strings.Fields(lang)[0], st.comment)
	head.Style = st.codeGround
	head.Pad = pad
	return widget.Col(head, body)
}

// codeSpans turns code and its highlighting into spans on ground g: a span
// of the code takes the role and attributes syntax gave it, the bytes
// between spans are drawn in the ink of g. An empty code is one blank
// line, so the block keeps its height.
func codeSpans(code string, spans []syntax.Span, g screen.Style, st *styles) []widget.Span {
	if code == "" {
		return []widget.Span{{Text: " ", Style: g}}
	}
	out := make([]widget.Span, 0, 2*len(spans)+1)
	at := 0
	for _, sp := range spans {
		if sp.Start < at || sp.End > len(code) || sp.Start >= sp.End {
			continue // a span of another text: drawn plain
		}
		if sp.Start > at {
			out = appendSpan(out, widget.Span{Text: code[at:sp.Start], Style: g})
		}
		out = appendSpan(out, widget.Span{Text: code[sp.Start:sp.End], Style: st.syntaxStyle(sp.Style, g)})
		at = sp.End
	}
	if at < len(code) {
		out = appendSpan(out, widget.Span{Text: code[at:], Style: g})
	}
	return out
}

// syntaxStyle is the style of a highlighted range on ground g.
func (st *styles) syntaxStyle(s syntax.Style, g screen.Style) screen.Style {
	out := widget.RoleStyle(st.theme, s.Role, st.ground)
	out.Bg = g.Bg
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

// diffFile is the diff of one file: the path its own headers name ("" for
// a diff of hunks alone, the card's file), and its lines in order, the
// hunk headers among them.
type diffFile struct {
	path  string
	lines []diffLine
}

// diffLine is one line of a unified diff: its sign (' ', '+' or '-', '@'
// for a hunk header, 0 for a note such as "\ No newline at end of file"),
// its text without the sign, and its numbers in the old and the new file
// (0 where it has none, or where the hunk header gave none). hl, hlOld and
// changed are filled in by highlightDiff and pairDiff (diff.go).
type diffLine struct {
	sign     byte
	text     string
	old, new int
	// hl is the highlighting of the text, byte ranges of it: from the old
	// file for a removed line, from the new one for an added or a context
	// line; hlOld is a context line's from the old file.
	hl, hlOld []syntax.Span
	// changed are the byte ranges of a paired line's text that its pair
	// does not have; nil for a line without a pair.
	changed [][2]int
}

// diffSyntax are the words of a diff's own headers, matched and never
// shown.
var diffSyntax = struct{ git, null, a, b string }{"diff --git ", "/dev/null", "a/", "b/"}

// parseDiff splits a unified diff into its files and their lines. A diff
// of hunks alone (a Claude Edit, a Codex change) is one file without a
// path; a diff with git's headers, as git diff writes one, is a file per
// "diff --git" (or per "---" and "+++" pair), named by its new path, or its
// old one when it was deleted, a path git quoted decoded.
//
// A hunk's lines are read by the counts of its header, so a removed line
// "-- x" is not taken for a header "--- x"; a hunk header without counts
// runs while its lines start with a sign. Lines between a file's header
// and its first hunk (index, mode, rename) are left out: the card says
// what happened to the file. Any other line is a note.
func parseDiff(diff string) []diffFile {
	var files []diffFile
	last := func() *diffFile {
		if len(files) == 0 {
			files = append(files, diffFile{})
		}
		return &files[len(files)-1]
	}
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	var old, nw int
	oldLeft, newLeft := 0, 0 // the lines a hunk still has; -1 when its header gave no counts
	inHeader := false        // between a file's header and its first hunk
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		counted := oldLeft > 0 || newLeft > 0
		loose := oldLeft < 0 && !fileHeader(lines, i) && (l == "" || strings.ContainsRune(" +-\\", rune(l[0])))
		if counted || loose {
			f := last()
			sign := byte(' ')
			if l != "" {
				sign = l[0]
			}
			switch sign {
			case '\\':
				f.lines = append(f.lines, diffLine{text: l})
				continue
			case ' ', '+', '-':
			default:
				// a counted hunk ended early: read the line anew
				oldLeft, newLeft = 0, 0
				i--
				continue
			}
			dl := diffLine{sign: sign}
			if l != "" {
				dl.text = l[1:]
			}
			if sign != '+' {
				dl.old, old = old, num(old)
				oldLeft = left(oldLeft)
			}
			if sign != '-' {
				dl.new, nw = nw, num(nw)
				newLeft = left(newLeft)
			}
			f.lines = append(f.lines, dl)
			continue
		}
		oldLeft, newLeft = 0, 0
		switch {
		case strings.HasPrefix(l, diffSyntax.git):
			files = append(files, diffFile{path: gitPath(l)})
			inHeader = true
		case fileHeader(lines, i):
			path := headerPath(lines[i+1][4:])
			if path == "" {
				path = headerPath(l[4:])
			}
			if !inHeader {
				files = append(files, diffFile{})
			}
			if path != "" {
				last().path = path
			}
			inHeader = true
			i++
		case strings.HasPrefix(l, "@@"):
			inHeader = false
			o, ol, n, nl, ok := hunkHeader(l)
			old, nw, oldLeft, newLeft = o, n, ol, nl
			if !ok {
				old, nw, oldLeft, newLeft = 0, 0, -1, -1
			}
			last().lines = append(last().lines, diffLine{sign: '@', text: l})
		case inHeader:
		case len(files) == 0 && (l == "" || strings.ContainsRune(" +-", rune(l[0]))):
			// lines with signs and no hunk header: numbers unknown
			old, nw, oldLeft, newLeft = 0, 0, -1, -1
			i--
		default:
			last().lines = append(last().lines, diffLine{text: l})
		}
	}
	return files
}

// num is the next line number after n; 0 stays 0, unknown.
func num(n int) int {
	if n == 0 {
		return 0
	}
	return n + 1
}

// left is the count of a hunk's lines after one more; -1 stays -1.
func left(n int) int {
	if n < 0 {
		return n
	}
	return n - 1
}

// fileHeader reports whether lines[i] and lines[i+1] are the "---" and
// "+++" lines of a file's header.
func fileHeader(lines []string, i int) bool {
	return strings.HasPrefix(lines[i], "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ")
}

// gitPath is the new path a "diff --git a/x b/y" line names. git quotes
// a path that holds a quote, a backslash, a control character or a byte
// past ASCII (diff --git "a/caf\303\251.go" "b/caf\303\251.go"), and
// a path it did not quote ends without a quote, so a quoted first path
// is read to its closing quote and an unquoted one up to the last " b/"
// or " "b/" before the second.
func gitPath(l string) string {
	rest := l[len(diffSyntax.git):]
	var second string
	switch {
	case strings.HasPrefix(rest, `"`):
		q, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return ""
		}
		second = strings.TrimPrefix(rest[len(q):], " ")
	case strings.HasSuffix(rest, `"`):
		i := strings.LastIndex(rest, ` "`+diffSyntax.b)
		if i < 0 {
			return ""
		}
		second = rest[i+1:]
	default:
		i := strings.LastIndex(rest, " "+diffSyntax.b)
		if i < 0 {
			return ""
		}
		second = rest[i+1:]
	}
	if s, ok := strings.CutPrefix(unquotePath(second), diffSyntax.b); ok {
		return s
	}
	return ""
}

// headerPath is the path of a "---" or "+++" line without its sign: the
// git prefix and a timestamp after a tab left out, a path git quoted
// decoded, "" for /dev/null.
func headerPath(p string) string {
	if !strings.HasPrefix(p, `"`) {
		if i := strings.IndexByte(p, '\t'); i >= 0 {
			p = p[:i]
		}
	} else if q, err := strconv.QuotedPrefix(p); err == nil {
		p = unquotePath(q)
	}
	if p == diffSyntax.null {
		return ""
	}
	if s, ok := strings.CutPrefix(p, diffSyntax.b); ok {
		return s
	}
	if s, ok := strings.CutPrefix(p, diffSyntax.a); ok {
		return s
	}
	return p
}

// unquotePath decodes a path git quoted: in double quotes, with C's
// escapes and a byte as three octal digits, which Go's own quoting reads
// the same way. A path that is not quoted, or not quoted well, is kept
// as it is.
func unquotePath(p string) string {
	if !strings.HasPrefix(p, `"`) {
		return p
	}
	if s, err := strconv.Unquote(p); err == nil {
		return s
	}
	return p
}

// hunkHeader reads "@@ -a,b +c,d @@": the first old line and the old
// lines, the first new line and the new lines. A count left out is 1.
func hunkHeader(l string) (old, oldN, nw, newN int, ok bool) {
	f := strings.Fields(l)
	if len(f) < 3 || f[0] != "@@" || f[1] == "" || f[1][0] != '-' || f[2] == "" || f[2][0] != '+' {
		return 0, 0, 0, 0, false
	}
	read := func(s string) (int, int, bool) {
		a, b, cut := strings.Cut(s[1:], ",")
		start, err := strconv.Atoi(a)
		if err != nil || start < 0 {
			return 0, 0, false
		}
		n := 1
		if cut {
			if n, err = strconv.Atoi(b); err != nil || n < 0 {
				return 0, 0, false
			}
		}
		return start, n, true
	}
	old, oldN, ok1 := read(f[1])
	nw, newN, ok2 := read(f[2])
	if !ok1 || !ok2 {
		return 0, 0, 0, 0, false
	}
	// a side of no lines names the line before it, 0 for an empty file
	return max(old, 1), oldN, max(nw, 1), newN, true
}

// codeLines is code cut to at most n lines, with the number of lines left
// out; all of it, and none left out, when n is negative.
func codeLines(code string, n int) (string, int) {
	lines := strings.Split(strings.TrimSuffix(code, "\n"), "\n")
	if n < 0 || len(lines) <= n {
		return strings.Join(lines, "\n"), 0
	}
	return strings.Join(lines[:n], "\n"), len(lines) - n
}

// moreLines is the muted line that says how many lines a card leaves out.
func moreLines(n int, st *styles) *widget.Element {
	return widget.Label(st.theme.Glyph(ui.GlyphEllipsis)+" "+ui.AI("more-lines", itoa(n)), st.muted)
}

// cardMore is moreLines in the card of the item id, keyed by the id,
// keyMore and part, which tells it from the card's other such lines: a
// click on it shows the card whole (transcript.showWhole).
func cardMore(id, part string, n int, st *styles) *widget.Element {
	el := moreLines(n, st)
	el.Key = id + keyMore + part
	return el
}
