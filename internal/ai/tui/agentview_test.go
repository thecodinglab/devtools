package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// readerConv is a fake conversation that reads the transcripts of its
// agents (conv.AgentReader) from what a test sets, by item and agent, and
// records every read; it is an io.Closer, which counts its closes, as a
// remote conversation is.
type readerConv struct {
	*aitest.Conversation
	mu     sync.Mutex
	docs   map[string]func(n int) (harness.AgentDoc, error) // by item "/" sub; n counts the reads of it
	reads  []string
	closed atomic.Int32
}

func newReaderConv(st conv.State) *readerConv {
	return &readerConv{Conversation: aitest.NewConversation(st), docs: map[string]func(int) (harness.AgentDoc, error){}}
}

// set makes the reads of the agent sub of item answer doc.
func (c *readerConv) set(item, sub string, doc harness.AgentDoc) {
	c.script(item, sub, func(int) (harness.AgentDoc, error) { return doc, nil })
}

// script makes the reads of the agent sub of item answer f.
func (c *readerConv) script(item, sub string, f func(n int) (harness.AgentDoc, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.docs[item+"/"+sub] = f
}

func (c *readerConv) Agent(ctx context.Context, item, sub string) (harness.AgentDoc, error) {
	c.mu.Lock()
	key := item + "/" + sub
	n := 0
	for _, r := range c.reads {
		if r == key {
			n++
		}
	}
	c.reads = append(c.reads, key)
	f := c.docs[key]
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return harness.AgentDoc{}, err
	}
	if f == nil {
		return harness.AgentDoc{}, fmt.Errorf("agent %s: %w", key, harness.ErrNoTranscript)
	}
	return f(n)
}

// readsOf counts the reads of the agent sub of item.
func (c *readerConv) readsOf(item, sub string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.reads {
		if r == item+"/"+sub {
			n++
		}
	}
	return n
}

func (c *readerConv) Close() error {
	c.closed.Add(1)
	return nil
}

var _ conv.AgentReader = (*readerConv)(nil)

// The items of the agents' scene: a running Explore agent with what it does
// now, one done, one failed, one that runs on in the background after its
// turn ended, and a workflow; the text is invented.
func agentCards(now time.Time) []harness.Item {
	return []harness.Item{
		{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "find the callers of lex",
			Input: `{"description":"find the callers of lex","prompt":"Find every caller of lex in internal/ and list them with their files.","subagent_type":"Explore"}`,
			Run:   harness.AgentRun{Kind: harness.AgentTask, ID: "a1b2c3d4", Tools: 14, Last: `Grep "lex(" internal/`}, Started: now.Add(-72 * time.Second)},
		{ID: "s2", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemDone, Agent: "general-purpose", Text: "update the token table",
			Input:  `{"description":"update the token table","prompt":"Add the three new tokens to the table in internal/lex/tokens.go.","subagent_type":"general-purpose"}`,
			Result: "The table now has ARROW, PIPE and SPREAD, each with its test.", Duration: 123 * time.Second,
			Run: harness.AgentRun{Kind: harness.AgentTask, ID: "e5f6a7b8", Tools: 31}},
		{ID: "s3", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemFailed, Agent: "Plan", Text: "plan the parser rewrite",
			Err: "the agent stopped: the model refused the request", Duration: 12 * time.Second, Run: harness.AgentRun{Kind: harness.AgentTask, ID: "c9d0e1f2"}},
		{ID: "s4", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "watch the benchmarks",
			Run: harness.AgentRun{Kind: harness.AgentTask, ID: "b3c4d5e6", Background: true, Tools: 3, Last: "Bash go test -bench . ./internal/lex"}, Started: now.Add(-40 * time.Second)},
		{ID: "w1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Text: "release-notes",
			Run: harness.AgentRun{Kind: harness.AgentWorkflow, ID: "run-7f3a"}, Started: now.Add(-190 * time.Second)},
	}
}

// agentDocs sets the transcripts of the scene's agents in c: s1 running,
// s2 done, none for s3, the workflow's overview, and the transcript of
// one of its agents.
func agentDocs(c *readerConv) {
	zero := 0
	c.set("s1", "", harness.AgentDoc{Title: "find the callers of lex", State: harness.ItemRunning, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Find every caller of lex in internal/ and list them with their files."},
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "I'll search the package for calls of `lex` first."},
		{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: `rg -n "lex\(" internal/`, ExitCode: &zero, Duration: 300 * time.Millisecond,
			Output: "internal/parse/parse.go:41:\ttoks := lex(src)\ninternal/fmt/fmt.go:88:\tfor _, t := range lex(in) {\n"},
		{ID: "g1", Type: harness.ItemTool, Tool: "Grep", State: harness.ItemRunning, Input: `{"pattern":"lex(","path":"internal/"}`},
	}})
	c.set("s2", "", harness.AgentDoc{Title: "update the token table", State: harness.ItemDone, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add the three new tokens to the table in internal/lex/tokens.go."},
		{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{Path: "internal/lex/tokens.go", Op: harness.FileUpdate,
			Diff: "@@ -12,3 +12,6 @@\n \tCOMMA\n \tDOT\n+\tARROW\n+\tPIPE\n+\tSPREAD\n }\n"}}},
		{ID: "m2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The table now has **ARROW**, **PIPE** and **SPREAD**, each with its test."},
	}})
	c.set("w1", "", harness.AgentDoc{Title: "release-notes", State: harness.ItemRunning, Phases: []string{"Gather", "Draft", "Review"}, Agents: []harness.WorkflowAgent{
		{ID: "ag-1", Label: "changelog", Phase: "Gather", Type: "general-purpose", Model: "claude-sonnet-5-5", State: harness.ItemDone, Tools: 9, Duration: 41 * time.Second},
		{ID: "ag-2", Label: "contributors", Phase: "Gather", Type: "general-purpose", State: harness.ItemDone, Tools: 4, Duration: 18 * time.Second},
		{ID: "ag-3", Label: "section-api", Phase: "Draft", Type: "writer", Model: "claude-opus-5-5", State: harness.ItemRunning, Tools: 18, Duration: 62 * time.Second},
		{ID: "ag-4", Label: "section-cli", Phase: "Draft", Type: "writer", State: harness.ItemFailed, Tools: 2, Duration: 7 * time.Second, Err: "the file was locked"},
	}})
	c.set("w1", "ag-1", harness.AgentDoc{Title: "changelog", State: harness.ItemDone, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Read the commits since v1.2 and group them."},
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Grouped 42 commits into features, fixes and chores."},
	}})
}

