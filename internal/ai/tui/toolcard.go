package tui

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Tool cards: a command, a file change, an MCP call, a tool of the
// harness, a web search, a subagent and a piece of reasoning. A card is a
// one-line header, an open or closed mark, the state (a spinner while it
// runs, a tick when done, a cross when it failed or was declined, the idle
// mark when a turn's end interrupted it), the tool, its argument and how
// long it ran, and below it, once opened with a click or ctrl+o, its body:
// the command highlighted as Bash and its output with its colours in a
// capped panel (output.go), the diff of every file in a capped panel
// (diff.go), the arguments and the result, at most bodyLines lines of each
// of those. A failed card shows its error under the header even when
// closed.

// bodyLines bounds each part of an open card's body that is not in a
// panel.
const bodyLines = 40

// spinner is the pulse of a running card's mark, one glyph per tick: the
// working dot for two ticks, the small dot for two. It is drawn from the
// glyphs of the status (never the pointers, which are the open and closed
// marks beside it), so the ASCII set has it too.
var spinner = [...]ui.Glyph{ui.GlyphWorking, ui.GlyphWorking, ui.GlyphPad, ui.GlyphPad}

// argKeys are the members of a tool's JSON input that name what it works
// on, best first: the header shows the first one that is a string.
var argKeys = []string{"file_path", "path", "notebook_path", "command", "pattern", "query", "url", "description", "prompt", "skill"}

// cardElement is the card of one item.
func (t *transcript) cardElement(e *entry) *widget.Element {
	st := t.st
	it := e.item
	col := widget.Col(t.cardHeader(e))
	if it.State == harness.ItemFailed && it.Err != "" && !e.expanded {
		col.Children = append(col.Children, t.cardLine(firstLine(it.Err), st.err))
	}
	// The image a codex imageView looked at is drawn under its header,
	// open or closed, once it has been looked at.
	if isImageView(it) && it.State == harness.ItemDone && len(e.images) > 0 {
		img := t.imageElement(e.images[0], screen.Style{})
		img.Pad = widget.Insets{Left: 4}
		col.Children = append(col.Children, img)
	}
	if e.expanded {
		if body := t.cardBody(e); body != nil {
			body.Pad = widget.Insets{Left: 4}
			col.Children = append(col.Children, body)
		}
	}
	return col
}

// cardHeader is the header line: open mark, state, tool, argument and
// duration. Its key is the item's with "/h": a click on it opens or closes
// the card.
func (t *transcript) cardHeader(e *entry) *widget.Element {
	st := t.st
	it := e.item
	open := ui.GlyphRight
	if e.expanded {
		open = ui.GlyphDown
	}
	glyph, gstyle := t.stateGlyph(it.State)
	tool, arg := cardTitle(it)
	name := widget.Label(tool, st.strong)
	argEl := widget.Label(arg, st.muted)
	argEl.W = widget.Fill(1)
	name.Pad = widget.Insets{Right: 1}
	children := []*widget.Element{st.markCol(st.theme.Glyph(open), st.muted, screen.Style{}), st.markCol(glyph, gstyle, screen.Style{}), name, argEl}
	if tail := t.cardTail(e); tail != "" {
		end := widget.Label(tail, st.muted)
		end.Pad = widget.Insets{Left: 1}
		children = append(children, end)
	}
	row := widget.RowOf(children...)
	row.Key = it.ID + keyHeader
	row.Animating = it.State == harness.ItemRunning
	return row
}

// stateGlyph is the mark of an item's state and its style.
func (t *transcript) stateGlyph(s harness.ItemState) (string, screen.Style) {
	st := t.st
	switch s {
	case harness.ItemRunning:
		return st.theme.Glyph(spinner[t.frame%len(spinner)]), st.accent
	case harness.ItemDone:
		return st.theme.Glyph(ui.GlyphDone), st.accent
	case harness.ItemFailed:
		return st.theme.Glyph(ui.GlyphFailed), st.err
	case harness.ItemDeclined:
		return st.theme.Glyph(ui.GlyphFailed), st.warning
	}
	return st.theme.Glyph(ui.GlyphIdle), st.warning
}

