package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// The keys of the tests of the queue, the cards and the agents.
var (
	keyAltE  = tea.KeyPressMsg{Code: 'e', Mod: tea.ModAlt}
	keyAltX  = tea.KeyPressMsg{Code: 'x', Mod: tea.ModAlt}
	keyCtrlX = tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl}
)

// queued gives the conversation of m a running turn and the queue texts,
// under the refs q1, q2, ... in order.
func queued(t *testing.T, c *aitest.Conversation, m *Model, texts ...string) {
	t.Helper()
	runTurn(t, c, m)
	var q []conv.Queued
	for i, s := range texts {
		q = append(q, conv.Queued{Ref: harness.TurnRef("q" + itoa(i+1)), Text: s})
	}
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: q})
	feed(m)
}

func TestAltEPullsTheMessageQueuedLastBackIntoTheComposer(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	queued(t, c, m, "first queued", "second queued")

	press(t, m, keyAltE)
	calls := convCalls(c, aitest.ConvUnqueue)
	if len(calls) != 1 || calls[0].Ref != "q2" {
		t.Fatalf("alt+e took back %+v, want q2", calls)
	}
	if got := m.comp.Text(); got != "second queued" {
		t.Fatalf("the composer holds %q", got)
	}
	if !toastSays(m, ui.AI("queue-edit")) {
		t.Fatalf("no notice that the message is back:\n%s", screenText(m))
	}

	// With text typed since, the message before it comes back in front of
	// the text.
	m.comp.Reset()
	typeText(t, m, "typed")
	press(t, m, keyAltE)
	if calls := convCalls(c, aitest.ConvUnqueue); len(calls) != 2 || calls[1].Ref != "q1" {
		t.Fatalf("the second alt+e took back %+v", calls)
	}
	if got := m.comp.Text(); got != "first queued"+draftGap+"typed" {
		t.Fatalf("the composer holds %q", got)
	}
}

func TestAltXDropsTheMessageQueuedLastAndLeavesTheComposer(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	queued(t, c, m, "only one")
	typeText(t, m, "draft")

	press(t, m, keyAltX)
	if calls := convCalls(c, aitest.ConvUnqueue); len(calls) != 1 || calls[0].Ref != "q1" {
		t.Fatalf("alt+x took back %+v", calls)
	}
	if got := m.comp.Text(); got != "draft" {
		t.Fatalf("alt+x changed the composer to %q", got)
	}
	if !toastSays(m, ui.AI("queue-dropped-one")) {
		t.Fatalf("no notice of the drop:\n%s", screenText(m))
	}
}

func TestAMessageNoLongerQueuedIsSaidToHaveGoneToTheHarness(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	queued(t, c, m, "started meanwhile")
	c.FailNext(aitest.ConvUnqueue, conv.ErrNotQueued)

	press(t, m, keyAltE)
	if m.comp.Text() != "" || !toastSays(m, ui.AI("queue-gone")) {
		t.Fatalf("the composer holds %q; the notices:\n%s", m.comp.Text(), screenText(m))
	}
}

func TestASteeredMessageCannotBeTakenBack(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	runTurn(t, c, m)
	typeText(t, m, "steer this")
	press(t, m, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if len(m.steered) != 1 {
		t.Fatalf("the steer is not listed: %+v", m.steered)
	}
	press(t, m, keyAltE)
	if n := len(convCalls(c, aitest.ConvUnqueue)); n != 0 {
		t.Fatalf("a steered message was asked back %d times", n)
	}
	if !toastSays(m, ui.AI("queue-steered-kept")) {
		t.Fatalf("no notice that a steered message stays:\n%s", screenText(m))
	}
}

// twoQuestions asks two questions of three options each.
func twoQuestions(t *testing.T, h harness.Name) (*aitest.Conversation, *Model) {
	t.Helper()
	c := aitest.NewConversation(fakeState(h))
	m := newModel(t, c, 120, 30, nil)
	opts := []harness.Option{{Label: "Go"}, {Label: "Rust"}, {Label: "Zig"}}
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "lang", Text: "Which language?", Options: opts},
		{ID: "next", Text: "Which one next?", Options: opts},
	}}})
	feed(m)
	if m.card == nil {
		t.Fatal("no card")
	}
	return c, m
}

