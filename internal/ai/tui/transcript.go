package tui

import (
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The transcript: every item of the conversation, top to bottom, in a
// virtualized scroll view of widget that follows the bottom while a turn
// streams. Each item is an entry that keeps what the item draws from (its
// last snapshot, the markdown parse of a message, whether a card is open)
// and a version that grows with every change of any of it, which is the
// version of the item's element: widget lays an unchanged item out once
// per width and keeps its height for the scroll view.

// styles are the styles of the transcript in one theme. gen is mixed into
// every version, so a new theme lays everything out again.
type styles struct {
	theme  ui.Theme
	gen    uint64
	ground ui.Ground

	ink, strong, muted, comment, accent, warning, err screen.Style
	quote                                             screen.Style
	codeGround                                        screen.Style // the ground of a code block
	userGround                                        screen.Style // the ground of a user message

	// mode2027 is the painter's Mode2027, for the Draw functions that
	// write text themselves (widget.DrawText); they read it as they draw,
	// since the layout cache keeps the elements they belong to.
	mode2027 bool
}

// newStyles makes the styles of theme t; gen tells them from those of the
// themes before.
func newStyles(t ui.Theme, gen uint64) *styles {
	role := func(r ui.Role) screen.Style { return widget.RoleStyle(t, r, ui.GroundNone) }
	st := &styles{
		theme: t, gen: gen << 32,
		ink: role(ui.RoleInk), strong: role(ui.RoleStrong), muted: role(ui.RoleMuted),
		comment: role(ui.RoleComment), accent: role(ui.RoleAccent), warning: role(ui.RoleWarning),
		err: role(ui.RoleError),
	}
	st.quote = st.comment
	st.quote.Attrs |= screen.Italic
	if t.HasGround(ui.GroundRaised) {
		st.codeGround = widget.RoleStyle(t, ui.RoleInk, ui.GroundRaised)
		st.userGround = st.codeGround
	}
	return st
}

// inlineCode is the style of inline code inside text of style cur.
func (st *styles) inlineCode(cur screen.Style) screen.Style {
	out := st.accent
	out.Bg = cur.Bg
	out.Attrs |= cur.Attrs &^ screen.Italic
	return out
}

// link is the style of a link to url inside text of style cur: underlined,
// in the accent colour, with the link for the terminal (OSC 8).
func (st *styles) link(cur screen.Style, url string) screen.Style {
	out := st.accent
	out.Bg = cur.Bg
	out.Attrs |= cur.Attrs
	out.Underline = 1
	out.Link = url
	return out
}

// heading is the style of a heading of level lv: the first in bold accent,
// the second in bold strong, the others in bold ink.
func (st *styles) heading(lv int) screen.Style {
	out := st.ink
	switch lv {
	case 1:
		out = st.accent
	case 2:
		out = st.strong
	}
	out.Attrs |= screen.Bold
	return out
}

// entry is what the transcript keeps of one item.
type entry struct {
	item     harness.Item
	ver      uint64    // the version of the item's element; grows with every change
	md       *mdDoc    // the parse of an agent message
	expanded bool      // a card shows its body
	since    time.Time // when the item was first seen running
	el       *widget.Element
	elVer    uint64 // the version el was built at
}

// transcript holds the entries of the items of a conversation and is the
// widget.Items of its scroll view.
//
// The rows of the scroll view are the line about the omitted items, when
// there are any, then the items, with the divider of a switch of harness
// before the first item of each segment but the first held (section 5,
// step 5): it names the harness and the model taking over. The carried
// context is not drawn again; the items before the divider show it. A
// divider whose segment began before the first item held goes at the top,
// and one whose segment has no item yet goes at the bottom. The rows are
// worked out again whenever the items' count, the omitted count or the
// segments change (sync); an item that changes in place leaves them as
// they are.
type transcript struct {
	items   []harness.Item // the items as the state has them, in order
	entries map[string]*entry
	omitted int // items dropped from the front of the state
	segs    []conv.Segment
	rows    []row // the rows of the scroll view, in order
	vers    uint64
	st      *styles
	now     func() time.Time
	frame   int // the spinner's frame
}

// row is one row of the transcript's scroll view: the line about the
// omitted items, an item (i into items), or the divider of a segment (i
// into segs).
type row struct {
	kind rowKind
	i    int
}

type rowKind uint8

const (
	rowItem rowKind = iota
	rowOmitted
	rowDivider
)

func newTranscript(st *styles, now func() time.Time) *transcript {
	return &transcript{entries: map[string]*entry{}, st: st, now: now}
}

// bump gives e a new version.
func (t *transcript) bump(e *entry) {
	t.vers++
	e.ver = t.vers
}

// sync takes the items of s: an entry is made for a new item and bumped
// for a changed one; the entries of items that are gone are dropped.
func (t *transcript) sync(s *conv.State) {
	t.items, t.omitted = s.Items, s.Omitted
	t.segs = slices.Clone(s.Segments)
	t.layoutRows()
	seen := make(map[string]bool, len(s.Items))
	for _, it := range s.Items {
		seen[it.ID] = true
		t.put(it)
	}
	for id, e := range t.entries {
		if !seen[id] {
			if e.md != nil {
				e.md.close()
			}
			delete(t.entries, id)
		}
	}
}

// put records the latest snapshot of one item.
func (t *transcript) put(it harness.Item) *entry {
	e := t.entries[it.ID]
	if e == nil {
		e = &entry{}
		t.entries[it.ID] = e
	} else if sameItem(e.item, it) {
		return e
	}
	if it.State == harness.ItemRunning && e.since.IsZero() {
		e.since = t.now()
	}
	e.item = it
	t.bump(e)
	return e
}

// sameItem reports whether two snapshots of an item draw the same.
func sameItem(a, b harness.Item) bool {
	return a.State == b.State && a.Text == b.Text && a.Output == b.Output && a.Command == b.Command &&
		a.Input == b.Input && a.Result == b.Result && a.Err == b.Err && a.Duration == b.Duration &&
		a.Tool == b.Tool && a.Query == b.Query && len(a.Files) == len(b.Files) && len(a.Steps) == len(b.Steps) &&
		filesEqual(a.Files, b.Files) && stepsEqual(a.Steps, b.Steps) && a.Agent == b.Agent && exitEqual(a.ExitCode, b.ExitCode)
}

func filesEqual(a, b []harness.File) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stepsEqual(a, b []harness.Step) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func exitEqual(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// restyle moves every entry to the styles st: each is built again.
func (t *transcript) restyle(st *styles) {
	t.st = st
	for _, e := range t.entries {
		t.bump(e)
	}
}

// tick moves the spinner on and bumps the entries that animate: the cards
// of running items, whose spinner and elapsed time change. It reports
// whether any did.
func (t *transcript) tick() bool {
	t.frame++
	any := false
	for _, e := range t.entries {
		if e.item.State == harness.ItemRunning && isCard(e.item.Type) {
			t.bump(e)
			any = true
		}
	}
	return any
}

// running reports whether an item is running.
func (t *transcript) running() bool {
	for _, it := range t.items {
		if it.State == harness.ItemRunning {
			return true
		}
	}
	return false
}

// close frees what the entries hold outside Go memory: the Docs of
// streaming code blocks.
func (t *transcript) close() {
	for _, e := range t.entries {
		if e.md != nil {
			e.md.close()
		}
	}
}

// layoutRows works the rows out from the items, the omitted count and the
// segments. The first segment held starts the transcript and has no
// divider; when MaxSegments dropped older ones, the switch to it loses its
// divider too, which is a thousand switches back.
func (t *transcript) layoutRows() {
	t.rows = t.rows[:0]
	if t.omitted > 0 {
		t.rows = append(t.rows, row{kind: rowOmitted})
	}
	s := 1
	for i := range t.items {
		for ; s < len(t.segs) && t.segs[s].AtItem-t.omitted <= i; s++ {
			t.rows = append(t.rows, row{kind: rowDivider, i: s})
		}
		t.rows = append(t.rows, row{kind: rowItem, i: i})
	}
	for ; s < len(t.segs); s++ {
		t.rows = append(t.rows, row{kind: rowDivider, i: s})
	}
}

// Len, Key, Version and Element make transcript a widget.Items, one row
// each.
func (t *transcript) Len() int { return len(t.rows) }

func (t *transcript) Key(i int) string {
	r := t.rows[i]
	switch r.kind {
	case rowOmitted:
		return keyOmitted
	case rowDivider:
		return t.dividerKey(r.i)
	}
	return t.items[r.i].ID
}

// dividerKey is the key of the divider of segment s: the item it goes
// before, and how many segments before it begin at that item too. Its
// version is a hash of its label, so a key that names another divider
// after older segments were dropped is laid out again.
func (t *transcript) dividerKey(s int) string {
	n := 0
	for j := s - 1; j >= 0 && t.segs[j].AtItem == t.segs[s].AtItem; j-- {
		n++
	}
	return keyDivider + strconv.Itoa(t.segs[s].AtItem) + "/" + strconv.Itoa(n)
}

// dividerLabel is the label of the divider of segment s.
func (t *transcript) dividerLabel(s int) string {
	return ui.AI("switched", string(t.segs[s].Harness), t.segs[s].Model)
}

func (t *transcript) Version(i int) uint64 {
	r := t.rows[i]
	switch r.kind {
	case rowOmitted:
		return uint64(t.omitted)<<1 | 1 ^ t.st.gen
	case rowDivider:
		h := fnv.New64a()
		h.Write([]byte(t.dividerLabel(r.i)))
		return h.Sum64() | 1 ^ t.st.gen
	}
	if e := t.entries[t.items[r.i].ID]; e != nil {
		return e.ver ^ t.st.gen
	}
	return 1
}

func (t *transcript) Element(i int) *widget.Element {
	r := t.rows[i]
	switch r.kind {
	case rowOmitted:
		el := widget.Label(ui.AI("omitted", strconv.Itoa(t.omitted)), t.st.muted)
		el.Key, el.Version = keyOmitted, t.Version(i)
		return el
	case rowDivider:
		el := t.dividerElement(t.dividerLabel(r.i))
		el.Key, el.Version = t.Key(i), t.Version(i)
		return el
	}
	it := t.items[r.i]
	e := t.entries[it.ID]
	if e == nil {
		e = t.put(it)
	}
	if e.el == nil || e.elVer != e.ver {
		e.el = t.build(e)
		e.elVer = e.ver
	}
	e.el.Key, e.el.Version = it.ID, t.Version(i)
	return e.el
}

// build makes the element of one item.
func (t *transcript) build(e *entry) *widget.Element {
	it := e.item
	switch it.Type {
	case harness.ItemUser:
		return t.userElement(it)
	case harness.ItemAgent:
		return t.agentElement(e)
	case harness.ItemCompaction:
		return t.dividerElement(ui.AI("compacted"))
	case harness.ItemPlan:
		return t.planElement(it)
	}
	return t.cardElement(e)
}

// gutter is the column of the mark before a message: two cells.
func gutter(glyph string, st screen.Style) *widget.Element {
	g := widget.Label(glyph, st)
	g.W = widget.Fixed(2)
	return g
}

// userElement is a message of the user: the prompt mark and the text as
// it was typed, on the raised ground where the theme has one.
func (t *transcript) userElement(it harness.Item) *widget.Element {
	st := t.st
	text := widget.Text(widget.Span{Text: strings.TrimRight(it.Text, "\n"), Style: st.ink})
	text.W = widget.Fill(1)
	row := widget.RowOf(gutter(st.theme.Glyph(ui.GlyphPrompt), st.muted), text)
	row.Style = st.userGround
	row.Pad = widget.Insets{Top: 1}
	return row
}

// agentElement is a message of the agent: its mark and its markdown, a
// block per element.
func (t *transcript) agentElement(e *entry) *widget.Element {
	st := t.st
	if e.md == nil {
		e.md = &mdDoc{}
	}
	e.md.update(e.item.Text, e.item.State != "" && e.item.State != harness.ItemRunning)
	body := widget.Col(e.md.mdElements(e.item.ID, st)...)
	body.Gap = 1
	body.W = widget.Fill(1)
	mark := st.accent
	if e.item.State == harness.ItemRunning {
		mark = st.muted
	}
	row := widget.RowOf(gutter(st.theme.Glyph(ui.GlyphWorking), mark), body)
	row.Pad = widget.Insets{Top: 1}
	return row
}

// dividerElement is a line across the transcript with a label: what
// happened between two turns, such as a compaction.
func (t *transcript) dividerElement(label string) *widget.Element {
	st := t.st
	l := widget.Label(" "+label+" ", st.muted)
	left, right := ruleElement(st), ruleElement(st)
	left.W, right.W = widget.Fixed(2), widget.Fill(1)
	row := widget.RowOf(left, l, right)
	row.Pad = widget.Insets{Top: 1}
	return row
}

// planElement is a plan as a checklist: a tick for a step done, the
// working mark for the step in progress, the idle mark for the others.
func (t *transcript) planElement(it harness.Item) *widget.Element {
	st := t.st
	col := widget.Col(widget.Label(ui.AI("plan"), st.strong))
	for _, s := range it.Steps {
		glyph, style := ui.GlyphIdle, st.muted
		switch s.Status {
		case harness.StepCompleted:
			glyph, style = ui.GlyphDone, st.accent
		case harness.StepInProgress:
			glyph, style = ui.GlyphWorking, st.warning
		}
		text := widget.Text(inline(s.Text, st.ink, st)...)
		text.W = widget.Fill(1)
		col.Children = append(col.Children, widget.RowOf(gutter(st.theme.Glyph(glyph), style), text))
	}
	col.Pad = widget.Insets{Top: 1, Left: 2}
	return col
}

// isCard reports whether items of type tp are drawn as a card.
func isCard(tp harness.ItemType) bool {
	switch tp {
	case harness.ItemUser, harness.ItemAgent, harness.ItemCompaction, harness.ItemPlan:
		return false
	}
	return true
}

// lastCard returns the id of the last item drawn as a card, "" when there
// is none.
func (t *transcript) lastCard() string {
	for i := len(t.items) - 1; i >= 0; i-- {
		if isCard(t.items[i].Type) {
			return t.items[i].ID
		}
	}
	return ""
}

// toggle opens or closes the card of the item id.
func (t *transcript) toggle(id string) bool {
	e := t.entries[id]
	if e == nil || !isCard(e.item.Type) {
		return false
	}
	e.expanded = !e.expanded
	t.bump(e)
	return true
}

func itoa(n int) string { return strconv.Itoa(n) }
