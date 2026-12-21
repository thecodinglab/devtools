package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// paletteCommands are the slash commands a fake Claude Code reports: one
// with an optional argument, one without, one the view takes (left out),
// one that needs an argument, and an MCP prompt whose name holds a space
// and whose description holds control characters.
var paletteCommands = []harness.Command{
	{Name: "clear", Description: "Start a new session with empty context", Args: "[name]"},
	{Name: "review", Description: "Review a pull request"},
	{Name: "model", Description: "Set the AI model for Claude Code", Args: "<model>"},
	{Name: "deploy", Description: "Deploy the app to an environment", Args: "<env>"},
	{Name: "rea:trace (MCP)", Description: "Trace a call\x07 through\x1b the binary\u202e"},
}

// paletteModel is a view of a fake conversation of h, whose session
// reports cmds.
func paletteModel(t *testing.T, h harness.Name, cmds []harness.Command) (*aitest.Conversation, *Model) {
	t.Helper()
	st := fakeState(h)
	st.Session.Commands = cmds
	c := aitest.NewConversation(st)
	return c, newModel(t, c, 100, 30, nil)
}

// paletteNames are the names of the palette's rows.
func paletteNames(m *Model) []string {
	var names []string
	for _, e := range m.paletteRowsNow() {
		names = append(names, e.name)
	}
	return names
}

// sentTexts are the texts the view sent.
func sentTexts(c *aitest.Conversation) []string {
	var got []string
	for _, call := range convCalls(c, aitest.ConvSend) {
		got = append(got, call.Input.Text)
	}
	return got
}

func TestASlashInAnEmptyComposerOpensThePaletteWithTheViewsAndTheHarnesssCommands(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, paletteCommands)
	typeText(t, m, "/")
	if m.pal == nil || m.comp.Text() != "/" {
		t.Fatalf("a / did not open the palette (composer %q)", m.comp.Text())
	}
	want := []string{"harness", "model", "compact", "rewind", "fork", "title", "resume", "copy-ref", "keys", "q", "clear", "review", "deploy", "rea:trace"}
	if got := paletteNames(m); !slices.Equal(got, want) {
		t.Fatalf("the palette lists %q, want %q", got, want)
	}
	s := screenText(m)
	for _, w := range []string{"/harness", ui.AI("palette-harness-args"), ui.AI("palette-harness"), "/resume", ui.AI("palette-resume")} {
		if !strings.Contains(s, w) {
			t.Fatalf("the palette does not show %q:\n%s", w, s)
		}
	}
	// The last row, past the rows shown, scrolls into view with up, which
	// goes round to it.
	press(t, m, keyUp)
	for _, w := range []string{"/rea:trace (MCP)", "Trace a call through the binary", "/clear", "[name]", "Start a new session"} {
		if s := screenText(m); !strings.Contains(s, w) {
			t.Fatalf("the palette does not show %q:\n%s", w, s)
		}
	}
	press(t, m, keyDown)
	if strings.Contains(s, "Set the AI model") {
		t.Fatalf("the harness's /model is listed beside the view's:\n%s", s)
	}

	// The harness's list changes while the palette is open: the palette
	// follows it.
	cmds := append(slices.Clone(paletteCommands), harness.Command{Name: "security-review", Description: "Review the changes for security"})
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5", Commands: cmds}})
	feed(m)
	if got := paletteNames(m); !slices.Contains(got, "security-review") {
		t.Fatalf("the palette does not list the new command: %q", got)
	}
	typeText(t, m, "sec")
	if s := screenText(m); !strings.Contains(s, "/security-review") || !strings.Contains(s, "Review the changes for security") {
		t.Fatalf("the palette does not show the new command:\n%s", s)
	}

	// esc closes it and keeps the text.
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	typeText(t, m, "cl")
	press(t, m, keyEsc)
	if m.pal != nil || m.comp.Text() != "/cl" {
		t.Fatalf("esc left the palette %v and the composer %q", m.pal, m.comp.Text())
	}
	if s := screenText(m); strings.Contains(s, ui.AI("palette-harness")) {
		t.Fatalf("the palette is still drawn:\n%s", s)
	}
	if calls := convCalls(c, aitest.ConvSend); len(calls) != 0 {
		t.Fatalf("esc sent %+v", calls)
	}

	// A / anywhere but in the empty composer is text; a space or no
	// slash closes the palette.
	m.comp.Reset()
	typeText(t, m, "a /")
	if m.pal != nil {
		t.Fatal("a / after text opened the palette")
	}
	m.comp.Reset()
	typeText(t, m, "/re")
	typeText(t, m, " ")
	if m.pal != nil {
		t.Fatal("a space kept the palette open")
	}
	m.comp.Reset()
	typeText(t, m, "/")
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if m.pal != nil || !m.comp.Empty() {
		t.Fatal("a backspace over the slash kept the palette open")
	}
}

