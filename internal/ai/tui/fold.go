package tui

import (
	"hash/fnv"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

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
// The fold line says what the turn did (foldParts): how many files it
// read or searched, commands it ran, tools it called (MCP's and the
// harness's others), web searches and agents, how many of its cards
// failed, in the error colour, the files it changed, each with the lines
// its diffs added and removed, and their total when there are several,
// and how long the turn took, when the view saw it end. A turn whose
// steps are none of those (reasoning and commentary alone) says how many
// steps it has. Where the line is too short for all of it, the parts
// that tell least go first: the reads, then the tools, the web searches,
// the agents and the names of the files, then the commands and the time;
// the failures and the total of the files go last. A turn without steps
// has no fold line. The row of a failed turn stays, whatever it follows.
//
// While a turn runs, its fold line is the line of its activity: the
// spinner and what runs now, as the status bar says it (itemActivity),
// leaving out the cards of its agents, which show what their agents do on
// a line of their own, and how long the turn has run so far, which keeps
// its cells while the activity gives way; its newest message of the agent
// streams under them. When the turn ends it folds as above. Questions and
// approvals wait in their card over the composer, never in a fold.
//
// The times of the turns are the view's own (turnTime): a turn's start is
// when the view saw it start, or, for one that ran before the view
// attached, the host's start of its oldest running item, else when the
// view first saw it run; its length is the one the end of the turn
// reports. A turn that ended before the view attached has no time on its
// fold line: neither the host nor its item log keeps one.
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

// readTools are the tools of a harness (claude's) whose cards read or
// search files, counted apart from the other tools on the fold line;
// webTools those that search or fetch the web, counted with codex's web
// searches. Names, never shown.
var (
	readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "LS": true, "NotebookRead": true}
	webTools  = map[string]bool{"WebSearch": true, "WebFetch": true}
)

// turnGroup is one turn of the transcript, and its fold.
type turnGroup struct {
	key  string // the turn's id, or anonTurn and the id of the message that opened it
	turn string // the turn's id, "" for a turn without one
	// head is the index (into items) of the turn's first message of the
	// user, which the fold line goes under; -1 when none is held, and
	// the line goes before the turn's first item, first.
	head, first int
	steps       int        // the items the fold hides while it is closed
	files       []foldFile // the files the turn changed, in order
	counts      foldCounts // the cards of the turn, by what they did
	running     bool
	activity    string        // what the turn does now, while it runs
	since       time.Time     // when the turn started, while it runs; zero when not known
	took        time.Duration // how long the turn took, once it ended; 0 when not known
	up, down    bool          // the rail joins the fold line to the row above, and goes on below it
}

// foldFile is a file a turn changed, as its fold line names it: its base
// name, and the lines the diffs of the turn added to it and removed from
// it; diffed says that any of them had a diff to count.
type foldFile struct {
	path, name string
	add, del   int
	diffed     bool
}

// foldCounts are the cards of a turn by what they did, for its fold line:
// files read or searched, commands run, tools called (MCP's and the
// harness's others), web searches, agents spawned, and how many of them
// failed.
type foldCounts struct {
	read, commands, tools, web, agents, failed int
}

