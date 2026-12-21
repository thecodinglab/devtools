package tui

import (
	"hash/fnv"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The search of the transcript: / in normal mode (and in the transcript),
// or ctrl+r, opens a bar above the composer, and what is typed there is
// looked for in the items of the conversation (the
// conv.State the view holds, not the cells painted): the text of messages
// as it was written, and of every card its header, command, output,
// arguments, result, diffs and error, whether the card is open or not and
// whether the fold of its turn (fold.go) hides it or not. An upper-case
// letter in the query makes it match case; without one it ignores case
// (smart case).
//
// Matches are counted per item by a pass on the screen's goroutine that
// goes from the newest item to the oldest and stops after searchItems
// items or searchBudget of time, whichever comes first, and goes on in the
// next message (searchMsg), as widget.Scroll.Measure does between frames:
// a transcript of thousands of items never makes a frame late. An item is
// counted again only when it changed. The newest match becomes the
// current one as soon as it is found; while the query is typed, up (or
// ctrl+r, ctrl+p) goes to the next older match and down (or shift+enter,
// ctrl+n) to the next newer one, round the ends. enter puts the line
// cursor of the transcript (select.go) on the current match and gives the
// transcript the keys, the bar staying with its query and its count: there
// n goes on to the next older match and N to the next newer one, the
// cursor following, / types the query again, and esc closes the bar. The current match's card is opened (and closed again when the
// search moves on to another item), as is the fold of its turn that hid it
// (closed again when the search moves on to another turn), and the
// transcript, and a capped panel the match lies in, scroll to show it. esc
// while the query is typed closes the bar, and gives the keys back to
// where it was opened from; enter with no match does too.
//
// The marks are painted from the elements of the items: every occurrence
// in the text an element draws (widget.Element.Marks), the current one in
// the stronger style. Text drawn by a Draw function (a table) is counted
// but not marked. An item counts its occurrences in its source text, so
// the k-th match of an item is the k-th occurrence drawn, or the last one
// drawn when it draws fewer (markdown that hides a link's address). Text
// drawn twice for one line of the source, the right-hand copy of a
// context line of a side-by-side diff, is marked in both places and is
// one occurrence, the left-hand one.

// searchItems and searchBudget bound one step of the search's pass: the
// items counted, and the time taken once one has been.
const (
	searchItems  = 500
	searchBudget = 2 * time.Millisecond
)

// searchMsg asks for the next step of the search's pass.
type searchMsg struct{}

// search is the search bar and the state of its pass.
type search struct {
	field composer
	f     finder
	gen   uint64 // the query's generation (Model.searchGen); an entry counted under another is stale

	cur    string // the item of the current match, "" none yet
	k      int    // the index of the current match among the item's
	opened string // the card the search opened, closed again when it moves on
	fold   string // the turn whose fold the search opened, closed again when it moves on to another turn

	next    int // the item the pass looks at next, counting down round the items
	clean   int // the items looked at since one was counted
	running bool
	done    bool
	reveal  bool // the next frame shows the current match
	typing  bool // the query has the keys; else the transcript has them
	follow  bool // the line cursor goes to the current match when it is shown
	line    int  // the line of the current match in its item, as the last frame showed it
	seek    int  // a move to the next match (-1 older, 1 newer) that waits for the pass
	scanned int  // the items counted by the last step

	total, pos int // the matches counted, and the place of the current one (from 1)
}

// openSearch opens the search bar, empty, or types the query of the open
// one again; the line cursor stays where it is, for esc to go back to.
func (m *Model) openSearch() tea.Cmd {
	m.vim.keys = ""
	if m.find == nil {
		m.find = &search{field: composer{want: -1}}
	}
	m.find.typing = true
	m.find.field.cur = len(m.find.field.s)
	m.lines.extend = false
	m.dirty = true
	return nil
}

// confirmSearch is enter in the query: the line cursor goes to the
// current match, and the transcript has the keys; with no match the bar
// closes.
func (m *Model) confirmSearch() tea.Cmd {
	s := m.find
	if s.cur == "" {
		m.closeSearch()
		return nil
	}
	s.typing, s.follow, s.reveal = false, true, true
	if !m.lines.on {
		m.lines = lineMode{on: true, key: s.cur}
		m.vim.keys = ""
	}
	m.dirty = true
	return nil
}

// followMatch puts the line cursor on the current match after a frame
// showed it, when the search asked for that.
func (m *Model) followMatch() bool {
	s := m.find
	if s == nil || !s.follow || !m.lines.on || s.cur == "" {
		return false
	}
	s.follow = false
	if i := m.rowIndex(s.cur); i >= 0 {
		m.lines.key, m.lines.line, m.lines.extend = s.cur, s.line, false
		m.selectLines()
		return true
	}
	return false
}

// closeSearch closes the search bar and takes its marks away; the card it
// opened stays open.
func (m *Model) closeSearch() {
	if m.find == nil {
		return
	}
	m.find = nil
	if m.tr.mq != nil {
		m.tr.mq = nil
		m.tr.bumpAll()
	}
	m.dirty = true
}

// searchKey handles a key while the query of the search is typed; ok
// false hands it on to the view's keys (pgup and pgdown, ctrl+o, ctrl+t,
// ctrl+d, alt+up).
func (m *Model) searchKey(act action, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	f := &m.find.field
	switch act {
	case actInterrupt, actQuit:
		m.closeSearch()
		return nil, true
	case actSend:
		return m.confirmSearch(), true
	case actSearch, actUp:
		return m.searchMove(-1), true
	case actNewline, actDown:
		return m.searchMove(1), true
	case actLeft:
		f.Left()
	case actRight:
		f.Right()
	case actHome:
		f.Home()
	case actEnd:
		f.End()
	case actBackspace:
		f.Backspace()
	case actDelete:
		f.Delete()
	case actKillToStart:
		f.KillToStart()
	case actKillWord:
		f.KillWord()
	case actKillLine:
		f.KillLine()
	case actSpace:
		f.Insert(" ")
	case actEOF:
		// ctrl+d over a query typed edits nothing and does not quit.
		return nil, f.Text() != ""
	case actPageUp, actPageDown, actExpand, actChildren, actTranscript:
		return nil, false
	default:
		t := typed(msg)
		if t == "" {
			return nil, true
		}
		f.Insert(t)
	}
	m.dirty = true
	return m.searchQuery(), true
}

// searchQuery starts the search of the query typed, when it changed: every
// item is counted again, the newest first, in steps.
func (m *Model) searchQuery() tea.Cmd {
	s, t := m.find, m.tr
	q := s.field.Text()
	if q == s.f.q {
		return nil
	}
	s.f = newFinder(q)
	m.searchGen++
	s.gen = m.searchGen
	s.cur, s.k, s.total, s.pos, s.seek = "", 0, 0, 0, 0
	s.next, s.clean, s.done = len(t.items)-1, 0, false
	t.mq = nil
	if q != "" {
		h := fnv.New64a()
		h.Write([]byte(q))
		if s.f.fold {
			h.Write([]byte{0})
		}
		t.mq = &markQuery{f: s.f, salt: h.Sum64()}
	}
	t.bumpAll()
	more := m.searchStep()
	m.recount()
	if more {
		return m.searchMore()
	}
	return nil
}

// searchMore asks for the next step of the pass, unless one is on its way.
func (m *Model) searchMore() tea.Cmd {
	s := m.find
	if s == nil || s.running {
		return nil
	}
	s.running = true
	return func() tea.Msg { return searchMsg{} }
}

// searchKick starts the pass again after the items changed: it counts
// those that changed, and the new ones.
func (m *Model) searchKick() tea.Cmd {
	s := m.find
	if s == nil || s.f.q == "" {
		return nil
	}
	s.clean, s.done = 0, false
	return m.searchMore()
}

// searchRun is one step of the pass, and a move to the next match that
// waited for it.
func (m *Model) searchRun() tea.Cmd {
	s := m.find
	if s == nil {
		return nil
	}
	s.running = false
	more := m.searchStep()
	m.recount()
	m.dirty = true
	var cmd tea.Cmd
	if s.seek != 0 {
		cmd = m.searchMove(s.seek)
	}
	if more {
		return tea.Batch(cmd, m.searchMore())
	}
	return cmd
}

// stale reports whether entry e has not been counted for the query, or
// was counted for another snapshot of its item than it.
func (m *Model) stale(e *entry, it harness.Item) bool {
	return e.hitGen != m.find.gen || !sameItem(e.hitItem, it)
}

// count counts the matches of item it, whose entry is e.
func (m *Model) count(e *entry, it harness.Item) {
	e.hits, e.hitGen, e.hitItem = m.find.f.countItem(it), m.find.gen, it
}

// searchStep counts the items that are stale, going round from the newest
// to the oldest from where the last step stopped, until searchItems were
// counted or searchBudget has passed since the step began. It reports
// whether items are left; none are after a whole round without a stale
// one.
func (m *Model) searchStep() (more bool) {
	s, t := m.find, m.tr
	s.scanned = 0
	n := len(t.items)
	if s.f.q == "" || n == 0 {
		s.done = true
		return false
	}
	start := time.Now()
	for s.clean < n {
		if s.next < 0 || s.next >= n {
			s.next = n - 1
		}
		it := t.items[s.next]
		if e := t.entries[it.ID]; e != nil && m.stale(e, it) {
			if s.scanned >= searchItems || s.scanned > 0 && time.Since(start) >= searchBudget {
				return true
			}
			m.count(e, it)
			s.scanned++
			s.clean = 0
		}
		s.clean++
		s.next--
	}
	s.done = true
	return false
}

// recount sums the matches counted, finds the place of the current one,
// and makes the newest match counted the current one when there is none
// (or the current item no longer matches).
func (m *Model) recount() {
	s, t := m.find, m.tr
	total, pos, newest := 0, 0, -1
	have := false
	for i, it := range t.items {
		e := t.entries[it.ID]
		if e == nil || e.hitGen != s.gen {
			if e != nil && it.ID == s.cur {
				have = true // not counted again yet: it stays
			}
			continue
		}
		if it.ID == s.cur && e.hits > 0 {
			if s.k >= e.hits {
				m.setCurrent(it.ID, e.hits-1)
			}
			have, pos = true, total+s.k+1
		}
		if e.hits > 0 {
			newest = i
		}
		total += e.hits
	}
	s.total, s.pos = total, pos
	if !have && newest >= 0 {
		e := t.entries[t.items[newest].ID]
		m.setCurrent(t.items[newest].ID, e.hits-1)
		m.recount()
		return
	}
	if !have && s.cur != "" {
		s.cur, s.k = "", 0
		if t.mq != nil {
			t.mq.cur = ""
		}
	}
}

// searchMove moves to the next match: dir -1 the next older, 1 the next
// newer, round the ends. Items not counted yet on the way are counted, at
// most searchItems of them; past that the move waits for the pass.
func (m *Model) searchMove(dir int) tea.Cmd {
	s, t := m.find, m.tr
	s.seek = 0
	if s.cur == "" {
		return nil
	}
	i := slices.IndexFunc(t.items, func(it harness.Item) bool { return it.ID == s.cur })
	e := t.entries[s.cur]
	if i < 0 || e == nil {
		return nil
	}
	if k := s.k + dir; e.hitGen == s.gen && k >= 0 && k < e.hits {
		m.setCurrent(s.cur, k)
		m.recount()
		return nil
	}
	n, counted := len(t.items), 0
	for step := 1; step <= n; step++ {
		j := ((i+dir*step)%n + n) % n
		it := t.items[j]
		f := t.entries[it.ID]
		if f == nil {
			continue
		}
		if m.stale(f, it) {
			if counted >= searchItems {
				s.seek = dir
				return m.searchMore()
			}
			m.count(f, it)
			counted++
		}
		if f.hits > 0 {
			k := f.hits - 1
			if dir > 0 {
				k = 0
			}
			m.setCurrent(it.ID, k)
			m.recount()
			return nil
		}
	}
	return nil
}

// setCurrent makes match k of item id the current one: the fold of its
// turn opens when it hides the item, and its card opens (the card and the
// fold the search opened before close, the fold only for another turn),
// both items are built again with their marks, and the next frame shows
// it.
func (m *Model) setCurrent(id string, k int) {
	s, t := m.find, m.tr
	if s.cur != id || s.k != k {
		if e := t.entries[s.cur]; e != nil {
			t.bump(e)
		}
		if s.opened != "" && s.opened != id {
			if e := t.entries[s.opened]; e != nil && e.expanded {
				t.toggle(s.opened)
			}
			s.opened = ""
		}
		if s.fold != "" && s.fold != t.turnOf(id) {
			t.setFold(s.fold, false)
			s.fold = ""
		}
		s.cur, s.k = id, k
		if t.mq != nil {
			t.mq.cur, t.mq.k, t.mq.curKey = id, k, ""
		}
		if e := t.entries[id]; e != nil {
			t.bump(e)
		}
	}
	// The match is shown whether it changed or not: n on the only match
	// shows it again after its fold or its card was closed.
	if key := t.foldOf(id); key != "" && !t.foldOpen(key) {
		t.setFold(key, true)
		s.fold = key
	}
	if e := t.entries[id]; e != nil && isCard(e.item.Type) && !e.expanded {
		t.toggle(id)
		s.opened = id
	}
	s.reveal = true
	m.dirty = true
}

// revealMatch scrolls the current match into view, in the panel it lies
// in and in the transcript: the transcript only when the match is not
// shown, putting it a third down the view. It reports whether the frame
// is to be painted again.
func (m *Model) revealMatch() bool {
	s, t := m.find, m.tr
	mq := t.mq
	if s.cur == "" || mq == nil {
		return false
	}
	i := m.rowIndex(s.cur)
	w, h, ok := m.transcriptView()
	if i < 0 || !ok {
		return false
	}
	box := m.p.Layout(t.Element(i), w, -1)
	row, again := 0, false
	if mq.curKey != "" {
		if r, ok := box.MarkRect(mq.curKey, mq.curMark); ok {
			row = r.Y
			if mq.panel != nil {
				if pr, ok := box.Rects()[mq.panelKey]; ok {
					in := r.Y - pr.Y
					top, _, view := mq.panel.Position()
					if view == 0 || in < top || in >= top+view {
						top = max(in-1, 0)
						mq.panel.ScrollToLine(top)
						again = true
					}
					row = pr.Y + min(max(in-top, 0), max(pr.H-1, 0))
				}
			}
		}
	}
	s.line = row
	for _, v := range m.scroll.Visible() {
		if v.Key == s.cur {
			if y := v.Y + row; y >= 0 && y < h {
				return again
			}
			break
		}
	}
	m.scroll.ScrollToLine(s.cur, max(row-h/3, 0))
	return true
}

// searchCount is what the bar says of the matches.
func (m *Model) searchCount() string {
	s := m.find
	switch {
	case s.f.q == "":
		return ""
	case s.total == 0 && !s.done:
		return ui.AI("searching")
	case s.total == 0:
		return ui.AI("search-none")
	case !s.done:
		return ui.AI("search-count-more", itoa(max(s.pos, 1)), itoa(s.total))
	}
	return ui.AI("search-count", itoa(max(s.pos, 1)), itoa(s.total))
}

// searchElement is the search bar, above the composer: its label, the
// query and where the search is.
func (m *Model) searchElement() *widget.Element {
	st := m.styles
	s := m.find
	avail := max(m.mainWidth()-2, 1)
	labelText, count := ui.AI("search-label"), m.searchCount()
	countW := max(ui.Width(count), 12)
	fixed := ui.Width(labelText) + 1 + countW + 2
	fw := max(avail-fixed, 1)
	lstyle := st.accent
	lstyle.Attrs |= screen.Bold
	label := widget.Label(labelText, lstyle)
	label.Pad = widget.Insets{Right: 1}
	field := s.field.element(keySearchField, fw, 1, ui.AI("search-placeholder"), st.ink, st.comment, st.ink, st.mode2027)
	field.W = widget.Fixed(fw)
	cstyle := st.muted
	if s.f.q != "" && s.total == 0 && s.done {
		cstyle = st.warning
	}
	cl := widget.Label(count, cstyle)
	cl.W = widget.Fixed(countW + 2)
	cl.Pad = widget.Insets{Left: 2}
	row := widget.RowOf(label, field, cl)
	row.Key = keySearch
	row.Pad = widget.PadXY(1, 0)
	row.H = widget.Fixed(1)
	return row
}

// markQuery is what the transcript marks while a search is open: the
// query, and the item and the index among its matches of the current one.
// salt is mixed into the version of every element that holds a mark, so
// the layout cache tells it from the same element unmarked. Building the
// current item records where its current mark went.
type markQuery struct {
	f    finder
	cur  string
	k    int
	salt uint64

	curKey   string // the element holding the current mark, "" none drawn
	curMark  int    // its index in the element's Marks
	panelKey string // the capped panel it lies in, "" none
	panel    *widget.Panel
}

// markRef is one mark set while an item is marked: the element (a copy)
// and the mark's index in it, and the capped panel around it.
type markRef struct {
	el       *widget.Element
	i        int
	panelKey string
	panel    *widget.Panel
}

// mark returns el, the element of the item id, with the occurrences of the
// query marked in the text its elements draw. Elements are never changed:
// one that gets marks, and every one above it, is a copy, as built
// elements may be kept and shown again (a diff's). The current match of
// the current item is the k-th mark, or its last, not counting the marks
// of mirrors: text elements that repeat another of the item (the
// right-hand copy of a context line side by side), whose source has the
// text once.
func (mq *markQuery) mark(id string, el *widget.Element, mirrors map[*widget.Element]bool) *widget.Element {
	mk := marker{f: &mq.f, salt: mq.salt, mirrors: mirrors}
	cur := id == mq.cur
	if cur {
		mk.salt ^= uint64(mq.k+1) * 0x9e3779b97f4a7c15
		mq.curKey, mq.panelKey, mq.panel = "", "", nil
	}
	out := mk.tree(el, "", nil)
	if refs := mk.refs; cur && len(refs) > 0 {
		r := refs[min(mq.k, len(refs)-1)]
		r.el.Marks[r.i].Current = true
		if r.el.Key == "" {
			r.el.Key = id + keyMatch
		}
		mq.curKey, mq.curMark, mq.panelKey, mq.panel = r.el.Key, r.i, r.panelKey, r.panel
	}
	return out
}

// marker is one pass of mark over an item's elements: the query, the salt
// of the versions, the mirrors whose marks are not matches of their own,
// and the marks that are, in the order they are drawn.
type marker struct {
	f       *finder
	salt    uint64
	mirrors map[*widget.Element]bool
	refs    []markRef
}

// tree marks el and what is under it, recording each mark that is a match
// in refs; pk and pn are the capped panel around el.
func (mk *marker) tree(el *widget.Element, pk string, pn *widget.Panel) *widget.Element {
	if el == nil || el.Scroll != nil {
		return el
	}
	if el.Panel != nil && el.Key != "" {
		pk, pn = el.Key, el.Panel
	}
	if len(el.Spans) > 0 || el.Stream != nil {
		var ms []widget.Mark
		mk.f.each(el.Text(), func(a, b int) { ms = append(ms, widget.Mark{Start: a, End: b}) })
		if len(ms) == 0 {
			return el
		}
		c := *el
		c.Marks = ms
		c.Version = mixVersion(c.Version, mk.salt)
		if !mk.mirrors[el] {
			for i := range ms {
				mk.refs = append(mk.refs, markRef{el: &c, i: i, panelKey: pk, panel: pn})
			}
		}
		return &c
	}
	var kids []*widget.Element
	for i, ch := range el.Children {
		if nc := mk.tree(ch, pk, pn); nc != ch {
			if kids == nil {
				kids = slices.Clone(el.Children)
			}
			kids[i] = nc
		}
	}
	if kids == nil {
		return el
	}
	c := *el
	c.Children = kids
	c.Version = mixVersion(c.Version, mk.salt)
	return &c
}

// mixVersion mixes salt into a version other than 0 (an element without
// one stays without).
func mixVersion(v, salt uint64) uint64 {
	if v == 0 {
		return 0
	}
	return (v^salt)*0x100000001b3 | 1
}

// bumpAll gives every entry a new version: the items are built again with
// the marks of a new query, or without marks.
func (t *transcript) bumpAll() {
	for _, e := range t.entries {
		t.bump(e)
	}
}

// finder finds a query in text: as it is when the query has an upper-case
// letter, else ignoring case (by Unicode's simple folding; an ASCII query
// in a faster way of its own).
type finder struct {
	q     string
	fold  bool
	ascii bool
	low   string // the query in lower case, for an ASCII query that ignores case
}

func newFinder(q string) finder {
	f := finder{q: q, fold: strings.IndexFunc(q, unicode.IsUpper) < 0, ascii: true}
	for i := 0; i < len(q); i++ {
		if q[i] >= utf8.RuneSelf {
			f.ascii = false
			break
		}
	}
	if f.fold && f.ascii {
		f.low = strings.ToLower(q)
	}
	return f
}

// each calls fn with the byte range of every match in s, left to right,
// none overlapping.
func (f *finder) each(s string, fn func(start, end int)) {
	q := f.q
	if q == "" {
		return
	}
	switch {
	case !f.fold:
		for at := 0; ; {
			i := strings.Index(s[at:], q)
			if i < 0 {
				return
			}
			fn(at+i, at+i+len(q))
			at += i + len(q)
		}
	case f.ascii:
		f.eachASCII(s, fn)
	default:
		for i := 0; i < len(s); {
			if n := foldPrefix(s[i:], q); n > 0 {
				fn(i, i+n)
				i += n
				continue
			}
			_, sz := utf8.DecodeRuneInString(s[i:])
			i += sz
		}
	}
}

// eachASCII is each of an ASCII query that ignores case: it jumps from one
// place of the query's first letter, in either case, to the next.
func (f *finder) eachASCII(s string, fn func(start, end int)) {
	low := f.low
	n := len(low)
	c0 := low[0]
	c1 := c0
	if c0 >= 'a' && c0 <= 'z' {
		c1 = c0 - 'a' + 'A'
	}
	next := func(c byte, from int) int {
		if j := strings.IndexByte(s[from:], c); j >= 0 {
			return from + j
		}
		return len(s)
	}
	p0, p1 := next(c0, 0), len(s)
	if c1 != c0 {
		p1 = next(c1, 0)
	}
	for i := 0; ; {
		if p0 < i {
			p0 = next(c0, i)
		}
		if c1 != c0 && p1 < i {
			p1 = next(c1, i)
		}
		i = min(p0, p1)
		if i+n > len(s) {
			return
		}
		if equalLowerASCII(s[i:i+n], low) {
			fn(i, i+n)
			i += n
		} else {
			i++
		}
	}
}

// equalLowerASCII reports whether s equals low, an ASCII text in lower
// case, ignoring the case of s's ASCII letters.
func equalLowerASCII(s, low string) bool {
	for i := 0; i < len(low); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != low[i] {
			return false
		}
	}
	return true
}