func TestThePaletteFiltersFuzzilyAndEnterRunsACommandWithoutArguments(t *testing.T) {
	entries := paletteEntries(paletteCommands)
	for q, want := range map[string][]string{
		"":    {"harness", "model", "compact", "rewind", "fork", "title", "resume", "copy-ref", "keys", "q", "clear", "review", "deploy", "rea:trace"},
		"re":  {"rewind", "resume", "review", "rea:trace", "copy-ref", "harness"},
		"RVW": {"review"},
		"es":  {"resume", "harness", "keys"},
		"mdl": {"model"},
		"cpt": {"compact"},
		"zzz": nil,
	} {
		var got []string
		for _, e := range filterPalette(entries, q) {
			got = append(got, e.name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q filters to %q, want %q", q, got, want)
		}
	}

	c, m := paletteModel(t, harness.Claude, paletteCommands)
	// up and down move round the ends; tab and shift+tab do not move.
	typeText(t, m, "/")
	for _, step := range []struct {
		k   tea.KeyPressMsg
		sel int
	}{{keyDown, 1}, {keyDown, 2}, {keyUp, 1}, {keyUp, 0}, {keyUp, 13}, {keyDown, 0}} {
		press(t, m, step.k)
		if m.pal == nil || m.pal.sel != step.sel {
			t.Fatalf("after %s the highlight is on %+v, want %d", step.k, m.pal, step.sel)
		}
	}
	// A change of the filter brings it back to the best match.
	press(t, m, keyDown)
	typeText(t, m, "rvw")
	if m.pal.sel != 0 || paletteNames(m)[0] != "review" {
		t.Fatalf("the filter rvw lists %q with the highlight on %d", paletteNames(m), m.pal.sel)
	}
	// review takes no argument: enter runs it, sent as typed.
	press(t, m, keyEnter)
	if got := sentTexts(c); !slices.Equal(got, []string{"/review"}) || m.pal != nil || !m.comp.Empty() {
		t.Fatalf("enter on /review sent %q, the palette %v, the composer %q", got, m.pal, m.comp.Text())
	}

	// tab completes the highlighted command and runs nothing; the palette
	// stays open on it, for enter to run it.
	typeText(t, m, "/re")
	press(t, m, keyDown)
	press(t, m, keyDown)
	press(t, m, keyTab)
	if m.comp.Text() != "/review" || m.pal == nil || m.pal.sel != 0 || paletteNames(m)[0] != "review" || len(sentTexts(c)) != 1 {
		t.Fatalf("tab on review left the composer %q, the palette %+v on %q, sent %q", m.comp.Text(), m.pal, paletteNames(m), sentTexts(c))
	}
	press(t, m, keyTab)
	press(t, m, keyShiftTab)
	if m.comp.Text() != "/review" || m.pal == nil || m.pal.sel != 0 {
		t.Fatalf("tab again left the composer %q, the palette %+v", m.comp.Text(), m.pal)
	}
	// Tab on a command spelled out puts the cursor after it.
	m.comp.Reset()
	m.pal = nil
	typeText(t, m, "/review")
	press(t, m, keyLeft)
	press(t, m, keyTab)
	if m.comp.Text() != "/review" || m.comp.cur != len("/review") {
		t.Fatalf("tab on /review left the composer %q with the cursor at %d", m.comp.Text(), m.comp.cur)
	}
	m.comp.Reset()
	m.pal = nil
	// A command that needs an argument completes with the space for it,
	// which closes the palette.
	typeText(t, m, "/dep")
	press(t, m, keyTab)
	if m.comp.Text() != "/deploy " || m.pal != nil || len(sentTexts(c)) != 1 {
		t.Fatalf("tab on /dep left the composer %q, the palette %v, sent %q", m.comp.Text(), m.pal, sentTexts(c))
	}
	m.comp.Reset()

	// deploy needs one: enter inserts it with a space, and sends nothing.
	typeText(t, m, "/depl")
	press(t, m, keyEnter)
	if m.comp.Text() != "/deploy " || m.pal != nil || len(sentTexts(c)) != 1 {
		t.Fatalf("enter on /deploy left the composer %q, the palette %v, sent %q", m.comp.Text(), m.pal, sentTexts(c))
	}
	typeText(t, m, "staging")
	press(t, m, keyEnter)
	if got := sentTexts(c); !slices.Equal(got, []string{"/review", "/deploy staging"}) {
		t.Fatalf("sent %q", got)
	}

	// An MCP prompt is typed by the first word of its name.
	typeText(t, m, "/trace")
	press(t, m, keyEnter)
	if got := sentTexts(c); got[len(got)-1] != "/rea:trace" {
		t.Fatalf("enter on the MCP prompt sent %q", got)
	}

	// With no row, enter sends the text as typed.
	typeText(t, m, "/zzz")
	if s := screenText(m); !strings.Contains(s, ui.AI("palette-none")) {
		t.Fatalf("no match does not say so:\n%s", s)
	}
	press(t, m, keyEnter)
	if got := sentTexts(c); got[len(got)-1] != "/zzz" {
		t.Fatalf("enter without a match sent %q", got)
	}
}

func TestAPaletteCommandRunsAsIfTyped(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, paletteCommands)
	m.o.Search, m.o.Scopes = newScripted(canned()).search, scopesIn
	m.o.Harnesses = fakeHarnesses

	// /resume opens the conversation picker.
	typeText(t, m, "/rsm")
	_, cmd := m.Update(keyEnter)
	runPick(t, m, cmd)
	if m.resume == nil || m.pal != nil || !m.comp.Empty() {
		t.Fatalf("the palette's /resume did not open the picker (composer %q)", m.comp.Text())
	}
	m.Update(keyEsc)
	if m.resume != nil {
		t.Fatal("esc did not close the picker")
	}

	// /harness, chosen by its row, opens the harness picker.
	typeText(t, m, "/")
	press(t, m, keyEnter)
	if m.picker == nil {
		t.Fatalf("the palette's /harness did not open the harness picker:\n%s", screenText(m))
	}
	press(t, m, keyEsc)

	// A click on a row runs it too.
	typeText(t, m, "/rev")
	m.View()
	x, y := cellOf(t, m, "/review")
	exec(t, m, mouse(m, widget.Press, x, y))
	mouse(m, widget.Release, x, y)
	if m.pal != nil {
		t.Fatal("a click on a row left the palette open")
	}

	// A harness command reaches Conversation.Send as its text, and the
	// view's commands never do.
	if got := sentTexts(c); !slices.Equal(got, []string{"/review"}) {
		t.Fatalf("sent %q, want only /review", got)
	}
	if n := len(convCalls(c, aitest.ConvCommand)); n != 0 {
		t.Fatalf("%d commands went through Conversation.Command; they go as typed", n)
	}
}

