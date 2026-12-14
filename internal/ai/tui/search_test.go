package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

var keyCtrlR = tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}

// searchFor opens the search bar, types q and runs the pass to its end, step
// by step as the messages would.
func searchFor(t *testing.T, m *Model, q string) {
	t.Helper()
	if m.find == nil || !m.find.typing {
		if m.vim.normal && !m.lines.on {
			press(t, m, keyMsg(t, "/"))
		} else {
			press(t, m, keyCtrlR)
		}
	}
	for m.find.field.Text() != "" {
		press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	typeText(t, m, q)
	finish(t, m)
}

// finish runs the steps of the search's pass until none is left, and
// returns how many it took.
func finish(t *testing.T, m *Model) int {
	t.Helper()
	steps := 0
	for m.find.running {
		m.Update(searchMsg{})
		steps++
		if steps > 10000 {
			t.Fatal("the search does not end")
		}
	}
	m.View()
	return steps
}

// currentMark is the text of the current mark on screen: the cells drawn
// in the style of the current match.
func currentMark(m *Model) string {
	m.View()
	_, cur := widget.MatchStyles(m.theme)
	var b strings.Builder
	w, h := m.canvas.Size()
	for y := range h {
		for x := range w {
			if c := m.canvas.At(x, y); c.Style.Fg == cur.Fg && c.Style.Attrs&cur.Attrs == cur.Attrs {
				b.WriteString(c.S)
			}
		}
	}
	return b.String()
}

func TestSearchFindsMatchesInCollapsedCardsAndOpensTheCurrentOne(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	zero := 0
	userSaid(c, "u1", "Find the needle in the config.")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "grep -rn haystack .",
		Output: "config/a.toml:3: the needle sits here\n", ExitCode: &zero})
	manyMessages(c, 20)
	item(c, harness.Item{ID: "a9", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The **needle** is in `config/a.toml`."})
	feed(m)
	if m.rowIndex("c1") >= 0 {
		t.Fatal("the card is shown before the search: it is a step of a folded turn")
	}

	searchFor(t, m, "needle")
	if m.find.total != 3 || m.find.cur != "a9" || m.find.pos != 3 {
		t.Fatalf("the search counts %d, the current is %q (%d)", m.find.total, m.find.cur, m.find.pos)
	}
	if got := currentMark(m); got != "needle" {
		t.Fatalf("the current mark on screen is %q:\n%s", got, screenText(m))
	}
	if !strings.Contains(screenText(m), ui.AI("search-count", "3", "3")) {
		t.Errorf("the bar does not say where the search is:\n%s", screenText(m))
	}

	// up: the next older match, in the closed card, which opens and comes
	// into view with its output.
	press(t, m, keyUp)
	if m.find.cur != "c1" || !m.tr.entries["c1"].expanded {
		t.Fatalf("up moved to %q, the card open %v", m.find.cur, m.tr.entries["c1"].expanded)
	}
	if !m.tr.foldOpen(anonTurn + "u1") {
		t.Fatal("the search did not open the fold that hid the card")
	}
	screen := screenText(m)
	if !strings.Contains(screen, "the needle sits here") || currentMark(m) != "needle" {
		t.Fatalf("the card's match is not shown as the current one:\n%s", screen)
	}
	if !strings.Contains(screen, ui.AI("search-count", "2", "3")) {
		t.Errorf("the bar does not say 2 of 3:\n%s", screen)
	}
	// on to the user's message: the card the search opened closes again
	press(t, m, keyCtrlR)
	if m.find.cur != "u1" || m.tr.entries["c1"].expanded {
		t.Fatalf("ctrl+r moved to %q, the card open %v", m.find.cur, m.tr.entries["c1"].expanded)
	}
	if !strings.Contains(screenText(m), "Find the needle in the config.") {
		t.Fatalf("the user's message is not in view:\n%s", screenText(m))
	}
	// older again goes round to the newest; shift+enter back
	press(t, m, keyUp)
	if m.find.cur != "a9" {
		t.Fatalf("up past the oldest went to %q", m.find.cur)
	}
	press(t, m, keyShiftEnter)
	if m.find.cur != "u1" {
		t.Fatalf("shift+enter went to %q", m.find.cur)
	}
	// esc closes the bar and takes the marks away; nothing is sent
	press(t, m, keyEsc)
	screen = screenText(m)
	if _, bar := m.p.Rect(keySearch); m.find != nil || currentMark(m) != "" || bar {
		t.Fatalf("esc left the search open:\n%s", screen)
	}
	if len(convCalls(c, "Send"))+len(convCalls(c, "Interrupt")) != 0 {
		t.Fatal("the search reached the conversation")
	}
}

func TestSearchIsSmartCase(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "needle, Needle and NEEDLE")
	userSaid(c, "u2", "Ärger und ärger")
	feed(m)
	for _, tc := range []struct {
		q    string
		want int
	}{
		{"needle", 3}, {"Needle", 1}, {"NEEDLE", 1}, {"neEdle", 0}, {"ärger", 2}, {"Ärger", 1}, {"haystack", 0},
	} {
		searchFor(t, m, tc.q)
		if m.find.total != tc.want {
			t.Errorf("%q finds %d, want %d", tc.q, m.find.total, tc.want)
		}
	}
	if !strings.Contains(screenText(m), ui.AI("search-none")) {
		t.Errorf("a search without a match does not say so:\n%s", screenText(m))
	}
}

