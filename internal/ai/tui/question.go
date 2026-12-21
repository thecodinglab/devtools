package tui

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The question card and the approval dialog: what a request of the harness
// asks the user, drawn above the composer while it waits, in place of the
// composer's keys. Requests are asked one at a time, the oldest first: the
// title of its card counts the requests that wait behind it, and says
// which agent asks a question when one of the agents does (an approval
// names its agent in its title).
//
// A question shows its options as buttons, one per line: one is chosen
// with enter (or a click), several are selected with space (or clicks) and
// sent with enter or the answer button, and a question that allows it, or
// has no options at all, has a field for an answer of one's own, which
// typing goes to; the field of a secret question shows masks. A request of
// several questions asks them one after the other and answers them all at
// once, through Conversation.Answer, with the labels of the options chosen
// or the text typed, by question id. The digits 1 to 9 choose the option
// (or the decision) of their number as enter on it would; [ and shift+tab
// go back to the question before, its answer chosen again as it was given,
// and the answers given so far stay until the last question is answered.
//
// ctrl+x declines the request, without interrupting the turn: a line
// opens under the buttons, enter declines and esc goes back to them. A
// question is declined with no answer, an approval or an elicitation with
// the first of the decisions it offers that refuses without cancelling the
// turn (declineDecisions): Claude Code's deny, Codex's decline or denied,
// an MCP server's decline, else its cancel. Where the harness passes a
// reason on (Claude Code's deny of a question or a call, whose message the
// model reads), the line takes one, typed on one line and optional; Codex
// takes none, and the line only asks.
//
// A request that can no longer be answered is not dropped silently: when
// the harness that asked exits, which takes its requests with it, or the
// conversation ends, or an answer fails because the request is no longer
// open, its card stays, grayed, and says why (card.gone). It takes no
// answer; esc, enter, space or ctrl+x put it away, and a request that
// waits behind it comes in its place.
//
// The card is at most half the screen high. Its buttons always fit: the text above them gives way, and the buttons of a question that
// has more than fit scroll, keeping the highlighted one in view.
//
// An approval or an elicitation shows the harness's own text and exactly
// the decisions the harness offers, spelled as it spells them, as buttons
// in a row; the one chosen is the answer. Under bypassPermissions and
// danger-full-access none is expected, but one that arrives anyway is
// asked, never answered by devtools itself (section 4, Permissions).

// card is the state of the card of one request.
type card struct {
	req     harness.Request
	harness harness.Name        // the harness that asks
	agent   string              // the title of the agent that asks, when the conversation holds its item
	waiting int                 // the requests that wait behind this one (Model.syncCard)
	qi      int                 // the question asked now
	answers map[string][]string // the answers of the questions before
	sel     int                 // the highlighted button: an option, then the field, then the answer button
	picked  map[int]bool        // the options selected of a multi-select question
	other   composer            // the field for an answer of one's own
	top     int                 // the first button shown when not all fit
	sent    bool                // the answer is on its way: the card takes no keys
	// until is the end of the card's guard (guard), zero when it has
	// none.
	until time.Time
	// declining is set while the line of a decline is open (ctrl+x), and
	// reason is the reason typed into it.
	declining bool
	reason    composer
	// gone says why the request can no longer be answered, "" while it
	// can: the card is drawn grayed with it and takes no answer.
	gone string
}

func newCard(r harness.Request, h harness.Name) *card {
	return &card{req: r, harness: h, answers: map[string][]string{}, picked: map[int]bool{}, other: composer{want: -1}, reason: composer{want: -1}}
}

// declineDecisions are the decisions that decline an approval or an
// elicitation without cancelling the turn, in the order a decline takes
// the first a request offers: Claude Code's deny, Codex's decline (its
// cancel interrupts the turn) and denied (its abort does), and an MCP
// server's decline, else its cancel, which ends nothing but the request.
var declineDecisions = []string{"deny", "decline", "denied", "cancel"}

// declineDecision is the decision a decline of the approval or the
// elicitation answers with, "" when it offers none of declineDecisions.
func (c *card) declineDecision() string {
	for _, d := range declineDecisions {
		if slices.Contains(c.req.Decisions, d) {
			return d
		}
	}
	return ""
}

// canDecline reports whether the request can be declined: a question
// always can, an approval or an elicitation that offers a decision of
// declineDecisions.
func (c *card) canDecline() bool {
	return c.isQuestion() || c.declineDecision() != ""
}

