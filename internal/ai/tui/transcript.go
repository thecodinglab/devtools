package tui

import (
	"hash/fnv"
	"maps"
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

// The transcript: every item of the conversation, top to bottom, but the
// steps of the turns whose fold is closed (fold.go), in a virtualized
// scroll view of widget that follows the bottom while a turn streams.
// Each item is an entry that keeps what the item draws from (its last
// snapshot, the markdown parse of a message, whether a card is open) and
// a version that grows with every change of any of it, which is the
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
	prompt                                            screen.Style // the text of a user message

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
	st.prompt = st.ink
	if t.HasGround(ui.GroundRaised) {
		st.codeGround = widget.RoleStyle(t, ui.RoleInk, ui.GroundRaised)
		st.userGround = st.codeGround
	} else {
		// Without the band, the weight sets a message of the user apart.
		st.prompt.Attrs |= screen.Bold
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
	item harness.Item
	ver  uint64 // the version of the item's element; grows with every change
	// up and down say whether the rail of the item's turn joins it to the
	// item above and goes on below it (linkRail).
	up, down bool
	// gap says whether a message of the user has the blank line under it:
	// the row after it has none of its own over it (linkRail).
	gap      bool
	md       *mdDoc    // the parse of an agent message
	expanded bool      // a card shows its body
	since    time.Time // when the item was first seen running; Item.Started comes first
	el       *widget.Element
	elVer    uint64 // the version el was built at
	// whole says that an open card shows its body whole, past the caps of
	// its parts (showWhole); cut that the item is held cut to fit the
	// wire (transcript.cut), and loading that its whole item is being
	// read.
	whole, cut, loading bool
	// echo says that the item is a message on its way to the harness
	// (setEchoes), whose mark is muted.
	echo bool
	// out is the converted output of a command or a tool, and outPanel
	// the panel it is shown in; diff is the diff view of a file_change.
	// Each keeps what the reader scrolled across every build of el.
	out      *outputView
	outPanel *widget.Panel
	diff     *diffView
	// hits is the number of matches of the search (search.go) in the
	// item, counted for the query of generation hitGen in the snapshot
	// hitItem.
	hits    int
	hitGen  uint64
	hitItem harness.Item
	// images are the paths of the images the item shows (itemImages),
	// each counted once in the store while the entry lives.
	images []string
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
	turn    string // the turn that runs, "" when none does; a plan of it is live
	rows    []row  // the rows of the scroll view, in order
	vers    uint64
	st      *styles
	now     func() time.Time
	frame   int // the spinner's frame

	// The layout of the open cards' bodies, from the size of the view
	// (setSize): whether diffs are drawn side by side, and the caps of the
	// panels of diffs and of output.
	side                 bool
	diffRows, outputRows int
	// width is the width of the main column; narrow says it is below
	// narrowBelow, where a card's header sets its tool in no column.
	width  int
	narrow bool
	// agents says that the conversation reads the transcripts of its
	// agents (conv.AgentReader), or is the view of an agent, which reads
	// those of the agents below it: a subagent's card with an agent id
	// opens its view (canOpen). below says that it is the view of an
	// agent, whose cards name agents below the item the chain of views
	// started from (readable). overview says that it is a workflow's
	// overview (agentconv.go): its agents are drawn by what the workflow
	// called them, under the rows of their phases.
	agents, below, overview bool
	// attach says that the view can attach to a conversation this one
	// spawned (Options.Attach), whose card opens it then; kids are its
	// live children by id, as the last poll listed them (spawned.go).
	attach bool
	kids   map[string]childRun
	// under are the items of a workflow's overview under the row of a
	// phase, drawn indented below it.
	under map[string]bool

	// groups are the turns of the items and their folds (fold.go), worked
	// out with the rows: groupOf is the turn of each item that has one,
	// groupIdx the turn of each key, and step says which items a closed
	// fold hides. opened holds the keys of the turns whose fold is open;
	// working says that the conversation works, which runs the newest turn
	// of a view that names none (an agent's). turnTimes are the times of
	// the turns by their keys, as far as the view knows them (turnTime),
	// and diffStats the lines the diffs of each file_change item add and
	// remove, counted once per change of its files.
	groups    []turnGroup
	groupOf   map[string]int
	groupIdx  map[string]int
	step      map[string]bool
	opened    map[string]bool
	working   bool
	turnTimes map[string]turnTime
	diffStats map[string]diffStat

	// cut holds the ids of the items the state holds cut to fit the wire
	// (conv.State.Cut), the state's own map.
	cut map[string]bool

	// mq is what the search marks, nil while none is open.
	mq *markQuery

	// imgs is the store of the images (image.go), shared with every
	// transcript on the same terminal; imageRows is the most rows an
	// image takes, a third of the view's height.
	imgs      *imageStore
	imageRows int

	// fails are the rows of the turns that failed, oldest first, at most
	// maxFails, each after the item it follows (progress.go), the notes of
	// a harness started again among them (recover.go), and failSeq
	// numbers them for their keys; end is the last row of a conversation
	// that has ended, nil before.
	fails   []turnFail
	failSeq uint64
	end     *endRow

	// What the view shows ahead of the host (optimistic.go): echoes are
	// the messages on their way to the harness, after every item, and
	// cutAt the item a rewind on its way goes back to before, from which
	// on no item is shown, "" for none.
	echoes []harness.Item
	cutAt  string
	// cutTurns are the turns that rewind cuts, whose first messages may
	// stand before cutAt.
	cutTurns map[string]bool
}

// turnFail is the row of a turn that failed: the item it goes after ("" for
// the top), its words, the number in its key, and whether it hangs on the
// rail of the item above it (linkRail). A note is the row of the host
// starting the harness again (recover.go), of no turn, drawn as a line
// across the transcript in the warning colour; a quiet note, the model or
// the effort set in the middle of a segment (modelNote), is drawn muted as
// a divider is.
type turnFail struct {
	after, text, turn string
	seq               uint64
	up                bool
	note, quiet       bool
}

// endRow is the last row of a conversation that has ended: its words, and
// whether they tell a failure, drawn in the error colour.
type endRow struct {
	text   string
	failed bool
}

// row is one row of the transcript's scroll view: the line about the
// omitted items, an item (i into items), the divider of a segment (i into
// segs), the row of a failed turn (i into fails), the last row of a
// conversation that has ended, the fold line of a turn (i into groups), or
// a message on its way to the harness (i into echoes).
type row struct {
	kind rowKind
	i    int
}

type rowKind uint8

const (
	rowItem rowKind = iota
	rowOmitted
	rowDivider
	rowFail
	rowEnd
	rowFold
	rowEcho
)

func newTranscript(st *styles, now func() time.Time, imgs *imageStore) *transcript {
	return &transcript{entries: map[string]*entry{}, st: st, now: now, diffRows: diffPanelRows, outputRows: outputPanelRows, imgs: imgs, imageRows: 1}
}

// setSize takes the size of the view: w the width of its main column, h
// its height. When the layout of the cards' bodies changes with it (diffs
// go side by side from sideBySideFrom columns; panels take at most a share
// of the height), every open card is bumped, so it is built again for the
// new layout; the scroll view lays the visible ones out first and keeps
// the reader's anchor, a key and a line, as for any resize. A closed card
// shows no body and keeps its version. The entries with images are bumped
// when the most rows an image takes changes with the height.
func (t *transcript) setSize(w, h int) {
	if rows := max(h/imageRowsShare, 1); rows != t.imageRows {
		t.imageRows = rows
		t.bumpImages("")
	}
	if w != t.width {
		// What a card's header fits changes with the width: the column
		// of the tool.
		narrow := w < narrowBelow
		for _, e := range t.entries {
			if narrow != t.narrow && isCard(e.item.Type) {
				t.bump(e)
			}
		}
		t.width, t.narrow = w, narrow
	}
	side := w >= sideBySideFrom
	diffRows := max(min(diffPanelRows, h/diffPanelShare), 1)
	outputRows := max(min(outputPanelRows, h/outputPanelShare), 1)
	if side == t.side && diffRows == t.diffRows && outputRows == t.outputRows {
		return
	}
	t.side, t.diffRows, t.outputRows = side, diffRows, outputRows
	for _, e := range t.entries {
		if e.expanded {
			t.bump(e)
		}
	}
}

// bump gives e a new version.
func (t *transcript) bump(e *entry) {
	t.vers++
	e.ver = t.vers
}

// sync takes the items of s: an entry is made for a new item and bumped
// for a changed one; the entries of items that are gone are dropped.
func (t *transcript) sync(s *conv.State) {
	t.items, t.omitted, t.cut = s.Items, s.Omitted, s.Cut
	t.working = s.Status == conv.Working
	t.segs = slices.Clone(s.Segments)
	if s.Turn != t.turn {
		// A plan of the turn that ended, or of the one that began, is
		// drawn live or still now.
		for _, e := range t.entries {
			if e.item.Type == harness.ItemPlan && (e.item.Turn == t.turn || e.item.Turn == s.Turn) {
				t.bump(e)
			}
		}
		t.turn = s.Turn
	}
	t.layoutRows()
	if t.overview {
		t.under = map[string]bool{}
		phased := false
		for _, it := range s.Items {
			phased = phased || it.Type == itemPhase
			t.under[it.ID] = phased && it.Type != itemPhase
		}
	}
	seen := make(map[string]bool, len(s.Items))
	for _, it := range s.Items {
		seen[it.ID] = true
		t.put(it)
	}
	for _, it := range t.echoes {
		seen[it.ID] = true
	}
	for id := range t.entries {
		if !seen[id] {
			t.forget(id)
		}
	}
	t.linkRail()
}

// forget drops the entry of an item that is gone.
func (t *transcript) forget(id string) {
	e := t.entries[id]
	if e == nil {
		return
	}
	if e.md != nil {
		e.md.close()
	}
	t.imgs.release(e.images)
	delete(t.entries, id)
}

// setEchoes makes items the messages on their way to the harness, and
// reports whether they are others than before. The item an echo stood for
// is put before its echo goes (Model.events), so that the store keeps the
// images the two share.
func (t *transcript) setEchoes(items []harness.Item) bool {
	same := func(a, b harness.Item) bool { return a.ID == b.ID }
	if slices.EqualFunc(items, t.echoes, same) {
		return false
	}
	was := t.echoes
	t.echoes = items
	for _, it := range items {
		t.put(it).echo = true
	}
	for _, it := range was {
		if !slices.ContainsFunc(items, func(o harness.Item) bool { return same(it, o) }) {
			t.forget(it.ID)
		}
	}
	t.layoutRows()
	t.linkRail()
	return true
}

// setCut hides the items of turns, and those from the one of the id item
// on, "" for none.
func (t *transcript) setCut(turns map[string]bool, item string) {
	if t.cutAt != item || !maps.Equal(t.cutTurns, turns) {
		t.cutTurns, t.cutAt = turns, item
		t.layoutRows()
		t.linkRail()
	}
}

// put records the latest snapshot of one item, and whether it is held cut
// (cut).
func (t *transcript) put(it harness.Item) *entry {
	e := t.entries[it.ID]
	cut := t.cut[it.ID]
	if e == nil {
		e = &entry{}
		t.entries[it.ID] = e
	} else if sameItem(e.item, it) && e.cut == cut {
		return e
	}
	e.cut = cut
	if it.State == harness.ItemRunning && e.since.IsZero() {
		e.since = t.now()
	}
	e.item = it
	if paths := itemImages(it); !slices.Equal(paths, e.images) {
		t.imgs.retain(paths)
		t.imgs.release(e.images)
		e.images = slices.Clone(paths)
	}
	t.bump(e)
	return e
}

// sameItem reports whether two snapshots of an item draw the same.
func sameItem(a, b harness.Item) bool {
	return a.Turn == b.Turn && a.State == b.State && a.Text == b.Text && a.Output == b.Output && a.Command == b.Command && slices.Equal(a.ImagePaths, b.ImagePaths) &&
		a.Input == b.Input && a.Result == b.Result && a.Err == b.Err && a.Duration == b.Duration &&
		a.Tool == b.Tool && a.Query == b.Query && len(a.Files) == len(b.Files) && len(a.Steps) == len(b.Steps) &&
		filesEqual(a.Files, b.Files) && stepsEqual(a.Steps, b.Steps) && a.Agent == b.Agent && exitEqual(a.ExitCode, b.ExitCode) &&
		a.Trigger == b.Trigger && a.Before == b.Before && a.Started.Equal(b.Started) && a.Run == b.Run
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
// of running items and of spawned conversations at work, whose spinner and
// elapsed time change, and the live
// plans whose step in progress spins (planSpins). It reports whether any
// did, or the fold line of a turn that runs spins: its version follows the
// frame.
func (t *transcript) tick() bool {
	t.frame++
	any := false
	for _, e := range t.entries {
		animates := e.item.State == harness.ItemRunning && (isCard(e.item.Type) || e.item.Type == itemPhase)
		if e.item.Type == harness.ItemPlan {
			animates = t.planSpins(e.item)
		}
		if _, ok := t.spawnActive(e.item); ok {
			animates = true
		}
		if animates {
			t.bump(e)
			any = true
		}
	}
	return any || t.foldRunning()
}

// planLive reports whether a plan is live: its turn runs, or the plan
// itself does (a plan whose turn the state does not name). The step in
// progress of a live plan spins; once the turn has ended it keeps the
// still working mark.
func (t *transcript) planLive(it harness.Item) bool {
	return it.State == harness.ItemRunning || it.Turn != "" && it.Turn == t.turn
}

// planSpins reports whether a plan has a spinner: it is live and has a
// step in progress.
func (t *transcript) planSpins(it harness.Item) bool {
	return t.planLive(it) && slices.ContainsFunc(it.Steps, func(s harness.Step) bool { return s.Status == harness.StepInProgress })
}

// running reports whether an item is running, a child it spawned works or
// waits on a question (spawnActive), a plan spins (planSpins) after its
// item has ended while its turn goes on, or the fold line of a turn that
// runs shows its spinner and its elapsed time.
func (t *transcript) running() bool {
	for _, it := range t.items {
		if it.State == harness.ItemRunning || it.Type == harness.ItemPlan && t.planSpins(it) {
			return true
		}
		if _, ok := t.spawnActive(it); ok {
			return true
		}
	}
	return t.foldRunning()
}

// close frees what the entries hold outside Go memory: the Docs of
// streaming code blocks; and it lets the store go of their images.
func (t *transcript) close() {
	for _, e := range t.entries {
		if e.md != nil {
			e.md.close()
		}
		t.imgs.release(e.images)
		e.images = nil
	}
}

// layoutRows works the rows out from the items, the omitted count and the
// segments, and the turns and their folds (groupTurns). The first segment
// held starts the transcript and has no divider; when MaxSegments dropped
// older ones, the switch to it loses its divider too, which is a thousand
// switches back. An item a closed fold hides has no row; the fold line of
// a turn goes right under its first message of the user, or before its
// first item when none is held. The row of a failed turn goes after the
// item it follows, hidden or not, and is gone with it; the messages on
// their way to the harness go after every item, and the last row of an
// ended conversation goes last. Nothing from the item cutAt on has a row.
func (t *transcript) layoutRows() {
	t.groupTurns()
	var under, before map[int]int // the fold lines after and before an item, by the item's index
	for gi, g := range t.groups {
		if !g.folded() {
			continue
		}
		if under == nil {
			under, before = map[int]int{}, map[int]int{}
		}
		if g.head >= 0 {
			under[g.head] = gi
		} else {
			before[g.first] = gi
		}
	}
	t.rows = t.rows[:0]
	if t.omitted > 0 {
		t.rows = append(t.rows, row{kind: rowOmitted})
	}
	var after map[string][]int
	for k, f := range t.fails {
		if f.after == "" {
			t.rows = append(t.rows, row{kind: rowFail, i: k})
			continue
		}
		if after == nil {
			after = map[string][]int{}
		}
		after[f.after] = append(after[f.after], k)
	}
	s := 1
	for i := range t.items {
		if t.cutAt != "" && t.items[i].ID == t.cutAt {
			s = len(t.segs)
			break
		}
		if t.cutTurns[t.items[i].Turn] {
			continue
		}
		for ; s < len(t.segs) && t.segs[s].AtItem-t.omitted <= i; s++ {
			if !t.segs[s].Restarted {
				t.rows = append(t.rows, row{kind: rowDivider, i: s})
			}
		}
		if gi, ok := before[i]; ok {
			t.rows = append(t.rows, row{kind: rowFold, i: gi})
		}
		if t.shown(i) {
			t.rows = append(t.rows, row{kind: rowItem, i: i})
		}
		if gi, ok := under[i]; ok {
			t.rows = append(t.rows, row{kind: rowFold, i: gi})
		}
		for _, k := range after[t.items[i].ID] {
			t.rows = append(t.rows, row{kind: rowFail, i: k})
		}
	}
	for ; s < len(t.segs); s++ {
		if !t.segs[s].Restarted {
			t.rows = append(t.rows, row{kind: rowDivider, i: s})
		}
	}
	for i := range t.echoes {
		t.rows = append(t.rows, row{kind: rowEcho, i: i})
	}
	if t.end != nil {
		t.rows = append(t.rows, row{kind: rowEnd})
	}
}

// addFail adds the row of failed turn turn, with text, after the item
// after; the oldest goes once there are maxFails.
func (t *transcript) addFail(after, text, turn string) {
	t.addRow(turnFail{after: after, text: text, turn: turn})
}

// addNote adds the note text after the item after: the row of the host
// starting the harness again. It counts against maxFails with the rows of
// failed turns.
func (t *transcript) addNote(after, text string) {
	t.addRow(turnFail{after: after, text: text, note: true})
}

// addQuiet adds the quiet note text after the item after: the model or
// the effort set in the middle of a segment. It counts against maxFails
// as a note does. A quiet note that is the last row added, after the same
// item, takes text in place of a second row: one /model with an effort
// is reported as two changes, the model's and then the effort's, and the
// first would name the old effort.
func (t *transcript) addQuiet(after, text string) {
	if n := len(t.fails); n > 0 && t.fails[n-1].quiet && t.fails[n-1].after == after {
		t.fails[n-1].text = text
		t.layoutRows()
		return
	}
	t.addRow(turnFail{after: after, text: text, note: true, quiet: true})
}

// addRow adds the row f, numbered; the oldest goes once there are
// maxFails.
func (t *transcript) addRow(f turnFail) {
	t.failSeq++
	f.seq = t.failSeq
	t.fails = append(t.fails, f)
	if len(t.fails) > maxFails {
		t.fails = slices.Delete(t.fails, 0, len(t.fails)-maxFails)
	}
	t.layoutRows()
	t.linkRail()
}

// setEnd sets the last row of a conversation that has ended.
func (t *transcript) setEnd(text string, failed bool) {
	t.end = &endRow{text: text, failed: failed}
	t.layoutRows()
	t.linkRail()
}

// Len, Key, Version and Element make transcript a widget.Items, one row
// each.
func (t *transcript) Len() int { return len(t.rows) }

// reach is the number of rows the transcript has had, those of the items
// dropped from its front (omitted) counted in: the line that stands for
// them is no row of its own. Unlike Len it grows with every item that
// comes, also when as many go from the front; the pill over the composer
// counts the rows that came below with it (Model.newRows).
func (t *transcript) reach() int {
	n := t.omitted + len(t.rows)
	if t.omitted > 0 {
		n--
	}
	return n
}

func (t *transcript) Key(i int) string {
	r := t.rows[i]
	switch r.kind {
	case rowOmitted:
		return keyOmitted
	case rowDivider:
		return t.dividerKey(r.i)
	case rowFail:
		return keyTurnFail + strconv.FormatUint(t.fails[r.i].seq, 10)
	case rowEnd:
		return keyEnded
	case rowFold:
		return keyFold + t.groups[r.i].key
	}
	return t.itemOf(r).ID
}

// itemOf is the item of row r, an item's or a message's on its way.
func (t *transcript) itemOf(r row) harness.Item {
	if r.kind == rowEcho {
		return t.echoes[r.i]
	}
	return t.items[r.i]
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

// dividerLabel is the label of the divider of segment s: the harness and
// the model that took over, and what the switch carried to it when the
// segment says (conv.Segment.Carried). A switch back that carried no turn
// says only who took over.
func (t *transcript) dividerLabel(s int) string {
	seg := t.segs[s]
	c := seg.Carried
	if c == nil || c.Turns == 0 && c.Summarized == 0 && c.Dropped == 0 {
		return ui.AI("switched", string(seg.Harness), seg.Model)
	}
	failed := ""
	if c.SummaryFailed {
		failed = "1"
	}
	return ui.AI("switched-carried", string(seg.Harness), seg.Model, strconv.Itoa(c.Turns), strconv.Itoa(c.Summarized),
		strconv.Itoa(c.Dropped), strconv.Itoa(c.Tokens), strconv.Itoa(c.Budget), failed)
}

// dividerWarns reports whether the divider of segment s is drawn in the
// warning colour: the summary its switch asked for failed, so that older
// turns were dropped with nothing in their place.
func (t *transcript) dividerWarns(s int) bool {
	c := t.segs[s].Carried
	return c != nil && c.SummaryFailed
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
	case rowFail, rowEnd:
		// A hash of what the row shows: its words, and how it hangs
		// on the rail or which colour it has.
		h := fnv.New64a()
		flag := false
		if r.kind == rowFail {
			h.Write([]byte(t.fails[r.i].text))
			flag = t.fails[r.i].up
			if t.fails[r.i].note {
				h.Write([]byte{2})
			}
			if t.fails[r.i].quiet {
				h.Write([]byte{3})
			}
		} else {
			h.Write([]byte(t.end.text))
			flag = t.end.failed
		}
		if flag {
			h.Write([]byte{1})
		}
		return h.Sum64() | 1 ^ t.st.gen
	case rowFold:
		return t.foldVersion(&t.groups[r.i])
	}
	if e := t.entries[t.itemOf(r).ID]; e != nil {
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
		if t.dividerWarns(r.i) {
			el = t.ruleRow(t.dividerLabel(r.i), t.st.warning)
		}
		el.Key, el.Version = t.Key(i), t.Version(i)
		return el
	case rowFail:
		el := t.failElement(t.fails[r.i])
		el.Key, el.Version = t.Key(i), t.Version(i)
		return el
	case rowEnd:
		style := t.st.muted
		if t.end.failed {
			style = t.st.err
		}
		el := t.ruleRow(t.end.text, style)
		el.Key, el.Version = t.Key(i), t.Version(i)
		return el
	case rowFold:
		el := t.foldElement(&t.groups[r.i])
		el.Key, el.Version = t.Key(i), t.Version(i)
		return el
	}
	it := t.itemOf(r)
	e := t.entries[it.ID]
	if e == nil {
		e = t.put(it)
	}
	if e.el == nil || e.elVer != e.ver {
		e.el = t.build(e)
		if t.mq != nil {
			var mirrors map[*widget.Element]bool
			if e.diff != nil {
				mirrors = e.diff.mirrors
			}
			e.el = t.mq.mark(it.ID, e.el, mirrors)
		}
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
		return t.userElement(e)
	case harness.ItemAgent:
		return t.agentElement(e)
	case harness.ItemCompaction:
		if conv.IsContinuedNotice(it) {
			return t.dividerElement(continuedLabel(it))
		}
		return t.dividerElement(compactionLabel(it))
	case harness.ItemPlan:
		return t.planElement(e)
	case itemPhase:
		return t.phaseElement(e)
	}
	if t.under[it.ID] {
		// an agent of a workflow under its phase
		el := widget.Col(t.cardElement(e))
		el.Pad = widget.Insets{Left: 2}
		return el
	}
	return t.cardElement(e)
}

// continuedLabel is the label of the divider that opens a conversation
// spawned to continue another (conv.ContinuedID, conv.ForkedID), or
// forked from another by its user at the point of the fork: that it
// continues the conversation the item's text names, or was forked from
// it.
func continuedLabel(it harness.Item) string {
	if conv.IsForkedNotice(it) {
		return ui.AI("forked-from", it.Text)
	}
	return ui.AI("continued-from", it.Text)
}

// gutter is the column of the mark before a row of a picker or a card:
// two cells.
func gutter(glyph string, st screen.Style) *widget.Element {
	g := widget.Label(glyph, st)
	g.W = widget.Fixed(2)
	return g
}

// markCol is the column of the mark before a row of the transcript (a
// message, a step of a plan, a card's header): two cells, the glyph in
// style and the rest blanks of ground, the ground of the row. It is drawn,
// not written as text, so a selection never takes it: a copy of a message
// is its text alone, and a press on the mark selects from the start of the
// row's text (widget's selection).
func (st *styles) markCol(glyph string, style, ground screen.Style) *widget.Element {
	gs := style
	if gs.Bg.Kind == 0 {
		gs.Bg = ground.Bg
	}
	if gs.Ul.Kind == 0 {
		gs.Ul = ground.Ul
	}
	ground.Link = ""
	return &widget.Element{
		W:       widget.Fixed(2),
		Measure: func(int) int { return 1 },
		Draw: func(c *screen.Canvas) {
			w, h := c.Size()
			c.Fill(screen.Rect{W: w, H: h}, screen.Cell{S: " ", W: 1, Style: ground})
			widget.DrawText(c, 0, 0, w, glyph, gs, st.mode2027)
		},
	}
}

// userElement is a message of the user: the prompt mark and the text as
// it was typed, then its images below it (image.go), on the raised ground
// where the theme has one. A note devtools queued itself (conv.IsNote, the
// note of a spawned conversation's turn) is not the user's: its text goes
// without the mark it opens with, under a muted label that says so. The
// mark of a message on its way to the harness is muted.
func (t *transcript) userElement(e *entry) *widget.Element {
	st := t.st
	it := e.item
	body := it.Text
	note := conv.IsNote(it)
	if note {
		body = strings.TrimPrefix(body, conv.NoteMark)
	}
	text := widget.Text(widget.Span{Text: strings.TrimRight(body, "\n"), Style: st.prompt})
	text.W = widget.Fill(1)
	if note {
		text = widget.Col(widget.Label(ui.AI("note-from-devtools"), st.muted), text)
		text.W = widget.Fill(1)
	}
	if len(e.images) > 0 {
		images := t.imageElements(e.images, st.userGround)
		if strings.TrimSpace(it.Text) != "" {
			images[0].Pad.Top = 1
			images = append([]*widget.Element{text}, images...)
		}
		text = widget.Col(images...)
		text.W = widget.Fill(1)
	}
	mark := st.accent
	if e.echo {
		mark = st.comment
	}
	row := widget.RowOf(st.railCol(st.theme.Glyph(ui.GlyphPrompt), mark, st.userGround, 0, false, e.down), text)
	row.Style = st.userGround
	out := widget.Col(row)
	if e.gap {
		// A blank line under the message keeps it apart from what the
		// turn does; the rail goes on through it to the turn's first item.
		gap := st.railCol("", st.comment, screen.Style{}, -1, false, e.down)
		gap.H = widget.Fixed(1)
		out = widget.Col(row, gap)
	}
	out.Pad = widget.Insets{Top: 1}
	return out
}

// narrowBelow is the width of the main column below which a card's header
// sets its tool in no column (toolColumn), so that the argument and how
// the card ended keep the cells.
const narrowBelow = 60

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
	body.Pad = widget.Insets{Top: 1}
	return widget.RowOf(st.railCol(st.theme.Glyph(ui.GlyphWorking), mark, screen.Style{}, 1, e.up, e.down), body)
}

// dividerElement is a line across the transcript with a label: what
// happened between two turns, such as a compaction.
func (t *transcript) dividerElement(label string) *widget.Element {
	return t.ruleRow(label, t.st.muted)
}

// failElement is the row of a turn that failed: the failure's mark in the
// column of the rail, hanging on the rail of the item above when it is of
// the turn, and the words in the error colour, wrapped.
func (t *transcript) failElement(f turnFail) *widget.Element {
	st := t.st
	if f.quiet {
		return t.ruleRow(f.text, st.muted)
	}
	if f.note {
		return t.ruleRow(f.text, st.warning)
	}
	text := widget.Text(widget.Span{Text: f.text, Style: st.err})
	text.W = widget.Fill(1)
	text.Pad = widget.Insets{Top: 1}
	return widget.RowOf(st.railCol(st.theme.Glyph(ui.GlyphFailed), st.err, screen.Style{}, 1, f.up, false), text)
}

// ruleRow is a line across the transcript with label in style on it.
func (t *transcript) ruleRow(label string, style screen.Style) *widget.Element {
	st := t.st
	l := widget.Label(" "+label+" ", style)
	left, right := ruleElement(st), ruleElement(st)
	left.W, right.W = widget.Fixed(2), widget.Fill(1)
	row := widget.RowOf(left, l, right)
	row.Pad = widget.Insets{Top: 1}
	return row
}

// compactionLabel is the label of a compaction's divider: that it runs,
// failed, was cut or was skipped (declined: a hook of the harness blocked
// it), or, once done, that it happened, with what started it
// and the tokens before when the harness said. The host's summary of a
// switch of harness is a compaction item done without either, and keeps
// the plain label.
func compactionLabel(it harness.Item) string {
	switch it.State {
	case harness.ItemRunning:
		return ui.AI("compacting")
	case harness.ItemFailed:
		return ui.AI("compact-failed")
	case harness.ItemInterrupted:
		return ui.AI("compact-interrupted")
	case harness.ItemDeclined:
		return ui.AI("compact-skipped")
	}
	return ui.AI("compacted-how", string(it.Trigger), strconv.FormatInt(it.Before, 10))
}

// planElement is a plan as a checklist that updates in place: its label,
// the plan's text (codex's plan mode) or the explanation of the update as
// markdown, then a row per step: a tick for a step done, the working mark
// for the step in progress, which spins while the plan is live
// (planLive), and the idle mark for the others. The step in progress says
// what it does (its Active form) when the harness gave one. The element
// keeps its key, the item's, so a plan above the view that grows leaves
// the reader's anchor where it was.
func (t *transcript) planElement(e *entry) *widget.Element {
	st := t.st
	it := e.item
	col := widget.Col(widget.Label(ui.AI("plan"), st.strong))
	if it.Text != "" {
		if e.md == nil {
			e.md = &mdDoc{}
		}
		e.md.update(it.Text, it.State != harness.ItemRunning)
		body := widget.Col(e.md.mdElements(it.ID, st)...)
		body.Gap = 1
		body.Pad = widget.Insets{Bottom: 1}
		col.Children = append(col.Children, body)
	}
	live := t.planLive(it)
	for _, s := range it.Steps {
		glyph, gstyle, tstyle, label := st.theme.Glyph(ui.GlyphIdle), st.muted, st.ink, s.Text
		animating := false
		switch s.Status {
		case harness.StepCompleted:
			glyph, gstyle, tstyle = st.theme.Glyph(ui.GlyphDone), st.accent, st.muted
		case harness.StepInProgress:
			glyph, gstyle, tstyle = st.theme.Glyph(ui.GlyphWorking), st.warning, st.strong
			if live {
				glyph, gstyle, animating = st.theme.Glyph(spinner[t.frame%len(spinner)]), st.accent, true
			}
			if s.Active != "" {
				label = s.Active
			}
		}
		text := widget.Text(inline(label, tstyle, st)...)
		text.W = widget.Fill(1)
		row := widget.RowOf(st.markCol(glyph, gstyle, screen.Style{}), text)
		row.Animating = animating
		col.Children = append(col.Children, row)
	}
	col.Pad = widget.Insets{Top: 1}
	col.W = widget.Fill(1)
	return widget.RowOf(st.railCol(st.theme.Glyph(ui.GlyphWorking), st.accent, screen.Style{}, 1, e.up, e.down), col)
}

// isCard reports whether items of type tp are drawn as a card.
func isCard(tp harness.ItemType) bool {
	switch tp {
	case harness.ItemUser, harness.ItemAgent, harness.ItemCompaction, harness.ItemPlan, itemPhase:
		return false
	}
	return true
}

// toggle opens or closes the card of the item id, or the fold of a turn
// when id is the key of its fold line (keyFold and the turn's key).
func (t *transcript) toggle(id string) bool {
	if key, ok := strings.CutPrefix(id, keyFold); ok {
		return t.toggleFold(key)
	}
	e := t.entries[id]
	if e == nil || !isCard(e.item.Type) {
		return false
	}
	e.expanded = !e.expanded
	if !e.expanded {
		e.whole = false
	}
	t.bump(e)
	return true
}

// showWhole shows the card of the item id whole, open and past the caps
// of its body (bodyLines, the panels of its output and its diffs,
// maxDiffRows), or, on a card shown whole already, as before; false for
// an item that is no card. Closing the card ends it too.
func (t *transcript) showWhole(id string) bool {
	e := t.entries[id]
	if e == nil || !isCard(e.item.Type) {
		return false
	}
	if e.expanded && e.whole {
		e.whole = false
	} else {
		e.expanded, e.whole = true, true
	}
	t.bump(e)
	return true
}

// setLoading notes that the whole item id is being read, or no longer.
func (t *transcript) setLoading(id string, on bool) {
	if e := t.entries[id]; e != nil && e.loading != on {
		e.loading = on
		t.bump(e)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// onRail reports whether items of type tp hang on the rail of their turn:
// every item but a compaction, which is drawn as a divider between turns.
func onRail(tp harness.ItemType) bool { return tp != harness.ItemCompaction && tp != itemPhase }

// linkRail works out the rail of every turn: the line in the column of the
// marks that joins a message of the user to the items of the turn it
// started, like the graph of git log. An item is joined to the row above
// it when both hang on the rail, nothing (a divider) is between them, and
// both belong to one turn (sameTurn); the last item goes on below while
// its turn runs. The fold line of a turn hangs on the rail as an item of
// its turn would (itemFold). The row of a failed turn hangs on the rail of
// the row right above it when that row is of the turn. An entry whose
// links change is bumped, so it is drawn again; a fold line and a row of a
// failed turn tell their links in their versions.
func (t *transcript) linkRail() {
	type link struct {
		it       *harness.Item // what the row stands as on the rail; nil for a row off it
		e        *entry
		fold     *turnGroup
		up, down bool
	}
	links := make([]link, len(t.rows))
	for k := range t.fails {
		t.fails[k].up = false
	}
	folds := make([]harness.Item, len(t.groups))
	for i, r := range t.rows {
		l := &links[i]
		switch r.kind {
		case rowItem, rowEcho:
			if l.e = t.entries[t.itemOf(r).ID]; l.e != nil && onRail(l.e.item.Type) {
				l.it = &l.e.item
			}
		case rowFold:
			l.fold = &t.groups[r.i]
			folds[r.i] = harness.Item{Turn: l.fold.turn, Type: itemFold}
			l.it = &folds[r.i]
		}
		if i == 0 {
			continue
		}
		it, prev := l.it, links[i-1].it
		if r.kind == rowFail && prev != nil && prev.Turn != "" && prev.Turn == t.fails[r.i].turn {
			links[i-1].down, t.fails[r.i].up = true, true
		}
		if it != nil && prev != nil && sameTurn(*prev, *it) {
			l.up, links[i-1].down = true, true
		}
	}
	if n := len(links); n > 0 && links[n-1].it != nil && t.turn != "" &&
		(links[n-1].it.Turn == "" || links[n-1].it.Turn == t.turn) {
		links[n-1].down = true
	}
	for i, l := range links {
		if l.e != nil && l.e.item.Type == harness.ItemUser {
			if gap := i+1 == len(t.rows) || !t.spaced(t.rows[i+1]); gap != l.e.gap {
				l.e.gap = gap
				t.bump(l.e)
			}
		}
		if l.fold != nil {
			l.fold.up, l.fold.down = l.up, l.down
		}
		if l.e != nil && (l.e.up != l.up || l.e.down != l.down) {
			l.e.up, l.e.down = l.up, l.down
			t.bump(l.e)
		}
	}
}

// spaced reports whether row r has a blank line of its own over it: a
// message, a plan, a phase of a workflow, a divider and the rows of a
// failed turn and of the end do; a card and the fold line of a turn do
// not.
func (t *transcript) spaced(r row) bool {
	switch r.kind {
	case rowFold:
		return false
	case rowItem:
		return !isCard(t.items[r.i].Type)
	}
	return true
}

// railCol is the column of the marks of an item on the rail: two cells,
// glyph in style on row node, the rail in comment above it when up and
// below it when down, and blanks of ground elsewhere. Like markCol it is
// drawn, not written, so a selection never takes it.
func (st *styles) railCol(glyph string, style, ground screen.Style, node int, up, down bool) *widget.Element {
	gs := style
	if gs.Bg.Kind == 0 {
		gs.Bg = ground.Bg
	}
	rail := st.comment
	ground.Link = ""
	line := st.theme.Glyph(ui.GlyphDividerV)
	return &widget.Element{
		W:       widget.Fixed(2),
		Measure: func(int) int { return node + 1 },
		Draw: func(c *screen.Canvas) {
			w, h := c.Size()
			c.Fill(screen.Rect{W: w, H: h}, screen.Cell{S: " ", W: 1, Style: ground})
			for y := range h {
				switch {
				case y == node:
					widget.DrawText(c, 0, y, w, glyph, gs, st.mode2027)
				case y < node && up, y > node && down:
					rs := rail
					if y > node {
						rs.Bg = ground.Bg
					}
					c.Set(0, y, screen.Cell{S: line, W: 1, Style: rs})
				}
			}
		},
	}
}

// sameTurn reports whether item b, right after item a, belongs to a's
// turn: by their turns' ids where both have one, so a message steered into
// a running turn stays on its rail and a turn that opens with a tool call
// starts one of its own; else b goes on a's turn unless it is a message of
// the user, which starts the next.
func sameTurn(a, b harness.Item) bool {
	if a.Turn != "" && b.Turn != "" {
		return a.Turn == b.Turn
	}
	return b.Type != harness.ItemUser
}