// agentRig is a parent view of the agents' scene at w by h, whose
// conversation reads its agents.
type agentRig struct {
	c   *readerConv
	m   *Model
	clk *clock
}

func newAgentRig(t *testing.T, w, h int, look ui.ThemeOptions) *agentRig {
	t.Helper()
	clk := newClock()
	c := newReaderConv(fakeState(harness.Claude))
	m := newModelIn(t, c, w, h, clk, look)
	c.Push(conv.Event{Kind: conv.KindTitle, Title: "Fix the lexer"})
	userSaid(c.Conversation, "u1", "Find who calls lex, update the tokens and draft the notes.")
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	item(c.Conversation, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Find who calls lex, update the tokens and draft the notes."})
	for _, it := range agentCards(clk.now()) {
		item(c.Conversation, it)
	}
	item(c.Conversation, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Two agents are still at work; the benchmarks run in the background."})
	agentDocs(c)
	feed(m)
	return &agentRig{c: c, m: m, clk: clk}
}

// open opens the agent of the item id from the view m with the line
// cursor: alt+up, then [ until the cursor is on its card, then enter.
func openByLines(t *testing.T, m *Model, id string) {
	t.Helper()
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	for range 20 {
		if m.lines.key == id {
			break
		}
		press(t, m, tea.KeyPressMsg{Code: '[', Text: "["})
	}
	if m.lines.key != id {
		t.Fatalf("the line cursor did not reach %s:\n%s", id, screenText(m))
	}
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != id || m.child.m.ro == nil {
		t.Fatalf("enter on the card of %s did not open its agent:\n%s", id, screenText(m))
	}
	m.View()
}

// openAgentOf opens the agent of the item id as the sidebar's list does.
func openAgentOf(t *testing.T, m *Model, id string) *Model {
	t.Helper()
	i := slices.IndexFunc(m.agents, func(it harness.Item) bool { return it.ID == id })
	exec(t, m, m.openSideAgent(i))
	if m.child == nil || m.child.id != id {
		t.Fatalf("the agent of %s is not shown:\n%s", id, screenText(m))
	}
	m.View()
	return m.child.m
}

// clickOpen clicks the open affordance of the card of the item id, a
// press and a release on it, and runs what that starts.
func clickOpen(t *testing.T, m *Model, id string) {
	t.Helper()
	m.View()
	r, ok := m.p.Rect(id + keyOpen)
	if !ok {
		t.Fatalf("the card of %s has no open affordance:\n%s", id, screenText(m))
	}
	_, cmd := m.Update(tea.MouseClickMsg{X: r.X + 2, Y: r.Y, Button: tea.MouseLeft})
	exec(t, m, cmd)
	_, cmd = m.Update(tea.MouseReleaseMsg{X: r.X + 2, Y: r.Y, Button: tea.MouseLeft})
	exec(t, m, cmd)
}

// agentScreens runs scene on the agents' rig at each of sizes in both
// tiers, and compares the frame of the innermost view shown with its
// golden, name-<tier>-<size>.
func agentScreens(t *testing.T, name string, sizes [][2]int, scene func(t *testing.T, r *agentRig)) {
	for _, tier := range tiers {
		for _, size := range sizes {
			t.Run(tier.name+"-"+sizeName(size), func(t *testing.T) {
				r := newAgentRig(t, size[0], size[1], tier.look)
				scene(t, r)
				r.m.View()
				shown := r.m
				for shown.child != nil {
					shown = shown.child.m
				}
				assertScreen(t, name+"-"+tier.name+"-"+sizeName(size), shown)
			})
		}
	}
}

func TestTheScreenOfAgentCards(t *testing.T) {
	agentScreens(t, "agent-card", threeSizes, func(t *testing.T, r *agentRig) {
		r.c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
		feed(r.m)
		r.m.tr.toggle("s2")
		r.clk.advance(3 * time.Second)
		r.m.Update(tickMsg{})
		r.m.scroll.ScrollToTop()
	})
}

func TestTheScreenOfARunningAgentsView(t *testing.T) {
	agentScreens(t, "agent-view-running", threeSizes, func(t *testing.T, r *agentRig) {
		openAgentOf(t, r.m, "s1")
	})
}

func TestTheScreenOfADoneAgentsView(t *testing.T) {
	agentScreens(t, "agent-view-done", threeSizes, func(t *testing.T, r *agentRig) {
		openAgentOf(t, r.m, "s2")
	})
}

func TestTheScreenOfAnAgentWithoutATranscript(t *testing.T) {
	agentScreens(t, "agent-view-missing", threeSizes, func(t *testing.T, r *agentRig) {
		openAgentOf(t, r.m, "s3")
	})
}

func TestTheScreenOfAWorkflowsOverview(t *testing.T) {
	agentScreens(t, "workflow-view", threeSizes, func(t *testing.T, r *agentRig) {
		openAgentOf(t, r.m, "w1")
	})
}

func TestTheScreenOfTheAgentsInTheSidebar(t *testing.T) {
	agentScreens(t, "agents-sidebar", [][2]int{{120, 40}, {160, 48}}, func(t *testing.T, r *agentRig) {
		listChildren(r.m, someChildren[:1])
		press(t, r.m, keyCtrlT)
		press(t, r.m, keyDown)
	})
}

func TestTheScreenOfTheAgentsOverlayOfANarrowScreen(t *testing.T) {
	agentScreens(t, "agents-overlay", [][2]int{{80, 24}}, func(t *testing.T, r *agentRig) {
		press(t, r.m, keyCtrlT)
		press(t, r.m, keyDown)
	})
}

func TestAClickOnTheOpenAffordanceEntersTheAgent(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	m.scroll.ScrollToTop()
	m.View()
	if !strings.Contains(screenText(m), ui.AI("agent-open")) {
		t.Fatalf("the affordance does not say %q:\n%s", ui.AI("agent-open"), screenText(m))
	}
	clickOpen(t, m, "s2")
	if m.child == nil || m.child.id != "s2" {
		t.Fatalf("the click did not open the agent:\n%s", screenText(m))
	}
	if got := r.c.readsOf("s2", ""); got != 1 {
		t.Fatalf("the agent was read %d times", got)
	}
	m.View()
	if s := screenText(m.child.m); !strings.Contains(s, "Add the three new tokens") || strings.Contains(s, "Find who calls lex") {
		t.Fatalf("the agent's view does not show its transcript alone:\n%s", s)
	}
}

func TestACardWithoutAReaderOrAnAgentIdHasNoOpenAffordance(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 40, nil)
	for _, it := range agentCards(time.Now()) {
		item(c, it)
	}
	feed(m)
	m.View()
	if _, ok := m.p.Rect("s2" + keyOpen); ok {
		t.Fatal("a conversation that reads no agents offers to open one")
	}
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	item(r.c.Conversation, harness.Item{ID: "s5", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "starting"})
	feed(r.m)
	r.m.View()
	if _, ok := r.m.p.Rect("s5" + keyOpen); ok {
		t.Fatal("an agent without an id offers to be opened")
	}
}

func TestEnterOnAnAgentCardInTheLineCursorEntersItAndSpaceOpensIt(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	for m.lines.key != "s2" {
		press(t, m, tea.KeyPressMsg{Code: '[', Text: "["})
	}
	press(t, m, keySpace)
	if m.child != nil || !m.tr.entries["s2"].expanded {
		t.Fatal("space on the agent's card did not open the card in place")
	}
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != "s2" {
		t.Fatalf("enter did not enter the agent:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	if m.child != nil || !m.lines.on {
		t.Fatal("esc did not come back to the line cursor")
	}
}

func TestTheAgentsListOpensAnAgentAndKeepsItsChoiceWhenRowsReorder(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	if m.sidebarShown() {
		t.Fatal("the sidebar shows by itself for agents alone")
	}
	press(t, m, keyCtrlT)
	if !m.sidebarShown() || !m.side.focused {
		t.Fatalf("ctrl+t did not show the agents:\n%s", screenText(m))
	}
	// running first, the newest first: w1, s4, s1; then s3, s2
	var order []string
	for _, it := range m.agents {
		order = append(order, it.ID)
	}
	if want := []string{"w1", "s4", "s1", "s3", "s2"}; !slices.Equal(order, want) {
		t.Fatalf("the agents are listed as %v, want %v", order, want)
	}
	press(t, m, keyDown)
	press(t, m, keyDown) // s1
	// s4 ends: the rows reorder, the choice stays on s1
	it := agentCards(r.clk.now())[3]
	it.State, it.Run.Background = harness.ItemDone, false
	item(r.c.Conversation, it)
	feed(m)
	if got := m.sideRowID(m.side.sel); got != keySideAgentRow+"s1" {
		t.Fatalf("the choice moved to %s", got)
	}
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != "s1" {
		t.Fatalf("enter on the row did not open the agent:\n%s", screenText(m))
	}
}

func TestEscBackFromAnAgentKeepsTheParentsScrollPosition(t *testing.T) {
	r := newAgentRig(t, 100, 20, ui.ThemeOptions{UTF8: true})
	m := r.m
	for i := range 30 {
		userSaid(r.c.Conversation, fmt.Sprintf("x%d", i), fmt.Sprintf("Another question, number %d.", i))
	}
	feed(m)
	m.View()
	m.scroll.ScrollToTop()
	m.dirty = true
	m.View()
	key, line := m.scroll.Top()
	clickOpen(t, m, "s2")
	m.child.m.scroll.ScrollToBottom()
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc did not go back")
	}
	m.View()
	if k, l := m.scroll.Top(); k != key || l != line {
		t.Fatalf("the parent's view is at %s:%d after esc, was at %s:%d", k, l, key, line)
	}
}

func TestLeftAndRightShowTheSiblingsInPlace(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	child := openAgentOf(t, m, "s2")
	if child.ro.pos != 2 || child.ro.of != 5 {
		t.Fatalf("the agent is %d of %d", child.ro.pos, child.ro.of)
	}
	if !strings.Contains(screenText(child), ui.AI("agent-of", "2", "5")) {
		t.Fatalf("the header does not say where the agent is:\n%s", screenText(child))
	}
	press(t, m, keyRight)
	if m.child == nil || m.child.id != "s3" {
		t.Fatalf("right did not show the next agent")
	}
	press(t, m, keyLeft)
	press(t, m, keyLeft)
	if m.child == nil || m.child.id != "s1" {
		t.Fatalf("left did not show the agents before")
	}
	press(t, m, keyLeft)
	if m.child == nil || m.child.id != "s1" {
		t.Fatal("left past the first agent moved")
	}
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc after the siblings did not go back to the parent")
	}
}

