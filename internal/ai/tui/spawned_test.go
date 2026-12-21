package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/tools"
	"devtools/internal/ui"
)

// spawnItem is the item of a call that spawned the conversation id, as a
// harness keeps it: the tool's text, and its JSON on a line of its own.
func spawnItem(id, child string) harness.Item {
	return harness.Item{ID: id, Turn: "t0", Type: harness.ItemMCP, State: harness.ItemDone, Server: "devtools", Tool: "conversation_spawn",
		Input:    `{"harness":"codex","prompt":"Write the release notes of 2.0.\nKeep them short.","title":"Write the release notes"}`,
		Result:   "Spawned the conversation " + child + " on codex.\n" + `{"ref":{"source":"devtools","id":"` + child + `"},"turn":"t-9","harness":"codex","depth":1,"continued_from":{"source":"devtools","id":"` + someChildren[2].ID + `"}}` + "\n",
		Duration: 1200 * time.Millisecond}
}

// spawnRig is an attachRig whose parent called conversation_spawn for the
// second child, which waits on a question.
func spawnRig(t *testing.T) *attachRig {
	t.Helper()
	r := newAttachRig(t)
	r.m.tr.attach = true // as New sets it from Options.Attach, which the rig sets later
	item(r.parent, spawnItem("sp1", someChildren[1].ID))
	feed(r.m)
	return r
}

func TestTheSpawnCardIsKnownByTheNamesTheHostAndTheToolsGive(t *testing.T) {
	if spawnServer != host.MCPServerName || spawnTool != tools.NameSpawn {
		t.Fatalf("the view knows the card of %s.%s, the tool is %s.%s", spawnServer, spawnTool, host.MCPServerName, tools.NameSpawn)
	}
}