// turnTime is what the view knows of the time of a turn: when it started,
// as far as the view could tell, and how long it took once it ended.
type turnTime struct {
	start time.Time
	took  time.Duration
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
	// The times of the turns that are gone (a rewind, the items dropped
	// from the front) go with them; the turn that runs keeps its start
	// while it has no item yet.
	for key := range t.turnTimes {
		if _, ok := t.groupIdx[key]; !ok && key != t.turn {
			delete(t.turnTimes, key)
		}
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
	stats := t.diffStats
	t.diffStats = make(map[string]diffStat, len(stats))
	for gi := range t.groups {
		t.classify(gi, members[gi], gi == len(t.groups)-1, stats)
	}
}

// turnBegan notes that turn id started now.
func (t *transcript) turnBegan(id string) {
	if id == "" {
		return
	}
	if t.turnTimes == nil {
		t.turnTimes = map[string]turnTime{}
	}
	t.turnTimes[id] = turnTime{start: t.now()}
}

// turnTook notes that turn id ended after took, which the end of the turn
// reported; one that reported none took the time since its start, when
// the view knows it.
func (t *transcript) turnTook(id string, took time.Duration) {
	if id == "" {
		return
	}
	if t.turnTimes == nil {
		t.turnTimes = map[string]turnTime{}
	}
	tt := t.turnTimes[id]
	if took <= 0 && !tt.start.IsZero() {
		took = t.now().Sub(tt.start)
	}
	if took > 0 {
		tt.took = took
		t.turnTimes[id] = tt
	}
}

// classify sets the steps, the files, the counts, the running, the
// activity and the time of turn gi, whose items are members; last says it
// is the newest turn. stats are the counts of the diffs of the pass
// before, which an unchanged file_change keeps.
func (t *transcript) classify(gi int, members []int, last bool, stats map[string]diffStat) {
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
	var seen map[string]int // the index into g.files of each path
	for _, i := range members {
		it := t.items[i]
		if it.State == harness.ItemDone && len(it.Files) > 0 {
			st := t.diffStat(it, stats)
			for k, f := range it.Files {
				at, ok := seen[f.Path]
				if !ok {
					if seen == nil {
						seen = map[string]int{}
					}
					at = len(g.files)
					seen[f.Path] = at
					g.files = append(g.files, foldFile{path: f.Path, name: path.Base(f.Path)})
				}
				ff := &g.files[at]
				ff.add += st.lines[k][0]
				ff.del += st.lines[k][1]
				ff.diffed = ff.diffed || f.Diff != ""
			}
		}
		g.counts.add(it)
		if i == tail || t.isResult(it, i, g.running, final, newest) {
			continue
		}
		t.step[it.ID] = true
		g.steps++
	}
	if tt := t.turnTimes[g.key]; g.running {
		// A turn the view did not see start started with its oldest
		// running item, as the host saw it, else now, as far as the
		// view can tell, which is kept for the next pass.
		if tt.start.IsZero() {
			for _, i := range members {
				if s := t.items[i].Started; !s.IsZero() && (tt.start.IsZero() || s.Before(tt.start)) {
					tt.start = s
				}
			}
			if tt.start.IsZero() {
				tt.start = t.now()
			}
			if t.turnTimes == nil {
				t.turnTimes = map[string]turnTime{}
			}
			t.turnTimes[g.key] = tt
		}
		g.since = tt.start
	} else {
		g.took = tt.took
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

// add counts item it among the cards of its turn: a command, a read or a
// search of files, a web search, an agent spawned (codex's other tools of
// its agents are no agent of their own), or another tool; a failed card
// counts as failed too. Messages, reasoning, plans and file changes,
// which the files of the fold line tell, count as none of them.
func (c *foldCounts) add(it harness.Item) {
	switch it.Type {
	case harness.ItemCommand:
		c.commands++
	case harness.ItemWebSearch:
		c.web++
	case harness.ItemMCP:
		c.tools++
	case harness.ItemTool:
		switch {
		case readTools[it.Tool]:
			c.read++
		case webTools[it.Tool]:
			c.web++
		default:
			c.tools++
		}
	case harness.ItemSubagent:
		if it.Run.Kind != harness.AgentThread || it.Tool == "" || it.Tool == toolSpawnAgent {
			c.agents++
		}
	}
	if it.State == harness.ItemFailed && isCard(it.Type) {
		c.failed++
	}
}

// diffStat is what the transcript keeps of the diffs of a file_change
// item between two passes of groupTurns: the files it counted, and the
// lines each file's diff adds and removes.
type diffStat struct {
	files []harness.File
	lines [][2]int
}

// diffStat counts the lines the diffs of it add and remove, per file,
// taking the counts of the pass before (stats) when its files are the
// same, and keeps them for the next pass.
func (t *transcript) diffStat(it harness.Item, stats map[string]diffStat) diffStat {
	if s, ok := stats[it.ID]; ok && len(s.files) == len(it.Files) && filesEqual(s.files, it.Files) {
		t.diffStats[it.ID] = s
		return s
	}
	s := diffStat{files: slices.Clone(it.Files), lines: make([][2]int, len(it.Files))}
	for k, f := range it.Files {
		s.lines[k][0], s.lines[k][1] = diffLines(f.Diff)
	}
	t.diffStats[it.ID] = s
	return s
}

// diffLines counts the lines a unified diff adds and removes, its files'
// headers left out (parseDiff).
func diffLines(diff string) (add, del int) {
	if diff == "" {
		return 0, 0
	}
	for _, df := range parseDiff(diff) {
		for _, l := range df.lines {
			switch l.sign {
			case '+':
				add++
			case '-':
				del++
			}
		}
	}
	return add, del
}

// foldPart is one part of the fold line of a turn that ended: its text,
// whether it is drawn in the error colour, and how much it tells (rank):
// where the line is short, the parts of the lowest rank go first.
type foldPart struct {
	text string
	err  bool
	rank int
}

// The ranks of the parts of a fold line, least telling first.
const (
	rankRead = iota
	rankTools
	rankWeb
	rankAgents
	rankNames
	rankCommands
	rankTime
	rankFiles
	rankFailed
)

// foldParts are the parts of the fold line of turn g after its mark, in
// order, that fit in w cells (any number when w is not positive) with the
// separators between them: what a turn that runs does now, else what the
// turn did (the counts of its cards, its failures, the files it changed
// and their total, how long it took), dropping the parts of the lowest
// rank first and the names of the files one by one, until they fit. A
// turn that runs keeps its elapsed time apart (foldElapsed).
func (t *transcript) foldParts(g *turnGroup, w int) []foldPart {
	if g.running {
		return []foldPart{{text: g.activity}}
	}
	c := g.counts
	var parts []foldPart
	add := func(n int, text string, rank int) {
		if n > 0 {
			parts = append(parts, foldPart{text: text, rank: rank})
		}
	}
	add(c.read, ui.AI("fold-read", strconv.Itoa(c.read)), rankRead)
	add(c.commands, ui.AI("fold-commands", strconv.Itoa(c.commands)), rankCommands)
	add(c.tools, ui.AI("fold-tools", strconv.Itoa(c.tools)), rankTools)
	add(c.web, ui.AI("fold-web", strconv.Itoa(c.web)), rankWeb)
	add(c.agents, ui.AI("fold-agents", strconv.Itoa(c.agents)), rankAgents)
	if len(parts) == 0 && len(g.files) == 0 {
		// reasoning and commentary alone
		add(g.steps, ui.AI("fold-steps", strconv.Itoa(g.steps)), rankCommands)
	}
	if c.failed > 0 {
		parts = append(parts, foldPart{text: ui.AI("fold-failed", strconv.Itoa(c.failed)), err: true, rank: rankFailed})
	}
	names := -1 // the index of the names of the files in parts
	switch len(g.files) {
	case 0:
	case 1:
		parts = append(parts, foldPart{text: fileText(g.files[0]), rank: rankFiles})
	default:
		names = len(parts)
		parts = append(parts, foldPart{text: fileNames(g.files, foldFiles), rank: rankNames})
		var tot foldFile
		for _, f := range g.files {
			tot.add, tot.del, tot.diffed = tot.add+f.add, tot.del+f.del, tot.diffed || f.diffed
		}
		tot.name = ui.AI("fold-files", strconv.Itoa(len(g.files)))
		parts = append(parts, foldPart{text: fileText(tot), rank: rankFiles})
	}
	if g.took >= time.Second {
		parts = append(parts, foldPart{text: ui.AIElapsed(g.took), rank: rankTime})
	}
	if w <= 0 {
		return parts
	}
	sep := ui.Width(t.foldSep())
	width := func() int {
		n := 0
		for i, p := range parts {
			if i > 0 {
				n += sep
			}
			n += ui.Width(p.text)
		}
		return n
	}
	shown := min(len(g.files), foldFiles)
	for len(parts) > 1 && width() > w {
		low := 0
		for i, p := range parts {
			if p.rank < parts[low].rank {
				low = i
			}
		}
		if low == names && shown > 1 {
			// the names give way one by one before they go
			shown--
			parts[names].text = fileNames(g.files, shown)
			continue
		}
		if low == names {
			names = -1
		} else if names > low {
			names--
		}
		parts = slices.Delete(parts, low, low+1)
	}
	return parts
}

// fileText is a file of the fold line, by name, and the lines its diffs
// added and removed, when it had any diff.
func fileText(f foldFile) string {
	if !f.diffed {
		return f.name
	}
	return f.name + " " + ui.AI("fold-lines", strconv.Itoa(f.add), strconv.Itoa(f.del))
}

// fileNames are the first n of files, each with its lines (fileText), and
// how many more there are.
func fileNames(files []foldFile, n int) string {
	n = min(n, len(files))
	names := make([]string, n)
	for i, f := range files[:n] {
		names[i] = fileText(f)
	}
	s := strings.Join(names, ", ")
	if more := len(files) - n; more > 0 {
		s += " " + ui.AI("fold-more", strconv.Itoa(more))
	}
	return s
}

// foldSep is what goes between two parts of a fold line.
func (t *transcript) foldSep() string { return " " + t.st.theme.Glyph(ui.GlyphPad) + " " }

// foldWidth is the cells the text of a fold line has: the main column
// less the column of the rail; 0 (any) before the view has a size.
func (t *transcript) foldWidth() int {
	if t.width <= 0 {
		return 0
	}
	return max(t.width-2, 1)
}

// foldElapsed is how long turn g has run so far while it runs, "" when it
// does not or the view knows no start.
func (t *transcript) foldElapsed(g *turnGroup) string {
	if !g.running || g.since.IsZero() {
		return ""
	}
	return ui.AIElapsed(t.now().Sub(g.since))
}

// foldText is the text of the fold line of turn g after its mark, as it
// is shown at the transcript's width: its parts (foldParts) and, while it
// runs, its elapsed time.
func (t *transcript) foldText(g *turnGroup) string {
	parts := t.foldParts(g, t.foldWidth())
	texts := make([]string, len(parts))
	for i, p := range parts {
		texts[i] = p.text
	}
	s := strings.Join(texts, t.foldSep())
	if e := t.foldElapsed(g); e != "" {
		s += t.foldSep() + e
	}
	return s
}

// foldVersion is the version of the fold line of turn g: a hash of what
// it shows, the spinner's frame while it runs.
func (t *transcript) foldVersion(g *turnGroup) uint64 {
	h := fnv.New64a()
	h.Write([]byte(g.key))
	h.Write([]byte{0})
	for _, p := range t.foldParts(g, t.foldWidth()) {
		h.Write([]byte(p.text))
		if p.err {
			h.Write([]byte{1})
		}
		h.Write([]byte{0})
	}
	h.Write([]byte(t.foldElapsed(g)))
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
// closed mark in the column of the rail, then, in comment, what a turn
// that ended did (foldParts), its failures in the error colour, or the
// spinner, the activity and the elapsed time of one that runs, the time
// keeping its cells. Its text is written, so the line cursor of the transcript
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
	for i, p := range t.foldParts(g, t.foldWidth()) {
		if i > 0 {
			spans = append(spans, widget.Span{Text: t.foldSep(), Style: st.comment})
		}
		style := st.comment
		if p.err {
			style = st.err
		}
		spans = append(spans, widget.Span{Text: p.text, Style: style})
	}
	text := &widget.Element{Spans: spans, Truncate: true, W: widget.Fill(1), H: widget.Fixed(1)}
	children := []*widget.Element{st.railCol(st.theme.Glyph(open), st.comment, screen.Style{}, 0, g.up, g.down), text}
	if e := t.foldElapsed(g); e != "" {
		// the activity takes what it needs, and the time follows it
		text.W = widget.Fit()
		e = t.foldSep() + e
		took := &widget.Element{Spans: []widget.Span{{Text: e, Style: st.comment}}, Truncate: true, H: widget.Fixed(1), MinW: ui.Width(e)}
		children = append(children, took, &widget.Element{W: widget.Fill(1), H: widget.Fixed(1)})
	}
	row := widget.RowOf(children...)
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
