package tui

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The command palette (section 8): a / typed into the empty composer, or
// : in normal mode (vim.go), opens it over the composer. It lists the
// view's own commands (viewCommands), then the commands the harness
// reported in its session info, those of a name the view takes left out,
// and keeps the rows whose name holds what follows the slash, in order
// (fuzzyRank). The composer keeps the keys that edit, so its text is the
// palette's filter; up and down, ctrl+p and ctrl+n move, tab completes the
// highlighted command into the text (paletteComplete), enter takes it, and
// esc closes the palette and keeps the text. A text that is no longer a
// slash and one word (a space starts the arguments) closes it too.
//
// A command that needs an argument (its hint is in angle brackets, as
// claude writes <model>) is inserted with a space after it, for the
// argument; every other command runs at once, through runText, exactly as
// typing it and enter does: the view's commands, and any other one sent
// to the harness as text. The palette follows the harness's list as it
// changes (claude's system/commands_changed, a switch of harness), since
// its rows are built from the session info whenever they are needed. A
// harness without slash commands, such as Codex, reports none, and only
// the view's are listed.
//
// The names, hints and descriptions of the harness are foreign text: each
// has its control characters dropped and is cut to a bound, and at most
// maxPaletteCommands of them are taken.

// The bounds of the harness's commands the palette takes, those its
// driver keeps (harness.CutCommands): a view may be of a host that kept
// more.
const (
	maxPaletteCommands = harness.MaxCommands
	maxCommandName     = harness.MaxCommandName
	maxCommandArgs     = harness.MaxCommandArgs
	maxCommandDesc     = harness.MaxCommandDesc
)

// paletteRows is the most rows the palette shows at once; it scrolls to
// keep the highlighted one in view.
const paletteRows = 8

// paletteMaxWidth bounds the width of the palette on a wide screen.
const paletteMaxWidth = 100

// palette is the state of the open palette: the highlighted row and the
// first row shown, both indexes into the rows of query, the filter they
// were found for.
type palette struct {
	sel, top int
	query    string
}

// paletteEntry is one command of the palette: name is what goes after the
// slash, label what the row shows of it (a harness's name may hold more
// than one word, such as "rea:trace (MCP)", whose first word is typed),
// args its argument hint and desc what it does.
type paletteEntry struct {
	name, label, args, desc string
	view                    bool // one of the view's own
}

// needsArgs reports whether the command needs an argument, which the
// palette leaves the user to type: its hint is in angle brackets.
func (e paletteEntry) needsArgs() bool { return strings.HasPrefix(e.args, "<") }

// paletteEntries are the view's commands, then up to maxPaletteCommands
// of the harness's, cleaned and cut, without the empty names, the names
// the view takes and the repeated ones.
func paletteEntries(cmds []harness.Command) []paletteEntry {
	var out []paletteEntry
	seen := map[string]bool{}
	for _, c := range viewCommands() {
		name := strings.TrimPrefix(c.name, "/")
		seen[name] = true
		out = append(out, paletteEntry{name: name, label: name, args: c.args, desc: c.desc, view: true})
	}
	taken := 0
	for _, c := range cmds {
		if taken == maxPaletteCommands {
			break
		}
		label := strings.TrimPrefix(foreignText(c.Name, maxCommandName), "/")
		f := strings.Fields(label)
		if len(f) == 0 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		taken++
		out = append(out, paletteEntry{name: f[0], label: label, args: foreignText(c.Args, maxCommandArgs), desc: foreignText(c.Description, maxCommandDesc)})
	}
	return out
}

// foreignText is the harness's text s made fit for a row: invalid UTF-8
// replaced, the control characters and the bidirectional controls dropped,
// the spaces around it trimmed, and cut to n bytes at a UTF-8 boundary.
func foreignText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "�"))
	return strings.TrimSpace(harness.CutUTF8(s, n))
}

// fuzzyRank reports whether every rune of q appears in name in order,
// ignoring case, and ranks the match, lower first: the name itself as
// typed (so that a completed name keeps its row highlighted, a name that
// differs from it in case only after it), a prefix, then a run
// of q elsewhere by how early it starts, then the scattered ones by how
// short a stretch of name they span. An empty q matches every name alike.
func fuzzyRank(name, q string) (int, bool) {
	if q == "" {
		return 0, true
	}
	n, l := []rune(strings.ToLower(name)), []rune(strings.ToLower(q))
	if name == q {
		return -1, true
	}
	if i := strings.Index(string(n), string(l)); i == 0 {
		return 0, true
	} else if i > 0 {
		return 1<<20 + len([]rune(string(n)[:i])), true
	}
	first, j := -1, 0
	for i, r := range n {
		if r != l[j] {
			continue
		}
		if first < 0 {
			first = i
		}
		if j++; j == len(l) {
			return 2<<20 + i - first, true
		}
	}
	return 0, false
}