func TestTheReadsOfAnAgentStopWhenItEndsAndOnLeave(t *testing.T) {
	defer func(d time.Duration) { agentEvery = d }(agentEvery)
	agentEvery = 2 * time.Millisecond
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	running := harness.AgentDoc{State: harness.ItemRunning, Items: []harness.Item{{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go."}}}
	r.c.script("s1", "", func(n int) (harness.AgentDoc, error) {
		if n < 4 {
			return running, nil
		}
		done := running
		done.State = harness.ItemDone
		return done, nil
	})
	openAgentOf(t, r.m, "s1")
	settled := func(read func() int) int {
		t.Helper()
		last, since := read(), time.Now()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if n := read(); n != last {
				last, since = n, time.Now()
			} else if time.Since(since) > 100*time.Millisecond {
				return n
			}
		}
		t.Fatal("the reads did not stop")
		return 0
	}
	if n := settled(func() int { return r.c.readsOf("s1", "") }); n != 5 {
		t.Fatalf("the agent was read %d times, want 5: until it ended", n)
	}
	// the change reaches the view as a resync, once
	feedChild(r.m)
	if r.m.child.m.st.Status != conv.Idle {
		t.Fatalf("the view did not take the end: %s", r.m.child.m.st.Status)
	}

	// an agent that runs on is read until the view is left
	r.c.script("s4", "", func(int) (harness.AgentDoc, error) { return running, nil })
	press(t, r.m, keyEsc)
	openAgentOf(t, r.m, "s4")
	for deadline := time.Now().Add(10 * time.Second); r.c.readsOf("s4", "") < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a running agent is not read again")
		}
	}
	a := r.m.child.conv.(*agentConv)
	press(t, r.m, keyEsc)
	n := settled(a.readCount)
	time.Sleep(50 * time.Millisecond)
	if got := a.readCount(); got != n {
		t.Fatalf("the agent was read %d times after the view was left", got-n)
	}
}