// foldPrefix is the length of the prefix of s that equals q under simple
// case folding, 0 when none does.
func foldPrefix(s, q string) int {
	at := 0
	for _, r := range q {
		if at >= len(s) {
			return 0
		}
		c, sz := utf8.DecodeRuneInString(s[at:])
		if !equalFold(c, r) {
			return 0
		}
		at += sz
	}
	return at
}

// equalFold reports whether two runes are one under simple case folding.
func equalFold(a, b rune) bool {
	if a == b {
		return true
	}
	for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
		if r == b {
			return true
		}
	}
	return false
}

// countIn is the number of matches in s.
func (f *finder) countIn(s string) int {
	n := 0
	f.each(s, func(int, int) { n++ })
	return n
}

// countItem is the number of matches in the texts of item it.
func (f *finder) countItem(it harness.Item) int {
	n := 0
	for _, s := range itemTexts(it) {
		n += f.countIn(s)
	}
	return n
}

// itemTexts are the texts of an item a search looks in, in the order the
// item shows them: a message's text as written; a plan's explanation and
// its steps as shown; a card's tool and argument, then its body (a
// command and its output without escapes, the files and their diffs, the
// arguments and the result), then its error. A compaction's divider is
// words of the view, not of the conversation, and is not searched.
func itemTexts(it harness.Item) []string {
	switch it.Type {
	case harness.ItemUser, harness.ItemAgent:
		return []string{it.Text}
	case harness.ItemCompaction:
		return nil
	case harness.ItemPlan:
		out := []string{it.Text}
		for _, s := range it.Steps {
			if s.Status == harness.StepInProgress && s.Active != "" {
				out = append(out, s.Active)
			} else {
				out = append(out, s.Text)
			}
		}
		return out
	}
	tool, arg := cardTitle(it)
	out := []string{tool, arg}
	switch it.Type {
	case harness.ItemCommand:
		out = append(out, it.Command, ansi.Strip(it.Output))
	case harness.ItemFileChange:
		for _, f := range it.Files {
			// the body names a file only when the header does not (diffElements)
			if len(it.Files) > 1 || f.MovePath != "" {
				out = append(out, f.Path, f.MovePath)
			}
			out = append(out, f.Diff)
		}
	case harness.ItemReasoning:
		out = append(out, it.Text)
	case harness.ItemWebSearch:
		out = append(out, it.Query)
	case harness.ItemSubagent:
		out = append(out, it.Text, it.Result)
	case harness.ItemMCP:
		if spawnedID(it) != "" {
			_, _, prompt := spawnCall(it)
			out = append(out, prompt)
			break
		}
		out = append(out, it.Input, ansi.Strip(it.Result), ansi.Strip(it.Output))
	default:
		out = append(out, it.Input, ansi.Strip(it.Result), ansi.Strip(it.Output))
	}
	return append(out, it.Err)
}