func TestCodexListsOnlyTheViewsCommands(t *testing.T) {
	_, m := paletteModel(t, harness.Codex, nil)
	typeText(t, m, "/")
	if got, want := paletteNames(m), []string{"harness", "model", "compact", "rewind", "fork", "title", "resume", "copy-ref", "keys", "q"}; !slices.Equal(got, want) {
		t.Fatalf("the palette of Codex lists %q, want %q", got, want)
	}
	// A switch to Codex leaves the commands of Claude Code behind.
	c, m := paletteModel(t, harness.Claude, paletteCommands)
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, Model: "gpt-6-sol", AtItem: 0}})
	feed(m)
	typeText(t, m, "/")
	if got := paletteNames(m); len(got) != 10 {
		t.Fatalf("after a switch to Codex the palette lists %q", got)
	}
}

// questionWithField pushes a question with a free-text field.
func questionWithField(c *aitest.Conversation) {
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{
		ID: "where", Text: "Where should the notes go?", Other: true,
		Options: []harness.Option{{Label: "README"}, {Label: "docs"}},
	}}}})
}

func TestThePaletteAndThePopupDoNotTakeKeysFromAnOpenQuestionCard(t *testing.T) {
	c, m := paletteModel(t, harness.Claude, paletteCommands)
	c.SetComplete(func(prefix string) []string { return []string{"notes.md", "docs/"} })

	// The palette is open when the question comes: it closes, and the
	// card takes the keys.
	typeText(t, m, "/")
	questionWithField(c)
	feed(m)
	if m.pal != nil || m.card == nil {
		t.Fatalf("the question left the palette open (%v) or shows no card", m.pal)
	}
	press(t, m, keyDown)
	if m.card.sel != 1 || m.comp.Text() != "/" {
		t.Fatalf("down went to the card %d, the composer %q", m.card.sel, m.comp.Text())
	}

	// Typed on the card, a / and an @ are the free text's.
	press(t, m, keyDown)
	typeText(t, m, "/ @no")
	if m.pal != nil || m.compl.on || m.card.other.Text() != "/ @no" {
		t.Fatalf("the card's field holds %q, the palette %v, the completion %v", m.card.other.Text(), m.pal, m.compl.on)
	}
	if n := len(convCalls(c, aitest.ConvComplete)); n != 0 {
		t.Fatalf("the card's text was completed %d times", n)
	}

	// The popup is open when the question comes: it closes too.
	c2, m2 := paletteModel(t, harness.Claude, nil)
	clk := newClock()
	m2.now = clk.now
	c2.SetComplete(func(prefix string) []string { return []string{"notes.md", "docs/"} })
	typeText(t, m2, "see @no")
	if !m2.compl.visible() {
		t.Fatal("the popup is not open")
	}
	questionWithField(c2)
	feed(m2)
	if m2.menuOpen() || m2.completeShown() {
		t.Fatal("the popup stayed open over the card")
	}
	press(t, m2, tea.KeyPressMsg{Code: tea.KeyTab})
	// The card came while the user typed: enter answers it only after its
	// guard (card.guard).
	press(t, m2, keyEnter)
	if a := convCalls(c2, aitest.ConvAnswer); len(a) != 0 {
		t.Fatalf("enter answered the card that came while the user typed: %+v", a)
	}
	clk.advance(cardGuard)
	press(t, m2, keyEnter)
	if m2.comp.Text() != "see @no" {
		t.Fatalf("a key on the card reached the composer: %q", m2.comp.Text())
	}
	if a := convCalls(c2, aitest.ConvAnswer); len(a) != 1 {
		t.Fatalf("enter did not answer the card: %+v", c2.Calls())
	}
}