func TestADigitChoosesTheOptionOfItsNumber(t *testing.T) {
	c, m := twoQuestions(t, harness.Claude)
	typeText(t, m, "3")
	if m.card.qi != 1 || m.card.answers["lang"][0] != "Zig" {
		t.Fatalf("3 did not answer the first question with Zig: %+v", m.card.answers)
	}
	typeText(t, m, "9") // past the last option: nothing
	if m.card.qi != 1 || len(convCalls(c, aitest.ConvAnswer)) != 0 {
		t.Fatal("9 of three options did something")
	}
	typeText(t, m, "1")
	a := convCalls(c, aitest.ConvAnswer)
	if len(a) != 1 || !slices.Equal(a[0].Answer.Answers["lang"], []string{"Zig"}) || !slices.Equal(a[0].Answer.Answers["next"], []string{"Go"}) {
		t.Fatalf("the answer is %+v", a)
	}
}

func TestBackGoesToTheQuestionBeforeAndKeepsItsAnswer(t *testing.T) {
	c, m := twoQuestions(t, harness.Claude)
	typeText(t, m, "2")
	if m.card.qi != 1 {
		t.Fatal("the first answer did not go on")
	}
	typeText(t, m, "[")
	if m.card.qi != 0 || m.card.sel != 1 || m.card.answers["lang"][0] != "Rust" {
		t.Fatalf("[ went to question %d, Rust chosen %v", m.card.qi, m.card.sel == 1)
	}
	typeText(t, m, "[") // the first question has none before it
	if m.card.qi != 0 {
		t.Fatal("[ on the first question moved")
	}
	press(t, m, keyDown)
	press(t, m, keyEnter) // Zig now
	press(t, m, keyShiftTab)
	if m.card.qi != 0 || m.card.sel != 2 {
		t.Fatalf("shift+tab went to question %d with %d chosen", m.card.qi, m.card.sel)
	}
	press(t, m, keyEnter)
	press(t, m, keyEnter)
	a := convCalls(c, aitest.ConvAnswer)
	if len(a) != 1 || !slices.Equal(a[0].Answer.Answers["lang"], []string{"Zig"}) || !slices.Equal(a[0].Answer.Answers["next"], []string{"Go"}) {
		t.Fatalf("the answer is %+v", a)
	}
}

func TestCtrlXDeclinesAQuestionWithAReasonWithoutInterrupting(t *testing.T) {
	c, m := twoQuestions(t, harness.Claude)
	press(t, m, keyCtrlX)
	if !m.card.declining || !strings.Contains(screenText(m), ui.AI("card-decline")) {
		t.Fatalf("ctrl+x opened no line of a decline:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	if m.card.declining {
		t.Fatal("esc did not close the line of the decline")
	}
	press(t, m, keyCtrlX)
	typeText(t, m, "not now")
	press(t, m, keyEnter)
	a := convCalls(c, aitest.ConvAnswer)
	if len(a) != 1 || a[0].Answer.Answers != nil || a[0].Answer.Message != "not now" || a[0].Answer.Decision != "" {
		t.Fatalf("the decline is %+v", a)
	}
	if n := len(convCalls(c, aitest.ConvInterrupt)); n != 0 {
		t.Fatalf("the decline interrupted %d times", n)
	}
}

func TestCtrlXDeclinesAnApprovalWithTheDecisionThatLeavesTheTurnRunning(t *testing.T) {
	for _, tc := range []struct {
		h         harness.Name
		decisions []string
		want      string
		reason    string
	}{
		{harness.Codex, []string{"accept", "acceptForSession", "decline", "cancel"}, "decline", ""},
		{harness.Codex, []string{"approved", "approved_for_session", "denied", "abort"}, "denied", ""},
		{harness.Claude, []string{"allow", "deny"}, "deny", "too risky"},
	} {
		c := aitest.NewConversation(fakeState(tc.h))
		m := newModel(t, c, 120, 30, nil)
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
		c.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Title: "Bash", Text: "rm -rf build", Decisions: tc.decisions}})
		feed(m)
		press(t, m, keyCtrlX)
		typeText(t, m, "too risky")
		press(t, m, keyEnter)
		a := convCalls(c, aitest.ConvAnswer)
		if len(a) != 1 || a[0].Answer.Decision != tc.want || a[0].Answer.Message != tc.reason {
			t.Fatalf("%s %q: the decline is %+v", tc.h, tc.decisions, a)
		}
	}
}

