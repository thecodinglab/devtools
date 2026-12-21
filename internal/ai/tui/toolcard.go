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
// mark when a turn's end interrupted it), the tool, its argument, the
// lines the diffs of a file change add and remove, and how long it ran,
// and below it, once opened with a click or the line cursor, its body:
// the command highlighted as Bash and its output with its colours in a
// capped panel (output.go), the diff of every file in a capped panel
// (diff.go), the arguments and the result, at most bodyLines lines of
// each of those, a muted line saying how many more there are. e on the
// card, or a click on such a line, shows the body whole: the panels as
// high as what they hold, and every line (transcript.showWhole). A failed
// card shows its error under the header even when closed, and one whose
// item the connection to a remote host cut to fit (conv.State.Cut) says
// so under it; e or a click on that line reads the item whole
// (Model.loadWhole) once it no longer runs. Every card but an agent's is
// a step of its turn, folded away once the turn has ended (fold.go).

// toolColumn is the cells of the tool's column in a card's header, its
// gap after it included: the tools of six letters and less (Run, Edit,
// Search) take it all, and their arguments line up.
const toolColumn = 7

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

// cardElement is the card of one item: the header with the item's state
// on the rail, then what the card shows, the rail going on beside it.
func (t *transcript) cardElement(e *entry) *widget.Element {
	st := t.st
	it := e.item
	var rest []*widget.Element
	if it.State == harness.ItemFailed && it.Err != "" && !e.expanded {
		rest = append(rest, t.cardLine(firstLine(it.Err), st.err))
	}
	// The image a codex imageView looked at is drawn under its header,
	// open or closed, once it has been looked at.
	if isImageView(it) && it.State == harness.ItemDone && len(e.images) > 0 {
		img := t.imageElement(e.images[0], screen.Style{})
		img.Pad = widget.Insets{Left: 2}
		rest = append(rest, img)
	}
	if e.expanded {
		if body := t.cardBody(e); body != nil {
			body.Pad = widget.Insets{Left: 2}
			rest = append(rest, body)
		}
	}
	if e.cut || e.loading {
		// The connection cut the item to fit: the card says so, open or
		// closed, and a click on the line reads the item whole.
		text := ui.AI("item-cut")
		if e.loading {
			text = ui.AI("item-loading")
		}
		l := t.cardLine(st.theme.Glyph(ui.GlyphEllipsis)+" "+text, st.muted)
		l.Key = it.ID + keyMore + keyMoreCut
		rest = append(rest, l)
	}
	if l := t.agentLast(e); l != nil {
		rest = append([]*widget.Element{l}, rest...)
	}
	header := t.cardHeader(e)
	if len(rest) == 0 {
		return widget.Col(header) // the transcript keys the element by the item
	}
	under := widget.Col(rest...)
	under.W = widget.Fill(1)
	return widget.Col(header, widget.RowOf(st.railCol("", screen.Style{}, screen.Style{}, -1, false, e.down), under))
}

