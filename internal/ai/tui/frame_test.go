package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// testPacer is the pacer of a view, on the test's clock: its waits move
// the clock instead of sleeping, and are recorded.
func testPacer(clk *clock) (*pacer, *[]time.Duration) {
	var waits []time.Duration
	p := newPacer(clk.now)
	p.wait = func(ctx context.Context, d time.Duration) {
		waits = append(waits, d)
		clk.advance(d)
	}
	return p, &waits
}

func TestManyDeltasInOneFrameProduceOneRender(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	p, waits := testPacer(clk)
	m.View()
	before := m.renders

	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemRunning})
	const n = 300
	for i := range n {
		delta(c, "a1", "word"+itoa(i)+" ")
	}
	msg, ok := p.next(context.Background(), m.sub).(eventsMsg)
	if !ok || len(msg.events) != n+1 {
		t.Fatalf("the batch holds %d events, want %d", len(msg.events), n+1)
	}
	m.Update(msg)
	m.View()
	m.View()
	if got := m.renders - before; got != 1 {
		t.Fatalf("%d deltas in one frame painted %d frames, want 1", n, got)
	}
	if !strings.Contains(screenText(m), "word"+itoa(n-1)) {
		t.Fatalf("the frame lacks the last delta:\n%s", screenText(m))
	}

	// The next event within the frame waits for the rest of it: one
	// batch per frame, at most widget.MaxFPS a second.
	clk.advance(5 * time.Millisecond)
	delta(c, "a1", "more")
	p.next(context.Background(), m.sub)
	frame := time.Second / 60
	if len(*waits) != 1 || (*waits)[0] != frame-5*time.Millisecond {
		t.Fatalf("the pacer waited %v, want one wait of %v", *waits, frame-5*time.Millisecond)
	}
}

func TestViewReturnsTheCachedStringWhenNothingChanged(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, clk)
	first := m.View()
	n := m.renders
	for range 5 {
		if v := m.View(); v.Content != first.Content {
			t.Fatalf("an unchanged view painted a different frame")
		}
	}
	// Messages that change nothing on screen paint nothing either: an
	// unbound key, a key that leaves the composer as it was, a tick with
	// nothing animating, a mouse motion.
	for _, msg := range []tea.Msg{
		tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl},
		keyLeft, tickMsg{},
		tea.MouseMotionMsg{X: 3, Y: 3},
	} {
		m.Update(msg)
		m.View()
	}
	if m.renders != n {
		t.Fatalf("unchanged views painted %d frames", m.renders-n)
	}
	typeText(t, m, "a")
	if v := m.View(); v.Content == first.Content || m.renders != n+1 {
		t.Fatalf("a typed key did not paint one frame (%d)", m.renders-n)
	}
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "parser"})
	feed(m)
	m.View()
	if m.renders != n+2 {
		t.Fatalf("an event painted %d frames, want 1", m.renders-n-1)
	}
}