func TestTheCardOfAHarnessThatExitedStaysGrayedAndTakesNoAnswer(t *testing.T) {
	c, m := twoQuestions(t, harness.Claude)
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited, Text: "exit 1"}})
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	feed(m)
	if m.card == nil || m.card.gone == "" {
		t.Fatalf("the card of the exited harness went: %+v", m.card)
	}
	if !strings.Contains(screenText(m), ui.AI("card-gone-exited", "claude")) {
		t.Fatalf("the card does not say why:\n%s", screenText(m))
	}
	typeText(t, m, "1")
	press(t, m, keyCtrlX)
	press(t, m, keyEnter)
	if n := len(convCalls(c, aitest.ConvAnswer)); n != 0 {
		t.Fatalf("the gone card answered %d times", n)
	}
	if m.card != nil {
		t.Fatal("the gone card was not put away")
	}
}

func TestAnAnswerToARequestNoLongerOpenGraysTheCard(t *testing.T) {
	c, m := twoQuestions(t, harness.Claude)
	c.FailNext(aitest.ConvAnswer, conv.ErrEnded)
	press(t, m, keyCtrlX)
	press(t, m, keyEnter)
	if m.card == nil || m.card.gone == "" {
		t.Fatalf("the card after a failed answer: %+v", m.card)
	}
	press(t, m, keyEsc)
	if m.card != nil {
		t.Fatal("esc did not put the gone card away")
	}
	feed(m)
	if m.card != nil {
		t.Fatal("the request put away came back")
	}
}

func TestXTwiceStopsTheChosenRunningAgent(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	press(t, m, tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	if !m.strip.focused {
		t.Fatal("ctrl+g did not give the keys to the running agents")
	}
	id := m.strip.selID
	typeText(t, m, "x")
	if n := len(convCalls(r.c.Conversation, aitest.ConvStopAgent)); n != 0 {
		t.Fatalf("one x stopped %d agents", n)
	}
	it, _ := m.st.Find(id)
	if !toastSays(m, ui.AI("agent-stop-confirm", agentTitle(it))) {
		t.Fatalf("the first x says nothing:\n%s", screenText(m))
	}
	typeText(t, m, "x")
	calls := convCalls(r.c.Conversation, aitest.ConvStopAgent)
	if len(calls) != 1 || calls[0].ItemID != id {
		t.Fatalf("x x stopped %+v, want %s", calls, id)
	}
	if !toastSays(m, ui.AI("agent-stopping", "claude", agentTitle(it))) {
		t.Fatalf("no notice of the stop:\n%s", screenText(m))
	}
}

func TestXInTheViewOfAnAgentStopsItAndACodexThreadCannotBe(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	openAgentOf(t, m, "s1")
	typeText(t, m, "x")
	typeText(t, m, "x")
	if calls := convCalls(r.c.Conversation, aitest.ConvStopAgent); len(calls) != 1 || calls[0].ItemID != "s1" {
		t.Fatalf("x x in the agent's view stopped %+v", calls)
	}

	c := aitest.NewConversation(fakeState(harness.Codex))
	cm := newModel(t, c, 120, 30, nil)
	c.PushHarness(harness.Event{Item: &harness.Item{ID: "th1", Type: harness.ItemSubagent, State: harness.ItemRunning, Text: "explore",
		Run: harness.AgentRun{Kind: harness.AgentThread, ID: "thread-1", Background: true}}})
	feed(cm)
	press(t, cm, tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	typeText(t, cm, "x")
	typeText(t, cm, "x")
	if n := len(convCalls(c, aitest.ConvStopAgent)); n != 0 {
		t.Fatalf("a codex thread was asked to stop %d times", n)
	}
	if !toastSays(cm, ui.AI("agent-stop-unsupported", "codex")) {
		t.Fatalf("no notice that codex cannot:\n%s", screenText(cm))
	}
}
