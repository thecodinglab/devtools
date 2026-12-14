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
// composer's keys.
//
// A question shows its options as buttons, one per line: one is chosen
// with enter (or a click), several are selected with space (or clicks) and
// sent with enter or the answer button, and a question that allows it, or
// has no options at all, has a field for an answer of one's own, which
// typing goes to; the field of a secret question shows masks. A request of
// several questions asks them one after the other and answers them all at
// once, through Conversation.Answer, with the labels of the options chosen
// or the text typed, by question id.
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
}

func newCard(r harness.Request, h harness.Name) *card {
	return &card{req: r, harness: h, answers: map[string][]string{}, picked: map[int]bool{}, other: composer{want: -1}}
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

// onField reports whether the highlight is on the free-text field.
func (c *card) onField() bool { return c.isQuestion() && c.sel == c.fieldIndex() }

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
// next one; after the last it returns the answer of the request, a copy
// the card keeps no hold of.
func (c *card) answer(labels []string) (harness.Answer, bool) {
	if len(labels) == 0 {
		return harness.Answer{}, false
	}
	c.answers[c.question().ID] = labels
	if c.qi+1 < len(c.req.Questions) {
		c.qi++
		c.sel, c.top, c.picked = 0, 0, map[int]bool{}
		c.other.Reset()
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
	if c.sent {
		room--
	}
	var col *widget.Element
	var title string
	if c.isQuestion() {
		col, title = c.questionBody(w, room, st)
	} else {
		col, title = c.decisionBody(room, st)
	}
	if c.sent {
		col.Children = append(col.Children, line(widget.Label(ui.AI("answering"), st.comment)))
	}
	ts := st.warning
	ts.Attrs |= screen.Bold
	col.Children = append([]*widget.Element{line(widget.Label(title, ts))}, col.Children...)
	col.W = widget.Fill(1)
	col.Pad = widget.Insets{Left: 1, Right: 1}
	// The card is a sheet on the raised ground where the theme has one,
	// its edge in the warning colour: what wants the reader.
	ground := st.codeGround
	bar := st.theme.Glyph(ui.GlyphHere)
	edgeStyle := st.warning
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
	var buttons []*widget.Element
	for i, o := range q.Options {
		mark := ui.GlyphIdle
		if q.Multi && c.picked[i] {
			mark = ui.GlyphDone
		} else if !q.Multi && i == c.sel {
			mark = ui.GlyphWorking
		}
		buttons = append(buttons, c.button(i, mark, o.Label, o.Description, st))
	}
	if c.hasField() {
		buttons = append(buttons, c.field(w, st))
	}
	if q.Multi {
		buttons = append(buttons, c.button(c.submitIndex(), ui.GlyphEnter, ui.AI("answer"), "", st))
	}
	// the buttons that fit under a line of the text; when not all do, a
	// window of them that holds the highlighted one, and a line that says
	// how many more there are
	hidden := 0
	if fit := room - 1; len(buttons) > fit {
		n := max(fit-1, 1)
		c.top = max(min(c.top, c.sel, len(buttons)-n), c.sel-n+1, 0)
		hidden = len(buttons) - n
		buttons = buttons[c.top : c.top+n]
	} else {
		c.top = 0
	}
	for _, b := range buttons {
		col.Children = append(col.Children, line(b))
	}
	if hidden > 0 {
		col.Children = append(col.Children, line(moreLines(hidden, st)))
	}
	return col, title
}

// button is one line of a question card: the highlight bar, a mark, the
// label and its description. Its key ends in the button's index.
func (c *card) button(i int, mark ui.Glyph, label, desc string, st *styles) *widget.Element {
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
	children := []*widget.Element{
		widget.Label(bar, st.accent), gutter(st.theme.Glyph(mark), mstyle), widget.Label(label, lstyle),
	}
	children[0].W = widget.Fixed(2)
	if desc != "" {
		d := widget.Label(desc, st.muted)
		d.W = widget.Fill(1)
		d.Pad = widget.Insets{Left: 2}
		children = append(children, d)
	}
	row := widget.RowOf(children...)
	row.Key = keyCard + keyButton + strconv.Itoa(i)
	return row
}

// field is the line of the free-text field: "Other" and what was typed
// (masked for a secret question), or the hint while it is empty.
func (c *card) field(w int, st *styles) *widget.Element {
	i := c.fieldIndex()
	row := c.button(i, ui.GlyphPrompt, ui.AI("other"), "", st)
	c.other.secret = c.question().Secret
	text := c.other.element(keyField, max(w-16, 1), 1, ui.AI("other-hint"), st.ink, st.comment, st.ink, st.mode2027)
	text.Pad = widget.Insets{Left: 2}
	row.Children = append(row.Children, text)
	return row
}

// decisionBody is the body of an approval or an elicitation and its
// title, with room lines inside the border: the text gets what the title
// and the decisions leave.
func (c *card) decisionBody(room int, st *styles) (*widget.Element, string) {
	r := c.req
	title := ui.AI("approval", string(c.harness))
	if r.Kind == harness.RequestElicitation {
		title = ui.AI("elicitation", r.Title)
	}
	col := widget.Col()
	fixed := 1 // the decisions
	if r.Kind != harness.RequestElicitation && r.Title != "" {
		col.Children = append(col.Children, line(widget.Label(r.Title, st.strong)))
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

// buttonOf returns the index of the button a key of the hit map names.
func buttonOf(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, keyCard+keyButton)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(rest)
	return i, err == nil
}
