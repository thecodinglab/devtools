package tui

import (
	"strings"
	"testing"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// TestAHarnessStartedAgainAfterACrashPutsTheCutMessagesBack plays what a
// host shows of a harness that exits in the middle of a turn and is
// started again (host/recover.go): the view goes on, with a row that says
// what happened in place of the end of the conversation, and the message
// of the cut turn and the one queued behind it are back in the composer.
func TestAHarnessStartedAgainAfterACrashPutsTheCutMessagesBack(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning, Text: "Looking"})
	c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "q1", Text: "Then the parser."}}})
	feed(m)

	// The host's order: the queue the exit dropped, the turn it cut, the
	// driver's notice, then the restart's segment, session and notice.
	c.Push(conv.Event{Kind: conv.KindQueue})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "harness: exit code 2", Exited: true, Covers: []harness.TurnRef{"q1"}}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: noticeExited, Text: "harness: exit code 2"}})
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(m)
	if !toastSays(m, "exit code 2") {
		t.Fatal("the crash has no toast")
	}
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Claude, Model: "claude-opus-5-5", AtItem: 2, Restarted: true}})
	c.PushHarness(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "claude-opus-5-5"}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeResumed, Exit: &harness.ExitError{Code: 2}}})
	feed(m)

	if m.ended || m.crashed {
		t.Fatalf("the view ended (%v) or holds the crash (%v)", m.ended, m.crashed)
	}
	if got, want := m.comp.s, "Fix the lexer.\n\nThen the parser."; got != want {
		t.Fatalf("the composer holds %q, want %q", got, want)
	}
	s := screenText(m)
	row := ui.AI("resumed", "claude", "2", "")
	if !strings.Contains(s, row) || strings.Index(s, row) < strings.Index(s, "Looking") {
		t.Fatalf("the row of the restart is not after the cut turn:\n%s", s)
	}
	if strings.Contains(s, ui.AI("switched", "claude", "claude-opus-5-5")) {
		t.Fatalf("the restart draws a divider:\n%s", s)
	}
	if toastSays(m, "exit code 2") || !toastSays(m, ui.AI("cut-back", row)) {
		t.Fatalf("the toasts are %+v", m.toasts)
	}
	// The next message is the user's to send.
	if calls := c.Calls(); len(calls) != 0 {
		t.Fatalf("the view sent %+v", calls)
	}
}

func TestAHarnessEndedAfterAnInterruptIsToldAndPutsNothingBack(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Run the build."})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeStuck, Text: "5s"}})
	feed(m)
	stuck := ui.AI("interrupt-stuck", "codex")
	if !toastSays(m, stuck) {
		t.Fatalf("no toast says %q: %+v", stuck, m.toasts)
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, AtItem: 1, Restarted: true}})
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeInfo, Code: harness.NoticeRestarted}})
	feed(m)
	if toastSays(m, stuck) {
		t.Fatal("the toast of the interrupt stays past the end of the turn")
	}
	if !strings.Contains(screenText(m), ui.AI("restarted", "codex")) || m.comp.s != "" {
		t.Fatalf("the composer holds %q:\n%s", m.comp.s, screenText(m))
	}
}

func TestAStallIsToldUntilTheHostClearsIt(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 140, 30, nil)
	runTurn(t, c, m)
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeStalled, Text: "5m0s"}})
	feed(m)
	if got := ui.AI("stalled", "claude", "5m"); got != "No output from Claude Code for 5m; ctrl+c to interrupt" || !toastSays(m, got) {
		t.Fatalf("the toasts are %+v", m.toasts)
	}
	if !strings.Contains(statusLine(m), ui.AI("status-stalled", "5m")) {
		t.Fatalf("the status bar does not tell the stall: %q", statusLine(m))
	}
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeDebug, Code: harness.NoticeStallCleared}})
	feed(m)
	if strings.Contains(statusLine(m), ui.AI("status-stalled", "5m")) || toastSays(m, "No output") {
		t.Fatalf("the stall stays: %q, %+v", statusLine(m), m.toasts)
	}
	c.PushHarness(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeRetryStalled, Text: "15m0s"}})
	feed(m)
	if !strings.Contains(statusLine(m), ui.AI("status-retry-stalled", "15m")) || !toastSays(m, ui.AI("retry-stalled", "claude", "15m")) {
		t.Fatalf("the retry is not told: %q, %+v", statusLine(m), m.toasts)
	}
}
