package tui

import (
	"strings"
	"testing"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// keyListQuestion asks a question whose options have descriptions far
// wider than the screen, with a field of one's own; the text is invented.
func keyListQuestion(t *testing.T, w, h int) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, w, h, nil)
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{
		ID: "gaps", Header: "Key list", Text: "Which of the key-list gaps should be fixed first?", Other: true,
		Options: []harness.Option{
			{Label: "Undocumented keys", Description: "Add the keys that work but are not listed anywhere in the key list: shift+up and shift+down to extend a selection in line mode, and the emacs-style editing keys of the composer."},
			{Label: "ctrl+d and n/N wording", Description: "Fix the two places where the key list is misleading rather than incomplete. The Modes group says ctrl+d quits on an empty draft, which only holds in insert mode."},
			{Label: "Clipped golden files", Description: "Look at why the 80x24 and 120x40 goldens cut off the later groups at the screen height, which hides the folds group entirely."},
			{Label: "Leave it alone", Description: "Treat this as a demo run only and change nothing."},
		},
	}}}})
	feed(m)
	return c, m
}

func TestTheDescriptionsOfAQuestionsOptionsAreReadInFull(t *testing.T) {
	_, m := keyListQuestion(t, 160, 48)
	screen := screenText(m)
	words := strings.Join(strings.Fields(screen), " ")
	for _, o := range m.card.question().Options {
		for _, w := range strings.Fields(o.Description) {
			if !strings.Contains(words, w) {
				t.Fatalf("the word %q of the description of %q is not on the screen:\n%s", w, o.Label, screen)
			}
		}
	}
	if strings.Contains(screen, "more line") || strings.Contains(screen, "…") {
		t.Fatalf("a description is cut:\n%s", screen)
	}
}

func TestTheOptionsOfAQuestionTooTallForTheCardShowAWindowAroundTheChoice(t *testing.T) {
	_, m := keyListQuestion(t, 80, 24)
	m.View()
	for range 4 {
		press(t, m, keyDown)
	}
	screen := screenText(m)
	if m.card.sel != m.card.fieldIndex() || !strings.Contains(screen, ui.AI("other")) {
		t.Fatalf("the field chosen is not shown:\n%s", screen)
	}
	if !strings.Contains(screen, "more line") {
		t.Fatalf("no count of the options left out:\n%s", screen)
	}
}

func TestTheCursorOfTheFieldIsAfterWhatWasTyped(t *testing.T) {
	_, m := keyListQuestion(t, 160, 48)
	for range 4 {
		press(t, m, keyDown)
	}
	if !m.card.onField() {
		t.Fatal("the field is not chosen")
	}
	typeText(t, m, "this is a test")
	v := m.View()
	cur := v.Cursor
	if cur == nil {
		t.Fatal("no cursor in the field")
	}
	rows := strings.Split(screenText(m), "\n")
	row := rows[cur.Position.Y]
	i := strings.Index(row, "this is a test")
	if i < 0 {
		t.Fatalf("the cursor's row is not the field's: %q", row)
	}
	want := ui.Width(row[:i]) + len("this is a test")
	if cur.Position.X != want {
		t.Fatalf("the cursor is at column %d, want %d, after the text: %q", cur.Position.X, want, row)
	}
}