func TestSearchOver5000ItemsTakesNoFrameLongerThanItsBudget(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 40, nil)
	want := 0
	for i := range conv.MaxItems {
		text := "Message " + itoa(i) + " with nothing in it."
		if i%7 == 0 {
			text = "Message " + itoa(i) + " with a needle in it, and another needle."
			want += 2
		}
		userSaid(c, "u"+itoa(i), text)
		if i%512 == 0 {
			feed(m)
		}
	}
	feed(m)
	m.View()
	if len(m.tr.items) != conv.MaxItems {
		t.Fatalf("the view holds %d items", len(m.tr.items))
	}
	press(t, m, keyCtrlR)
	typeText(t, m, "needl")
	if m.find.scanned > searchItems {
		t.Fatalf("a key counted %d items in its frame", m.find.scanned)
	}
	steps, counted := 0, m.find.scanned
	for m.find.running {
		m.Update(searchMsg{})
		m.View()
		if m.find.scanned > searchItems {
			t.Fatalf("step %d counted %d items, more than %d", steps, m.find.scanned, searchItems)
		}
		counted += m.find.scanned
		steps++
	}
	if steps < conv.MaxItems/searchItems-1 || counted != conv.MaxItems {
		t.Fatalf("the pass took %d steps and counted %d items", steps, counted)
	}
	if !m.find.done || m.find.total != want || m.find.cur != "u4998" {
		t.Fatalf("the pass found %d of %d, done %v, the current %q", m.find.total, want, m.find.done, m.find.cur)
	}
	// One more letter counts every item again, in steps of its own.
	typeText(t, m, "e")
	if m.find.scanned > searchItems || m.find.done {
		t.Fatalf("the key counted %d items, done %v", m.find.scanned, m.find.done)
	}
	finish(t, m)
	if m.find.total != want {
		t.Fatalf("needle finds %d, want %d", m.find.total, want)
	}
	// Moving older a whole round comes back to where it began.
	for range want {
		press(t, m, keyUp)
	}
	if m.find.cur != "u4998" || m.find.k != 1 {
		t.Fatalf("a round of %d moves ended at %q, match %d", want, m.find.cur, m.find.k)
	}
}

func TestASearchAfterTheBarWasClosedCountsItsOwnQuery(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "banana")
	feed(m)
	searchFor(t, m, "x")
	if m.find.total != 0 {
		t.Fatalf("x finds %d", m.find.total)
	}
	press(t, m, keyEsc)
	searchFor(t, m, "b")
	if m.find.total != 1 || m.find.cur != "u1" {
		t.Fatalf("b, searched after the bar was closed, finds %d, the current %q", m.find.total, m.find.cur)
	}
}