// cardHeader is the header line: the item's state on the rail, the tool,
// its argument and the open or closed mark right after them, then how it
// ended and how long it ran at the right end. Its key is the item's with
// "/h": a click on it, the state included, opens or closes the card.
func (t *transcript) cardHeader(e *entry) *widget.Element {
	st := t.st
	it := e.item
	open := ui.GlyphRight
	if e.expanded {
		open = ui.GlyphDown
	}
	glyph, gstyle, animates := t.cardLook(it)
	mark := disclosureMark(st.theme.Glyph(open), st)
	var children []*widget.Element
	if t.overview && it.Type == harness.ItemSubagent {
		// An agent of a workflow's overview: what the workflow called it,
		// then its type and its model.
		label := widget.Label(firstLine(it.Text), st.ink)
		meta := widget.Label(agentMeta(it, st.theme.Glyph(ui.GlyphPad)), st.comment)
		meta.Pad = widget.Insets{Left: 2}
		children = []*widget.Element{st.railCol(glyph, gstyle, screen.Style{}, 0, e.up, false), label, meta, mark, {W: widget.Fill(1)}}
	} else {
		tool, arg := cardTitle(it)
		// When the line is short the argument gives way first: the tool
		// keeps up to 24 cells and how it ended all of its own.
		name := widget.Label(tool, st.strong)
		name.Pad = widget.Insets{Right: 1}
		name.MinW = min(ui.Width(tool), 24) + 1
		if name.MinW < toolColumn && !t.narrow {
			// The arguments of the cards one under the other start in
			// one column, as in a log.
			name.W = widget.Fixed(toolColumn)
		}
		argEl := widget.Label(arg, st.ink)
		children = []*widget.Element{st.railCol(glyph, gstyle, screen.Style{}, 0, e.up, false), name, argEl, mark, {W: widget.Fill(1)}}
	}
	if extra := agentTail(it); extra != "" {
		// What an agent did so far, before how it ended, in comment
		// whatever its end.
		el := widget.Label(extra, st.comment)
		el.Pad = widget.Insets{Left: 2}
		el.MinW = ui.Width(extra) + 2
		children = append(children, el)
	}
	if spawnedID(it) != "" {
		if tail, style := t.childTail(it); tail != "" {
			end := widget.Label(tail, style)
			end.Pad = widget.Insets{Left: 2}
			end.MinW = ui.Width(tail) + 2
			children = append(children, end)
		}
	} else if tail := t.cardTail(e); tail != "" {
		style := st.comment
		if it.State == harness.ItemFailed || it.State == harness.ItemDeclined || it.State == harness.ItemInterrupted {
			_, style = t.stateGlyph(it.State)
		}
		end := widget.Label(tail, style)
		end.Pad = widget.Insets{Left: 2}
		end.MinW = ui.Width(tail) + 2
		children = append(children, end)
	}
	if t.canOpen(it) {
		children = append(children, openMark(it.ID, st))
	}
	row := widget.RowOf(children...)
	row.Key = it.ID + keyHeader
	row.Animating = animates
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

// cardTail is what the header says after the argument: the lines the
// diffs of a file change add and remove, the word of an interrupted,
// declined or failed item, the exit code of a failed command, and the
// duration, or the time a running item has run so far.
func (t *transcript) cardTail(e *entry) string {
	it := e.item
	var parts []string
	if add, del, ok := t.fileLines(it); ok {
		parts = append(parts, ui.AI("fold-lines", strconv.Itoa(add), strconv.Itoa(del)))
	}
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

// fileLines is the lines the diffs of a file_change item add and remove,
// all its files together, as its turn's fold line counts them (diffStat);
// ok is false for any other item and for one without a diff.
func (t *transcript) fileLines(it harness.Item) (add, del int, ok bool) {
	if it.Type != harness.ItemFileChange {
		return 0, 0, false
	}
	s, cached := t.diffStats[it.ID]
	if !cached || len(s.files) != len(it.Files) || !filesEqual(s.files, it.Files) {
		s = diffStat{lines: make([][2]int, len(it.Files))}
		for k, f := range it.Files {
			s.lines[k][0], s.lines[k][1] = diffLines(f.Diff)
		}
	}
	for k, f := range it.Files {
		add, del = add+s.lines[k][0], del+s.lines[k][1]
		ok = ok || f.Diff != ""
	}
	return add, del, ok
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
		switch {
		case it.Run.Kind == harness.AgentWorkflow:
			return ui.AI("tool-workflow"), firstLine(it.Text)
		case it.Run.Kind == harness.AgentThread && it.Tool != "" && it.Tool != toolSpawnAgent:
			// codex's other tools of its agents (wait, sendInput,
			// closeAgent) name what they do to the agent.
			return it.Tool, ui.AI("agent-title", it.Agent, firstLine(it.Text))
		}
		return ui.AI("tool-agent"), ui.AI("agent-title", it.Agent, firstLine(it.Text))
	case harness.ItemReasoning:
		return ui.AI("thinking"), firstLine(it.Text)
	case harness.ItemMCP:
		if isSpawn(it) {
			name, title, _ := spawnCall(it)
			return ui.AI("tool-agent"), ui.AI("agent-title", name, title)
		}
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
	l.Pad = widget.Insets{Left: 2}
	return l
}

// cardBody is the body of an open card, its parts capped unless the card
// is shown whole (entry.whole); nil when the item has nothing more to
// show.
func (t *transcript) cardBody(e *entry) *widget.Element {
	st := t.st
	it := e.item
	var parts []*widget.Element
	limit := bodyLines
	if e.whole {
		limit = -1
	}
	add := func(text string, style screen.Style) {
		if strings.TrimSpace(text) == "" {
			return
		}
		shown, more := codeLines(text, limit)
		parts = append(parts, widget.Text(widget.Span{Text: shown, Style: style}))
		if more > 0 {
			parts = append(parts, cardMore(it.ID, itoa(len(parts)), more, st))
		}
	}
	output := func() {
		if out := t.outputElement(e); out != nil {
			parts = append(parts, out)
		}
	}
	switch it.Type {
	case harness.ItemCommand:
		parts = append(parts, t.commandElement(e)...)
		output()
	case harness.ItemFileChange:
		parts = append(parts, t.diffElements(e)...)
	case harness.ItemReasoning:
		add(it.Text, st.comment)
	case harness.ItemWebSearch:
		add(it.Query, st.ink)
	case harness.ItemSubagent:
		// The prompt the agent was given and what it returned; the
		// arguments of the call (a workflow's script) are not shown.
		add(agentPrompt(it), st.muted)
		add(ansi.Strip(it.Result), st.ink)
	case harness.ItemMCP:
		if spawnedID(it) != "" {
			// The prompt of the child; its ref, which the call answers
			// with, is the model's.
			_, _, prompt := spawnCall(it)
			add(prompt, st.muted)
			break
		}
		add(prettyJSON(it.Input), st.muted)
		add(ansi.Strip(it.Result), st.ink)
		output()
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

// disclosureMark is the open or closed mark of a card's header, one cell
// after the argument. Like the marks of the rail it is drawn, not written,
// so neither a selection nor the search takes it.
func disclosureMark(glyph string, st *styles) *widget.Element {
	return &widget.Element{
		W:       widget.Fixed(3),
		MinW:    3,
		Measure: func(int) int { return 1 },
		Draw: func(c *screen.Canvas) {
			// Every cell is the element's to write (widget.Element.Draw):
			// the canvas is not cleared between frames, so a cell left
			// alone keeps what an earlier frame drew there, such as the
			// ground of the line cursor.
			w, h := c.Size()
			c.Fill(screen.Rect{W: w, H: h}, screen.Cell{S: " ", W: 1})
			widget.DrawText(c, 1, 0, w, glyph, st.comment, st.mode2027)
		},
	}
}

// toolSpawnAgent is codex's tool that spawns an agent: its card is the
// agent's, named as a claude Agent's is. A name, never shown.
var toolSpawnAgent = "spawnAgent"

// promptArg is the member of a claude Agent call's input that holds its
// prompt. A name, never shown.
var promptArg = "prompt"

// agentTail is what the header of a subagent's card says before how it
// ended: the tools its agent called, and that it runs in the background.
// A workflow's card says neither: its agents are counted in its view.
func agentTail(it harness.Item) string {
	if it.Type != harness.ItemSubagent || it.Run.Kind == harness.AgentWorkflow {
		return ""
	}
	var parts []string
	if it.Run.Tools > 0 {
		parts = append(parts, ui.AI("agent-tools", strconv.Itoa(it.Run.Tools)))
	}
	if it.Run.Background && it.State == harness.ItemRunning {
		parts = append(parts, ui.AI("agent-background"))
	}
	return strings.Join(parts, "  ")
}

// agentMeta is the type and the model of an agent of a workflow, the
// middle dot between them, each left out when not known.
func agentMeta(it harness.Item, dot string) string {
	var parts []string
	for _, p := range []string{it.Agent, it.Run.Model} {
		if p = firstLine(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " "+dot+" ")
}

// agentPrompt is the prompt of a subagent's card: the "prompt" of a
// claude Agent call's input, the text of a codex agent tool's call (its
// prompt); "" for a workflow, whose input is a script.
func agentPrompt(it harness.Item) string {
	if it.Run.Kind == harness.AgentWorkflow {
		return ""
	}
	if it.Input != "" {
		var in map[string]any
		if json.Unmarshal([]byte(it.Input), &in) == nil {
			if s, ok := in[promptArg].(string); ok {
				return s
			}
		}
	}
	if it.Run.Kind == harness.AgentThread {
		return it.Text
	}
	return ""
}

// canOpen reports whether the card of it opens the view of its agent: a
// subagent's card whose agent a harness reads (readable), in a view whose
// conversation reads agents (or an agent's view, which reads the agents
// below it), or the card of a spawn whose child the view can attach to.
func (t *transcript) canOpen(it harness.Item) bool {
	return t.agents && readable(it, t.below) || t.attach && spawnedID(it) != ""
}

// agentLast is the line under the header of a running subagent's card
// while it is closed: what its agent does now (Run.Last), in comment,
// under the argument; nil for any other card.
func (t *transcript) agentLast(e *entry) *widget.Element {
	it := e.item
	last := firstLine(it.Run.Last)
	if it.Type != harness.ItemSubagent || it.State != harness.ItemRunning || e.expanded || last == "" {
		return nil
	}
	pad := 0 // the label of an agent of a workflow's overview starts after the rail
	if !t.overview || it.Type != harness.ItemSubagent {
		tool, _ := cardTitle(it)
		pad = min(ui.Width(tool), 24) + 1
		if pad < toolColumn && !t.narrow {
			pad = toolColumn
		}
	}
	l := widget.Label(last, t.st.comment)
	l.Pad = widget.Insets{Left: pad}
	return l
}

// openMark is the affordance at the right end of the header of a card that
// opens the view of its agent, keyed by the item's id and keyOpen. Like
// the disclosure mark it is drawn, not written, so neither a selection nor
// the search takes it.
func openMark(id string, st *styles) *widget.Element {
	text := st.theme.Glyph(ui.GlyphPrompt) + " " + ui.AI("agent-open")
	w := ui.Width(text) + 2
	return &widget.Element{
		Key:     id + keyOpen,
		W:       widget.Fixed(w),
		MinW:    w,
		Measure: func(int) int { return 1 },
		Draw: func(c *screen.Canvas) {
			cw, ch := c.Size()
			c.Fill(screen.Rect{W: cw, H: ch}, screen.Cell{S: " ", W: 1}) // every cell, as disclosureMark's
			widget.DrawText(c, 2, 0, cw, text, st.accent, st.mode2027)
		},
	}
}
