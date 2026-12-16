package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

var (
	keyR      = tea.KeyPressMsg{Code: 'r', Text: "r"}
	keyF      = tea.KeyPressMsg{Code: 'f', Text: "f"}
	keyLineUp = tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}
	errFake   = errors.New("the socket closed")
)

// twoTurns is a view of a conversation of two finished turns.
func twoTurns(t *testing.T) (*aitest.Conversation, *Model, *clock) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Claude))
	clk := newClock()
	m := newModel(t, c, 80, 24, clk)
	userSaid(c, "u1", "First question.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "First answer."})
	userSaid(c, "u2", "Second question.")
	item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Second answer."})
	feed(m)
	m.View()
	return c, m, clk
}

func TestRTwiceRewindsToBeforeTheMessageOfTheTurnAndPutsItInTheComposer(t *testing.T) {
	c, m, clk := twoTurns(t)

	// The cursor starts on the last answer; r there arms the rewind to
	// before the message of its turn, and says what a second r does.
	press(t, m, keyLineUp)
	press(t, m, keyR)
	if n := len(convCalls(c, aitest.ConvRewind)); n != 0 || !toastSays(m, ui.AI("rewind-confirm")) {
		t.Fatalf("one r rewound (%d calls) or did not say what a second does: %+v", n, m.toasts)
	}
	// A second r after the window only arms it again.
	clk.advance(rewindWindow + 1)
	press(t, m, keyR)
	if n := len(convCalls(c, aitest.ConvRewind)); n != 0 {
		t.Fatalf("an r after the window rewound")
	}
	press(t, m, keyR)
	calls := convCalls(c, aitest.ConvRewind)
	if len(calls) != 1 || calls[0].Rewind != (conv.RewindTo{Item: "u2", Interrupt: true}) {
		t.Fatalf("r r rewound with %+v", calls)
	}
	if m.lines.on || m.comp.Text() != "Second question." || !toastSays(m, ui.AI("rewound")) {
		t.Fatalf("after the rewind the cursor is %+v, the composer %q", m.lines, m.comp.Text())
	}

	// The host's rewind drops the message and what came after it.
	c.Push(conv.Event{Kind: conv.KindRewind, Rewind: &conv.Rewind{Item: "u2"}})
	feed(m)
	if got := len(m.st.Items); got != 2 {
		t.Fatalf("after the rewind the view holds %d items, want 2", got)
	}
	if s := screenText(m); strings.Contains(s, "Second answer.") || !strings.Contains(s, "First answer.") {
		t.Fatalf("the transcript did not lose the rewound turn:\n%s", s)
	}
}

func TestARewindThatFailsSaysWhyAndLeavesTheComposer(t *testing.T) {
	c, m, _ := twoTurns(t)
	c.FailNext(aitest.ConvRewind, conv.ErrBusy)
	press(t, m, keyLineUp)
	press(t, m, keyR)
	press(t, m, keyR)
	if !toastSays(m, ui.AI("cut-busy")) || !m.comp.Empty() {
		t.Fatalf("a refused rewind showed %+v, the composer %q", m.toasts, m.comp.Text())
	}
}

func TestFForksAtTheMessageOfTheTurnAndEndsTheViewWithTheFork(t *testing.T) {
	c, m, _ := twoTurns(t)
	c.ForkID = "c2"
	press(t, m, keyLineUp)
	// up to the first turn's answer
	for range 20 {
		if it, ok := m.promptAt(m.rowIndex(m.lines.key)); ok && it.ID == "u1" {
			break
		}
		press(t, m, keyUp)
	}
	press(t, m, keyF)
	calls := convCalls(c, aitest.ConvFork)
	if len(calls) != 1 || calls[0].Fork.Item != "u1" {
		t.Fatalf("f forked with %+v", calls)
	}
	if m.forkedTo == nil || *m.forkedTo != (Forked{ID: "c2", Draft: "First question."}) {
		t.Fatalf("the view ends with the fork %+v", m.forkedTo)
	}
}

func TestSlashForkForksTheWholeConversation(t *testing.T) {
	c, m, _ := twoTurns(t)
	command(t, m, "/fork")
	calls := convCalls(c, aitest.ConvFork)
	if len(calls) != 1 || calls[0].Fork.Item != "" {
		t.Fatalf("/fork forked with %+v", calls)
	}
	if m.forkedTo == nil || *m.forkedTo != (Forked{ID: "fork"}) {
		t.Fatalf("the view ends with the fork %+v", m.forkedTo)
	}

	// A fork that fails says why, and the view goes on.
	c2, m2, _ := twoTurns(t)
	c2.FailNext(aitest.ConvFork, errFake)
	command(t, m2, "/fork")
	if m2.forkedTo != nil || !toastSays(m2, ui.AI("not-forked", errFake.Error())) {
		t.Fatalf("a failed fork ended the view with %+v, notices %+v", m2.forkedTo, m2.toasts)
	}
	before := len(convCalls(c2, aitest.ConvFork))
	command(t, m2, "/fork now")
	if !toastSays(m2, ui.AI("fork-usage")) || len(convCalls(c2, aitest.ConvFork)) != before {
		t.Fatalf("/fork with arguments forked: %+v", m2.toasts)
	}
}

func TestSlashRewindPutsTheCursorOnTheLastMessage(t *testing.T) {
	c, m, _ := twoTurns(t)
	command(t, m, "/rewind")
	if !m.lines.on || !toastSays(m, ui.AI("rewind-how")) {
		t.Fatalf("/rewind left the cursor %+v, notices %+v", m.lines, m.toasts)
	}
	if it, ok := m.promptAt(m.rowIndex(m.lines.key)); !ok || it.ID != "u2" {
		t.Fatalf("/rewind put the cursor on %+v", it)
	}
	press(t, m, keyR)
	press(t, m, keyR)
	if calls := convCalls(c, aitest.ConvRewind); len(calls) != 1 || calls[0].Rewind.Item != "u2" {
		t.Fatalf("r r after /rewind rewound with %+v", calls)
	}

	// Nothing to rewind to in an empty conversation.
	c2 := aitest.NewConversation(fakeState(harness.Claude))
	m2 := newModel(t, c2, 80, 24, nil)
	command(t, m2, "/rewind")
	if m2.lines.on || !toastSays(m2, ui.AI("cut-no-message")) {
		t.Fatalf("/rewind of an empty conversation: cursor %+v, notices %+v", m2.lines, m2.toasts)
	}
}
