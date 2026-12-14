package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// normalModel is a view whose composer holds draft in normal mode, the
// cursor on the draft's first letter.
func normalModel(t *testing.T, draft string) *Model {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	m.comp.Insert(draft)
	press(t, m, keyEsc)
	if !m.vim.normal {
		t.Fatal("esc did not take the composer to normal mode")
	}
	typeText(t, m, "gg0")
	if m.comp.cur != 0 {
		t.Fatalf("gg0 put the cursor at %d", m.comp.cur)
	}
	return m
}

// draftAt is the draft with a bar where its cursor is.
func draftAt(m *Model) string {
	return m.comp.s[:m.comp.cur] + "|" + m.comp.s[m.comp.cur:]
}

func TestTheMotionsOfNormalModeMoveTheCursorOverTheDraft(t *testing.T) {
	m := normalModel(t, "alpha beta.gamma\ndelta epsilon zeta")
	for _, step := range []struct{ keys, want string }{
		{"w", "alpha |beta.gamma\ndelta epsilon zeta"},
		{"w", "alpha beta|.gamma\ndelta epsilon zeta"},
		{"W", "alpha beta.gamma\n|delta epsilon zeta"},
		{"b", "alpha beta.|gamma\ndelta epsilon zeta"},
		{"B", "alpha |beta.gamma\ndelta epsilon zeta"},
		{"e", "alpha bet|a.gamma\ndelta epsilon zeta"},
		{"E", "alpha beta.gamm|a\ndelta epsilon zeta"},
		{"$", "alpha beta.gamm|a\ndelta epsilon zeta"},
		{"0", "|alpha beta.gamma\ndelta epsilon zeta"},
		{"j", "alpha beta.gamma\n|delta epsilon zeta"},
		{"3l", "alpha beta.gamma\ndel|ta epsilon zeta"},
		{"k", "alp|ha beta.gamma\ndelta epsilon zeta"},
		{"2w", "alpha beta|.gamma\ndelta epsilon zeta"},
		{"G", "alpha beta.gamma\n|delta epsilon zeta"},
		{"$", "alpha beta.gamma\ndelta epsilon zet|a"},
		{"^", "alpha beta.gamma\n|delta epsilon zeta"},
		{"gg", "|alpha beta.gamma\ndelta epsilon zeta"},
	} {
		typeText(t, m, step.keys)
		if got := draftAt(m); got != step.want {
			t.Fatalf("after %q the draft is %q, want %q", step.keys, got, step.want)
		}
	}
	if !m.vim.normal || m.vim.keys != "" {
		t.Fatalf("the motions left normal mode %v, the keys %q pending", m.vim.normal, m.vim.keys)
	}
}