// filterPalette keeps the entries whose name matches q, best first; equal
// ranks keep their order, so the view's commands come before the
// harness's.
func filterPalette(entries []paletteEntry, q string) []paletteEntry {
	type ranked struct {
		e    paletteEntry
		rank int
	}
	var rs []ranked
	for _, e := range entries {
		if r, ok := fuzzyRank(e.name, q); ok {
			rs = append(rs, ranked{e, r})
		}
	}
	slices.SortStableFunc(rs, func(a, b ranked) int { return cmp.Compare(a.rank, b.rank) })
	out := make([]paletteEntry, len(rs))
	for i, r := range rs {
		out[i] = r.e
	}
	return out
}

// paletteText reports whether the composer's text s keeps the palette
// open, and returns its filter: a slash and one word, nothing else. A chip
// closes it: a message with images goes to the harness as it is (the send
// of composerKey), and the palette would take the chip's rune for text.
func paletteText(s string) (string, bool) {
	q, ok := strings.CutPrefix(s, "/")
	if !ok || strings.IndexFunc(q, func(r rune) bool { return unicode.IsSpace(r) || isChip(r) }) >= 0 {
		return "", false
	}
	return q, true
}

// paletteRowsNow are the rows of the open palette: the commands of the
// view and of the harness the conversation runs on now, matching the
// composer's text.
func (m *Model) paletteRowsNow() []paletteEntry {
	q, _ := paletteText(m.comp.s)
	return filterPalette(paletteEntries(m.st.Session.Commands), q)
}

// syncPalette closes the palette when the composer's text no longer keeps
// it open, and brings the highlight back to the first row when the filter
// changed; the highlight stays within the rows.
func (m *Model) syncPalette() {
	p := m.pal
	if p == nil {
		return
	}
	q, ok := paletteText(m.comp.s)
	if !ok {
		m.pal = nil
		return
	}
	if q != p.query {
		p.query, p.sel, p.top = q, 0, 0
	}
	p.sel = max(min(p.sel, len(m.paletteRowsNow())-1), 0)
}

// paletteKey handles a key the palette takes.
func (m *Model) paletteKey(act action) tea.Cmd {
	p := m.pal
	m.dirty = true
	n := len(m.paletteRowsNow())
	p.sel = max(min(p.sel, n-1), 0)
	switch act {
	case actUp:
		p.move(-1, n)
	case actDown:
		p.move(1, n)
	case actTab:
		return m.paletteComplete(p.sel)
	case actSend:
		return m.paletteChoose(p.sel)
	case actInterrupt, actQuit:
		m.pal = nil
		if m.vim.stash != nil {
			// A command line of : given up: the draft comes back.
			m.restoreDraft()
		}
	}
	return nil
}

// fit brings the highlight and the first row shown back within the rows
// as they are now, rows of which n are shown, and the highlight into view:
// the rows change under an open palette when the harness's list does
// (claude's system/commands_changed), the filter staying the same. With
// no row both are 0.
func (p *palette) fit(rows, n int) {
	p.sel = max(min(p.sel, rows-1), 0)
	if n <= 0 {
		p.top = 0
		return
	}
	p.top = max(min(p.top, p.sel), p.sel-n+1, 0)
	p.top = min(p.top, max(rows-n, 0))
}

// move moves the highlight by d rows, round the ends of n rows.
func (p *palette) move(d, n int) {
	if n == 0 {
		return
	}
	p.sel = (p.sel + d + n) % n
}

// paletteComplete puts the name of row i in the composer in place of what
// was typed, as a shell completes a word, and runs nothing. A command that
// needs an argument gets the space after it too, which closes the palette
// for the argument to be typed; any other keeps the palette open on its
// row, its name ranking first (fuzzyRank), for enter to run it or a space
// to start its arguments; the cursor goes after it. The draft stays the
// same (composer.Replace). With no row there the text stays as it is.
func (m *Model) paletteComplete(i int) tea.Cmd {
	rows := m.paletteRowsNow()
	if i < 0 || i >= len(rows) {
		return nil
	}
	text := "/" + rows[i].name
	if rows[i].needsArgs() {
		text += " "
	}
	m.edited()
	m.comp.Replace(text)
	return m.composerChanged()
}