func TestReadsThatFailBackOff(t *testing.T) {
	defer func(d time.Duration) { agentEvery = d }(agentEvery)
	agentEvery = time.Millisecond
	a := newAgentConv(context.Background(), nil, "s1", "", harness.Item{State: harness.ItemRunning})
	defer a.Close()
	if a.take(harness.AgentDoc{}, harness.ErrNoTranscript) != true {
		t.Fatal("a running agent without a transcript yet is not read again")
	}
	first := a.delay()
	a.take(harness.AgentDoc{}, harness.ErrNoTranscript)
	a.take(harness.AgentDoc{}, harness.ErrNoTranscript)
	if d := a.delay(); d != 4*first || first != agentEvery {
		t.Fatalf("after three failures the wait is %v, after one %v", d, first)
	}
	if a.take(harness.AgentDoc{}, errors.ErrUnsupported) {
		t.Fatal("a conversation that cannot read agents is read again")
	}
}

func TestLeavingAnAgentsViewDoesNotCloseTheConversation(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	openAgentOf(t, m, "s2")
	a := m.child.conv.(*agentConv)
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc did not go back")
	}
	if n := r.c.closed.Load(); n != 0 {
		t.Fatalf("leaving the agent's view closed the conversation %d times", n)
	}
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if !closed {
		t.Fatal("the agent's conversation was not closed")
	}
	// the parent still works
	typeText(t, m, "Thanks.")
	press(t, m, keyEnter)
	if sends := convCalls(r.c.Conversation, aitest.ConvSend); len(sends) != 1 {
		t.Fatalf("the parent got %d sends after the agent's view", len(sends))
	}
}

func TestAnAgentsViewTakesNoPasteAndSendsNothing(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	child := openAgentOf(t, m, "s1")
	m.Update(tea.PasteMsg{Content: "hello there"})
	typeText(t, m, "abc")
	press(t, m, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	press(t, m, tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	press(t, m, tea.KeyPressMsg{Code: '/', Text: "/"})
	if child.comp.s != "" || child.pal != nil {
		t.Fatalf("the agent's view took text: %q", child.comp.s)
	}
	for _, method := range []string{aitest.ConvSend, aitest.ConvInterrupt, aitest.ConvCommand} {
		if n := len(convCalls(r.c.Conversation, method)); n != 0 {
			t.Fatalf("the conversation got %d calls of %s", n, method)
		}
	}
	if len(child.toasts) != 0 || len(m.toasts) != 0 {
		t.Fatalf("the keys made toasts: %+v %+v", child.toasts, m.toasts)
	}
	if strings.Contains(screenText(child), ui.AI("placeholder")) {
		t.Fatalf("the agent's view shows a composer:\n%s", screenText(child))
	}
}

func TestAMissingTranscriptSaysSoWithoutToasts(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	child := openAgentOf(t, r.m, "s3")
	if s := screenText(child); !strings.Contains(s, ui.AI("agent-missing")) {
		t.Fatalf("the view does not say the transcript is missing:\n%s", s)
	}
	if len(child.toasts) != 0 || len(r.m.toasts) != 0 {
		t.Fatalf("a missing transcript made toasts")
	}
	if n := r.c.readsOf("s3", ""); n != 1 {
		t.Fatalf("an ended agent without a transcript was read %d times", n)
	}
}

func TestAWorkflowsAgentOpensFromItsOverview(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	wf := openAgentOf(t, m, "w1")
	s := screenText(wf)
	if strings.Contains(s, ui.AI("phase-count", "0", "0")) {
		t.Error("a phase without agents counts them")
	}
	for _, want := range []string{"Gather", ui.AI("phase-count", "2", "2"), "Draft", ui.AI("phase-count", "1", "2"), "Review", "changelog", "general-purpose · claude-sonnet-5-5"} {
		if !strings.Contains(s, want) {
			t.Errorf("the overview does not say %q:\n%s", want, s)
		}
	}
	openByLines(t, wf, "ag-1")
	if n := r.c.readsOf("w1", "ag-1"); n != 1 {
		t.Fatalf("the workflow's agent was read %d times with the workflow's item", n)
	}
	agent := wf.child.m
	m.View()
	if s := screenText(agent); !strings.Contains(s, "Grouped 42 commits") {
		t.Fatalf("the agent's transcript is not shown:\n%s", s)
	}
	header := strings.SplitN(screenText(agent), "\n", 2)[0]
	for _, want := range []string{"Fix the lexer", "release-notes", "changelog"} {
		if !strings.Contains(header, want) {
			t.Errorf("the breadcrumb %q does not name %q", header, want)
		}
	}
	// right goes to the workflow's next agent, esc back one level
	press(t, m, keyRight)
	if wf.child == nil || wf.child.id != "ag-2" {
		t.Fatal("right did not show the workflow's next agent")
	}
	press(t, m, keyEsc)
	if m.child == nil || wf.child != nil {
		t.Fatal("esc did not go back to the overview")
	}
	press(t, m, keyEsc)
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc did not go back to the conversation")
	}
}

func TestAnAgentsViewSaysWhenTheConversationWaits(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	child := openAgentOf(t, m, "s1")
	if strings.Contains(screenText(child), ui.AI("needs-you")) {
		t.Fatal("the view says the conversation waits before it does")
	}
	r.c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feed(m)
	m.View()
	if !strings.Contains(screenText(child), ui.AI("needs-you")) {
		t.Fatalf("the view does not say the conversation waits:\n%s", screenText(child))
	}
	press(t, m, keyEsc)
	if m.child != nil || m.card == nil {
		t.Fatal("esc did not go back to the waiting card")
	}
}

// A background agent does not hold its turn open: the turn has ended and
// has no line of its activity, while the agent's card spins on.
func TestABackgroundAgentDoesNotHoldItsTurnOpen(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	// the turn ends: its own agents end, the background one runs on
	for _, it := range agentCards(r.clk.now()) {
		if it.ID == "s1" || it.ID == "w1" {
			it.State = harness.ItemDone
			item(r.c.Conversation, it)
		}
	}
	r.c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if g := m.tr.groups[m.tr.groupIdx["t1"]]; g.running || g.folded() {
		t.Fatalf("the turn runs on with its background agent: %+v", g)
	}
	if !m.tr.running() {
		t.Fatal("the background agent's card stopped spinning")
	}
}

func TestTheAgentsConversationRefusesEveryCall(t *testing.T) {
	a := newAgentConv(context.Background(), nil, "s1", "", harness.Item{})
	defer a.Close()
	ctx := context.Background()
	_, send := a.Send(ctx, harness.Input{Text: "x"})
	_, complete := a.Complete(ctx, "x")
	for name, err := range map[string]error{
		"Send": send, "Answer": a.Answer(ctx, "q", harness.Answer{}), "Interrupt": a.Interrupt(ctx, true),
		"Switch": a.Switch(ctx, conv.SwitchTo{}), "SetModel": a.SetModel(ctx, "m", ""), "Compact": a.Compact(ctx),
		"Command": a.Command(ctx, "x", ""), "Complete": complete,
	} {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("%s returned %v", name, err)
		}
	}
}

