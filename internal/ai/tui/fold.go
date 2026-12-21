package tui

import (
	"hash/fnv"
	"path"
	"slices"
	"strconv"
	"strings"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// Results first: a turn shows what it came to, and folds away how it got
// there. Once a turn has ended, the transcript shows its message of the
// user, one fold line under it, the cards of its subagents and workflows
// (one line each, the way into their views), and its result: the final
// answer (the agent messages of PhaseFinal), else, for a turn cut short,
// its last message of the agent, and for a turn without one its last item
// (a failed command, which a view attached later sees as well) unless the
// row of its error says what it came to. Everything else of the turn (the
// tool cards, the commands, the file changes, the reasoning, the plans
// and the commentary between the tools) is a step, hidden in the fold.
// The fold line says how many steps there are and the names of the files
// the turn changed; a turn without steps has none. The row of a failed
// turn stays, whatever it follows.
//
// While a turn runs, its fold line is the line of its activity: the
// spinner and what runs now, as the status bar says it (itemActivity),
// leaving out the cards of its agents, which show what their agents do on
// a line of their own; its newest message of the agent streams under
// them. When the turn ends it folds as above. Questions and approvals
// wait in their card over the composer, never in a fold.
//
// A fold opens and closes per turn: a click on its line, ctrl+o for the
// newest turn, the line cursor's toggle on the fold line or the turn's
// message or result, zo, zc, za, zR and zM there (select.go), and the
// search, which opens the fold of the item its current match lies in.
// toggleFold, toggleFoldAt, openFolds and closeFolds are what keys bind
// to. An open fold shows every item of its turn as the transcript always
// did, in order. Whether a fold is open is kept by the turn's key, so it
// outlives a redraw or a resize; a new turn starts folded. The items of a
// turn are told by their turn's id; items without one go on the turn of
// the message of the user before them (sameTurn), whose key is anonTurn
// and that message's id. The overview of a workflow is no transcript and
// has no folds.

// anonTurn starts the key of a turn whose items have no turn id, before
// the id of the message of the user that opened it. A name, never shown.
const anonTurn = "@"

// foldFiles is the most names of changed files a fold line shows; the
// others are counted.
const foldFiles = 3

// itemFold is the item type the fold line of a turn stands as on the rail
// (linkRail): an item only the view makes, never a harness. A name, never
// shown.
const itemFold harness.ItemType = "devtools-fold"

// turnGroup is one turn of the transcript, and its fold.
type turnGroup struct {
	key  string // the turn's id, or anonTurn and the id of the message that opened it
	turn string // the turn's id, "" for a turn without one
	// head is the index (into items) of the turn's first message of the
	// user, which the fold line goes under; -1 when none is held, and
	// the line goes before the turn's first item, first.
	head, first int
	steps       int      // the items the fold hides while it is closed
	files       []string // the base names of the files the turn changed, in order
	running     bool
	activity    string // what the turn does now, while it runs
	up, down    bool   // the rail joins the fold line to the row above, and goes on below it
}

// folded reports whether g has a fold line: it has steps, or it runs.
func (g *turnGroup) folded() bool { return g.steps > 0 || g.running }

// groupTurns works the turns of the items out: their keys, the steps of
// each, the items that are steps (t.step), and the files, the running and
// the activity of each turn.
func (t *transcript) groupTurns() {
	t.groups = t.groups[:0]
	if t.groupOf == nil {
		t.groupOf, t.groupIdx, t.step = map[string]int{}, map[string]int{}, map[string]bool{}
	}
	clear(t.groupOf)
	clear(t.groupIdx)
	clear(t.step)
	if t.overview {
		return
	}
	prev := -1
	for i, it := range t.items {
		key := it.Turn
		if key == "" {
			switch {
			case it.Type == harness.ItemUser:
				key = anonTurn + it.ID
			case prev >= 0:
				key = t.groups[prev].key
			default:
				continue // before every turn: always shown
			}
		}
		g, ok := t.groupIdx[key]
		if !ok {
			g = len(t.groups)
			t.groupIdx[key] = g
			t.groups = append(t.groups, turnGroup{key: key, turn: it.Turn, head: -1, first: i})
		}
		t.groupOf[it.ID] = g
		if it.Type == harness.ItemUser && t.groups[g].head < 0 {
			t.groups[g].head = i
		}
		prev = g
	}
	if len(t.groups) == 0 {
		return
	}
	// The members of each turn, in order.
	members := make([][]int, len(t.groups))
	for i, it := range t.items {
		if g, ok := t.groupOf[it.ID]; ok {
			members[g] = append(members[g], i)
		}
	}
	for gi := range t.groups {
		t.classify(gi, members[gi], gi == len(t.groups)-1)
	}
}

// classify sets the steps, the files, the running and the activity of
// turn gi, whose items are members; last says it is the newest turn.
func (t *transcript) classify(gi int, members []int, last bool) {
	g := &t.groups[gi]
	// A turn runs while the state says so; one without an id while the
	// conversation works and it is the newest (an agent's view, which
	// names no turn); any turn while an item of it runs, but an agent
	// left running in the background after its turn ended.
	g.running = g.turn != "" && g.turn == t.turn || g.turn == "" && last && t.turn == "" && t.working
	final, newest := false, -1
	for _, i := range members {
		it := t.items[i]
		if it.State == harness.ItemRunning && !(it.Type == harness.ItemSubagent && it.Run.Background) {
			g.running = true
		}
		if it.Type == harness.ItemAgent {
			final = final || it.Phase == harness.PhaseFinal
			newest = i
		}
	}
	// A turn that ended without a message of the agent (it failed, or
	// was cut short, before one) has its last item for its result: what
	// it came to is what it did last, a failed command say, which a view
	// attached after the turn ended sees too. The row of its error, when
	// the view saw it fail, says it instead.
	tail := -1
	if !g.running && newest < 0 && !t.failed(g.turn) {
		for k := len(members) - 1; k >= 0 && tail < 0; k-- {
			if t.items[members[k]].Type != harness.ItemUser {
				tail = members[k]
			}
		}
	}
	var seen map[string]bool
	for _, i := range members {
		it := t.items[i]
		if it.State == harness.ItemDone {
			for _, f := range it.Files {
				if !seen[f.Path] {
					if seen == nil {
						seen = map[string]bool{}
					}
					seen[f.Path] = true
					g.files = append(g.files, path.Base(f.Path))
				}
			}
		}
		if i == tail || t.isResult(it, i, g.running, final, newest) {
			continue
		}
		t.step[it.ID] = true
		g.steps++
	}
	if g.running {
		// The card of an agent shows what it does on a line of its own,
		// and is not said again.
		g.activity = ui.AI("activity-thinking")
		for k := len(members) - 1; k >= 0; k-- {
			it := t.items[members[k]]
			if (it.Type == harness.ItemSubagent || isSpawn(it)) && !t.step[it.ID] {
				continue
			}
			if a, ok := itemActivity(it); ok {
				g.activity = a
				break
			}
		}
	}
}

// isResult reports whether item it, at index i of a turn that runs or has
// ended, is shown while the turn's fold is closed: a message of the user,
// a divider, the card of a subagent, a workflow or a spawned conversation
// (spawned.go), and the turn's result:
// while it runs its newest message of the agent; once it ended its final
// answer (the messages of PhaseFinal, when it has any: final), else its
// last message (newest).
func (t *transcript) isResult(it harness.Item, i int, running, final bool, newest int) bool {
	switch it.Type {
	case harness.ItemUser, harness.ItemCompaction, itemPhase:
		return true
	case harness.ItemSubagent:
		// codex's other tools of its agents (wait, sendInput, closeAgent)
		// are steps; the card that spawned the agent opens it.
		return it.Run.Kind != harness.AgentThread || it.Tool == "" || it.Tool == toolSpawnAgent
	case harness.ItemMCP:
		return isSpawn(it)
	case harness.ItemAgent:
		if running || !final {
			return i == newest
		}
		return it.Phase == harness.PhaseFinal
	}
	return false
}

// failed reports whether the transcript has the row of the error of turn
// id, which the view saw fail.
func (t *transcript) failed(id string) bool {
	return id != "" && slices.ContainsFunc(t.fails, func(f turnFail) bool { return f.turn == id })
}

// foldSame reports whether two snapshots of an item count the same for
// the fold of their turn (classify): the same turn, type, state, phase
// and kind of agent, the same files, and the same activity.
func foldSame(a, b harness.Item) bool {
	if a.Turn != b.Turn || a.Type != b.Type || a.State != b.State || a.Phase != b.Phase || a.Tool != b.Tool ||
		a.Run.Kind != b.Run.Kind || a.Run.Background != b.Run.Background || len(a.Files) != len(b.Files) || !filesEqual(a.Files, b.Files) {
		return false
	}
	aa, _ := itemActivity(a)
	ba, _ := itemActivity(b)
	return aa == ba
}

// shown reports whether item i is shown: it is no step, or the fold of
// its turn is open.
func (t *transcript) shown(i int) bool {
	id := t.items[i].ID
	if !t.step[id] {
		return true
	}
	return t.opened[t.groups[t.groupOf[id]].key]
}

// foldText is the fold line's text after its mark: the activity of a turn
// that runs, else its steps and the names of the files it changed, the
// first foldFiles of them and how many more.
func (g *turnGroup) foldText() string {
	if g.running {
		return g.activity
	}
	s := ui.AI("fold-steps", strconv.Itoa(g.steps))
	if len(g.files) == 0 {
		return s
	}
	names := g.files[:min(len(g.files), foldFiles)]
	s += "  " + strings.Join(names, ", ")
	if n := len(g.files) - len(names); n > 0 {
		s += " " + ui.AI("fold-more", strconv.Itoa(n))
	}
	return s
}

// foldVersion is the version of the fold line of turn g: a hash of what
// it shows, the spinner's frame while it runs.
func (t *transcript) foldVersion(g *turnGroup) uint64 {
	h := fnv.New64a()
	h.Write([]byte(g.key))
	h.Write([]byte{0})
	h.Write([]byte(g.foldText()))
	var flags byte
	for k, b := range []bool{t.opened[g.key], g.running, g.up, g.down} {
		if b {
			flags |= 1 << k
		}
	}
	h.Write([]byte{flags})
	if g.running {
		h.Write([]byte(strconv.Itoa(t.frame % len(spinner))))
	}
	return h.Sum64() | 1 ^ t.st.gen
}

// foldElement is the fold line of turn g, one row on its rail: the open or
// closed mark in the column of the rail, then, in comment, the steps and
// the files of a turn that ended, or the spinner and the activity of one
// that runs. Its text is written, so the line cursor of the transcript
// (select.go) stops on it and a copy takes it; the search counts the
// items, never it. Its key is the fold's with keyHeader: a click on it
// opens or closes the fold, as one on a card's header does.
func (t *transcript) foldElement(g *turnGroup) *widget.Element {
	st := t.st
	open := ui.GlyphRight
	if t.opened[g.key] {
		open = ui.GlyphDown
	}
	var spans []widget.Span
	if g.running {
		spans = append(spans, widget.Span{Text: st.theme.Glyph(spinner[t.frame%len(spinner)]) + " ", Style: st.accent})
	}
	spans = append(spans, widget.Span{Text: g.foldText(), Style: st.comment})
	text := &widget.Element{Spans: spans, Truncate: true, W: widget.Fill(1), H: widget.Fixed(1)}
	row := widget.RowOf(st.railCol(st.theme.Glyph(open), st.comment, screen.Style{}, 0, g.up, g.down), text)
	row.Key = keyFold + g.key + keyHeader
	row.Animating = g.running
	return widget.Col(row)
}

// toggleFold opens or closes the fold of turn key; false when the turn
// has no fold line.
func (t *transcript) toggleFold(key string) bool {
	g, ok := t.groupIdx[key]
	if !ok || !t.groups[g].folded() {
		return false
	}
	t.setFold(key, !t.opened[key])
	return true
}

// setFold opens or closes the fold of turn key, and lays the rows out
// again.
func (t *transcript) setFold(key string, open bool) {
	if t.opened[key] == open {
		return
	}
	if t.opened == nil {
		t.opened = map[string]bool{}
	}
	if open {
		t.opened[key] = true
	} else {
		delete(t.opened, key)
	}
	t.relayout()
}

// relayout works the rows and the rail out again after a fold opened or
// closed.
func (t *transcript) relayout() {
	t.layoutRows()
	t.linkRail()
}

// hasFold reports whether turn key has a fold line.
func (t *transcript) hasFold(key string) bool {
	g, ok := t.groupIdx[key]
	return ok && t.groups[g].folded()
}

// foldOpen reports whether the fold of turn key is open.
func (t *transcript) foldOpen(key string) bool { return t.opened[key] }

// foldAt is the key of the turn row i belongs to: the turn of its item, or
// of its fold line, or of the failed turn it tells; "" for any other row.
func (t *transcript) foldAt(i int) string {
	if i < 0 || i >= len(t.rows) {
		return ""
	}
	r := t.rows[i]
	switch r.kind {
	case rowFold:
		return t.groups[r.i].key
	case rowItem:
		if g, ok := t.groupOf[t.items[r.i].ID]; ok {
			return t.groups[g].key
		}
	case rowFail:
		if g, ok := t.groupIdx[t.fails[r.i].turn]; ok {
			return t.groups[g].key
		}
	}
	return ""
}

// toggleFoldAt opens or closes the fold of the turn row i belongs to;
// false when it has none.
func (t *transcript) toggleFoldAt(i int) bool {
	key := t.foldAt(i)
	return key != "" && t.toggleFold(key)
}

// openFolds opens the fold of every turn that has one.
func (t *transcript) openFolds() {
	if t.opened == nil {
		t.opened = map[string]bool{}
	}
	for _, g := range t.groups {
		if g.folded() {
			t.opened[g.key] = true
		}
	}
	t.relayout()
}

// closeFolds closes every fold.
func (t *transcript) closeFolds() {
	clear(t.opened)
	t.relayout()
}

// newestFold is the key of the newest turn with a fold line, "" when none
// has one.
func (t *transcript) newestFold() string {
	for i := len(t.groups) - 1; i >= 0; i-- {
		if t.groups[i].folded() {
			return t.groups[i].key
		}
	}
	return ""
}

// foldOf is the key of the turn of item id while it is a step its fold
// hides, "" when it is shown whatever the fold.
func (t *transcript) foldOf(id string) string {
	if !t.step[id] {
		return ""
	}
	return t.groups[t.groupOf[id]].key
}

// foldRunning reports whether the fold line of a turn that runs is shown,
// whose spinner turns.
func (t *transcript) foldRunning() bool {
	for _, g := range t.groups {
		if g.running {
			return true
		}
	}
	return false
}

// turnOf is the key of the turn of item id, "" for an item of none.
func (t *transcript) turnOf(id string) string {
	if g, ok := t.groupOf[id]; ok {
		return t.groups[g].key
	}
	return ""
}
