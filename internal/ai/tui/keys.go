package tui

import (
	tea "charm.land/bubbletea/v2"

	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The list of every key, the one place that names them: the views show no
// key hints. f1 from anywhere, ? in a normal mode (vim.go), or /keys in
// the composer opens it over the whole view, and esc, q, ?, f1 or ctrl+c
// close it again, giving the keys back to what had them. It lists the
// keys by where they act: the modes, the composer in insert mode and in
// normal mode, the transcript and its folds, the search, the agents, the
// card of a question or an approval, the pickers and the palette, each
// key once in its group with what it does there (the "keys-" tables of
// ui.AIHints). The groups are set in as many columns as the width takes
// (at most keysMaxColumns, each at least keysMinColumn wide), balanced so
// the tallest is as short as it can be; when they are taller than the
// screen, j and k, up and down, ctrl+d and ctrl+u, pgup and pgdown, gg
// and G, home and end scroll them.

// keysMinColumn is the narrowest column of the list; keysMaxColumns the
// most columns, keysGap the cells between two.
const (
	keysMinColumn  = 32
	keysMaxColumns = 4
	keysGap        = 3
)

// keysView is the state of the open list: the first line shown, and the
// lines that were shown and could be at the last frame, for the keys that
// scroll it.
type keysView struct {
	top, shown, total int
}

// keyLineKind is what a line of the list is.
type keyLineKind uint8

const (
	keyLineKey  keyLineKind = iota // a key and what it does
	keyLineHead                    // the heading of a group
	keyLineSub                     // the heading of a part of a group
)

// keyLine is one line of the list: keyW is the cells the keys of its
// group take, the widest of them and two more, so that what they do
// starts in one column in each group.
type keyLine struct {
	kind       keyLineKind
	key, label string
	keyW       int
}

// keyGroups are the groups of the list, in order: the names of their
// headings and of their tables.
var keyGroups = []string{"modes", "insert", "normal", "transcript", "folds", "search", "agents", "questions", "pickers", "commands"}

// keyBlocks are the blocks of the list, in order: a group, or a part of
// one, which a column never splits. The keys of a block are its tables'
// in order.
func keyBlocks() [][]keyLine {
	block := func(head, sub string, tables ...[][2]string) []keyLine {
		var out []keyLine
		if head != "" {
			out = append(out, keyLine{kind: keyLineHead, label: head})
		}
		if sub != "" {
			out = append(out, keyLine{kind: keyLineSub, label: sub})
		}
		for _, hs := range tables {
			for _, h := range hs {
				out = append(out, keyLine{key: h[0], label: h[1]})
			}
		}
		return out
	}
	var blocks [][]keyLine
	for _, g := range keyGroups {
		blocks = append(blocks, block(ui.AI("keys-group", g), "", ui.AIHints("keys-"+g)))
	}
	// A block without a heading of its own goes on its group's.
	for i := 0; i < len(blocks); {
		j, w := i+1, 0
		for j < len(blocks) && blocks[j][0].kind != keyLineHead {
			j++
		}
		for _, b := range blocks[i:j] {
			for _, l := range b {
				if l.kind == keyLineKey {
					w = max(w, ui.Width(l.key)+2)
				}
			}
		}
		for _, b := range blocks[i:j] {
			for k := range b {
				b[k].keyW = w
			}
		}
		i = j
	}
	return blocks
}

// keyColumns sets blocks in at most n columns, in order, a blank line
// between two blocks of a column: the fewest lines the tallest column
// can have, found by trying each height from the tallest block's up.
func keyColumns(blocks [][]keyLine, n int) [][]keyLine {
	fill := func(h int) [][]keyLine {
		var cols [][]keyLine
		var cur []keyLine
		for _, b := range blocks {
			if len(cur) > 0 && len(cur)+1+len(b) > h {
				cols, cur = append(cols, cur), nil
			}
			if len(cur) > 0 {
				cur = append(cur, keyLine{kind: keyLineSub})
			}
			cur = append(cur, b...)
		}
		if len(cur) > 0 {
			cols = append(cols, cur)
		}
		return cols
	}
	h, total := 0, 0
	for _, b := range blocks {
		h = max(h, len(b))
		total += len(b) + 1
	}
	for ; h < total; h++ {
		if cols := fill(h); len(cols) <= n {
			return cols
		}
	}
	return fill(total)
}

// openKeys opens the list of every key.
func (m *Model) openKeys() {
	m.help, m.dirty = &keysView{}, true
}

// keysKey handles a key while the list is open: esc, q, ?, f1 and ctrl+c
// close it, j and k and the arrows, ctrl+d and ctrl+u, the pages, gg and
// G, home and end scroll it, and every other key does nothing.
func (m *Model) keysKey(act action, msg tea.KeyPressMsg) tea.Cmd {
	k := m.help
	page := max(k.shown-1, 1)
	keys := m.vim.keys + typed(msg)
	m.vim.keys = ""
	switch {
	case act == actInterrupt || act == actKeys || act == actQuit || keys == "q" || keys == "?":
		m.help = nil
	case act == actUp || keys == "k":
		k.top--
	case act == actDown || keys == "j":
		k.top++
	case act == actKillToStart:
		k.top -= max(page/2, 1)
	case act == actEOF:
		k.top += max(page/2, 1)
	case act == actPageUp:
		k.top -= page
	case act == actPageDown:
		k.top += page
	case act == actHome || keys == "gg":
		k.top = 0
	case act == actEnd || keys == "G":
		k.top = k.total
	case keys == "g":
		m.vim.keys = keys
		return nil
	default:
		return nil
	}
	if m.help != nil && k.shown > 0 {
		// within the lines of the last frame; before the first, the
		// frame brings it within them
		k.top = max(min(k.top, k.total-k.shown), 0)
	}
	m.dirty = true
	return nil
}

// element builds the list on a screen w wide and h high: as wide as the
// screen, and as high as the columns of the groups, or the screen when
// they are higher, then as many lines of them as
// fit from the first shown.
func (k *keysView) element(w, h int, st *styles) *widget.Element {
	col := widget.Col()
	col.Key = keyKeys
	col.Border = widget.BorderRounded
	col.BorderStyle = st.comment
	col.Title = ui.AI("keys-title")
	col.TitleStyle = st.strong
	col.Pad = widget.PadXY(1, 0)
	inner := max(w-4, 1)
	n := max(min((inner+keysGap)/(keysMinColumn+keysGap), keysMaxColumns), 1)
	cols := keyColumns(keyBlocks(), n)
	colW := max((inner-keysGap*(len(cols)-1))/len(cols), 1)

	k.total = 0
	for _, c := range cols {
		k.total = max(k.total, len(c))
	}
	k.shown = max(min(h-2, k.total), 1) // less the border
	col.W, col.H = widget.Fixed(w), widget.Fixed(k.shown+2)
	k.top = max(min(k.top, k.total-k.shown), 0)
	body := widget.Col()
	body.H = widget.Fill(1)
	for y := k.top; y < min(k.top+k.shown, k.total); y++ {
		row := widget.RowOf()
		row.Gap = keysGap
		row.H = widget.Fixed(1)
		for _, c := range cols {
			var l keyLine
			if y < len(c) {
				l = c[y]
			} else {
				l.kind = keyLineSub
			}
			cell := keyCell(l, min(l.keyW, colW/2), st)
			cell.W = widget.Fixed(colW)
			row.Children = append(row.Children, cell)
		}
		body.Children = append(body.Children, row)
	}
	col.Children = append(col.Children, body)
	return col
}

// keyCell is one line of a column: a heading in bold accent, the heading
// of a part in muted, or a key in bold strong,
// and what it does in ink, cut to the column.
func keyCell(l keyLine, keyW int, st *styles) *widget.Element {
	switch l.kind {
	case keyLineHead:
		s := st.accent
		s.Attrs |= screen.Bold
		el := widget.Label(l.label, s)
		el.Truncate = true
		return el
	case keyLineSub:
		el := widget.Label(l.label, st.muted)
		el.Truncate = true
		return el
	}
	ks := st.strong
	ks.Attrs |= screen.Bold
	key := widget.Label(l.key, ks)
	key.Truncate = true
	key.W = widget.Fixed(keyW)
	label := widget.Label(l.label, st.ink)
	label.Truncate = true
	label.W = widget.Fill(1)
	return widget.RowOf(key, label)
}