func TestAChildShownInPlaceSaysWhenItsParentWaits(t *testing.T) {
	r := newAttachRig(t)
	child := showSecondChild(t, r)
	r.parent.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feed(r.m)
	r.m.View()
	header := strings.SplitN(screenText(child), "\n", 2)[0]
	for _, want := range []string{ui.AI("needs-you"), "Write the release notes"} {
		if !strings.Contains(header, want) {
			t.Errorf("the child's header %q does not say %q", header, want)
		}
	}
	// The keys that go back are in the list of every key, not here.
	if strings.Contains(header, "esc") {
		t.Errorf("the child's header %q names a key", header)
	}
}

func TestEscOnAPendingOpenClosesTheNarrowOverlayAndAnswersNothing(t *testing.T) {
	r := newAgentRig(t, 80, 24, ui.ThemeOptions{UTF8: true})
	m := r.m
	r.c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestApproval, Text: "rm -rf build", Decisions: []string{"accept", "decline"}}})
	feed(m)
	r.clk.advance(time.Minute) // no guard holds the card's keys back
	press(t, m, keyCtrlT)
	if !m.side.overlay || !m.side.focused {
		t.Fatalf("ctrl+t did not open the overlay of the agents:\n%s", screenText(m))
	}
	// enter opens the agent of the row; its first read is on its way
	if _, cmd := m.Update(keyEnter); cmd == nil || m.attachCancel == nil {
		t.Fatal("enter on a row of the overlay opened nothing")
	}
	press(t, m, keyEsc)
	if m.attachCancel != nil || m.side.overlay || m.side.focused {
		t.Fatalf("esc left the open pending %v, the overlay shown %v, focused %v", m.attachCancel != nil, m.side.overlay, m.side.focused)
	}
	m.View()
	if _, ok := m.p.Rect(keyAgents); ok {
		t.Fatalf("the overlay is still drawn after esc:\n%s", screenText(m))
	}
	if a := convCalls(r.c.Conversation, aitest.ConvAnswer); len(a) != 0 {
		t.Fatalf("esc answered the card: %+v", a)
	}
	// An overlay shown has the keys, whatever else said that it has them:
	// a space never reaches the card under it.
	press(t, m, keyCtrlT)
	m.side.focused = false
	press(t, m, keySpace)
	press(t, m, keyEnter)
	if a := convCalls(r.c.Conversation, aitest.ConvAnswer); len(a) != 0 || m.card == nil || m.card.sent {
		t.Fatalf("a key over the overlay answered the card under it: %+v", a)
	}
}

func TestTheAgentsOverlayMovesIntoTheSidebarWhenTheScreenGrowsWideEnough(t *testing.T) {
	for _, kids := range [][]Child{nil, someChildren} {
		t.Run(strconv.Itoa(len(kids))+" children", func(t *testing.T) {
			r := newAgentRig(t, 80, 24, ui.ThemeOptions{UTF8: true})
			m := r.m
			listChildren(m, kids)
			press(t, m, keyCtrlT)
			press(t, m, keyDown)
			press(t, m, keyDown)
			if !m.side.overlay || !m.side.focused {
				t.Fatalf("ctrl+t did not open the overlay of the agents:\n%s", screenText(m))
			}
			sel := m.side.selID
			m.Update(sizeMsg(160, 40))
			m.View()
			if m.side.overlay || !m.sidebarShown() || !m.side.focused || m.side.selID != sel {
				t.Fatalf("after the resize: overlay %v, sidebar %v, focused %v, choice %q of %q",
					m.side.overlay, m.sidebarShown(), m.side.focused, m.side.selID, sel)
			}
			if _, ok := m.p.Rect(keyAgents); ok {
				t.Fatalf("the overlay is still drawn beside the sidebar:\n%s", screenText(m))
			}
			if _, ok := m.p.Rect(keySidebar); !ok {
				t.Fatalf("the sidebar is not drawn:\n%s", screenText(m))
			}
			// the list keeps the keys: down moves its choice
			press(t, m, keyDown)
			if m.side.selID == sel {
				t.Fatal("the sidebar did not take the keys of the overlay")
			}
		})
	}
}

func TestAPasteOverTheAgentsOverlayEditsNothingUnderIt(t *testing.T) {
	r := newAgentRig(t, 80, 24, ui.ThemeOptions{UTF8: true})
	m := r.m
	typeText(t, m, "a draft")
	press(t, m, keyCtrlT)
	if !m.side.overlay {
		t.Fatal("ctrl+t did not open the overlay of the agents")
	}
	m.Update(tea.PasteMsg{Content: "pasted"})
	if got := m.comp.Text(); got != "a draft" {
		t.Fatalf("a paste over the overlay reached the composer: %q", got)
	}
	press(t, m, keyEsc)
	// a free-text question under it
	r.c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "x", Text: "Which branch?"}}}})
	feed(m)
	if m.card == nil || !m.card.hasField() {
		t.Fatal("no question with a field")
	}
	press(t, m, keyCtrlT)
	if !m.side.overlay {
		t.Fatal("ctrl+t did not open the overlay over the question")
	}
	m.Update(tea.PasteMsg{Content: "pasted"})
	if got := m.card.other.Text(); got != "" {
		t.Fatalf("a paste over the overlay reached the question's field: %q", got)
	}
}