func TestTheOperatorsOfNormalModeEditAndUndoRedoesThem(t *testing.T) {
	const draft = "alpha beta.gamma\ndelta epsilon zeta"
	for _, c := range []struct {
		keys, want string
		changes    int
	}{
		{"x", "|lpha beta.gamma\ndelta epsilon zeta", 1},
		{"3x", "|ha beta.gamma\ndelta epsilon zeta", 1},
		{"dw", "|beta.gamma\ndelta epsilon zeta", 1},
		{"2dw", "|.gamma\ndelta epsilon zeta", 1},
		{"de", "| beta.gamma\ndelta epsilon zeta", 1},
		{"wdb", "|beta.gamma\ndelta epsilon zeta", 1},
		{"wd$", "alpha| \ndelta epsilon zeta", 1},
		{"D", "|\ndelta epsilon zeta", 1},
		{"dd", "|delta epsilon zeta", 1},
		{"jdd", "|alpha beta.gamma", 1},
		{"2dd", "|", 1},
		{"rx", "|xlpha beta.gamma\ndelta epsilon zeta", 1},
		{"yyp", "alpha beta.gamma\n|alpha beta.gamma\ndelta epsilon zeta", 1},
		{"yyP", "|alpha beta.gamma\nalpha beta.gamma\ndelta epsilon zeta", 1},
		{"ywP", "alpha| alpha beta.gamma\ndelta epsilon zeta", 1},
		{"y$jp", "alpha beta.gamma\ndalpha beta.gamm|aelta epsilon zeta", 1},
		{"xp", "l|apha beta.gamma\ndelta epsilon zeta", 2},
	} {
		m := normalModel(t, draft)
		typeText(t, m, c.keys)
		if got := draftAt(m); got != c.want {
			t.Errorf("%q made %q, want %q", c.keys, got, c.want)
			continue
		}
		if !m.vim.normal {
			t.Errorf("%q left normal mode", c.keys)
		}
		// u takes the draft back as it was, one change at a time; ctrl+r
		// does it again.
		for range c.changes {
			typeText(t, m, "u")
		}
		if m.comp.Text() != draft {
			t.Errorf("%q and %d u made %q", c.keys, c.changes, m.comp.Text())
			continue
		}
		press(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		if c.changes == 1 && m.comp.Text() != strings.ReplaceAll(c.want, "|", "") {
			t.Errorf("%q, u and ctrl+r made %q", c.keys, m.comp.Text())
		}
	}
}

func TestTheChangesOfNormalModeEnterInsertModeWhereVimDoes(t *testing.T) {
	const draft = "alpha beta.gamma\ndelta epsilon zeta"
	for _, c := range []struct{ keys, want string }{
		{"i", "|alpha beta.gamma\ndelta epsilon zeta"},
		{"a", "a|lpha beta.gamma\ndelta epsilon zeta"},
		{"A", "alpha beta.gamma|\ndelta epsilon zeta"},
		{"wI", "|alpha beta.gamma\ndelta epsilon zeta"},
		{"o", "alpha beta.gamma\n|\ndelta epsilon zeta"},
		{"O", "|\nalpha beta.gamma\ndelta epsilon zeta"},
		{"cw", "| beta.gamma\ndelta epsilon zeta"},
		{"ce", "| beta.gamma\ndelta epsilon zeta"},
		{"cc", "|\ndelta epsilon zeta"},
		{"wC", "alpha |\ndelta epsilon zeta"},
		{"s", "|lpha beta.gamma\ndelta epsilon zeta"},
		{"jS", "alpha beta.gamma\n|"},
	} {
		m := normalModel(t, draft)
		typeText(t, m, c.keys)
		if got := draftAt(m); got != c.want || m.vim.normal {
			t.Errorf("%q made %q in normal mode %v, want %q in insert mode", c.keys, got, m.vim.normal, c.want)
			continue
		}
		// What is typed then, and esc, is one change: u takes it back.
		typeText(t, m, "new")
		press(t, m, keyEsc)
		typeText(t, m, "u")
		if m.comp.Text() != draft {
			t.Errorf("%q, typing and u made %q", c.keys, m.comp.Text())
		}
	}
}

func TestTheCursorIsABarInInsertModeAndABlockInNormalMode(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "draft")
	if cur := m.View().Cursor; cur == nil || cur.Shape != tea.CursorBar {
		t.Fatalf("the cursor of insert mode is %+v", cur)
	}
	press(t, m, keyEsc)
	if cur := m.View().Cursor; cur == nil || cur.Shape != tea.CursorBlock {
		t.Fatalf("the cursor of normal mode is %+v", cur)
	}
	rows := strings.Split(screenText(m), "\n")
	if bar := rows[len(rows)-1]; !strings.HasPrefix(strings.TrimSpace(bar), ui.AI("mode", "normal")) {
		t.Fatalf("the status bar of normal mode is %q", bar)
	}
}

func TestKOnTheFirstLineGoesUpIntoTheTranscriptAndJPastItsEndComesBack(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "List three things.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Alpha one.\n\nBeta two."})
	feed(m)
	m.comp.Insert("first\nsecond")
	press(t, m, keyEsc)
	typeText(t, m, "k")
	if m.lines.on || m.comp.lineOf(m.comp.cur) != 0 {
		t.Fatalf("k on the second line of the draft left the draft (%+v)", m.lines)
	}
	typeText(t, m, "k")
	if !m.lines.on || m.p.SelectedText() != "Beta two." {
		t.Fatalf("k on the first line put the cursor on %q (%+v)", m.p.SelectedText(), m.lines)
	}
	typeText(t, m, "k") // over the blank row
	if got := m.p.SelectedText(); got != "Alpha one." {
		t.Fatalf("k moved to %q", got)
	}
	typeText(t, m, "j")
	if !m.lines.on {
		t.Fatal("j on the last row but one left the transcript")
	}
	typeText(t, m, "j")
	if m.lines.on || !m.vim.normal || m.comp.Text() != "first\nsecond" {
		t.Fatalf("j past the end: the cursor %+v, normal mode %v, the draft %q", m.lines, m.vim.normal, m.comp.Text())
	}
	// i in the transcript goes to the composer in insert mode; esc or h
	// there goes back to its normal mode.
	typeText(t, m, "k")
	typeText(t, m, "i")
	if m.lines.on || m.vim.normal {
		t.Fatalf("i in the transcript: the cursor %+v, normal mode %v", m.lines, m.vim.normal)
	}
	press(t, m, keyEsc)
	typeText(t, m, "k")
	typeText(t, m, "h")
	if m.lines.on || !m.vim.normal {
		t.Fatalf("h in the transcript: the cursor %+v, normal mode %v", m.lines, m.vim.normal)
	}
}