// cardTail is what the header says after the argument: the word of an
// interrupted, declined or failed item, the exit code of a failed command,
// and the duration, or the time a running item has run so far.
func (t *transcript) cardTail(e *entry) string {
	it := e.item
	var parts []string
	switch it.State {
	case harness.ItemInterrupted:
		parts = append(parts, ui.AI("interrupted"))
	case harness.ItemDeclined:
		parts = append(parts, ui.AI("declined"))
	case harness.ItemFailed:
		if it.ExitCode != nil && *it.ExitCode != 0 {
			parts = append(parts, ui.AI("exit", strconv.Itoa(*it.ExitCode)))
		} else {
			parts = append(parts, ui.AI("failed"))
		}
	}
	d := it.Duration
	if it.State == harness.ItemRunning {
		// The host's start of the item, when it gave one: a view that
		// attached while the item ran saw it first only then.
		since := it.Started
		if since.IsZero() {
			since = e.since
		}
		if !since.IsZero() {
			d = max(d, t.now().Sub(since))
		}
	}
	if d > 0 {
		parts = append(parts, ui.AIDuration(d.Round(100*time.Millisecond)))
	}
	return strings.Join(parts, " ")
}

// cardTitle is the tool and the argument of an item's header.
func cardTitle(it harness.Item) (tool, arg string) {
	switch it.Type {
	case harness.ItemCommand:
		return ui.AI("tool-command"), firstLine(it.Command)
	case harness.ItemFileChange:
		if len(it.Files) == 0 {
			return ui.AI("tool-update"), ""
		}
		f := it.Files[0]
		switch {
		case f.MovePath != "":
			tool = ui.AI("tool-move")
		case f.Op == harness.FileAdd:
			tool = ui.AI("tool-add")
		case f.Op == harness.FileDelete:
			tool = ui.AI("tool-delete")
		default:
			tool = ui.AI("tool-update")
		}
		arg = f.Path
		if n := len(it.Files) - 1; n > 0 {
			arg += " " + ui.AI("more-files", strconv.Itoa(n))
		}
		return tool, arg
	case harness.ItemWebSearch:
		return ui.AI("tool-search"), firstLine(it.Query)
	case harness.ItemSubagent:
		name := ui.AI("tool-agent")
		if it.Agent != "" {
			name += " " + it.Agent
		}
		return name, firstLine(it.Text)
	case harness.ItemReasoning:
		return ui.AI("thinking"), firstLine(it.Text)
	case harness.ItemMCP:
		tool = it.Tool
		if it.Server != "" {
			tool = it.Server + "." + it.Tool
		}
		return tool, inputArg(it.Input)
	}
	return it.Tool, inputArg(it.Input)
}

// inputArg is the argument a header shows for a tool's JSON input: the
// first of argKeys that is a string, else the input on one line.
func inputArg(input string) string {
	if input == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(input), &m) == nil {
		for _, k := range argKeys {
			if s, ok := m[k].(string); ok && s != "" {
				return firstLine(s)
			}
		}
	}
	return firstLine(input)
}

// firstLine is the first line of s that is not blank, trimmed.
func firstLine(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			return t
		}
	}
	return ""
}

// cardLine is one line of text in a card, under the header.
func (t *transcript) cardLine(s string, style screen.Style) *widget.Element {
	l := widget.Label(s, style)
	l.Pad = widget.Insets{Left: 4}
	return l
}

// cardBody is the body of an open card; nil when the item has nothing more
// to show.
func (t *transcript) cardBody(e *entry) *widget.Element {
	st := t.st
	it := e.item
	var parts []*widget.Element
	add := func(text string, style screen.Style) {
		if strings.TrimSpace(text) == "" {
			return
		}
		shown, more := codeLines(text, bodyLines)
		parts = append(parts, widget.Text(widget.Span{Text: shown, Style: style}))
		if more > 0 {
			parts = append(parts, moreLines(more, st))
		}
	}
	output := func() {
		if out := t.outputElement(e); out != nil {
			parts = append(parts, out)
		}
	}
	switch it.Type {
	case harness.ItemCommand:
		parts = append(parts, t.commandElement(it.Command)...)
		output()
	case harness.ItemFileChange:
		parts = append(parts, t.diffElements(e)...)
	case harness.ItemReasoning:
		add(it.Text, st.comment)
	case harness.ItemWebSearch:
		add(it.Query, st.ink)
	case harness.ItemSubagent:
		add(it.Text, st.ink)
		add(it.Result, st.ink)
	default:
		add(prettyJSON(it.Input), st.muted)
		add(ansi.Strip(it.Result), st.ink)
		output()
	}
	add(it.Err, st.err)
	if len(parts) == 0 {
		return nil
	}
	return widget.Col(parts...)
}

// prettyJSON indents a JSON object for reading; anything else is returned
// as it is.
func prettyJSON(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return s
	}
	return string(b)
}
