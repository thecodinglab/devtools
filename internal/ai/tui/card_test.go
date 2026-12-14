package tui

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// askCard pushes a request to a view of a fake conversation at 80x24 and
// waits for its card.
func askCard(t *testing.T, r harness.Request) (*Model, *aitest.Conversation) {
	t.Helper()
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	c.PushHarness(harness.Event{Request: &r})
	feed(m)
	if m.card == nil {
		t.Fatal("no card for the request")
	}
	return m, c
}

// buttonInCard reports whether button i of the card is drawn whole inside
// the card's border, with its row of the screen.
func buttonInCard(t *testing.T, m *Model, i int) (string, bool) {
	t.Helper()
	rows := strings.Split(screenText(m), "\n")
	card, ok := m.p.Rect(keyCard)
	if !ok {
		t.Fatalf("no card on screen:\n%s", strings.Join(rows, "\n"))
	}
	r, ok := m.p.Rect(keyCard + keyButton + itoa(i))
	if !ok || r.H < 1 || r.Y < card.Y+1 || r.Y+r.H > card.Y+card.H || r.Y >= len(rows) {
		return "", false
	}
	return rows[r.Y], true
}

func numbered(n int) string {
	var lines []string
	for i := range n {
		lines = append(lines, "line "+itoa(i+1)+" of what the command does")
	}
	return strings.Join(lines, "\n")
}

func TestTheDecisionsOfALongApprovalStayOnScreen(t *testing.T) {
	m, c := askCard(t, harness.Request{ID: "a1", Kind: harness.RequestApproval, Title: "Run a command", Text: numbered(15), Decisions: []string{"accept", "decline"}})
	for i, d := range []string{"accept", "decline"} {
		row, ok := buttonInCard(t, m, i)
		if !ok || !strings.Contains(row, ui.AIDecision(d)) {
			t.Fatalf("the decision %q is not on screen:\n%s", d, screenText(m))
		}
	}
	press(t, m, keyEnter)
	if a := convCalls(c, "Answer"); len(a) != 1 || a[0].Answer.Decision != "accept" {
		t.Fatalf("answered %+v", a)
	}
}

func TestTheHighlightedOptionOfALongQuestionStaysOnScreen(t *testing.T) {
	var opts []harness.Option
	for i := range 20 {
		opts = append(opts, harness.Option{Label: "option " + itoa(i)})
	}
	m, c := askCard(t, harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "pick", Text: numbered(30), Options: opts},
	}})
	if _, ok := buttonInCard(t, m, 0); !ok {
		t.Fatalf("the first option is not on screen:\n%s", screenText(m))
	}
	for i := 1; i < 16; i++ {
		press(t, m, keyDown)
		if row, ok := buttonInCard(t, m, i); !ok || !strings.Contains(row, "option "+itoa(i)) {
			t.Fatalf("the highlighted option %d is not on screen:\n%s", i, screenText(m))
		}
	}
	if s := screenText(m); !strings.Contains(s, "line 1 of") {
		t.Fatalf("the question's text is gone:\n%s", s)
	}
	press(t, m, keyEnter)
	if a := convCalls(c, "Answer"); len(a) != 1 || !slices.Equal(a[0].Answer.Answers["pick"], []string{"option 15"}) {
		t.Fatalf("answered %+v", a)
	}
}

func TestASecretAnswerIsMaskedOnScreen(t *testing.T) {
	m, c := askCard(t, harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "key", Text: "Which key?", Other: true, Secret: true, Options: []harness.Option{{Label: "none"}}},
	}})
	press(t, m, keyDown) // to the field: h, j, k and l choose among the options
	typeText(t, m, "hunter2")
	if !m.card.onField() {
		t.Fatal("typing did not go to the field")
	}
	if s := screenText(m); strings.Contains(s, "hunter2") || !strings.Contains(s, "*******") {
		t.Fatalf("the secret is shown:\n%s", s)
	}
	press(t, m, keyEnter)
	if a := convCalls(c, "Answer"); len(a) != 1 || !slices.Equal(a[0].Answer.Answers["key"], []string{"hunter2"}) {
		t.Fatalf("answered %+v", a)
	}
}

