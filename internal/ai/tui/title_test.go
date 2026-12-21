package tui

import (
	"errors"
	"fmt"
	"testing"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

func TestSlashTitleRenamesTheConversationAndAloneSaysItsTitle(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	command(t, m, "/title")
	if !toastSays(m, "no title yet") {
		t.Fatalf("/title alone without a title says %+v", m.toasts)
	}
	command(t, m, "/title   Fix the  parser ")
	calls := convCalls(c, aitest.ConvSetTitle)
	if len(calls) != 1 || calls[0].Title != "Fix the  parser" {
		t.Fatalf("SetTitle got %+v", calls)
	}
	if n := len(convCalls(c, aitest.ConvSend)); n != 0 {
		t.Fatalf("/title was sent to the harness: %d sends", n)
	}
	if !toastSays(m, "Renamed") {
		t.Fatalf("no notice of the rename: %+v", m.toasts)
	}
	// The host's event renames the view, the window title with it.
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "Fix the  parser"})
	feed(m)
	if got := m.View().WindowTitle; got != "Fix the  parser" {
		t.Fatalf("the window title is %q", got)
	}
	m.toasts = nil
	command(t, m, "/title")
	if !toastSays(m, "Title: Fix the  parser") {
		t.Fatalf("/title alone says %+v", m.toasts)
	}
}

func TestSlashTitleOnAHostTooOldSaysSo(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	c.FailNext(aitest.ConvSetTitle, fmt.Errorf("no request ai.title: %w", errors.ErrUnsupported))
	command(t, m, "/title New name")
	if !toastSays(m, "older than /title") {
		t.Fatalf("a refused rename says %+v", m.toasts)
	}
	c.FailNext(aitest.ConvSetTitle, conv.ErrEnded)
	command(t, m, "/title New name")
	if !toastSays(m, "Not renamed") {
		t.Fatalf("a failed rename says %+v", m.toasts)
	}
}