func TestTheFoldKeysOpenAndCloseTheTurnsUnderTheCursor(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 40, nil)
	zero := 0
	userSaid(c, "u1", "Fix the lexer.")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./lexer", Output: "ok\n", ExitCode: &zero})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The lexer passes."})
	userSaid(c, "u2", "Now the parser.")
	item(c, harness.Item{ID: "c2", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./parser", Output: "ok\n", ExitCode: &zero})
	item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The parser passes."})
	feed(m)
	m.View()
	t1, t2 := anonTurn+"u1", anonTurn+"u2"
	if m.tr.foldOpen(t1) || m.tr.foldOpen(t2) {
		t.Fatal("a turn that ended starts open")
	}
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	if m.lines.key != "a2" {
		t.Fatalf("the cursor starts on %q", m.lines.key)
	}
	for _, step := range []struct {
		keys       string
		open1, two bool
	}{
		{"zo", false, true},
		{"zc", false, false},
		{"za", false, true},
		{"za", false, false},
		{"zR", true, true},
		{"zM", false, false},
	} {
		typeText(t, m, step.keys)
		m.View()
		if m.tr.foldOpen(t1) != step.open1 || m.tr.foldOpen(t2) != step.two {
			t.Fatalf("after %s the folds are open %v and %v, want %v and %v", step.keys, m.tr.foldOpen(t1), m.tr.foldOpen(t2), step.open1, step.two)
		}
		if !m.lines.on || m.vim.keys != "" {
			t.Fatalf("after %s the cursor is %+v, the keys %q pending", step.keys, m.lines, m.vim.keys)
		}
	}
	// [ goes to the fold line, and enter there opens it.
	typeText(t, m, "[")
	if m.lines.key != keyFold+t2 {
		t.Fatalf("[ went to %q", m.lines.key)
	}
	press(t, m, keyEnter)
	if !m.tr.foldOpen(t2) || m.tr.foldOpen(t1) {
		t.Fatal("enter on the fold line did not open its turn alone")
	}
}

func TestNAndShiftNMoveTheSearchAndTheCursorFollows(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "Find the needle in the config.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "A needle here."})
	userSaid(c, "u2", "And another needle?")
	item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The last needle."})
	feed(m)
	searchFor(t, m, "needle")
	if m.find.cur != "a2" {
		t.Fatalf("the search starts on %q", m.find.cur)
	}
	// enter gives the transcript the keys, the cursor on the match.
	press(t, m, keyEnter)
	if m.find == nil || m.find.typing || !m.lines.on || m.lines.key != "a2" {
		t.Fatalf("enter: the search %+v, the cursor %+v", m.find, m.lines)
	}
	for _, step := range []struct{ keys, want string }{
		{"n", "u2"}, {"n", "a1"}, {"2n", "a2"}, {"N", "u1"}, {"N", "a1"},
	} {
		typeText(t, m, step.keys)
		m.View()
		if m.find.cur != step.want || m.lines.key != step.want {
			t.Fatalf("after %s the search is on %q, the cursor on %q; want %q", step.keys, m.find.cur, m.lines.key, step.want)
		}
	}
	// esc closes the search and keeps the cursor; esc again leaves it.
	press(t, m, keyEsc)
	if m.find != nil || !m.lines.on {
		t.Fatalf("the first esc: the search %v, the cursor %+v", m.find != nil, m.lines)
	}
	press(t, m, keyEsc)
	if m.lines.on || !m.vim.normal {
		t.Fatalf("the second esc: the cursor %+v, normal mode %v", m.lines, m.vim.normal)
	}
}

func TestAColonOpensThePaletteOverTheDraftWhichComesBack(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "half a thought")
	press(t, m, keyEsc)
	typeText(t, m, ":")
	if m.pal == nil || m.comp.Text() != "/" || m.vim.normal {
		t.Fatalf(": opened the palette %v over %q, normal mode %v", m.pal != nil, m.comp.Text(), m.vim.normal)
	}
	cur := m.vim.stash.cur
	press(t, m, keyEsc)
	if m.pal != nil {
		t.Fatal("esc left the palette open")
	}
	// One esc gives the palette up and brings the draft back as it was.
	if m.comp.Text() != "half a thought" || m.comp.cur != cur || !m.vim.normal || m.vim.stash != nil {
		t.Fatalf("the draft did not come back: %q at %d, normal mode %v", m.comp.Text(), m.comp.cur, m.vim.normal)
	}
	// :keys runs a command, and the draft comes back after it.
	typeText(t, m, ":keys")
	press(t, m, keyEnter)
	if m.help == nil || m.comp.Text() != "half a thought" {
		t.Fatalf(":keys: the list %v, the draft %q", m.help != nil, m.comp.Text())
	}
	press(t, m, keyEsc)
	// :q quits.
	typeText(t, m, ":q")
	press(t, m, keyEnter)
	if !m.quitting {
		t.Fatal(":q did not quit")
	}
}