func TestTheChildOfASpawnIsFoundInItsResult(t *testing.T) {
	child := someChildren[1].ID
	ref := `{"ref":{"source":"devtools","id":"` + child + `"},"turn":"t-9"}`
	for _, c := range []struct {
		name string
		edit func(it *harness.Item)
		want string
	}{
		{"the tool's text and its JSON", func(*harness.Item) {}, child},
		{"the structured result alone", func(it *harness.Item) { it.Result = ref }, child},
		{"an indented result", func(it *harness.Item) { it.Result = prettyJSON(ref) }, child},
		{"a path in the tool's words that looks like a ref", func(it *harness.Item) {
			it.Result = `It runs at /w/"ref":{"source":"devtools","id":"` + someChildren[0].ID + `"}.` + "\n" + ref + "\n"
		}, child},
		{"a ref of another source", func(it *harness.Item) { it.Result = strings.Replace(ref, "devtools", "claude", 1) }, ""},
		{"a call that still runs", func(it *harness.Item) { it.State = harness.ItemRunning }, ""},
		{"a call that failed", func(it *harness.Item) { it.State, it.Result, it.Err = harness.ItemFailed, "", "no room" }, ""},
		{"another tool", func(it *harness.Item) { it.Tool = "conversation_status" }, ""},
		{"another server", func(it *harness.Item) { it.Server = "other" }, ""},
		{"a result without a ref", func(it *harness.Item) { it.Result = `{"continued_from":{"source":"devtools","id":"` + child + `"}}` }, ""},
	} {
		it := spawnItem("sp1", child)
		c.edit(&it)
		if got := spawnedID(it); got != c.want {
			t.Errorf("%s: the child is %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTheCardOfASpawnWhoseInputWasCutStillNamesItsTask(t *testing.T) {
	it := spawnItem("sp1", someChildren[1].ID)
	it.Input = `{"harness":"codex","title":"Notes","prompt":"Write the \"release\" notes.\n` + strings.Repeat("x", 200<<10) + `"}`
	it, cut := conv.Fit(it, 64<<10)
	if !cut {
		t.Fatal("the input was not cut")
	}
	name, title, prompt := spawnCall(it)
	if name != ui.AI("harness", "codex") || title != "Notes" || !strings.HasPrefix(prompt, "Write the \"release\" notes.\nxxx") {
		t.Fatalf("the cut call shows %q, %q, %.40q", name, title, prompt)
	}
	if n, _, _ := spawnCall(harness.Item{Input: "no JSON"}); n != "" {
		t.Fatalf("an input that is no JSON shows the harness %q", n)
	}
}

func TestAChildShownInPlaceNamesItsOwnWorktree(t *testing.T) {
	r := spawnRig(t)
	r.m.o.Place = "proj/main"
	r.m.o.PlaceOf = func(cwd string) string { return "place of " + cwd }
	clickOpen(t, r.m, "sp1")
	if r.m.child == nil {
		t.Fatal("the child is not shown")
	}
	want := "place of " + r.kids[someChildren[1].ID].Snapshot().Session.Cwd
	if got := r.m.child.m.o.Place; got != want {
		t.Fatalf("the child's place is %q, want %q", got, want)
	}
}

func TestTheScreenOfASpawnedConversation(t *testing.T) {
	sidebarScreens(t, "spawned", [][2]int{{80, 24}, {120, 30}}, func(t *testing.T, c *aitest.Conversation, m *Model) {
		m.tr.attach = true
		item(c, spawnItem("sp1", someChildren[0].ID))
		item(c, spawnItem("sp2", someChildren[1].ID))
		item(c, spawnItem("sp3", someChildren[2].ID))
		feed(m)
		listChildren(m, someChildren)
	})
}

func TestTheCardOfASpawnIsAnAgentsCardThatNoFoldHides(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 120, 40, clk)
	m.tr.attach = true
	child := someChildren[0]
	item(c, harness.Item{ID: "u1", Turn: "t0", Type: harness.ItemUser, State: harness.ItemDone, Text: "Hand the notes out."})
	item(c, harness.Item{ID: "c1", Turn: "t0", Type: harness.ItemCommand, State: harness.ItemDone, Command: "git log --oneline"})
	item(c, spawnItem("sp1", child.ID))
	item(c, harness.Item{ID: "a1", Turn: "t0", Type: harness.ItemAgent, State: harness.ItemDone, Text: "It is on its way."})
	feed(m)
	card := func() string {
		t.Helper()
		for _, l := range strings.Split(screenText(m), "\n") {
			if strings.Contains(l, "Write the release notes") {
				return l
			}
		}
		t.Fatalf("the card is not shown:\n%s", screenText(m))
		return ""
	}
	got := card()
	for _, want := range []string{ui.AI("tool-agent"), ui.AI("agent-title", ui.AI("harness", "codex"), "Write the release notes"), ui.AI("agent-open")} {
		if !strings.Contains(got, want) {
			t.Errorf("the card does not say %q: %q", want, got)
		}
	}
	if s := screenText(m); strings.Contains(s, "conversation_spawn") || strings.Contains(s, "1.2s") || strings.Contains(s, "git log") {
		t.Fatalf("the card shows the call, or the fold is open:\n%s", s)
	}

	// While the child works the card spins with the time it has worked,
	// and asks for ticks; once it is idle it stands still.
	if m.tr.running() {
		t.Fatal("the transcript animates before the child is listed")
	}
	child.Status = conv.Working
	listChildren(m, []Child{child})
	clk.advance(42 * time.Second)
	m.tick()
	if got := card(); !strings.Contains(got, "42s") || !m.tr.running() {
		t.Fatalf("the card of a child at work, animated %v: %q", m.tr.running(), got)
	}
	child.Status = conv.Blocked
	listChildren(m, []Child{child})
	if got := card(); !strings.Contains(got, ui.AgentWord("blocked")) || !strings.Contains(got, "42s") {
		t.Fatalf("the card of a child that waits on a question: %q", got)
	}
	child.Status = conv.Idle
	listChildren(m, []Child{child})
	if got := card(); strings.Contains(got, "42s") || m.tr.running() {
		t.Fatalf("the card of an idle child, animated %v: %q", m.tr.running(), got)
	}

	// Open, it shows the prompt, and neither the JSON nor the ref.
	m.tr.toggle("sp1")
	m.dirty = true
	if s := screenText(m); !strings.Contains(s, "Keep them short.") || strings.Contains(s, child.ID) {
		t.Fatalf("the open card:\n%s", s)
	}
}

func TestTheCardOfASpawnThatFailedSaysWhyAndOpensNothing(t *testing.T) {
	r := newAttachRig(t)
	r.m.tr.attach = true
	it := spawnItem("sp1", someChildren[1].ID)
	it.State, it.Result, it.Err = harness.ItemFailed, "", "16 live spawned conversations, at most 16"
	item(r.parent, it)
	feed(r.m)
	r.m.tr.toggle("sp1")
	r.m.dirty = true
	if s := screenText(r.m); !strings.Contains(s, "at most 16") || !strings.Contains(s, ui.AI("failed")) {
		t.Fatalf("the card of a spawn that failed:\n%s", s)
	}
	if _, ok := r.m.p.Rect("sp1" + keyOpen); ok || r.m.openable("sp1") {
		t.Fatal("the card of a spawn that failed opens something")
	}
}

func TestTheCardOfASpawnOpensItsConversationInPlaceAndEscComesBackToIt(t *testing.T) {
	r := spawnRig(t)
	m := r.m
	child := someChildren[1].ID
	shown := func(how string) {
		t.Helper()
		if m.child == nil || m.child.id != child || !strings.Contains(screenText(m.child.m), "Write the release notes") {
			t.Fatalf("%s did not open the child:\n%s", how, screenText(m))
		}
	}
	back := func() {
		t.Helper()
		press(t, m, keyEsc) // out of the insert mode of the child's composer
		press(t, m, keyEsc)
		if m.child != nil || !m.lines.on || m.lines.key != "sp1" {
			t.Fatalf("esc did not come back to the card: child %v, the line cursor %+v", m.child != nil, m.lines)
		}
	}
	clickOpen(t, m, "sp1")
	shown("a click on the affordance")
	back()
	press(t, m, keyEnter)
	shown("enter on the card")
	back()
	if got := r.attached(); !slices.Equal(got, []string{child, child}) {
		t.Fatalf("Attach was asked for %q", got)
	}
}

func TestSpawnedConversationsAreListedOverTheComposerWhileTheyWorkOrNeedTheUser(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 30, clk)
	kids := slices.Clone(someChildren)
	item(c, backgroundAgent("s1", "Map the lexer", clk.now()))
	feed(m)
	listChildren(m, kids)
	clk.advance(75 * time.Second)
	m.tick()

	// the one that waits on a question first, then the harness's own
	// agent, then the one that works; the idle one is not listed
	rows := stripRows(m)
	want := [][]string{
		{"Write the release notes", ui.AgentWord("blocked"), "Codex", "1m 15s"},
		{"Map the lexer", "1m 15s"},
		{"Port the lexer to the new tokens", "Claude Code", "1m 15s"},
	}
	if len(rows) != len(want) {
		t.Fatalf("the running agents are %q, want %d rows", rows, len(want))
	}
	for i, words := range want {
		for _, w := range words {
			if !strings.Contains(rows[i], w) {
				t.Errorf("row %d of the running agents is %q, want %q in it", i, rows[i], w)
			}
		}
	}

	// A question answered does not start the time again.
	kids[1].Status = conv.Working
	listChildren(m, kids)
	if rows := stripRows(m); len(rows) != 3 || !strings.Contains(rows[2], "Write the release notes") || !strings.Contains(rows[2], "1m 15s") {
		t.Fatalf("the rows after the question was answered: %q", rows)
	}

	// The conversation works while a child does, and is idle once all are.
	item(c, harness.Item{ID: "s1", Turn: "t0", Type: harness.ItemSubagent, State: harness.ItemDone, Agent: "Explore", Text: "Map the lexer"})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("working")) {
		t.Fatalf("the status bar while children work: %q", got)
	}
	kids[0].Status, kids[1].Status = conv.Idle, conv.Idle
	listChildren(m, kids)
	if rows := stripRows(m); rows != nil {
		t.Fatalf("idle children are still listed over the composer: %q", rows)
	}
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord("idle")) {
		t.Fatalf("the status bar once the children are idle: %q", got)
	}

	// The next turn of a child counts from its start.
	kids[0].Status = conv.Working
	listChildren(m, kids)
	clk.advance(3 * time.Second)
	m.tick()
	if rows := stripRows(m); len(rows) != 1 || !strings.Contains(rows[0], " 3s") {
		t.Fatalf("the row of a child that works again: %q", rows)
	}
}