// takesReason reports whether a decline passes a reason on to the model:
// Claude Code's deny of a question or of a call carries a message.
func (c *card) takesReason() bool {
	return c.harness == harness.Claude && (c.isQuestion() || c.req.Kind == harness.RequestApproval && c.declineDecision() == "deny")
}

// decline is the answer that declines the request, with the reason typed
// when the harness takes one.
func (c *card) decline() harness.Answer {
	var a harness.Answer
	if !c.isQuestion() {
		a.Decision = c.declineDecision()
	}
	if c.takesReason() {
		a.Message = strings.Join(strings.Fields(c.reason.Text()), " ")
	}
	return a
}

// back goes back to the question before the one asked now, its answer
// chosen again as it was given. It reports false on the first question.
func (c *card) back() bool {
	if !c.isQuestion() || c.qi == 0 {
		return false
	}
	c.qi--
	c.recall()
	return true
}

// recall sets the choices of the question asked now as its answer given
// before chose them, or as new when it has none: the options whose labels
// it holds selected (the first of them highlighted), and a label no
// option has typed into the field.
func (c *card) recall() {
	c.sel, c.top, c.picked = 0, 0, map[int]bool{}
	c.other.Reset()
	q := c.question()
	labels, ok := c.answers[q.ID]
	if !ok {
		return
	}
	first := -1
	for _, l := range labels {
		i := slices.IndexFunc(q.Options, func(o harness.Option) bool { return o.Label == l })
		switch {
		case i >= 0 && q.Multi:
			c.picked[i] = true
		case i < 0 && c.hasField():
			c.other.Insert(l)
			if first < 0 {
				first = c.fieldIndex()
			}
			continue
		case i < 0:
			continue
		}
		if first < 0 {
			first = i
		}
	}
	if first >= 0 {
		c.sel = first
	}
}

// pick is the digit n, from 1: the option, or the decision, of that
// number, chosen as choose does. A number past the last does nothing.
func (c *card) pick(n int) (harness.Answer, bool) {
	i := n - 1
	if c.isQuestion() && (i < 0 || i >= len(c.question().Options)) || !c.isQuestion() && (i < 0 || i >= len(c.req.Decisions)) {
		return harness.Answer{}, false
	}
	return c.choose(i)
}

// The guard of a card. A card takes the keys the moment it comes, with
// its first button highlighted, so an enter or a space the user meant for
// the message they were typing would answer it unseen: approve a command
// they never read. So when the composer's text was typed (or sent) during
// the typedWithin before the card came, enter and space do nothing on the
// card for cardGuard after it came; the arrows, esc and the other keys
// work as ever, and so does a click, which is aimed.
const (
	cardGuard   = 400 * time.Millisecond
	typedWithin = time.Second
)

// guard starts the card's guard when it comes at now and the composer's
// text was last typed at typed (zero when never).
func (c *card) guard(now, typed time.Time) {
	if !typed.IsZero() && !now.Before(typed) && now.Sub(typed) <= typedWithin {
		c.until = now.Add(cardGuard)
	}
}

// edited notes that the user changed or sent the composer's text now, the
// start of a card's guard (guard). Every way the text changes or leaves
// calls it: a key, a paste, the clipboard's text or images (ctrl+v), a
// path the completion inserts and a row of the palette, which sends or
// fills in a command as enter does.
func (m *Model) edited() { m.typedAt = m.now() }

// guarded reports whether the card's guard holds at now: enter and space
// do nothing.
func (c *card) guarded(now time.Time) bool {
	return !c.until.IsZero() && now.Before(c.until)
}

// isQuestion reports whether the card asks questions (else it offers
// decisions).
func (c *card) isQuestion() bool {
	return c.req.Kind == harness.RequestQuestion && len(c.req.Questions) > 0
}

// question is the question asked now.
func (c *card) question() harness.Question { return c.req.Questions[c.qi] }

// hasField reports whether the question asked now has a free-text field:
// it allows an answer of one's own, or it offers no options, so text is
// the only answer (Codex asks so, with isOther false).
func (c *card) hasField() bool {
	q := c.question()
	return q.Other || len(q.Options) == 0
}

// fieldIndex is the index of the free-text field among the buttons, -1
// when the question has none.
func (c *card) fieldIndex() int {
	if !c.hasField() {
		return -1
	}
	return len(c.question().Options)
}

