package tui

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The conversation picker (section 5 of docs/ai-plan.md, "Search scopes",
// In the picker; section 8, Pickers): a query field with the scope bar of
// the hub, and under it the conversations that match, newest first, each
// with the badges of the harnesses it ran on, its title, where it ran and
// how long ago it last changed, a live one marked. It runs on its own as
// the screen of devtools ai resume (Pick), and as a modal overlay of a
// view, opened by /resume.
//
// The scopes are the hub's semantics (internal/hub, Model.step) without
// the hub: tab and shift+tab step through them, wrapping, and the query is
// kept across a change of scope. Inside a worktree they are worktree,
// project and all; outside a project, where neither worktree nor project
// can be resolved, directory and all (PickScopes).
//
// The picker never reads a file: it searches through the Search function
// it is given, on a goroutine of a command, so the index's I/O stays the
// caller's and the tests hand it canned results. Every change of the query
// or the scope bumps a generation and cancels the search that runs: a
// change of scope searches at once, a key of the query after
// searchDebounce without another key, and a result is shown only when it
// answers the generation that is current, so a stale search is dropped
// even when its Search did not heed the cancel. The results of the last
// search stay on screen until the next one answers, so typing does not
// flicker; but none of them can be chosen meanwhile, by enter or by a
// click, since they may not match the query or the scope as they are
// now.
//
// A search answers with one page of index.MaxLimit results. Going down
// onto the last result loads the page after it, through the cursor of the
// results shown (index.Results.Next): the page of the same query and
// scope, as any change of them starts a new generation, which drops the
// page on its way. The picker holds at most maxPickRows results.
//
// The searches run on goroutines of the program, which does not wait for
// them as it ends, and a canceled search of the index still ends and
// reaps the `codex app-server` it started, which a process that exits
// first would leave running (proc starts it in a session of its own). So
// every search goes through the searchGroup of its program, and the
// program's end waits for those that run, up to searchCleanupWait.
//
// Every title and place is the harness's or the user's text, untrusted:
// the widgets draw foreign text without its control characters.

// searchDebounce is how long after the last key of the query the picker
// searches: long enough that a word typed at speed is one search, short
// enough that the results follow the typing.
const searchDebounce = 150 * time.Millisecond

// maxPickRows bounds the results the picker holds, twenty pages of
// index.MaxLimit: past it going down loads no more, and a narrower query
// finds the rest.
const maxPickRows = 20 * index.MaxLimit

// searchCleanupWait bounds how long the end of a program waits for the
// searches of its pickers to return once they are canceled. A canceled
// search of the index returns at once but for the end of the `codex
// app-server` it started, which proc kills when the context ends and the
// index reaps, within two exit graces of 5 s each when a process the
// app-server started holds its pipes.
const searchCleanupWait = 15 * time.Second

// SearchFunc searches the conversations for query in scope, the page
// after cursor ("" is the first); it is Index.List with the caller's cwd
// and Query.Cursor, and it heeds ctx, which the picker cancels when a
// newer search replaces it. It should return only once what it started
// has ended: the end of its program waits for it (searchGroup).
type SearchFunc func(ctx context.Context, query string, scope index.ScopeKind, cursor string) (index.Results, error)

// searchGroup tracks the searches the pickers of one program run, so that
// the program's end can wait for them. Once wait has been called no
// search starts: one whose command runs later answers as canceled.
type searchGroup struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// enter registers a search about to run; it reports false, and registers
// nothing, once the group waits. Every enter that reported true happens
// before wait's Wait, as both hold mu around closed.
func (g *searchGroup) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

// leave ends a search that enter registered.
func (g *searchGroup) leave() { g.wg.Done() }

// wait refuses every search from now on, and waits up to d for those that
// run to return; it reports whether they all did.
func (g *searchGroup) wait(d time.Duration) bool {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// PickScopes returns the scopes of the picker for a caller inside a
// worktree, inside a project, or outside both, and the default: worktree,
// project and all inside a worktree (worktree the default); project and
// all at a project's top, outside its worktrees; directory and all outside
// every project (directory the default), as section 5 has them.
func PickScopes(inWorktree, inProject bool) ([]index.ScopeKind, index.ScopeKind) {
	var scopes []index.ScopeKind
	if inWorktree {
		scopes = append(scopes, index.ScopeWorktree)
	}
	if inProject || inWorktree {
		scopes = append(scopes, index.ScopeProject)
	} else {
		scopes = append(scopes, index.ScopeDirectory)
	}
	scopes = append(scopes, index.ScopeAll)
	return scopes, scopes[0]
}

// pickDueMsg says that the debounce of generation gen of picker p is over.
type pickDueMsg struct {
	p   *convPicker
	gen uint64
}

// pickResultsMsg is the answer of the search of generation gen of p:
// its first page, or the page after the results shown when more is set.
type pickResultsMsg struct {
	p    *convPicker
	gen  uint64
	more bool
	res  index.Results
	err  error
}

// pickOutcome is what a key did to the picker.
type pickOutcome uint8

const (
	pickNone     pickOutcome = iota
	pickChosen               // enter, or a click, chose the highlighted result
	pickCanceled             // esc or ctrl+c
)

// convPicker is the state of the conversation picker.
type convPicker struct {
	search   SearchFunc
	scopes   []index.ScopeKind
	scope    int // the index of the current scope in scopes
	query    composer
	home     string
	now      func() time.Time
	debounce time.Duration
	ctx      context.Context // the lifetime of the searches: the view's
	group    *searchGroup    // the searches of the program, which its end waits for

	gen     uint64             // bumped by every change of the query or the scope
	shown   uint64             // the generation whose results are shown; 0 before any
	cancel  context.CancelFunc // cancels the search, or the page, that runs; nil when none does
	loading bool               // the page after the results shown is on its way
	res     index.Results
	err     error
	sel     int // the highlighted result
	top     int // the first result shown when not all fit
}

// newConvPicker returns a picker that searches with search in the scopes,
// starting at def (the first scope when def is not one of them; all when
// scopes is empty). Its searches end with ctx, and run in group (nil is
// a group of its own).
func newConvPicker(ctx context.Context, search SearchFunc, group *searchGroup, scopes []index.ScopeKind, def index.ScopeKind, home string, now func() time.Time) *convPicker {
	if len(scopes) == 0 {
		scopes = []index.ScopeKind{index.ScopeAll}
	}
	if now == nil {
		now = time.Now
	}
	if group == nil {
		group = &searchGroup{}
	}
	p := &convPicker{search: search, group: group, scopes: scopes, home: home, now: now, debounce: searchDebounce, ctx: ctx, query: composer{want: -1}}
	for i, s := range scopes {
		if s == def {
			p.scope = i
		}
	}
	return p
}

// current is the scope searched.
func (p *convPicker) current() index.ScopeKind { return p.scopes[p.scope] }

// searching reports whether the results shown are not those of the
// current query and scope yet.
func (p *convPicker) searching() bool { return p.shown != p.gen }

// close cancels the search, or the page, that runs; the picker is done.
func (p *convPicker) close() {
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.loading = false
}

// bump starts a new generation: the search that runs is canceled, and its
// answer will be dropped.
func (p *convPicker) bump() {
	p.gen++
	p.close()
}

// start searches at once for the current query and scope: the first
// search, and the one of a change of scope.
func (p *convPicker) start() tea.Cmd {
	p.bump()
	return p.run()
}

// changed is a change of the query: the search comes after the debounce,
// unless another key comes first.
func (p *convPicker) changed() tea.Cmd {
	p.bump()
	gen, d, ctx := p.gen, p.debounce, p.ctx
	return func() tea.Msg {
		sleep(ctx, d)
		return pickDueMsg{p: p, gen: gen}
	}
}

// due takes the end of a debounce: the search runs when no key came
// since.
func (p *convPicker) due(msg pickDueMsg) tea.Cmd {
	if msg.gen != p.gen || p.cancel != nil {
		return nil
	}
	return p.run()
}

// run is the command of the search of the current generation, on a
// context of its own that the next change cancels.
func (p *convPicker) run() tea.Cmd {
	ctx, cancel := context.WithCancel(p.ctx)
	p.cancel = cancel
	return p.fetch(ctx, "", false)
}

// more is the command that loads the page after the results shown, when
// the highlight is on the last of them and there is one: of the current
// query and scope, which the results shown answer, as they are of the
// current generation. Nothing is loaded while a search or another page
// runs, nor past maxPickRows.
func (p *convPicker) more() tea.Cmd {
	if p.searching() || p.cancel != nil || p.err != nil || p.res.Next == "" ||
		p.sel < len(p.res.Items)-1 || len(p.res.Items) >= maxPickRows {
		return nil
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.cancel, p.loading = cancel, true
	return p.fetch(ctx, p.res.Next, true)
}

// fetch is the command of one search of the current generation, query
// and scope, for the page after cursor, on ctx. Without a Search it
// answers with no results at once; once the program's group waits, it
// answers as canceled without searching.
func (p *convPicker) fetch(ctx context.Context, cursor string, more bool) tea.Cmd {
	gen, query, scope, search, group := p.gen, strings.TrimSpace(p.query.Text()), p.current(), p.search, p.group
	return func() tea.Msg {
		msg := pickResultsMsg{p: p, gen: gen, more: more}
		if search == nil {
			return msg
		}
		if !group.enter() {
			msg.err = context.Canceled
			return msg
		}
		defer group.leave()
		msg.res, msg.err = search(ctx, query, scope, cursor)
		return msg
	}
}

// results takes the answer of a search; it reports whether the answer
// was shown, which only that of the current generation is. A page after
// the results shown is added to them, up to maxPickRows, the highlight
// left where it is; one that failed keeps them, with its error.
func (p *convPicker) results(msg pickResultsMsg) bool {
	if msg.gen != p.gen {
		return false
	}
	p.close()
	if msg.more {
		if msg.err != nil {
			p.err = msg.err
			return true
		}
		room := maxPickRows - len(p.res.Items)
		items := msg.res.Items[:min(len(msg.res.Items), max(room, 0))]
		p.res.Items = append(p.res.Items, items...)
		p.res.Next = msg.res.Next
		p.res.Notices = append(p.res.Notices, msg.res.Notices...)
		return true
	}
	p.shown, p.res, p.err = msg.gen, msg.res, msg.err
	if p.err != nil {
		p.res = index.Results{}
	}
	p.sel, p.top = 0, 0
	return true
}

// chosen returns the highlighted result, when there is one and the
// results shown answer the current query and scope: while a search of
// them runs, the results of the last one may not match them.
func (p *convPicker) chosen() (index.Result, bool) {
	if p.searching() || p.sel < 0 || p.sel >= len(p.res.Items) {
		return index.Result{}, false
	}
	return p.res.Items[p.sel], true
}

// step goes to the next scope (d 1) or the one before (-1), wrapping, and
// searches it with the query as it is.
func (p *convPicker) step(d int) tea.Cmd {
	n := len(p.scopes)
	p.scope = ((p.scope+d)%n + n) % n
	return p.start()
}

// move moves the highlight by d results, stopping at the ends.
func (p *convPicker) move(d int) {
	p.sel = max(min(p.sel+d, len(p.res.Items)-1), 0)
}

// key handles a key: it returns the command the key starts and what it
// did to the picker. page is how many results a page key moves.
func (p *convPicker) key(act action, msg tea.KeyPressMsg, page int) (tea.Cmd, pickOutcome) {
	switch act {
	case actInterrupt, actQuit:
		return nil, pickCanceled
	case actEOF:
		if p.query.Empty() {
			return nil, pickCanceled
		}
		return nil, pickNone
	case actSend:
		if _, ok := p.chosen(); ok {
			return nil, pickChosen
		}
		return nil, pickNone
	case actTab:
		return p.step(1), pickNone
	case actBackTab:
		return p.step(-1), pickNone
	case actUp:
		p.move(-1)
		return nil, pickNone
	case actDown:
		p.move(1)
		return p.more(), pickNone
	case actPageUp:
		p.move(-max(page, 1))
		return nil, pickNone
	case actPageDown:
		p.move(max(page, 1))
		return p.more(), pickNone
	}
	before := p.query.s
	switch act {
	case actLeft:
		p.query.Left()
	case actRight:
		p.query.Right()
	case actHome:
		p.query.Home()
	case actEnd:
		p.query.End()
	case actBackspace:
		p.query.Backspace()
	case actDelete:
		p.query.Delete()
	case actKillToStart:
		p.query.KillToStart()
	case actKillWord:
		p.query.KillWord()
	case actKillLine:
		p.query.KillLine()
	case actSpace:
		p.query.Insert(" ")
	default:
		if t := typed(msg); t != "" {
			p.query.Insert(t)
		}
	}
	if p.query.s != before {
		return p.changed(), pickNone
	}
	return nil, pickNone
}

// The fixed parts of the picker's columns, in cells.
const (
	pickBadgesW = 13 // "claude codex" and a space
	pickAgoW    = 9  // "59m ago", "11mo ago" and a space before
)

// rowsFit is the number of result rows a picker h high shows: what the
// border, the query line, the status line and the hint leave.
func rowsFit(h int) int { return max(h-2-3, 1) }

// element builds the picker w wide and h high.
func (p *convPicker) element(w, h int, st *styles) *widget.Element {
	col := widget.Col()
	col.Key = keyResume
	col.Border = widget.BorderRounded
	col.BorderStyle = st.accent
	col.Title = ui.AI("resume-title")
	col.TitleStyle = st.strong
	col.Pad = widget.PadXY(1, 0)
	col.W, col.H = widget.Fixed(w), widget.Fixed(h)
	inner := max(w-4, 1)

	col.Children = append(col.Children, p.queryLine(inner, st))

	rows := widget.Col()
	rows.H = widget.Fill(1)
	items := p.res.Items
	fit := rowsFit(h)
	first := 0
	if len(items) > fit {
		p.top = max(min(p.top, p.sel, len(items)-fit), p.sel-fit+1, 0)
		first, items = p.top, items[p.top:p.top+fit]
	} else {
		p.top = 0
	}
	for k, r := range items {
		rows.Children = append(rows.Children, line(p.rowElement(first+k, r, inner, st)))
	}
	col.Children = append(col.Children, rows, line(p.statusLine(st)), line(widget.Label(ui.AI("hint-resume"), st.muted)))
	return col
}

// queryLine is the prompt, the query field and the scope bar: every scope
// with the current one in accent and bold, only the current one below 60
// cells, as the hub's bar is.
func (p *convPicker) queryLine(w int, st *styles) *widget.Element {
	bar := widget.RowOf()
	bar.Gap = 2
	for i, s := range p.scopes {
		if w < 60 && i != p.scope {
			continue
		}
		style := st.comment
		if i == p.scope {
			style = st.accent
			style.Attrs |= screen.Bold
		}
		l := widget.Label(ui.AI("scope", string(s)), style)
		l.Key = keyResumeScope + strconv.Itoa(i)
		bar.Children = append(bar.Children, l)
	}
	bar.Pad = widget.Insets{Left: 2}
	field := p.query.element(keyResumeQuery, max(w-2-p.barWidth(w), 1), 1, ui.AI("resume-placeholder"), st.ink, st.muted, st.ink, st.mode2027)
	return line(widget.RowOf(gutter(st.theme.Glyph(ui.GlyphPrompt), st.accent), field, bar))
}

// barWidth is the width of the scope bar with its gap before it, in a
// line w wide.
func (p *convPicker) barWidth(w int) int {
	n := 0
	for i, s := range p.scopes {
		if w < 60 && i != p.scope {
			continue
		}
		if n > 0 {
			n += 2
		}
		n += ui.Width(ui.AI("scope", string(s)))
	}
	return n + 2
}

// rowElement is one result w wide: the highlight bar, the live mark, the
// badges, the title, where it ran (from 60 cells) and how long ago it
// changed.
func (p *convPicker) rowElement(i int, r index.Result, w int, st *styles) *widget.Element {
	on := i == p.sel
	bar, title := " ", st.ink
	if on {
		bar, title = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	mark := " "
	if r.Live {
		mark = st.theme.Glyph(ui.GlyphWorking)
	}
	badges := widget.RowOf()
	badges.Gap = 1
	badges.W = widget.Fixed(pickBadgesW)
	for _, h := range r.Harnesses {
		style := st.accent
		if h == harness.Codex {
			style = st.warning
		}
		badges.Children = append(badges.Children, widget.Label(ui.AI("badge", string(h)), style))
	}
	text := oneLine(r.Title)
	if text == "" {
		text, title = ui.AI("untitled"), st.muted
	}
	t := widget.Label(text, title)
	t.W = widget.Fill(1)
	kids := []*widget.Element{lead, gutter(mark, st.accent), badges, t}
	if w >= 60 {
		pl := widget.Label(p.place(r), st.comment)
		pl.W = widget.Fixed(min(max(w/4, 12), 32))
		pl.Pad = widget.Insets{Left: 2}
		kids = append(kids, pl)
	}
	ago := widget.Label(ui.AIAgo(p.now().Sub(r.Updated), !r.Updated.IsZero()), st.comment)
	ago.W = widget.Fixed(pickAgoW)
	ago.Pad = widget.Insets{Left: 1}
	kids = append(kids, ago)
	row := widget.RowOf(kids...)
	row.Key = keyResumeRow + strconv.Itoa(i)
	return row
}

// place is where a result ran: its worktree, else its directory with the
// home directory written ~.
func (p *convPicker) place(r index.Result) string {
	if r.Worktree != "" {
		return oneLine(r.Worktree)
	}
	cwd := r.Cwd
	if p.home != "" {
		if rel, err := filepath.Rel(p.home, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			cwd = "~"
			if rel != "." {
				cwd += "/" + rel
			}
		}
	}
	return oneLine(cwd)
}

// statusLine says what the list shows: that a search runs, or a page
// after it, why it failed, that nothing matched, or how many matched, with
// the first notice of a source that failed or was cut.
func (p *convPicker) statusLine(st *styles) *widget.Element {
	switch {
	case p.searching():
		return widget.Label(ui.AI("searching"), st.muted)
	case p.loading:
		return widget.Label(ui.AI("loading-more"), st.muted)
	case p.err != nil:
		return widget.Label(ui.AI("not-listed", p.err.Error()), st.err)
	}
	var spans []widget.Span
	n := len(p.res.Items)
	switch {
	case n == 0:
		spans = append(spans, widget.Span{Text: ui.AI("none-found"), Style: st.muted})
	case p.res.Next != "" && n < maxPickRows:
		spans = append(spans, widget.Span{Text: ui.AI("found-next", strconv.Itoa(n)), Style: st.muted})
	case p.res.Next != "":
		spans = append(spans, widget.Span{Text: ui.AI("found-more", strconv.Itoa(n)), Style: st.muted})
	default:
		spans = append(spans, widget.Span{Text: ui.AI("found", strconv.Itoa(n)), Style: st.muted})
	}
	if len(p.res.Notices) > 0 {
		nt := p.res.Notices[0]
		word := ui.AI("notice-failed", string(nt.Source), nt.Detail)
		if nt.Kind == index.NoticeCut {
			word = ui.AI("notice-cut", string(nt.Source), nt.Detail)
		}
		spans = append(spans, widget.Span{Text: "  ", Style: st.muted}, widget.Span{Text: word, Style: st.warning})
	}
	e := widget.Text(spans...)
	e.Truncate = true
	return e
}

// oneLine is foreign text on one line: its control characters and line
// breaks become spaces.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

// resumeRowOf returns the index of the result a key of the hit map names.
func resumeRowOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyResumeRow)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// resumeScopeOf returns the index of the scope a key of the hit map names.
func resumeScopeOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyResumeScope)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}

// click handles a press of the left button on target, a key of the hit
// map: a result is highlighted and chosen, a scope searched. A result of
// a search that a newer one replaces is not chosen (chosen).
func (p *convPicker) click(target string) (tea.Cmd, pickOutcome) {
	if i, ok := resumeRowOf(target); ok && i < len(p.res.Items) {
		if p.searching() {
			return nil, pickNone
		}
		p.sel = i
		return nil, pickChosen
	}
	if i, ok := resumeScopeOf(target); ok && i < len(p.scopes) && i != p.scope {
		p.scope = i
		return p.start(), pickNone
	}
	return nil, pickNone
}

// cursorIn returns where the terminal's cursor goes in the query field,
// whose rectangle the painter p laid out.
func (p *convPicker) cursorIn(pt *widget.Painter) *tea.Cursor {
	r, ok := pt.Rect(keyResumeQuery)
	if !ok || r.W <= 0 {
		return nil
	}
	x, y := p.query.cursor(r.W)
	if y != 0 {
		return nil
	}
	c := tea.NewCursor(r.X+min(x, r.W-1), r.Y)
	c.Shape = tea.CursorBar
	c.Blink = false
	return c
}

// pickModel is the bubbletea model of Pick: the picker alone, over the
// whole screen.
type pickModel struct {
	o        PickOptions
	ctx      context.Context
	cancel   context.CancelFunc
	searches *searchGroup
	term     *terminal

	look     ui.ThemeOptions
	theme    ui.Theme
	styles   *styles
	p        *widget.Painter
	canvas   *screen.Canvas
	w, h     int
	mode2027 bool
	picker   *convPicker

	dirty  bool
	cached string
	cursor *tea.Cursor

	picked         *index.Result
	gone, quitting bool
}

// newPickModel returns the model of Pick in theme t, built from look; its
// searches end with ctx, or when the model is closed.
func newPickModel(ctx context.Context, o PickOptions, look ui.ThemeOptions, t ui.Theme) *pickModel {
	m := &pickModel{o: o, look: look, theme: t, dirty: true}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.styles = newStyles(t, 0)
	m.p = widget.NewPainter(t)
	m.searches = &searchGroup{}
	m.picker = newConvPicker(m.ctx, o.Search, m.searches, o.Scopes, o.Default, o.Home, o.Now)
	return m
}

// close ends the searches, and waits up to searchCleanupWait for them to
// return.
func (m *pickModel) close() {
	m.picker.close()
	m.cancel()
	m.searches.wait(searchCleanupWait)
}

// Init starts the first search and the watch of the terminal, and asks
// the terminal for its background colour.
func (m *pickModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.picker.start(), tea.RequestBackgroundColor}
	if m.term != nil {
		cmds = append(cmds, m.term.wait(m.ctx))
	}
	return tea.Batch(cmds...)
}