func TestCtrlGOpensASpawnedConversationAndEscComesBackToItsRow(t *testing.T) {
	r := spawnRig(t)
	m := r.m
	press(t, m, keyCtrlG)
	press(t, m, tea.KeyPressMsg{Code: 'j', Text: "j"})
	if !m.strip.focused || m.strip.selID != someChildren[0].ID {
		t.Fatalf("ctrl+g and j chose %+v, want the child that works", m.strip)
	}
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != someChildren[0].ID {
		t.Fatalf("enter on the row of a child did not open it:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	press(t, m, keyEsc)
	if m.child != nil || !m.strip.focused || m.strip.selID != someChildren[0].ID {
		t.Fatalf("esc did not come back to the child's row: %+v", m.strip)
	}

	// A click on a row opens it too, and gives the keys to no list.
	press(t, m, keyEsc)
	clickKey(t, m, keyStripRow+"0")
	if m.child == nil || m.child.id != someChildren[1].ID {
		t.Fatalf("a click on the row of a child did not open it:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	press(t, m, keyEsc)
	if m.child != nil || m.strip.focused || m.lines.on {
		t.Fatalf("after the click and esc: child %v, the list %+v, the line cursor %v", m.child != nil, m.strip, m.lines.on)
	}
}

func TestTheChoiceOfTheRunningAgentsLeavesWithTheLastChild(t *testing.T) {
	r := spawnRig(t)
	m := r.m
	press(t, m, keyCtrlG)
	if !m.strip.focused {
		t.Fatal("ctrl+g did not give the list the keys")
	}
	listChildren(m, nil)
	if m.strip.focused || m.stripShown() {
		t.Fatalf("the list keeps the keys without a row: %+v", m.strip)
	}
	typeText(t, m, "ok")
	if got := composerText(m); got != "ok" {
		t.Fatalf("the composer holds %q", got)
	}
}

func TestTheSearchFindsThePromptOfASpawnAndNotItsRef(t *testing.T) {
	it := spawnItem("sp1", someChildren[1].ID)
	texts := fmt.Sprint(itemTexts(it))
	if !strings.Contains(texts, "Keep them short.") || strings.Contains(texts, someChildren[1].ID) {
		t.Fatalf("the search reads %q", texts)
	}
}
