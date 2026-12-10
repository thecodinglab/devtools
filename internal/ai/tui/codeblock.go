package tui

import (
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
// above the code, the code on the raised ground where the theme has one,
// one cell in from each side.
func codeElement(lang, code string, spans []syntax.Span, st *styles) *widget.Element {
	body := widget.Text(codeSpans(code, spans, st.codeGround, st)...)
	body.Style = st.codeGround
	body.Pad = widget.PadXY(1, 0)
	if lang == "" {
		return body
	}
	head := widget.Label(strings.Fields(lang)[0], st.comment)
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

// diffLine is one line of a unified diff: its sign (' ', '+', '-' or '@'
// for a hunk header, 0 for anything else) and its text without the sign.
type diffLine struct {
	sign byte
	text string
}

// parseDiff splits a unified diff into its lines. The header lines of a
// file (---, +++) are left out: the card names the file.
func parseDiff(diff string) []diffLine {
	var out []diffLine
	for l := range strings.SplitSeq(strings.TrimSuffix(diff, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "@@"):
			out = append(out, diffLine{sign: '@', text: l})
		case l != "" && (l[0] == '+' || l[0] == '-' || l[0] == ' '):
			out = append(out, diffLine{sign: l[0], text: l[1:]})
		case l == "":
			out = append(out, diffLine{sign: ' '})
		default:
			out = append(out, diffLine{text: l})
		}
	}
	return out
}

// diffSpans draws the diff of a file a tool changed: the sign of each line
// in its colour (accent for an added line, error for a removed one, comment
// for a hunk header), and the text highlighted by the file's extension.
// The lines of both sides are highlighted together, as one text: a removed
// line among added ones may confuse the parser for a few tokens, which the
// highlighting forgives.
func diffSpans(path, diff string, st *styles) []widget.Span {
	lines := parseDiff(diff)
	var src strings.Builder
	starts := make([]int, len(lines))
	for i, l := range lines {
		starts[i] = src.Len()
		if l.sign != '@' && l.sign != 0 {
			src.WriteString(l.text)
		}
		src.WriteByte('\n')
	}
	var hl []syntax.Span
	if lang, ok := syntax.LangOfPath(path); ok {
		hl = syntax.Highlight(lang, []byte(src.String()))
	}
	text := src.String()
	var out []widget.Span
	k := 0
	for i, l := range lines {
		if i > 0 {
			out = appendSpan(out, widget.Span{Text: "\n", Style: st.ink})
		}
		switch l.sign {
		case '@':
			out = appendSpan(out, widget.Span{Text: l.text, Style: st.comment})
			continue
		case 0:
			out = appendSpan(out, widget.Span{Text: l.text, Style: st.muted})
			continue
		case '+':
			out = appendSpan(out, widget.Span{Text: "+", Style: st.accent})
		case '-':
			out = appendSpan(out, widget.Span{Text: "-", Style: st.err})
		default:
			out = appendSpan(out, widget.Span{Text: " ", Style: st.ink})
		}
		start, end := starts[i], starts[i]+len(l.text)
		for k < len(hl) && hl[k].End <= start {
			k++
		}
		var sub []syntax.Span
		for j := k; j < len(hl) && hl[j].Start < end; j++ {
			s := hl[j]
			s.Start, s.End = max(s.Start, start)-start, min(s.End, end)-start
			sub = append(sub, s)
		}
		if l.text != "" {
			for _, sp := range codeSpans(text[start:end], sub, st.ink, st) {
				out = appendSpan(out, sp)
			}
		}
	}
	return out
}

// codeLines is code cut to at most n lines, with the number of lines left
// out.
func codeLines(code string, n int) (string, int) {
	lines := strings.Split(strings.TrimSuffix(code, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n"), 0
	}
	return strings.Join(lines[:n], "\n"), len(lines) - n
}

// moreLines is the muted line that says how many lines a card leaves out.
func moreLines(n int, st *styles) *widget.Element {
	return widget.Label(st.theme.Glyph(ui.GlyphEllipsis)+" "+ui.AI("more-lines", itoa(n)), st.muted)
}
