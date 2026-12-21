package tui

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// historyModel is a view of a conversation whose messages were first,
// a second of two lines, the same again, and third, with a note of
// devtools's own among them.
func historyModel(t *testing.T) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	userSaid(c, "u1", "first")
	userSaid(c, "u2", "second\nof two lines")
	userSaid(c, "u3", "second\nof two lines")
	item(c, harness.Item{ID: "n1", Type: harness.ItemUser, State: harness.ItemDone, Text: conv.NoteMark + "a note"})
	userSaid(c, "u4", "third")
	feed(m)
	return c, m
}

func TestUpAndDownWalkTheMessagesSentAndComeBackToTheDraft(t *testing.T) {
	_, m := historyModel(t)
	if got := m.prompts(); len(got) != 3 {
		t.Fatalf("the history is %q", got)
	}
	steps := []struct {
		k    tea.KeyPressMsg
		text string
		cur  int
	}{
		{keyUp, "third", len("third")},
		{keyUp, "second\nof two lines", len("second")}, // walking back: the end of its first line
		{keyUp, "first", len("first")},
		{keyUp, "first", len("first")}, // the oldest stays
		{keyDown, "second\nof two lines", len("second\nof two lines")},
		{keyUp, "second\nof two lines", len("second")}, // up moves between its lines first
		{keyDown, "second\nof two lines", len("second\nof two lines")},
		{keyDown, "third", len("third")},
		{keyDown, "", 0}, // past the latest: the draft in progress
	}
	for i, s := range steps {
		press(t, m, s.k)
		if m.comp.s != s.text || m.comp.cur != s.cur {
			t.Fatalf("step %d (%s): the composer holds %q, cursor %d; want %q, %d", i, s.k, m.comp.s, m.comp.cur, s.text, s.cur)
		}
	}
	if m.hist.on {
		t.Fatal("the walk goes on past the draft")
	}
	press(t, m, keyDown)
	if m.comp.s != "" {
		t.Fatalf("down on an empty draft recalled %q", m.comp.s)
	}
}

func TestEditingARecalledMessageMakesItADraft(t *testing.T) {
	c, m := historyModel(t)
	press(t, m, keyUp)
	typeText(t, m, " again")
	if m.hist.on || m.comp.s != "third again" {
		t.Fatalf("after an edit the walk is %v and the composer %q", m.hist.on, m.comp.s)
	}
	press(t, m, keyUp)
	if m.comp.s != "third again" {
		t.Fatalf("up on the edited message walked on: %q", m.comp.s)
	}
	press(t, m, keyEnter)
	if sent := convCalls(c, aitest.ConvSend); len(sent) != 1 || sent[0].Input.Text != "third again" {
		t.Fatalf("sent %+v", sent)
	}
}

func TestUpWalksNoHistoryOverADraftAMenuOrInNormalMode(t *testing.T) {
	_, m := historyModel(t)
	typeText(t, m, "typed")
	press(t, m, keyUp)
	if m.comp.s != "typed" {
		t.Fatalf("up on a draft of one line recalled %q", m.comp.s)
	}
	press(t, m, keyCtrlC)

	// The palette takes up.
	typeText(t, m, "/")
	press(t, m, keyUp)
	if m.pal == nil || m.comp.s != "/" {
		t.Fatalf("up over the palette recalled %q (palette %v)", m.comp.s, m.pal)
	}
	press(t, m, keyEsc) // closes the palette
	press(t, m, keyCtrlC)

	// k and up in normal mode go up into the transcript.
	press(t, m, keyEsc)
	press(t, m, keyUp)
	if m.comp.s != "" || !m.lines.on {
		t.Fatalf("up in normal mode recalled %q (transcript %v)", m.comp.s, m.lines.on)
	}
}

func TestAFailedSendOfARecalledMessageComesBack(t *testing.T) {
	c, m := historyModel(t)
	press(t, m, keyUp)
	c.FailNext(aitest.ConvSend, errors.New("refused"))
	press(t, m, keyEnter)
	if m.comp.s != "third" || m.hist.on {
		t.Fatalf("the composer holds %q (walk %v)", m.comp.s, m.hist.on)
	}
}