func TestTheReadsOfAnAgentStopWhenTheConversationEnds(t *testing.T) {
	defer func(d time.Duration) { agentEvery = d }(agentEvery)
	agentEvery = 2 * time.Millisecond
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	running := harness.AgentDoc{State: harness.ItemRunning, Items: []harness.Item{{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go on."}}}
	r.c.script("s1", "", func(n int) (harness.AgentDoc, error) {
		if n < 2 {
			return running, nil
		}
		// the host stopped, or the connection to it broke: the view stays
		return harness.AgentDoc{}, fmt.Errorf("remote: %w", conv.ErrEnded)
	})
	child := openAgentOf(t, r.m, "s1")
	if n := settledReads(t, func() int { return r.c.readsOf("s1", "") }); n != 3 {
		t.Fatalf("the agent was read %d times, want 3: until the conversation ended", n)
	}
	feedChild(r.m)
	r.m.View()
	if len(child.st.Items) != 1 || !strings.Contains(screenText(child), "Go on.") {
		t.Fatalf("the view did not keep the last transcript read:\n%s", screenText(child))
	}
}

func TestTheReadsOfAnAgentEndAfterOneMoreOnceItsCardHasEnded(t *testing.T) {
	defer func(d time.Duration) { agentEvery = d }(agentEvery)
	// The storage says that the agent runs, whatever the card says: a
	// transcript whose end was never written.
	running := harness.AgentDoc{State: harness.ItemRunning, Items: []harness.Item{{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go on."}}}
	t.Run("read every interval", func(t *testing.T) {
		agentEvery = 2 * time.Millisecond
		r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
		r.c.script("s1", "", func(int) (harness.AgentDoc, error) { return running, nil })
		openAgentOf(t, r.m, "s1")
		for deadline := time.Now().Add(10 * time.Second); r.c.readsOf("s1", "") < 3; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("a running agent is not read again")
			}
		}
		endCard(r, "s1")
		a := r.m.child.conv.(*agentConv)
		n := settledReads(t, a.readCount)
		time.Sleep(50 * time.Millisecond)
		if got := a.readCount(); got != n {
			t.Fatalf("the agent was read %d times more after its card ended", got-n)
		}
	})
	t.Run("the last read comes at once", func(t *testing.T) {
		agentEvery = time.Hour
		r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
		r.c.script("s1", "", func(int) (harness.AgentDoc, error) { return running, nil })
		openAgentOf(t, r.m, "s1")
		a := r.m.child.conv.(*agentConv)
		endCard(r, "s1")
		for deadline := time.Now().Add(10 * time.Second); r.c.readsOf("s1", "") < 2; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the card's end did not bring the last read")
			}
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			a.mu.Lock()
			polling := a.polling
			a.mu.Unlock()
			if !polling {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the reads go on after the last")
			}
		}
		if n := r.c.readsOf("s1", ""); n != 2 {
			t.Fatalf("the agent was read %d times, want 2", n)
		}
	})
}

// endCard ends the card of the item id in the rig's conversation, done,
// and paints the view, which hands the card down to the agent's view.
func endCard(r *agentRig, id string) {
	for _, it := range agentCards(r.clk.now()) {
		if it.ID == id {
			it.State, it.Duration = harness.ItemDone, time.Minute
			item(r.c.Conversation, it)
		}
	}
	feed(r.m)
	r.m.View()
}

// settledReads waits until read has not changed for 100ms and returns its
// value then.
func settledReads(t *testing.T, read func() int) int {
	t.Helper()
	last, since := read(), time.Now()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if n := read(); n != last {
			last, since = n, time.Now()
		} else if time.Since(since) > 100*time.Millisecond {
			return n
		}
	}
	t.Fatal("the reads did not stop")
	return 0
}

// nestedDocs sets in c the transcript of the agent of s2 with two agents
// it started, and below the first of them one more, each read through s2;
// the text is invented.
func nestedDocs(c *readerConv) {
	sub := func(id, run, agent, text string) harness.Item {
		return harness.Item{ID: id, Type: harness.ItemSubagent, State: harness.ItemDone, Agent: agent, Text: text, Duration: 9 * time.Second,
			Run: harness.AgentRun{Kind: harness.AgentTask, ID: run, Tools: 2}}
	}
	c.set("s2", "", harness.AgentDoc{Title: "update the token table", State: harness.ItemDone, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add the three new tokens to the table in internal/lex/tokens.go."},
		sub("n1", "deep-a", "Explore", "list the token tests"),
		sub("n2", "deep-b", "Explore", "check the docs"),
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Both looked; the table is done."},
	}})
	c.set("s2", "deep-a", harness.AgentDoc{Title: "list the token tests", State: harness.ItemDone, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "List the tests of the tokens."},
		sub("n3", "deeper-x", "Explore", "read the lexer tests"),
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Four tests cover the tokens."},
	}})
	c.set("s2", "deep-b", harness.AgentDoc{Title: "check the docs", State: harness.ItemDone, Items: []harness.Item{
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The docs name every token."},
	}})
	c.set("s2", "deeper-x", harness.AgentDoc{Title: "read the lexer tests", State: harness.ItemDone, Items: []harness.Item{
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "lex_test.go has them."},
	}})
}

