package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// The rail joins the items of one turn by the turns' ids: a message
// steered into a running turn stays on its rail, and a turn that opens
// with a tool call starts a rail of its own.
func TestTheRailFollowsTheIdsOfTheTurns(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	zero := 0
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "On it."})
	item(c, harness.Item{ID: "u2", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Keep the old one."})
	item(c, harness.Item{ID: "c1", Turn: "t2", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...", ExitCode: &zero})
	feed(m)
	links := func(id string) [2]bool { e := m.tr.entries[id]; return [2]bool{e.up, e.down} }
	for id, want := range map[string][2]bool{
		"u1": {false, true}, "a1": {true, true}, "u2": {true, false}, "c1": {false, false},
	} {
		if got := links(id); got != want {
			t.Errorf("%s: up, down = %v, want %v", id, got, want)
		}
	}
}

// Items without the id of a turn fall back to a message of the user
// starting the next turn.
func TestTheRailWithoutIdsStartsATurnAtAMessageOfTheUser(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "One.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done."})
	userSaid(c, "u2", "Two.")
	feed(m)
	if e := m.tr.entries["a1"]; !e.up || e.down {
		t.Errorf("a1: up, down = %v, %v, want true, false", e.up, e.down)
	}
	if e := m.tr.entries["u2"]; e.up {
		t.Error("the second message of the user is joined to the turn before it")
	}
}

// A failed command whose line is far wider than the screen keeps its tool
// and its exit code: the argument gives way.
func TestALongFailedCommandKeepsItsToolAndExitCode(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	one := 1
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemFailed,
		Command: strings.Repeat("go test ./internal/config ", 16), ExitCode: &one})
	feed(m)
	s := screenText(m)
	if !strings.Contains(s, header(ui.AI("tool-command"), "go test")) || !strings.Contains(s, ui.AI("exit", "1")) {
		t.Fatalf("the header lost its tool or its exit code:\n%s", s)
	}
}

// The open or closed mark of a card is drawn, not written: a drag across
// the whole header copies its text without it.
func TestACopyOfACardsHeaderLeavesItsMarkOut(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	zero := 0
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go vet", ExitCode: &zero})
	feed(m)
	x, y := cellOf(t, m, "go vet")
	got, ok := clipboardOf(t, drag(m, x, y, x+len("go vet")+4, y))
	if !ok || got != "go vet" {
		t.Fatalf("the drag copied %q (%v), want %q", got, ok, "go vet")
	}
}

// The status bar names the mode of the keys at its left, and no view
// names a key: the list of every key does.
func TestTheStatusBarNamesTheModeAndNothingNamesAKey(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 24, nil)
	userSaid(c, "u1", "Why does the parser test fail?")
	feed(m)
	status := func() string {
		rows := strings.Split(screenText(m), "\n")
		return strings.TrimSpace(rows[len(rows)-1])
	}
	for _, step := range []struct {
		key  tea.KeyPressMsg
		mode string
	}{
		{tea.KeyPressMsg{}, "insert"},
		{keyEsc, "normal"},
		{keyMsg(t, "k"), "transcript"},
		{keyMsg(t, "V"), "visual"},
		{keyEsc, "transcript"},
		{keyMsg(t, "i"), "insert"},
	} {
		if step.key.Code != 0 {
			press(t, m, step.key)
		}
		if got := status(); !strings.HasPrefix(got, ui.AI("mode", step.mode)+" ") {
			t.Fatalf("the status bar says %q, want the mode %s first", got, step.mode)
		}
		for _, hint := range []string{"enter send", "esc ", "ctrl+", "f1"} {
			if strings.Contains(screenText(m), hint) {
				t.Fatalf("the screen names a key (%q):\n%s", hint, screenText(m))
			}
		}
	}
}

// header is the text of a card's header with tool and arg: the tool in its
// column (toolColumn), then the argument.
func header(tool, arg string) string {
	return tool + strings.Repeat(" ", max(toolColumn-ui.Width(tool), 1)) + arg
}

// unmargined is row without the margin on the left of the reading column
// of m (mainWidth), set in the middle of the screen.
func unmargined(m *Model, row string) string {
	return strings.TrimPrefix(row, strings.Repeat(" ", (m.areaWidth()-m.mainWidth())/2))
}

// On a narrow screen a failed command keeps how it ended whole: the tool
// takes no column there.
func TestANarrowFailedCommandKeepsItsEndWhole(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 26, 12, nil)
	one := 1
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemFailed,
		Command: strings.Repeat("go test ./internal/config ", 4), ExitCode: &one, Duration: 3200 * time.Millisecond})
	feed(m)
	s := screenText(m)
	if !strings.Contains(s, ui.AI("tool-command")+" g") || !strings.Contains(s, ui.AI("exit", "1")+" 3.2s") {
		t.Fatalf("the header lost its tool or its end:\n%s", s)
	}
}