// paletteChoose takes row i: a command that needs an argument is inserted
// for it, any other runs as if typed. With no row there, the text runs as
// typed, as enter would without the palette. Either changes or sends the
// draft, as enter on the composer does: a card that comes now is guarded
// (card.guard). A command line of : gives the draft it put aside back once
// its command has run.
func (m *Model) paletteChoose(i int) tea.Cmd {
	rows := m.paletteRowsNow()
	m.pal = nil
	m.dirty = true
	m.edited()
	text := m.comp.Text()
	if i >= 0 && i < len(rows) {
		text = "/" + rows[i].name
		if rows[i].needsArgs() {
			m.comp.Replace(text + " ")
			return m.composerChanged()
		}
	}
	// What is sent comes back should its send fail (putBack): the text as
	// typed, or the command of the row chosen in its place, not the filter
	// typed to find it.
	sent := m.comp.snap()
	if i >= 0 && i < len(rows) {
		sent = draftSnap{s: text, cur: len(text)}
	}
	m.outgoing = &sent
	m.comp.Reset()
	cmd := m.runText(text, harness.Queue)
	m.outgoing = nil
	if m.comp.Empty() {
		m.restoreDraft()
	}
	return cmd
}

// paletteRowOf returns the index of the row a key of the hit map names.
func paletteRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyPaletteRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// paletteOverlay is the palette over the composer: as wide as the
// composer's box (at most paletteMaxWidth), its bottom on the row above
// the box, as many rows as fit above it up to paletteRows. The box is
// where the frame before put it, or at the bottom before any (render
// paints again when it moved).
func (m *Model) paletteOverlay() widget.Overlay {
	st := m.styles
	box := m.composerBox()
	rows := m.paletteRowsNow()
	p := m.pal
	n := min(len(rows), paletteRows, max(box.Y-2, 1))
	p.fit(len(rows), n)
	nameW := 0
	for _, r := range rows[p.top : p.top+n] {
		nameW = max(nameW, ui.Width(r.label)+1+ui.Width(r.args)+min(len(r.args), 1))
	}
	// The usage takes at most half of the row inside the border, after the
	// highlight bar, and never more than 40 cells; what it does takes the
	// rest.
	width := max(min(box.W, paletteMaxWidth), 1)
	nameW = max(min(nameW, 40, (width-2-2)/2), 1)
	col := widget.Col()
	for i := p.top; i < p.top+n; i++ {
		col.Children = append(col.Children, m.paletteRow(i, rows[i], nameW))
	}
	if n == 0 {
		col.Children = append(col.Children, line(padded(widget.Label(ui.AI("palette-none"), st.muted))))
	}
	h := len(col.Children) + 2
	col.Key = keyPalette
	col.Border = widget.BorderRounded
	col.BorderStyle = st.comment
	col.W = widget.Fixed(width)
	col.H = widget.Fixed(h)
	// PlaceAt hangs the overlay below its anchor's row: one row above
	// the palette's top puts its bottom right above the box.
	return widget.Overlay{El: col, Place: widget.PlaceAt, X: box.X, Y: box.Y - h - 1, Modal: true}
}

// paletteRow is row i of the palette: the highlight bar, the command as
// it is typed (its name with its slash, then its argument hint), then what
// it does, cut to the row.
func (m *Model) paletteRow(i int, e paletteEntry, nameW int) *widget.Element {
	st := m.styles
	on := i == m.pal.sel
	bar, name := " ", st.ink
	if on {
		bar, name = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	// The command as it is typed: its name, then its arguments.
	usage := []widget.Span{{Text: "/" + e.label, Style: name}}
	if e.args != "" {
		usage = append(usage, widget.Span{Text: " " + e.args, Style: st.comment})
	}
	label := widget.Text(usage...)
	label.Truncate = true
	label.W = widget.Fixed(nameW + 1)
	desc := widget.Text(widget.Span{Text: e.desc, Style: st.muted})
	desc.Truncate = true
	desc.W = widget.Fill(1)
	desc.Pad = widget.Insets{Left: 1, Right: 1}
	row := widget.RowOf(lead, label, desc)
	st.selectRow(row, on)
	row.Key = keyPaletteRow + strconv.Itoa(i)
	return row
}

// padded is a line of a menu that is no row: it starts where the rows'
// text does, after the highlight bar.
func padded(e *widget.Element) *widget.Element {
	e.Pad = widget.Insets{Left: 2, Right: 1}
	return e
}