func TestANestedAgentOpensFromAnAgentsTranscriptThroughTheTopItem(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	nestedDocs(r.c)
	m := r.m
	agent := openAgentOf(t, m, "s2")
	if _, ok := agent.p.Rect("n1" + keyOpen); !ok {
		t.Fatalf("the card of an agent the agent started has no open affordance:\n%s", screenText(agent))
	}

	// enter in the line cursor opens it, read through the top item
	openByLines(t, agent, "n1")
	if n := r.c.readsOf("s2", "deep-a"); n != 1 {
		t.Fatalf("the nested agent was read %d times through s2", n)
	}
	nested := agent.child.m
	m.View()
	if s := screenText(nested); !strings.Contains(s, "Four tests cover the tokens.") || strings.Contains(s, "Both looked") {
		t.Fatalf("the nested agent's view does not show its transcript alone:\n%s", s)
	}
	header := strings.SplitN(screenText(nested), "\n", 2)[0]
	for _, want := range []string{"Fix the lexer", "update the token table", "list the token tests", ui.AI("agent-of", "1", "2")} {
		if !strings.Contains(header, want) {
			t.Errorf("the breadcrumb %q does not name %q", header, want)
		}
	}

	// left and right move among the agents of the same transcript
	press(t, m, keyRight)
	if agent.child == nil || agent.child.id != "n2" || r.c.readsOf("s2", "deep-b") != 1 {
		t.Fatalf("right did not show the other agent of the transcript")
	}
	press(t, m, keyLeft)
	if agent.child == nil || agent.child.id != "n1" {
		t.Fatal("left did not come back")
	}

	// a click opens one more level, whose breadcrumb keeps the root and
	// the last two once it is too long
	nested = agent.child.m
	m.View()
	clickOpen(t, nested, "n3")
	if nested.child == nil || nested.child.id != "n3" || r.c.readsOf("s2", "deeper-x") != 1 {
		t.Fatalf("the click did not open the agent two levels down:\n%s", screenText(nested))
	}
	deepest := nested.child.m
	m.View()
	if s := screenText(deepest); !strings.Contains(s, "lex_test.go has them.") {
		t.Fatalf("the deepest view does not show its transcript:\n%s", s)
	}
	m.Update(sizeMsg(70, 24))
	m.View()
	header = strings.SplitN(screenText(deepest), "\n", 2)[0]
	for _, want := range []string{"Fix the lexer", "…", "list the token tests", "read the lexer tests"} {
		if !strings.Contains(header, want) {
			t.Errorf("the narrow breadcrumb %q does not name %q", header, want)
		}
	}
	if strings.Contains(header, "update the token table") {
		t.Errorf("the narrow breadcrumb %q keeps the middle", header)
	}

	// esc takes off one level at a time
	press(t, m, keyEsc)
	if nested.child != nil || agent.child == nil || agent.child.id != "n1" {
		t.Fatal("esc did not go back to the nested agent")
	}
	press(t, m, keyEsc)
	if agent.child != nil || m.child == nil {
		t.Fatal("esc did not go back to the agent")
	}
	press(t, m, keyEsc)
	if m.child != nil {
		t.Fatal("esc did not go back to the conversation")
	}
}