func TestTheScreenOfThePalette(t *testing.T) {
	tieredScreens(t, "palette", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Why does the parser test fail?")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The test feeds a tab where the lexer expects spaces."})
		c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5", Effort: "high", Commands: paletteCommands}})
		feed(m)
		typeText(t, m, "/")
		press(t, m, keyDown)
		press(t, m, keyDown)
		press(t, m, keyDown)
	})
}

func TestAScrolledPaletteSurvivesTheHarnessDroppingEveryMatch(t *testing.T) {
	var cmds []harness.Command
	for i := range 12 {
		cmds = append(cmds, harness.Command{Name: fmt.Sprintf("zz-%02d", i), Description: "a command"})
	}
	c, m := paletteModel(t, harness.Claude, cmds)
	typeText(t, m, "/zz")
	for range 11 {
		press(t, m, keyDown)
	}
	if s := screenText(m); !strings.Contains(s, "/zz-11") || m.pal.top == 0 {
		t.Fatalf("the palette did not scroll (top %d):\n%s", m.pal.top, s)
	}
	// The harness's new list holds none of the matches, then fewer.
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5"}})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("palette-none")) {
		t.Fatalf("the palette without matches:\n%s", s)
	}
	if m.pal.sel != 0 || m.pal.top != 0 {
		t.Fatalf("the highlight %d and the first row %d of no rows", m.pal.sel, m.pal.top)
	}
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5", Commands: cmds}})
	feed(m)
	for range 11 {
		press(t, m, keyDown)
	}
	screenText(m)
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5", Commands: cmds[:3]}})
	feed(m)
	if s := screenText(m); !strings.Contains(s, "/zz-00") || !strings.Contains(s, "/zz-02") || m.pal.sel != 2 || m.pal.top != 0 {
		t.Fatalf("the palette of three rows (highlight %d, first %d):\n%s", m.pal.sel, m.pal.top, s)
	}
	press(t, m, keyEnter)
	if got := sentTexts(c); !slices.Equal(got, []string{"/zz-02"}) {
		t.Fatalf("enter sent %q", got)
	}
}

func TestAFullNameAsTypedRanksFirst(t *testing.T) {
	entries := []paletteEntry{{name: "q"}, {name: "Q"}, {name: "quit"}}
	for q, want := range map[string]string{"q": "q", "Q": "Q", "qu": "quit"} {
		if got := filterPalette(entries, q); len(got) == 0 || got[0].name != want {
			t.Errorf("%q ranks %v first, want %q", q, got, want)
		}
	}
}
