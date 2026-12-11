package tui

import (
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// retry pushes a retry of the harness, attempt n of most.
func retry(c *aitest.Conversation, n, most int, text string) {
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: text, Attempt: n, MaxRetries: most}})
}

// toastKinds returns the kinds of the toasts shown, oldest first.
func toastKinds(m *Model) []toastKind {
	var out []toastKind
	for _, t := range m.toasts {
		out = append(out, t.kind)
	}
	return out
}

func TestARetryToastReplacesTheLastRetryToast(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	retry(c, 1, 10, "overloaded")
	feed(m)
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeInfo, Code: "other", Text: "a notice between"}})
	feed(m)
	clk.advance(5 * time.Second)
	retry(c, 2, 10, "overloaded")
	feed(m)
	if got := toastKinds(m); len(got) != 2 || got[0] != toastNotice || got[1] != toastRetry {
		t.Fatalf("the toasts are %+v, want the notice and one retry", m.toasts)
	}
	want := ui.AI("retrying", "claude", "2", "10", "overloaded")
	if m.toasts[1].text != want || !strings.Contains(screenText(m), "attempt 2 of 10") {
		t.Fatalf("the retry toast says %q, want %q; the screen:\n%s", m.toasts[1].text, want, screenText(m))
	}
	// The new retry is shown for its own life: the notice before it goes
	// first.
	clk.advance(ui.NoticeLife - 4*time.Second)
	m.Update(tickMsg{})
	if got := toastKinds(m); len(got) != 1 || got[0] != toastRetry {
		t.Fatalf("after the notice's life the toasts are %+v", m.toasts)
	}
	clk.advance(5 * time.Second)
	m.Update(tickMsg{})
	if len(m.toasts) != 0 {
		t.Fatalf("the retry did not leave after its life: %+v", m.toasts)
	}
}

func TestAnErrorToastStaysUntilClicked(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	runTurn(t, c, m)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "rate limited"}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeInfo, Code: "other", Text: "a notice"}})
	feed(m)
	if got := toastKinds(m); len(got) != 2 || got[0] != toastError {
		t.Fatalf("the toasts are %+v, want the failure as an error and the notice", m.toasts)
	}
	clk.advance(ui.NoticeLife + time.Minute)
	m.Update(tickMsg{})
	if got := toastKinds(m); len(got) != 1 || got[0] != toastError {
		t.Fatalf("after a notice's life the toasts are %+v, want the error alone", m.toasts)
	}
	if m.animating() {
		t.Fatalf("an error that stays keeps the animation ticking")
	}
	// More toasts than fit push the notices out before the error.
	for i := range maxToasts + 1 {
		m.toast("notice "+itoa(i), toastNotice)
	}
	if got := toastKinds(m); len(got) != maxToasts || got[0] != toastError {
		t.Fatalf("the error went before the notices: %+v", m.toasts)
	}
	clickKey(t, m, keyToastRow+"0")
	if toastSays(m, "rate limited") || len(m.toasts) != maxToasts-1 {
		t.Fatalf("a click on the error did not dismiss it alone: %+v", m.toasts)
	}
	if !strings.Contains(screenText(m), "notice "+itoa(maxToasts)) {
		t.Fatalf("the screen after the click:\n%s", screenText(m))
	}
}

func TestTheScreenOfToastsOfEveryKind(t *testing.T) {
	tieredScreens(t, "toasts", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Fix the failing test.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Reading the test first."})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "the API refused the request"}})
		retry(c, 1, 10, "overloaded")
		feed(m)
		retry(c, 3, 10, "overloaded")
		feed(m)
		m.toast(ui.AI("switching", "codex"), toastNotice)
	})
}