// Update handles one message.
func (m *pickModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h, m.dirty = msg.Width, msg.Height, true
	case tea.ColorProfileMsg:
		m.look.Colors = profileColors(msg.Profile)
		m.retheme()
	case tea.BackgroundColorMsg:
		m.look.Known, m.look.Dark = true, msg.IsDark()
		m.retheme()
	case tea.ModeReportMsg:
		if reports2027(msg) && !m.mode2027 {
			m.mode2027, m.p.Mode2027, m.styles.mode2027, m.dirty = true, true, true, true
		}
	case goneMsg:
		m.gone, m.quitting = true, true
		return m, tea.Quit
	case pickDueMsg:
		if msg.p == m.picker {
			return m, m.picker.due(msg)
		}
	case pickResultsMsg:
		if msg.p == m.picker && m.picker.results(msg) {
			m.dirty = true
		}
	case tea.KeyPressMsg:
		cmd, out := m.picker.key(bindings[msg.String()], msg, rowsFit(m.h))
		m.dirty = true
		return m, m.outcome(cmd, out)
	case tea.PasteMsg:
		m.picker.query.Insert(msg.Content)
		m.dirty = true
		return m, m.picker.changed()
	case tea.MouseMsg:
		ev, ok := mouseEvent(msg)
		if !ok {
			return m, nil
		}
		res := m.p.Handle(ev)
		if res.Handled || ev.Action != widget.Press || ev.Button != widget.ButtonLeft {
			m.dirty = m.dirty || res.Handled
			return m, nil
		}
		cmd, out := m.picker.click(res.Target)
		m.dirty = true
		return m, m.outcome(cmd, out)
	}
	return m, nil
}