func TestABackgroundAgentThatEndsAfterItsParentsLastReadEndsInItsViewAndThenInTheParents(t *testing.T) {
	defer func(d time.Duration) { agentEvery = d }(agentEvery)
	agentEvery = 2 * time.Millisecond
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	bg := func(state harness.ItemState) harness.AgentDoc {
		return harness.AgentDoc{Title: "update the token table", State: harness.ItemDone, Items: []harness.Item{
			{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add the three new tokens."},
			{ID: "bg", Type: harness.ItemSubagent, State: state, Agent: "Explore", Text: "watch the tests",
				Run: harness.AgentRun{Kind: harness.AgentTask, ID: "deep-bg", Background: true}},
			{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The tests run on in the background."},
		}}
	}
	// The parent (s2, done) is read once, while its background agent
	// runs; a read after that would tell it ended.
	r.c.script("s2", "", func(n int) (harness.AgentDoc, error) {
		if n == 0 {
			return bg(harness.ItemRunning), nil
		}
		return bg(harness.ItemDone), nil
	})
	r.c.script("s2", "deep-bg", func(n int) (harness.AgentDoc, error) {
		doc := harness.AgentDoc{Title: "watch the tests", State: harness.ItemRunning, Items: []harness.Item{
			{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Still green."},
		}}
		if n >= 2 {
			doc.State = harness.ItemDone
		}
		return doc, nil
	})
	m := r.m
	agent := openAgentOf(t, m, "s2")
	openByLines(t, agent, "bg")
	child := agent.child.m
	settledReads(t, child.ro.ac.readCount)
	if n := r.c.readsOf("s2", "deep-bg"); n != 3 {
		t.Fatalf("the background agent was read %d times, want 3: until it ended", n)
	}
	feedChild(agent)
	m.View()
	if _, _, words := child.agentState(); !strings.HasPrefix(words, ui.AI("agent-done")) || child.animating() {
		t.Fatalf("the bar of an agent whose transcript ended says %q, animating %v", words, child.animating())
	}

	// back in the parent, its transcript is read once more, and the card
	// ends there too
	press(t, m, keyEsc)
	if agent.child != nil {
		t.Fatal("esc did not go back to the parent")
	}
	for deadline := time.Now().Add(10 * time.Second); r.c.readsOf("s2", "") < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the parent's transcript was not read again")
		}
	}
	settledReads(t, agent.ro.ac.readCount)
	if n := r.c.readsOf("s2", ""); n != 2 {
		t.Fatalf("the parent was read %d times, want 2", n)
	}
	feedChild(m)
	if it, _ := agent.st.Find("bg"); it.State != harness.ItemDone {
		t.Fatalf("the background agent's card in the parent is %s", it.State)
	}
}

func TestANestedThreadOrWorkflowNoHarnessReadsOpensNoView(t *testing.T) {
	// Below the top item, a harness reads only a claude agent as sub: a
	// codex child thread and a workflow started by an agent are cards
	// that open and close, with no way into a view that cannot be read.
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	sub := func(id string, run harness.AgentRun, text string) harness.Item {
		return harness.Item{ID: id, Type: harness.ItemSubagent, State: harness.ItemDone, Agent: "worker", Text: text, Duration: 9 * time.Second, Run: run}
	}
	r.c.set("s2", "", harness.AgentDoc{Title: "update the token table", State: harness.ItemDone, Items: []harness.Item{
		{ID: "p1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add the three new tokens."},
		sub("n1", harness.AgentRun{Kind: harness.AgentThread, ID: "0199a0b1-c2d3-7e4f-8a9b-0c1d2e3f4a5b"}, "check the docs"),
		sub("n2", harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_notes"}, "draft the notes"),
		sub("n3", harness.AgentRun{Kind: harness.AgentTask, ID: "deep-a"}, "list the token tests"),
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "All three looked."},
	}})
	r.c.set("s2", "deep-a", harness.AgentDoc{Title: "list the token tests", State: harness.ItemDone, Items: []harness.Item{
		{ID: "m1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Four tests cover the tokens."},
	}})
	m := r.m
	agent := openAgentOf(t, m, "s2")
	for _, id := range []string{"n1", "n2"} {
		if _, ok := agent.p.Rect(id + keyOpen); ok {
			t.Errorf("the card of %s has an open affordance:\n%s", id, screenText(agent))
		}
	}
	if _, ok := agent.p.Rect("n3" + keyOpen); !ok {
		t.Fatalf("the card of a claude agent below has no open affordance:\n%s", screenText(agent))
	}
	if ids := agent.siblings(); !slices.Equal(ids, []string{"n3"}) {
		t.Fatalf("the agents left and right move among are %q", ids)
	}

	// enter in the line cursor opens the card in place, and reads nothing
	press(t, agent, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	for range 20 {
		if agent.lines.key == "n1" {
			break
		}
		press(t, agent, tea.KeyPressMsg{Code: '[', Text: "["})
	}
	press(t, agent, keyEnter)
	if agent.child != nil || !agent.tr.entries["n1"].expanded {
		t.Fatalf("enter on a codex thread's card did not open the card in place:\n%s", screenText(agent))
	}
	press(t, agent, keyEsc)

	// the agents' list scrolls to it instead
	i := slices.IndexFunc(agent.agents, func(it harness.Item) bool { return it.ID == "n2" })
	if cmd := agent.openSideAgent(i); cmd != nil || agent.child != nil {
		t.Fatal("the agents' list opened a nested workflow")
	}
	if r.c.readsOf("s2", "0199a0b1-c2d3-7e4f-8a9b-0c1d2e3f4a5b")+r.c.readsOf("s2", "wf_notes") != 0 {
		t.Fatal("a nested thread or workflow was read")
	}
}

func TestAPhaseRunsWhileOneOfItsAgentsRuns(t *testing.T) {
	ag := func(state harness.ItemState) harness.WorkflowAgent {
		return harness.WorkflowAgent{ID: string(state), Phase: "P", State: state}
	}
	for _, c := range []struct {
		name   string
		agents []harness.WorkflowAgent
		want   harness.ItemState
	}{
		{"none yet", nil, ""},
		{"one runs, one failed", []harness.WorkflowAgent{ag(harness.ItemFailed), ag(harness.ItemRunning)}, harness.ItemRunning},
		{"one queued, one failed", []harness.WorkflowAgent{ag(harness.ItemFailed), ag("")}, harness.ItemRunning},
		{"none runs, one failed", []harness.WorkflowAgent{ag(harness.ItemDone), ag(harness.ItemFailed)}, harness.ItemFailed},
		{"all done", []harness.WorkflowAgent{ag(harness.ItemDone), ag(harness.ItemDone)}, harness.ItemDone},
		{"one interrupted", []harness.WorkflowAgent{ag(harness.ItemDone), ag(harness.ItemInterrupted)}, harness.ItemInterrupted},
	} {
		doc := harness.AgentDoc{Phases: []string{"P"}, Agents: c.agents}
		items := overviewItems(doc)
		if items[0].Type != itemPhase || items[0].State != c.want {
			t.Errorf("%s: the phase is %q, want %q", c.name, items[0].State, c.want)
		}
	}

	// In the overview, a phase whose agent runs beside one that failed
	// has the spinner, not the cross.
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	wf := openAgentOf(t, r.m, "w1")
	for _, l := range strings.Split(screenText(wf), "\n") {
		if strings.Contains(l, "Draft") && (strings.Contains(l, wf.styles.theme.Glyph(ui.GlyphFailed)) || !strings.Contains(l, wf.styles.theme.Glyph(ui.GlyphWorking))) {
			t.Errorf("the running phase is drawn %q", l)
		}
	}
}

func TestARunningAgentsCardWithoutWhatItDoesTakesOneLine(t *testing.T) {
	c := newReaderConv(fakeState(harness.Claude))
	m := newModel(t, c, 120, 40, nil)
	userSaid(c.Conversation, "u1", "Draft the notes.")
	// the running workflow's card, which says nothing of what it does,
	// right before another card
	w1 := agentCards(time.Now())[4]
	item(c.Conversation, w1)
	item(c.Conversation, harness.Item{ID: "s6", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "after the workflow",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "f0f0f0f0"}})
	feed(m)
	lines := strings.Split(screenText(m), "\n")
	i := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, w1.Text) })
	if w1.Run.Last != "" || i < 0 || i+1 >= len(lines) || !strings.Contains(lines[i+1], "after the workflow") {
		t.Fatalf("the running workflow's card takes more than its header:\n%s", screenText(m))
	}
}

func TestCtrlFAndCtrlBPageAnAgentsTranscriptAndShowNoSibling(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	child := openAgentOf(t, m, "s2")
	before := child.lines
	press(t, m, keyMsg(t, "ctrl+f"))
	if m.child == nil || m.child.id != "s2" {
		t.Fatal("ctrl+f showed a sibling")
	}
	press(t, m, keyMsg(t, "ctrl+b"))
	if m.child == nil || m.child.id != "s2" {
		t.Fatal("ctrl+b showed a sibling")
	}
	if child.lines.key != before.key || child.lines.line != before.line {
		t.Fatalf("a page down and up moved the cursor from %+v to %+v", before, child.lines)
	}
}

func TestALongPhaseTitleIsCutBeforeItsCount(t *testing.T) {
	r := newAgentRig(t, 80, 24, ui.ThemeOptions{UTF8: true})
	long := strings.Repeat("a very long phase title ", 8)
	r.c.set("w1", "", harness.AgentDoc{Title: "release-notes", State: harness.ItemRunning, Phases: []string{long}, Agents: []harness.WorkflowAgent{
		{ID: "ag-1", Label: "one", Phase: long, State: harness.ItemDone},
		{ID: "ag-2", Label: "two", Phase: long, State: harness.ItemRunning},
	}})
	child := openAgentOf(t, r.m, "w1")
	got := screenText(child)
	if !strings.Contains(got, "a very long phase title") || !strings.Contains(got, "…  1 of 2") {
		t.Errorf("the phase's row has no cut title and whole count:\n%s", got)
	}
}