func TestCtrlDQuitsOnAnEmptyDraftInInsertModeOnly(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "x")
	press(t, m, keyMsg(t, "ctrl+d"))
	if m.quitting {
		t.Fatal("ctrl+d quit with a draft")
	}
	m.comp.Reset()
	press(t, m, keyEsc)
	press(t, m, keyMsg(t, "ctrl+d"))
	if m.quitting {
		t.Fatal("ctrl+d quit in normal mode, where it scrolls")
	}
	typeText(t, m, "i")
	press(t, m, keyMsg(t, "ctrl+d"))
	if !m.quitting {
		t.Fatal("ctrl+d on an empty draft in insert mode did not quit")
	}
}

func TestTheWorkflowOverviewIsWalkedWithJAndKAndEnterOpensAnAgent(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	wf := openAgentOf(t, m, "w1")
	if !wf.lines.on || !wf.openable(wf.lines.key) {
		t.Fatalf("the overview opens with the cursor %+v, not on an agent's row:\n%s", wf.lines, screenText(wf))
	}
	first := wf.lines.key
	typeText(t, m, "j")
	if wf.lines.key == first && wf.lines.line == 0 {
		t.Fatalf("j did not move the overview's cursor: %+v", wf.lines)
	}
	typeText(t, m, "k")
	if wf.lines.key != first {
		t.Fatalf("j and k came back to %q, not %q", wf.lines.key, first)
	}
	press(t, m, keyEnter)
	if wf.child == nil {
		t.Fatalf("enter on %q opened no agent", first)
	}
	// h goes back, with the cursor where it was.
	typeText(t, m, "h")
	if m.child == nil || wf.child != nil || !wf.lines.on || wf.lines.key != first {
		t.Fatalf("h: the overview shown %v, the agent shown %v, the overview's cursor %+v", m.child != nil, wf.child != nil, wf.lines)
	}
	typeText(t, m, "h")
	if m.child != nil {
		t.Fatal("h in the overview did not go back")
	}
}