// buttons is the number of buttons of the card: the options, the field
// and, for a multi-select question, the answer button; or the decisions.
func (c *card) buttons() int {
	if !c.isQuestion() {
		return len(c.req.Decisions)
	}
	q := c.question()
	n := len(q.Options)
	if c.hasField() {
		n++
	}
	if q.Multi {
		n++
	}
	return n
}

// submitIndex is the index of the answer button, -1 when there is none.
func (c *card) submitIndex() int {
	if !c.isQuestion() || !c.question().Multi {
		return -1
	}
	return c.buttons() - 1
}

// move moves the highlight by d buttons, around the ends.
func (c *card) move(d int) {
	n := c.buttons()
	if n == 0 {
		return
	}
	c.sel = ((c.sel+d)%n + n) % n
}

// onField reports whether the highlight is on the free-text field, which
// then has the keys: not while the line of a decline is open, nor on a
// card whose request is gone.
func (c *card) onField() bool {
	return c.isQuestion() && c.sel == c.fieldIndex() && !c.declining && c.gone == ""
}

// toggle selects or unselects option i of a multi-select question.
func (c *card) toggle(i int) {
	if c.picked[i] {
		delete(c.picked, i)
	} else {
		c.picked[i] = true
	}
}

// choose acts on button i: a decision answers at once; an option of a
// single-choice question answers it; an option of a multi-select question
// is selected or unselected; the field takes the focus; the answer button
// answers. It returns the answer when the request is answered whole, and
// done true then.
func (c *card) choose(i int) (harness.Answer, bool) {
	if !c.isQuestion() {
		if i < 0 || i >= len(c.req.Decisions) {
			return harness.Answer{}, false
		}
		return harness.Answer{Decision: c.req.Decisions[i]}, true
	}
	q := c.question()
	c.sel = i
	switch {
	case i == c.fieldIndex() && q.Multi:
		return c.answer(c.pickedLabels())
	case i == c.fieldIndex():
		if strings.TrimSpace(c.other.Text()) == "" {
			return harness.Answer{}, false
		}
		return c.answer([]string{strings.TrimSpace(c.other.Text())})
	case i == c.submitIndex():
		return c.answer(c.pickedLabels())
	case i >= 0 && i < len(q.Options) && q.Multi:
		c.toggle(i)
		return harness.Answer{}, false
	case i >= 0 && i < len(q.Options):
		return c.answer([]string{q.Options[i].Label})
	}
	return harness.Answer{}, false
}

// enter is the enter key: on an option of a multi-select question it
// answers with the options selected (the highlighted one when none is),
// elsewhere it chooses the highlighted button.
func (c *card) enter() (harness.Answer, bool) {
	q := harness.Question{}
	if c.isQuestion() {
		q = c.question()
	}
	if c.isQuestion() && q.Multi && c.sel < len(q.Options) {
		labels := c.pickedLabels()
		if len(labels) == 0 {
			labels = []string{q.Options[c.sel].Label}
		}
		return c.answer(labels)
	}
	return c.choose(c.sel)
}

// pickedLabels are the labels of the selected options, in their order,
// with the field's text after them when something was typed.
func (c *card) pickedLabels() []string {
	q := c.question()
	var out []string
	for i, o := range q.Options {
		if c.picked[i] {
			out = append(out, o.Label)
		}
	}
	if t := strings.TrimSpace(c.other.Text()); c.hasField() && t != "" {
		out = append(out, t)
	}
	return out
}

// answer records the answer of the question asked now and goes to the
// next one, chosen as it was answered when the user came back from it
// (back); after the last it returns the answer of the request, a copy the
// card keeps no hold of.
func (c *card) answer(labels []string) (harness.Answer, bool) {
	if len(labels) == 0 {
		return harness.Answer{}, false
	}
	c.answers[c.question().ID] = labels
	if c.qi+1 < len(c.req.Questions) {
		c.qi++
		c.recall()
		return harness.Answer{}, false
	}
	out := make(map[string][]string, len(c.answers))
	for id, l := range c.answers {
		out[id] = slices.Clone(l)
	}
	return harness.Answer{Answers: out}, true
}