// The questions of the request of the Codex driver's own test
// (TestAQuestionIsAnsweredByQuestionIdAndClosesOnServerRequestResolved in
// internal/ai/harness/codex), as the driver hands them on: the second has
// no options and no isOther, and is answered with text.
func TestAQuestionWithoutOptionsIsAnsweredWithText(t *testing.T) {
	m, c := askCard(t, harness.Request{ID: "7", Kind: harness.RequestQuestion, Item: "call_1", Questions: []harness.Question{
		{ID: "lang", Header: "Language", Text: "Which language?", Options: []harness.Option{{Label: "Go", Description: "a Go script"}, {Label: "Python"}}, Other: true, Blocking: true},
		{ID: "token", Header: "Token", Text: "Your token?", Secret: true, Blocking: true},
	}})
	press(t, m, keyEnter)
	if !strings.Contains(screenText(m), "Your token?") {
		t.Fatalf("the second question is not asked:\n%s", screenText(m))
	}
	typeText(t, m, "t0k")
	if s := screenText(m); strings.Contains(s, "t0k") {
		t.Fatalf("the secret is shown:\n%s", s)
	}
	press(t, m, keyEnter)
	a := convCalls(c, "Answer")
	if len(a) != 1 || a[0].RequestID != "7" || !slices.Equal(a[0].Answer.Answers["lang"], []string{"Go"}) || !slices.Equal(a[0].Answer.Answers["token"], []string{"t0k"}) {
		t.Fatalf("answered %+v", a)
	}
}

func TestAnAnswerOnItsWayDoesNotChangeWithTheNextKeys(t *testing.T) {
	m, c := askCard(t, harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{
		{ID: "lang", Text: "Which language?", Options: []harness.Option{{Label: "Go"}, {Label: "Rust"}}},
	}})
	_, first := m.Update(keyEnter)
	for _, k := range []tea.KeyPressMsg{keyDown, keyEnter} {
		if _, cmd := m.Update(k); cmd != nil {
			exec(t, m, cmd)
		}
	}
	exec(t, m, first)
	a := convCalls(c, "Answer")
	if len(a) != 1 || !slices.Equal(a[0].Answer.Answers["lang"], []string{"Go"}) {
		t.Fatalf("answered %+v, want Go once", a)
	}
}

// gatedConv is a conversation whose Send waits until the gate opens.
type gatedConv struct {
	*aitest.Conversation
	gate chan struct{}
}

func (g *gatedConv) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	<-g.gate
	return g.Conversation.Send(ctx, in)
}

func TestSendsAndInterruptsReachTheConversationInTheOrderOfTheKeys(t *testing.T) {
	c := &gatedConv{Conversation: aitest.NewConversation(fakeState(harness.Claude)), gate: make(chan struct{})}
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "hello")
	var cmds []tea.Cmd
	for _, k := range []tea.KeyPressMsg{keyEnter, keyCtrlC, keyCtrlC} {
		_, cmd := m.Update(k)
		if cmd == nil {
			t.Fatalf("%v started no call", k)
		}
		cmds = append(cmds, cmd)
	}
	// bubbletea runs every command on a goroutine of its own: the last
	// first here
	var wg sync.WaitGroup
	for i := len(cmds) - 1; i >= 0; i-- {
		wg.Add(1)
		go func(cmd tea.Cmd) { defer wg.Done(); cmd() }(cmds[i])
		time.Sleep(20 * time.Millisecond)
	}
	close(c.gate)
	wg.Wait()
	var got []string
	for _, call := range c.Calls() {
		s := call.Method
		if call.Method == "Interrupt" && call.CancelQueued {
			s += "+queue"
		}
		got = append(got, s)
	}
	if want := []string{"Send", "Interrupt", "Interrupt+queue"}; !slices.Equal(got, want) {
		t.Fatalf("the calls came %q, want %q", got, want)
	}
}