// outcome ends the program on a choice or a cancel, else runs cmd.
func (m *pickModel) outcome(cmd tea.Cmd, out pickOutcome) tea.Cmd {
	switch out {
	case pickChosen:
		if r, ok := m.picker.chosen(); ok {
			m.picked = &r
		}
		fallthrough
	case pickCanceled:
		m.picker.close()
		m.quitting = true
		return tea.Quit
	}
	return cmd
}

// retheme builds the theme anew; a theme that changed gets new styles and
// a new painter.
func (m *pickModel) retheme() {
	t, err := ui.NewTheme(m.look)
	if err != nil || t == m.theme {
		return
	}
	m.theme = t
	m.styles = newStyles(t, 0)
	m.styles.mode2027 = m.mode2027
	m.p = widget.NewPainter(t)
	m.p.Mode2027 = m.mode2027
	m.dirty = true
}

// View returns the frame; it paints only when something changed.
func (m *pickModel) View() tea.View {
	if m.dirty {
		m.render()
	}
	v := tea.NewView(m.cached)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = ui.AI("resume-title")
	v.Cursor = m.cursor
	return v
}

// render lays the picker out over the whole screen and paints it.
func (m *pickModel) render() {
	m.dirty = false
	if m.w <= 0 || m.h <= 0 {
		m.cached, m.cursor = "", nil
		return
	}
	if m.canvas == nil {
		m.canvas = screen.New(m.w, m.h)
	} else if w, h := m.canvas.Size(); w != m.w || h != m.h {
		m.canvas.Resize(m.w, m.h)
	}
	m.p.Frame(m.canvas, m.picker.element(m.w, m.h, m.styles))
	m.cached = m.canvas.Render()
	m.cursor = nil
	if !m.quitting {
		m.cursor = m.picker.cursorIn(m.p)
	}
}