// element builds the card at width w, at most maxH lines high: a bar in
// the warning colour down its left edge, as a card that wants the reader,
// then its title and the body, a blank line above it to keep it
// apart from the transcript.
func (c *card) element(w, maxH int, st *styles) *widget.Element {
	maxH = max(maxH, 3)
	room := maxH - 2 // less the blank line and the title
	if c.sent || c.declining {
		room--
	}
	var col *widget.Element
	var title string
	if c.isQuestion() {
		col, title = c.questionBody(w, room, st)
	} else {
		col, title = c.decisionBody(room, st)
	}
	switch {
	case c.gone != "":
		col = c.goneBody(st)
	case c.sent:
		col.Children = append(col.Children, line(widget.Label(ui.AI("answering"), st.comment)))
	case c.declining:
		col.Children = append(col.Children, c.declineLine(w, st))
	}
	col.Children = append([]*widget.Element{c.titleRow(title, st)}, col.Children...)
	col.W = widget.Fill(1)
	col.Pad = widget.Insets{Left: 1, Right: 1}
	// The card is a sheet on the raised ground where the theme has one,
	// its edge in the warning colour: what wants the reader; grayed when
	// its request is gone.
	ground := st.codeGround
	bar := st.theme.Glyph(ui.GlyphHere)
	edgeStyle := st.warning
	if c.gone != "" {
		edgeStyle = st.comment
	}
	edgeStyle.Bg = ground.Bg
	edge := &widget.Element{W: widget.Fixed(1), Draw: func(cv *screen.Canvas) {
		_, h := cv.Size()
		for y := range h {
			cv.Set(0, y, screen.Cell{S: bar, W: 1, Style: edgeStyle})
		}
	}}
	sheet := widget.RowOf(edge, col)
	sheet.Style = ground
	sheet.W = widget.Fill(1)
	row := widget.RowOf(sheet)
	row.Key = keyCard
	row.Pad = widget.Insets{Top: 1, Left: 1, Right: 1}
	row.MaxH = maxH
	return row
}

// line marks a line of the card, or of a picker, that never gives way to
// the text: a button or a row.
func line(e *widget.Element) *widget.Element {
	e.MinH = 1
	return e
}

// titleRow is the title line of the card: title in bold warning, then in
// comment who asks a question when one of the agents does (an approval
// names its agent in its title already), and how many more requests wait
// behind this one, which keep their cells while the title gives way.
func (c *card) titleRow(title string, st *styles) *widget.Element {
	ts := st.warning
	if c.gone != "" {
		ts = st.comment
	}
	ts.Attrs |= screen.Bold
	head := widget.Label(title, ts)
	var meta []string
	if c.isQuestion() {
		switch {
		case c.agent != "":
			meta = append(meta, ui.AI("card-agent", c.agent))
		case c.req.Subagent:
			meta = append(meta, ui.AI("card-subagent"))
		}
	}
	if c.waiting > 0 {
		meta = append(meta, ui.AI("card-waiting", strconv.Itoa(c.waiting)))
	}
	if len(meta) == 0 {
		return line(head)
	}
	text := strings.Join(meta, "  ")
	tail := widget.Label(text, st.comment)
	tail.Pad = widget.Insets{Left: 2}
	tail.MinW = ui.Width(text) + 2
	row := widget.RowOf(head, tail, &widget.Element{W: widget.Fill(1)})
	return line(row)
}

// questionBody is the body of a question card and its title, with room
// lines inside the border.
func (c *card) questionBody(w, room int, st *styles) (*widget.Element, string) {
	q := c.question()
	title := q.Header
	if n := len(c.req.Questions); n > 1 {
		title = ui.AI("question-of", strconv.Itoa(c.qi+1), strconv.Itoa(n))
		if q.Header != "" {
			title += " " + q.Header
		}
	}
	if title == "" {
		title = ui.AI("question")
	}
	text := strings.TrimSpace(q.Text)
	if text == "" {
		text = c.req.Text
	}
	body := widget.Text(inline(text, st.strong, st)...)
	body.MinH = 1
	col := widget.Col(body)
	// The labels stand in one column and the descriptions in the next, each
	// wrapped whole to its width, so that every word of them can be read;
	// the field of an answer of one's own takes the column of the
	// descriptions. inner is the width inside the card: w less its edge and
	// its padding (element).
	inner := max(w-1, 1)
	labels := make([]string, 0, len(q.Options)+2)
	for _, o := range q.Options {
		labels = append(labels, o.Label)
	}
	if c.hasField() {
		labels = append(labels, ui.AI("other"))
	}
	if q.Multi {
		labels = append(labels, ui.AI("answer"))
	}
	lw := 1
	for _, l := range labels {
		lw = max(lw, ui.Width(l))
	}
	lw = min(lw, max(inner/3, 12))
	dw := max(inner-buttonLead-lw-buttonGap, 1)
	var buttons []*widget.Element
	var heights []int
	add := func(b *widget.Element, h int) {
		buttons, heights = append(buttons, b), append(heights, h)
	}
	for i, o := range q.Options {
		mark := ui.GlyphIdle
		if q.Multi && c.picked[i] {
			mark = ui.GlyphDone
		} else if !q.Multi && i == c.sel {
			mark = ui.GlyphWorking
		}
		add(c.button(i, mark, o.Label, o.Description, lw, dw, st))
	}
	if c.hasField() {
		add(c.field(lw, dw, st))
	}
	if q.Multi {
		add(c.button(c.submitIndex(), ui.GlyphEnter, ui.AI("answer"), "", lw, dw, st))
	}
	// the buttons that fit under a line of the text; when not all do, a
	// window of them that holds the highlighted one, and a line that says
	// how many more lines the buttons left out take
	first, last := buttonWindow(heights, c.top, c.sel, room-1)
	c.top = first
	for _, b := range buttons[first:last] {
		col.Children = append(col.Children, line(b))
	}
	hidden := 0
	for i, h := range heights {
		if i < first || i >= last {
			hidden += h
		}
	}
	if hidden > 0 {
		col.Children = append(col.Children, line(moreLines(hidden, st)))
	}
	return col, title
}