func TestBackFromAnAgentTheKeysAreWhereTheyWereAndEscInterruptsNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		w, h int
	}{{"sidebar", 120, 40}, {"overlay", 80, 24}} {
		t.Run(c.name, func(t *testing.T) {
			r := newAgentRig(t, c.w, c.h, ui.ThemeOptions{UTF8: true})
			m := r.m
			press(t, m, keyCtrlT)
			if !m.side.focused || m.side.overlay != (c.name == "overlay") {
				t.Fatalf("ctrl+t: focused %v, the overlay %v", m.side.focused, m.side.overlay)
			}
			want := keySideAgentRow + "s2"
			for range 10 {
				if m.side.selID == want {
					break
				}
				typeText(t, m, "j")
			}
			if m.side.selID != want {
				t.Fatalf("j did not reach the row of s2: on %q", m.side.selID)
			}
			press(t, m, keyEnter)
			if m.child == nil || m.child.id != "s2" {
				t.Fatalf("enter did not open s2:\n%s", screenText(m))
			}
			press(t, m, keyEsc)
			if m.child != nil || !m.side.focused || m.side.selID != want || m.side.overlay != (c.name == "overlay") {
				t.Fatalf("back: shown %v, focused %v on %q, the overlay %v", m.child != nil, m.side.focused, m.side.selID, m.side.overlay)
			}
			press(t, m, keyEsc)
			if m.side.focused || m.side.overlay {
				t.Fatalf("the second esc left the list focused %v, the overlay %v", m.side.focused, m.side.overlay)
			}
			press(t, m, keyEsc)
			press(t, m, keyEsc)
			if n := len(convCalls(r.c.Conversation, "Interrupt")); n != 0 || !m.busy() {
				t.Fatalf("esc interrupted the running turn %d times", n)
			}
		})
	}
	t.Run("transcript", func(t *testing.T) {
		r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
		m := r.m
		openByLines(t, m, "s2")
		press(t, m, keyEsc)
		if m.child != nil || !m.lines.on || m.lines.key != "s2" {
			t.Fatalf("back: shown %v, the cursor %+v", m.child != nil, m.lines)
		}
	})
}

func TestCWOnTheLastCharacterOfAWordChangesOnlyToItsEnd(t *testing.T) {
	for _, c := range []struct{ draft, keys, want string }{
		{"foo bar", "llcw", "fo| bar"},
		{"a.b c", "llcW", "a.| c"},
		{"foo bar baz", "llc2w", "fo| baz"},
		{"foo bar baz", "c2w", "| baz"},
		{"foo", "llcw", "fo|"},
	} {
		m := normalModel(t, c.draft)
		typeText(t, m, c.keys)
		if got := draftAt(m); got != c.want || m.vim.normal {
			t.Errorf("%q on %q made %q in normal mode %v, want %q in insert mode", c.keys, c.draft, got, m.vim.normal, c.want)
		}
	}
}

func TestACountThatOverflowsIsBoundedAndAPutTooLargeChangesNothing(t *testing.T) {
	m := normalModel(t, "ab")
	typeText(t, m, "yl")
	typeText(t, m, "99999999999999999999999p")
	if want := 2 + vimCountMax; len(m.comp.Text()) != want {
		t.Fatalf("a count that overflows put %d bytes, want %d", len(m.comp.Text()), want)
	}
	typeText(t, m, "u")
	typeText(t, m, "9999999999w99999999999999999999dd")
	if m.comp.Text() != "" {
		t.Fatalf("an overflowing count of dd left %q", m.comp.Text())
	}
	// A register that a count would repeat past vimPutMax is put not at
	// all; once, it is.
	m = normalModel(t, "ab")
	big := strings.Repeat("x", vimPutMax/100+1)
	m.vim.reg, m.vim.regLines = big, false
	undos := len(m.vim.undo)
	typeText(t, m, "100p")
	if m.comp.Text() != "ab" || len(m.vim.undo) != undos {
		t.Fatalf("a put past the bound made a draft of %d bytes", len(m.comp.Text()))
	}
	typeText(t, m, "p")
	if len(m.comp.Text()) != 2+len(big) {
		t.Fatalf("one put of a large register made a draft of %d bytes", len(m.comp.Text()))
	}
}

func TestAPutOfAnImageNeverMakesMoreImagesThanAMessageTakes(t *testing.T) {
	m := newModel(t, aitest.NewConversation(fakeState(harness.Claude)), 80, 24, nil)
	m.comp.InsertChip("/tmp/a.png", "[image a.png]")
	press(t, m, keyEsc)
	typeText(t, m, "0yl")
	typeText(t, m, "8p")
	if n := m.comp.chipCount(); n != 1 || !toastSays(m, ui.AI("image-limit", "8")) {
		t.Fatalf("8p of an image made %d images, the toast %v", n, toastSays(m, ui.AI("image-limit", "8")))
	}
	typeText(t, m, "7p")
	if n := m.comp.chipCount(); n != harness.MaxImages {
		t.Fatalf("7p of an image made %d images", n)
	}
	before := m.comp.Text()
	typeText(t, m, "p")
	if m.comp.Text() != before {
		t.Fatal("p of a ninth image changed the draft")
	}
	if text, images := m.comp.message(); len(images) != harness.MaxImages {
		t.Fatalf("the draft sends %d images (%q)", len(images), text)
	}
}