func TestAPasteWhileTheSearchIsOpenGoesIntoTheQuery(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "Find the needle in the config.")
	feed(m)
	press(t, m, keyCtrlR)
	_, cmd := m.Update(tea.PasteMsg{Content: "needle"})
	exec(t, m, cmd)
	finish(t, m)
	if m.find.field.Text() != "needle" || !m.comp.Empty() {
		t.Fatalf("the query is %q, the composer %q", m.find.field.Text(), m.comp.Text())
	}
	if m.find.total != 1 || m.find.cur != "u1" {
		t.Fatalf("the pasted query finds %d, the current %q", m.find.total, m.find.cur)
	}
	// A question pending with a field of its own does not take it either.
	c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "name", Text: "Which name?", Other: true, Options: []harness.Option{{Label: "a"}}},
	}}})
	feed(m)
	m.Update(tea.PasteMsg{Content: " in"})
	if m.find.field.Text() != "needle in" || m.card == nil || m.card.other.Text() != "" || !m.comp.Empty() {
		t.Fatalf("the query is %q, the composer %q", m.find.field.Text(), m.comp.Text())
	}
}

func TestTheCurrentMatchOfASideBySideDiffIsTheOneCounted(t *testing.T) {
	diff := "@@ -1,2 +1,3 @@\n" +
		" the needle stays\n" +
		" plain context\n" +
		"+a new needle line\n"
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 160, 30, nil)
	item(c, harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone,
		Files: []harness.File{{Path: "notes.txt", Op: harness.FileUpdate, Diff: diff}}})
	feed(m)
	m.View()
	if !m.tr.side {
		t.Fatal("the diff is not side by side at 160 columns")
	}
	searchFor(t, m, "needle")
	if m.find.total != 2 || m.find.pos != 2 {
		t.Fatalf("the search counts %d, at %d", m.find.total, m.find.pos)
	}
	_, cur := widget.MatchStyles(m.theme)
	x, y := cellOf(t, m, "a new needle")
	if st := m.canvas.At(x+len("a new "), y).Style; st.Fg != cur.Fg || st.Attrs&cur.Attrs != cur.Attrs {
		t.Fatalf("the newest match, on the added line, is not the current one:\n%s", screenText(m))
	}
	// Older: the context line, whose two copies are one match.
	press(t, m, keyUp)
	if m.find.pos != 1 {
		t.Fatalf("up moved to match %d", m.find.pos)
	}
	if got := currentMark(m); got != "needle" {
		t.Fatalf("the current mark is %q", got)
	}
}

func TestSearchingOneLetterInALongUnbrokenLineIsQuick(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	zero := 0
	userSaid(c, "u1", strings.Repeat("a", 50000))
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "cat a.txt",
		Output: strings.Repeat("a", 50000) + "\n", ExitCode: &zero})
	feed(m)
	m.View()
	start := time.Now()
	press(t, m, keyCtrlR)
	typeText(t, m, "a")
	m.View()
	took := time.Since(start)
	finish(t, m)
	t.Logf("the key and its frame took %v", took)
	if m.find.total < 100000 {
		t.Fatalf("a finds %d", m.find.total)
	}
	press(t, m, keyEnter)
	m.View()
	if took > 500*time.Millisecond {
		t.Fatalf("the key and its frame took %v", took)
	}
}

// n and N on the only match show it again after its fold was closed.
func TestNShowsTheOnlyMatchAgainAfterItsFoldWasClosed(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "Fix the lexer.")
	item(c, harness.Item{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "Looking for the needle first."})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Done."})
	feed(m)
	m.View()
	if m.tr.foldOf("m1") == "" {
		t.Fatal("the commentary is not a step")
	}
	searchFor(t, m, "needle")
	press(t, m, keyEnter)
	m.View()
	if !m.lines.on || m.lines.key != "m1" {
		t.Fatalf("enter put the cursor on %+v", m.lines)
	}
	for _, k := range []string{"n", "N"} {
		typeText(t, m, "zc")
		m.View()
		if m.rowIndex("m1") >= 0 {
			t.Fatal("zc did not close the fold")
		}
		typeText(t, m, k)
		m.View()
		if m.rowIndex("m1") < 0 || m.lines.key != "m1" {
			t.Fatalf("%s did not show the match again: the cursor %+v", k, m.lines)
		}
	}
}