// The columns of a button of a question card: the highlight bar and the
// mark before the label, and the gap between the label and its
// description.
const (
	buttonLead = 4
	buttonGap  = 2
)

// buttonWindow is the buttons of heights shown in lines lines, from first
// to last (not included): all of them when they fit, else a window that
// holds the highlighted one, sel, with a line left for the count of the
// rest, as near to the window shown before, from top, as it can be. A
// highlighted button taller than the lines is shown alone, cut by the card.
func buttonWindow(heights []int, top, sel, lines int) (first, last int) {
	total := 0
	for _, h := range heights {
		total += h
	}
	if total <= lines {
		return 0, len(heights)
	}
	room := max(lines-1, 1)
	sel = min(max(sel, 0), len(heights)-1)
	first = min(max(top, 0), sel)
	used := 0
	for i := first; i <= sel; i++ {
		used += heights[i]
	}
	for first < sel && used > room {
		used -= heights[first]
		first++
	}
	last = sel + 1
	for last < len(heights) && used+heights[last] <= room {
		used += heights[last]
		last++
	}
	for first > 0 && used+heights[first-1] <= room {
		first--
		used += heights[first]
	}
	return first, last
}

// button is one button of a question card, and the lines it takes: the
// highlight bar down its lines, a mark, the label in a column lw wide and
// its description in one dw wide beside it, each wrapped. Its key ends in
// the button's index.
func (c *card) button(i int, mark ui.Glyph, label, desc string, lw, dw int, st *styles) (*widget.Element, int) {
	on := i == c.sel
	bar := " "
	lstyle, mstyle := st.ink, st.muted
	if on {
		bar = st.theme.Glyph(ui.GlyphSelected)
		lstyle, mstyle = st.strong, st.accent
	}
	if mark == ui.GlyphDone {
		mstyle = st.accent
	}
	ls := []widget.Span{{Text: label, Style: lstyle}}
	h := max(len(widget.WrapSpans(ls, lw)), 1)
	var ds []widget.Span
	if desc != "" {
		ds = []widget.Span{{Text: desc, Style: st.muted}}
		h = max(h, len(widget.WrapSpans(ds, dw)))
	}
	b := widget.Text(widget.Span{Text: strings.TrimSuffix(strings.Repeat(bar+"\n", h), "\n"), Style: st.accent})
	b.W = widget.Fixed(2)
	l := widget.Text(ls...)
	l.W = widget.Fixed(lw)
	children := []*widget.Element{b, gutter(st.theme.Glyph(mark), mstyle), l}
	if ds != nil {
		d := widget.Text(ds...)
		d.W = widget.Fixed(dw)
		children = append(children, buttonSpace(), d)
	}
	row := widget.RowOf(children...)
	row.Key = keyCard + keyButton + strconv.Itoa(i)
	row.H = widget.Fixed(h)
	return row, h
}

// buttonSpace is the gap between the label of a button and what follows it.
func buttonSpace() *widget.Element {
	return &widget.Element{W: widget.Fixed(buttonGap), H: widget.Fixed(1)}
}