func TestBackFromAnAgentAfterAResizeTheListHasTheKeysAtTheNewWidth(t *testing.T) {
	for _, c := range []struct {
		name       string
		from, to   int
		wantOverly bool
	}{{"narrower", 120, 80, true}, {"wider", 80, 120, false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newAgentRig(t, c.from, 40, ui.ThemeOptions{UTF8: true})
			m := r.m
			press(t, m, keyCtrlT)
			want := keySideAgentRow + "s2"
			for range 10 {
				if m.side.selID == want {
					break
				}
				typeText(t, m, "j")
			}
			press(t, m, keyEnter)
			if m.child == nil || m.child.id != "s2" {
				t.Fatalf("enter did not open s2:\n%s", screenText(m))
			}
			m.Update(tea.WindowSizeMsg{Width: c.to, Height: 40})
			m.View()
			press(t, m, keyEsc)
			if m.child != nil || !m.side.focused || m.side.selID != want || m.side.overlay != c.wantOverly {
				t.Fatalf("back: shown %v, focused %v on %q, the overlay %v", m.child != nil, m.side.focused, m.side.selID, m.side.overlay)
			}
		})
	}
}

func TestAYankOfTranscriptRowsIsPutAsWholeLines(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "List two things.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Alpha one.\n\nBeta two."})
	feed(m)
	typeText(t, m, "draft")
	press(t, m, keyEsc)
	typeText(t, m, "k")
	if m.p.SelectedText() != "Beta two." {
		t.Fatalf("k put the cursor on %q", m.p.SelectedText())
	}
	typeText(t, m, "Vy")
	typeText(t, m, "j")
	if m.lines.on {
		t.Fatal("j did not come back to the composer")
	}
	typeText(t, m, "p")
	if got := draftAt(m); got != "draft\n|Beta two." {
		t.Fatalf("p of one row yanked made %q", got)
	}
	typeText(t, m, "u")
	typeText(t, m, "P")
	if got := draftAt(m); got != "|Beta two.\ndraft" {
		t.Fatalf("P of one row yanked made %q", got)
	}
	typeText(t, m, "u")
	typeText(t, m, "kVky")
	typeText(t, m, "jj")
	if m.lines.on {
		t.Fatal("j did not come back to the composer")
	}
	typeText(t, m, "p")
	if got := m.comp.Text(); got != "draft\nAlpha one.\nBeta two." {
		t.Fatalf("p of two rows yanked made %q", got)
	}
}

func TestAPasteGoesWhereTheKeysAreAndIsOneChangeInNormalMode(t *testing.T) {
	m := normalModel(t, "abc")
	typeText(t, m, "x")
	m.Update(tea.PasteMsg{Content: "ZZ"})
	if m.comp.Text() != "ZZbc" || !m.vim.normal {
		t.Fatalf("a paste in normal mode made %q, normal mode %v", m.comp.Text(), m.vim.normal)
	}
	typeText(t, m, "u")
	if m.comp.Text() != "bc" {
		t.Fatalf("u after a paste made %q, want the draft before the paste", m.comp.Text())
	}
	typeText(t, m, "u")
	if m.comp.Text() != "abc" {
		t.Fatalf("u after x made %q", m.comp.Text())
	}

	c := aitest.NewConversation(fakeState(harness.Claude))
	m = newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "Say it.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Said."})
	feed(m)
	typeText(t, m, "draft")
	press(t, m, keyEsc)
	typeText(t, m, "kV")
	if !m.lines.on || !m.lines.extend {
		t.Fatalf("kV: the cursor %+v", m.lines)
	}
	m.Update(tea.PasteMsg{Content: "pasted"})
	if m.comp.Text() != "draft" || !m.lines.on || !m.lines.extend {
		t.Fatalf("a paste in the transcript made the draft %q, the cursor %+v", m.comp.Text(), m.lines)
	}
	m.Update(clipboardMsg{text: "clip", draft: m.comp.draft})
	if m.comp.Text() != "draft" {
		t.Fatalf("the clipboard pasted in the transcript made the draft %q", m.comp.Text())
	}
}
