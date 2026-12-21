package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

func TestAFailedTurnOfAKnownCauseSaysWhatToDo(t *testing.T) {
	for _, c := range []struct {
		h     harness.Name
		class harness.ErrClass
		hint  string
	}{
		{harness.Claude, harness.ErrAuth, ui.AI("hint-auth", "claude")},
		{harness.Codex, harness.ErrAuth, ui.AI("hint-auth", "codex")},
		{harness.Claude, harness.ErrOverloaded, ui.AI("hint-overloaded")},
		{harness.Codex, harness.ErrContext, ui.AI("hint-context")},
		{harness.Codex, harness.ErrNetwork, ui.AI("hint-network")},
		{harness.Claude, harness.ErrLimit, ui.AI("hint-limit", "")},
	} {
		t.Run(string(c.h)+"-"+string(c.class), func(t *testing.T) {
			cv := aitest.NewConversation(fakeState(c.h))
			m := newModel(t, cv, 140, 30, nil)
			runTurn(t, cv, m)
			cv.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed,
				Err: "the harness's own words", Class: c.class}})
			feed(m)
			want := ui.AI("turn-failed-hint", c.hint)
			if !toastSays(m, c.hint) {
				t.Fatalf("the toast does not say %q", c.hint)
			}
			m.toasts = nil
			m.dirty = true
			if s := screenText(m); !strings.Contains(s, want) || strings.Contains(s, "the harness's own words") {
				t.Fatalf("the row does not say %q alone:\n%s", want, s)
			}
		})
	}
	// A failure the driver could not place keeps the harness's words.
	cv := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, cv, 140, 30, nil)
	runTurn(t, cv, m)
	cv.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "something else"}})
	feed(m)
	m.toasts = nil
	m.dirty = true
	if s := screenText(m); !strings.Contains(s, ui.AI("turn-failed", "something else")) {
		t.Fatalf("an unplaced failure lost its words:\n%s", s)
	}
}

func TestTheStatusBarTellsTheUsageLimitUntilItResets(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 140, 30, clk)
	resets := clk.now().Add(150 * time.Minute)
	clock := ui.AIClock(resets, clk.now())

	// Used below the threshold: nothing.
	c.PushHarness(harness.Event{Limit: &harness.Limit{UsedPercent: 40, ResetsAt: resets}})
	feed(m)
	if s := screenText(m); strings.Contains(s, ui.AI("limit-used", "40")) {
		t.Fatalf("a limit used 40%% is told:\n%s", s)
	}
	// High: the share used, and a timer for the reset.
	c.PushHarness(harness.Event{Limit: &harness.Limit{UsedPercent: 85, ResetsAt: resets}})
	_, cmd := m.Update(eventsMsg{events: drainNow(m)})
	if cmd == nil || !m.limitAt.Equal(resets) {
		t.Fatalf("no timer is set for the reset at %v (set for %v)", resets, m.limitAt)
	}
	if s := screenText(m); !strings.Contains(s, ui.AI("limit-used", "85")) {
		t.Fatalf("a limit used 85%% is not told:\n%s", s)
	}
	// A turn that fails for the limit makes it reached, and its advice
	// names the reset.
	runTurn(t, c, m)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed,
		Err: "usage limit", Class: harness.ErrLimit}})
	feed(m)
	if !toastSays(m, ui.AI("hint-limit", clock)) {
		t.Fatalf("the advice does not name the reset %s", clock)
	}
	m.toasts = nil
	m.dirty = true
	if s := screenText(m); !strings.Contains(s, ui.AI("limit-until", clock)) || strings.Contains(s, ui.AI("limit-used", "85")) {
		t.Fatalf("the bar does not say the limit is reached until %s:\n%s", clock, s)
	}
	// The timer that fires early changes nothing; once the reset has
	// come, the limit goes, with a notice.
	m.Update(limitMsg{})
	if m.st.Limit == nil || len(m.toasts) != 0 {
		t.Fatal("the limit went before its reset")
	}
	clk.advance(151 * time.Minute)
	m.Update(limitMsg{})
	if m.st.Limit != nil || !toastSays(m, ui.AI("limit-reset", "codex")) {
		t.Fatalf("the limit stays after its reset, or its reset is not told (toasts %v)", m.toasts)
	}
	m.toasts = nil
	m.dirty = true
	if s := screenText(m); strings.Contains(s, ui.AI("limit-until", clock)) {
		t.Fatalf("the bar still tells the limit:\n%s", s)
	}
}

func TestALimitThatResetBeforeTheViewSawItIsNotTold(t *testing.T) {
	clk := newClock()
	st := fakeState(harness.Claude)
	st.Limit = &harness.Limit{Reached: true, ResetsAt: clk.now().Add(-time.Minute)}
	c := aitest.NewConversation(st)
	m := newModel(t, c, 140, 30, clk)
	m.Init()
	if m.st.Limit != nil || len(m.toasts) != 0 {
		t.Fatalf("a limit that had reset stays, or is told: %v, %v", m.st.Limit, m.toasts)
	}
	if s := screenText(m); strings.Contains(s, ui.AI("limit-until", "")) {
		t.Fatalf("the bar tells it:\n%s", s)
	}
}

func TestAHarnessThatCannotStartIsToldWithWhatToDo(t *testing.T) {
	notFound := fmt.Errorf("host: starting codex: proc: codex: %w", harness.ErrNotInstalled)
	if got, want := switchError(notFound, harness.Codex), ui.AI("not-installed", "codex"); got != want {
		t.Errorf("a switch to a codex not installed says %q, want %q", got, want)
	}
	old := &harness.VersionError{Harness: harness.Claude, Got: harness.Version{Major: 2}, Min: harness.Version{Major: 2, Minor: 1, Patch: 336}}
	if got, want := switchError(fmt.Errorf("host: starting claude: %w", old), harness.Claude), ui.AI("too-old", "claude", "2.0.0", "2.1.336"); got != want {
		t.Errorf("a switch to a claude too old says %q, want %q", got, want)
	}
	// Over the wire the versions are gone; the kind is not.
	if got, want := switchError(fmt.Errorf("x: %w", harness.ErrTooOld), harness.Codex), ui.AI("too-old", "codex", "", ""); got != want {
		t.Errorf("a remote too-old says %q, want %q", got, want)
	}
	if got, want := switchError(fmt.Errorf("boom"), harness.Codex), ui.AI("not-switched", "boom"); got != want {
		t.Errorf("another failure says %q, want %q", got, want)
	}
}
