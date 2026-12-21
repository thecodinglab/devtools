package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// wholeConv is a conversation whose Item reads the items of whole, as a
// host reads an item whole that the connection cut for the view.
type wholeConv struct {
	*aitest.Conversation
	whole map[string]harness.Item
	reads int
}

func (c *wholeConv) Item(ctx context.Context, id string) (harness.Item, error) {
	c.reads++
	if it, ok := c.whole[id]; ok {
		return it, nil
	}
	return c.Conversation.Item(ctx, id)
}

// clickAt presses and releases the left button on the first cell of the
// element of the hit map key, and runs what the click starts.
func clickAt(t *testing.T, m *Model, key string) {
	t.Helper()
	m.View()
	r, ok := m.p.Rect(key)
	if !ok {
		t.Fatalf("no element %q on the screen:\n%s", key, screenText(m))
	}
	mouse(m, widget.Press, r.X, r.Y)
	exec(t, m, mouse(m, widget.Release, r.X, r.Y))
}

// The card of a request counts the requests that wait behind it, and a
// question one of the agents asks says which.
func TestTheCardOfARequestCountsTheRequestsBehindItAndNamesItsAgent(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 30, nil)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "find the callers",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1"}})
	q := func(id string) harness.Request {
		return harness.Request{ID: id, Kind: harness.RequestQuestion, Subagent: true, Agent: "s1",
			Questions: []harness.Question{{ID: "q", Text: "Which package?", Options: []harness.Option{{Label: "lex"}, {Label: "parse"}}}}}
	}
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	for _, id := range []string{"r1", "r2", "r3"} {
		r := q(id)
		c.PushHarness(harness.Event{Request: &r})
	}
	feed(m)
	agent := ui.AI("card-agent", ui.AI("agent-title", "Explore", "find the callers"))
	s := screenText(m)
	if !strings.Contains(s, agent) || !strings.Contains(s, ui.AI("card-waiting", "2")) {
		t.Fatalf("the card does not say who asks and how many wait:\n%s", s)
	}
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "r1"}})
	feed(m)
	if s := screenText(m); !strings.Contains(s, ui.AI("card-waiting", "1")) || m.card.req.ID != "r2" {
		t.Fatalf("the next card does not count the one behind it:\n%s", s)
	}
	c.PushHarness(harness.Event{Resolved: &harness.Resolved{ID: "r2"}})
	feed(m)
	if s := screenText(m); strings.Contains(s, "waiting") {
		t.Fatalf("the last card counts requests behind it:\n%s", s)
	}
}

// An item the connection cut says so on its card, open or closed; e on the
// card, or a click on that line, shows the card whole and reads the item
// whole, after which the card no longer says it is cut.
func TestACutItemSaysSoAndLoadsWhole(t *testing.T) {
	base := aitest.NewConversation(fakeState(harness.Claude))
	zero := 0
	whole := harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "make", Output: numbered(30), ExitCode: &zero}
	c := &wholeConv{Conversation: base, whole: map[string]harness.Item{"c1": whole}}
	m := newModel(t, c, 100, 40, nil)
	userSaid(base, "u1", "Build it.")
	cut := whole
	cut.Output = numbered(3)
	base.Push(conv.Event{Kind: conv.KindHarness, Harness: &harness.Event{Kind: harness.KindItem, Item: &cut}, Truncated: true})
	item(base, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Built."})
	feed(m)
	if !m.st.Cut["c1"] {
		t.Fatal("the state does not hold the item cut")
	}
	m.tr.openFolds()
	m.dirty = true
	if s := screenText(m); !strings.Contains(s, ui.AI("item-cut")) {
		t.Fatalf("the cut card does not say so:\n%s", s)
	}
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	pressKeys(t, m, "g", "g", "]", "]")
	if m.lines.key != "c1" {
		t.Fatalf("the cursor is on %q", m.lines.key)
	}
	pressKeys(t, m, "e")
	if c.reads != 1 || m.st.Cut["c1"] {
		t.Fatalf("e read the item %d times; cut %v", c.reads, m.st.Cut["c1"])
	}
	e := m.tr.entries["c1"]
	if !e.expanded || !e.whole || e.cut || e.loading || e.item.Output != whole.Output {
		t.Fatalf("the card is not shown whole: %+v", e)
	}
	if s := screenText(m); strings.Contains(s, ui.AI("item-cut")) || !strings.Contains(s, "line 30") {
		t.Fatalf("the whole card:\n%s", s)
	}

	// A later event that cuts it marks it again; a click on the line
	// reads it whole.
	base.Push(conv.Event{Kind: conv.KindHarness, Harness: &harness.Event{Kind: harness.KindItem, Item: &cut}, Truncated: true})
	feed(m)
	if !m.tr.entries["c1"].cut {
		t.Fatal("the item cut again is not marked")
	}
	clickAt(t, m, "c1"+keyMore+keyMoreCut)
	if c.reads != 2 || m.tr.entries["c1"].cut {
		t.Fatalf("the click read the item %d times", c.reads)
	}
}

// A read that fails says so, and the card stays cut.
func TestACutItemThatDoesNotLoadSaysSo(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	userSaid(c, "u1", "Build it.")
	cut := harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "make", Output: "a\n"}
	c.Push(conv.Event{Kind: conv.KindHarness, Harness: &harness.Event{Kind: harness.KindItem, Item: &cut}, Truncated: true})
	feed(m)
	m.tr.openFolds()
	c.FailNext(aitest.ConvItem, conv.ErrEnded)
	exec(t, m, m.moreWhole("c1"))
	if e := m.tr.entries["c1"]; !e.cut || e.loading || !toastSays(m, ui.AI("not-loaded", conv.ErrEnded.Error())) {
		t.Fatalf("the failed read: cut %v, loading %v; the screen:\n%s", e.cut, e.loading, screenText(m))
	}
}

// e on an open card shows its body past the caps of its parts: every line
// of a long result and of a long command, the whole output and the whole
// diff, the lines that say how many more there are gone; e again goes
// back to the caps, and a click on such a line shows the card whole.
func TestECardShowsTheWholeBody(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	zero := 0
	userSaid(c, "u1", "Look around.")
	item(c, harness.Item{ID: "t1", Type: harness.ItemTool, State: harness.ItemDone, Tool: "Read", Input: `{"file_path":"x.go"}`, Result: numbered(bodyLines + 5)})
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "seq 50", Output: numbered(50), ExitCode: &zero})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Looked."})
	feed(m)
	m.tr.openFolds()
	openCard(m, "t1")
	more := ui.AI("more-lines", "5")
	if s := screenText(m); !strings.Contains(s, more) {
		t.Fatalf("the capped card does not count the lines it leaves out:\n%s", s)
	}
	clickAt(t, m, "t1"+keyMore+"2") // the input and the result are the parts before it
	if e := m.tr.entries["t1"]; !e.whole {
		t.Fatal("the click on the line did not show the card whole")
	}
	m.scroll.ScrollToBottom()
	if s := screenText(m); strings.Contains(s, more) {
		t.Fatalf("the whole card still counts lines:\n%s", s)
	}
	e := m.tr.entries["c1"]
	m.tr.showWhole("c1")
	if el := m.tr.outputElement(e); el == nil || el.MaxH != 0 {
		t.Fatalf("the output of a card shown whole is capped: %+v", el)
	}
	m.tr.showWhole("c1")
	if el := m.tr.outputElement(e); el == nil || el.MaxH != m.tr.outputRows || !e.expanded || e.whole {
		t.Fatalf("e again did not go back to the caps: %+v", el)
	}
}