// field is the line of the free-text field: "Other" in the column of the
// labels, and what was typed (masked for a secret question), or the hint
// while it is empty, in the column of the descriptions. The gap before
// the text is an element of its own, not the text's padding: the cursor
// is put from where the text element was painted (cursorCell), which a
// padding would move off the text.
func (c *card) field(lw, dw int, st *styles) (*widget.Element, int) {
	i := c.fieldIndex()
	row, h := c.button(i, ui.GlyphPrompt, ui.AI("other"), "", lw, dw, st)
	c.other.secret = c.question().Secret
	text := c.other.element(keyField, dw, 1, ui.AI("other-hint"), st.ink, st.comment, st.ink, st.mode2027)
	row.Children = append(row.Children, buttonSpace(), text)
	return row, h
}

// decisionBody is the body of an approval or an elicitation and its
// title, with room lines inside the border: the text gets what the title
// and the decisions leave.
func (c *card) decisionBody(room int, st *styles) (*widget.Element, string) {
	r := c.req
	var title string
	switch {
	case r.Kind == harness.RequestElicitation:
		title = ui.AI("elicitation", r.Title)
	case c.agent != "":
		title = ui.AI("approval-agent", string(c.harness), c.agent)
	case r.Subagent:
		title = ui.AI("approval-subagent", string(c.harness))
	default:
		title = ui.AI("approval", string(c.harness))
	}
	col := widget.Col()
	fixed := 1 // the decisions
	if r.Kind != harness.RequestElicitation && r.Title != "" {
		col.Children = append(col.Children, line(widget.Label(r.Title, st.strong)))
		fixed++
	}
	if t := strings.TrimSpace(r.Reason); t != "" && r.Kind == harness.RequestApproval {
		// why the harness asks, wrapped: it is a sentence, not code
		col.Children = append(col.Children, widget.Text(widget.Span{Text: oneLine(t), Style: st.muted}))
		fixed++
	}
	if t := strings.TrimSpace(r.Text); t != "" {
		n := min(bodyLines/2, max(room-fixed, 1))
		shown, more := codeLines(t, n)
		if more > 0 && n > 1 {
			shown, more = codeLines(t, n-1)
		}
		// a long line wraps: the text gives way to the lines under it
		col.Children = append(col.Children, widget.Text(widget.Span{Text: shown, Style: st.ink}))
		if more > 0 {
			col.Children = append(col.Children, line(moreLines(more, st)))
		}
	}
	row := widget.RowOf()
	row.Gap = 1
	for i, d := range r.Decisions {
		b := widget.Label(" "+ui.AIDecision(d)+" ", buttonStyle(i == c.sel, st))
		b.Key = keyCard + keyButton + strconv.Itoa(i)
		row.Children = append(row.Children, b)
	}
	col.Children = append(col.Children, line(row))
	return col, title
}

// goneBody is the body of a card whose request is gone: what it asked, on
// one line, and why it can no longer be answered, both grayed.
func (c *card) goneBody(st *styles) *widget.Element {
	text := c.req.Text
	switch {
	case c.isQuestion() && strings.TrimSpace(c.question().Text) != "":
		text = c.question().Text
	case !c.isQuestion() && c.req.Kind != harness.RequestElicitation && c.req.Title != "":
		text = c.req.Title
	}
	col := widget.Col()
	if t := oneLine(strings.TrimSpace(text)); t != "" {
		col.Children = append(col.Children, line(widget.Label(t, st.comment)))
	}
	why := widget.Text(widget.Span{Text: c.gone, Style: st.muted})
	why.MinH = 1
	col.Children = append(col.Children, why)
	return col
}

// declineLine is the line of a decline under the buttons, w the width of
// the card: the word for it, then the field of the reason where the
// harness takes one, else what enter does.
func (c *card) declineLine(w int, st *styles) *widget.Element {
	word := ui.AI("card-decline")
	label := widget.Label(word, st.warning)
	if !c.takesReason() {
		return line(widget.RowOf(label, buttonSpace(), widget.Label(ui.AI("card-decline-ask"), st.comment)))
	}
	fw := max(w-1-ui.Width(word)-buttonGap, 1)
	field := c.reason.element(keyReason, fw, 1, ui.AI("card-decline-hint"), st.ink, st.comment, st.ink, st.mode2027)
	return line(widget.RowOf(label, buttonSpace(), field))
}

// buttonOf returns the index of the button a key of the hit map names.
func buttonOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyCard+keyButton)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}
