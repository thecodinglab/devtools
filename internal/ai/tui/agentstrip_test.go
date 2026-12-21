package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

var keyCtrlG = tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl}

// stripRows are the rows of the running agents over the composer, nil
// while the frame has none.
func stripRows(m *Model) []string {
	rows := strings.Split(screenText(m), "\n")
	r, ok := m.p.Rect(keyStrip)
	if !ok || r.H == 0 {
		return nil
	}
	return rows[r.Y:min(r.Y+r.H, len(rows))]
}

// backgroundAgent is a subagent of turn t0, which has ended, that runs on
// in the background.
func backgroundAgent(id, text string, started time.Time) harness.Item {
	return harness.Item{ID: id, Turn: "t0", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: text,
		Started: started, Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a-" + id, Background: true}}
}

func TestTheStatusBarSaysWorkingWhileAnAgentRunsAfterItsTurn(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, clk)
	working, idle := ui.AgentWord(string(conv.Working)), ui.AgentWord(string(conv.Idle))
	if got := statusLine(m); !strings.Contains(got, idle) {
		t.Fatalf("the status bar of an idle conversation: %q", got)
	}
	it := backgroundAgent("s1", "Map the lexer", clk.now())
	item(c, it)
	feed(m)
	if got := statusLine(m); !strings.Contains(got, working) || strings.Contains(got, idle) {
		t.Fatalf("the status bar while an agent runs in the background: %q", got)
	}
	it.State = harness.ItemDone
	item(c, it)
	feed(m)
	if got := statusLine(m); !strings.Contains(got, idle) {
		t.Fatalf("the status bar once the agent ended: %q", got)
	}
	if rows := stripRows(m); rows != nil {
		t.Fatalf("an agent that ended is still listed over the composer: %q", rows)
	}
}

func TestAQuestionStillSaysNeedsYouWhileAnAgentRuns(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, nil)
	item(c, backgroundAgent("s1", "Map the lexer", time.Time{}))
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
	feed(m)
	if got := statusLine(m); !strings.Contains(got, ui.AgentWord(string(conv.Blocked))) {
		t.Fatalf("the status bar of a question while an agent runs: %q", got)
	}
}

func TestTheRunningAgentsAreListedOverTheComposer(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	rows := stripRows(m)
	// running, the newest first: w1, s4, s1; s2 and s3 have ended
	want := []string{"release-notes", "watch the benchmarks", "find the callers of lex"}
	if len(rows) != len(want) {
		t.Fatalf("the running agents are %q, want %q", rows, want)
	}
	for i, w := range want {
		if !strings.Contains(rows[i], w) {
			t.Fatalf("row %d of the running agents is %q, want %q", i, rows[i], w)
		}
	}
	if !strings.Contains(rows[1], "Bash go test -bench") || !strings.Contains(rows[1], "40s") {
		t.Fatalf("the row of a running agent says neither what it does nor how long: %q", rows[1])
	}
	s, _ := m.p.Rect(keyStrip)
	c, _ := m.p.Rect(keyComposer)
	if s.Y+s.H > c.Y {
		t.Fatalf("the running agents are not over the composer: %v, the composer %v", s, c)
	}
}

func TestCtrlGOpensARunningAgentAndEscComesBackToItsRow(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	press(t, m, keyCtrlG)
	if !m.strip.focused || m.strip.selID != "w1" {
		t.Fatalf("ctrl+g did not give the running agents the keys on the newest: %+v", m.strip)
	}
	press(t, m, tea.KeyPressMsg{Code: 'j', Text: "j"})
	press(t, m, keyEnter)
	if m.child == nil || m.child.id != "s4" || m.child.m.ro == nil {
		t.Fatalf("enter on the second running agent did not open it:\n%s", screenText(m))
	}
	press(t, m, keyEsc)
	if m.child != nil || !m.strip.focused || m.strip.selID != "s4" {
		t.Fatalf("esc did not come back to the agent's row: %+v", m.strip)
	}
	press(t, m, keyEsc)
	if m.strip.focused {
		t.Fatal("esc did not give the keys back to the composer")
	}
	press(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if got := m.comp.Text(); got != "x" {
		t.Fatalf("the composer after the list gave the keys back: %q", got)
	}
}

func TestTheChoiceOfTheRunningAgentsStaysOnItsAgentAndLeavesWithTheLast(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	press(t, m, keyCtrlG)
	press(t, m, tea.KeyPressMsg{Code: 'G', Text: "G"}) // s1
	cards := agentCards(r.clk.now())
	end := func(i int) {
		it := cards[i]
		it.State, it.Run.Background = harness.ItemDone, false
		item(r.c.Conversation, it)
		feed(m)
	}
	end(3) // s4 ends: s1 moves up a row
	if m.strip.selID != "s1" || m.strip.sel != 1 {
		t.Fatalf("the choice did not stay on s1: %+v", m.strip)
	}
	end(0) // s1 ends: the choice goes to the row it had, within the rows
	if !m.strip.focused || m.strip.selID != "w1" {
		t.Fatalf("the choice after its agent ended: %+v", m.strip)
	}
	end(4)
	if m.strip.focused || stripRows(m) != nil {
		t.Fatalf("the list keeps the keys or shows with no agent running: %+v", m.strip)
	}
}

func TestAClickOnARunningAgentOpensIt(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	m := r.m
	m.View()
	row, ok := m.p.Rect(keyStripRow + "2")
	if !ok {
		t.Fatalf("no third running agent:\n%s", screenText(m))
	}
	_, cmd := m.Update(tea.MouseClickMsg{X: row.X + 4, Y: row.Y, Button: tea.MouseLeft})
	exec(t, m, cmd)
	if m.child == nil || m.child.id != "s1" {
		t.Fatalf("a click on the row did not open its agent:\n%s", screenText(m))
	}
}

func TestMoreRunningAgentsThanRowsAreCountedAndFollowTheChoice(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, clk)
	for i := range 6 {
		item(c, backgroundAgent(fmt.Sprintf("s%d", i), fmt.Sprintf("agent number %d", i), clk.now()))
	}
	feed(m)
	rows := stripRows(m)
	if len(rows) != maxStripRows || !strings.Contains(rows[0], "agent number 5") || !strings.Contains(rows[maxStripRows-1], ui.AI("queue-more", "3")) {
		t.Fatalf("six running agents in %d rows: %q", maxStripRows, rows)
	}
	press(t, m, keyCtrlG)
	press(t, m, tea.KeyPressMsg{Code: 'G', Text: "G"})
	rows = stripRows(m)
	if len(rows) != maxStripRows || !strings.Contains(rows[maxStripRows-2], "agent number 0") {
		t.Fatalf("the last running agent chosen is not shown: %q", rows)
	}
}

func TestCtrlGWithNoAgentRunningDoesNothing(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, nil)
	press(t, m, keyCtrlG)
	if m.strip.focused {
		t.Fatal("ctrl+g gave the keys to a list that is not shown")
	}
}

func TestTheRunningAgentsGiveTheKeysBackWhenTheConversationEnds(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, nil)
	item(c, backgroundAgent("s1", "Map the lexer", time.Time{}))
	feed(m)
	press(t, m, keyCtrlG)
	if !m.strip.focused {
		t.Fatal("ctrl+g did not give the running agents the keys")
	}
	hostEnds(c)
	feed(m)
	press(t, m, tea.KeyPressMsg{Code: 'k', Text: "k"})
	if m.strip.focused || !m.lines.on {
		t.Fatalf("a key after the end went to a list no longer shown: %+v", m.strip)
	}
}

func TestKFromTheComposerGoesThroughTheRunningAgentsToTheTranscript(t *testing.T) {
	for _, keys := range []struct {
		name     string
		up, down tea.KeyPressMsg
	}{
		{"k and j", tea.KeyPressMsg{Code: 'k', Text: "k"}, tea.KeyPressMsg{Code: 'j', Text: "j"}},
		{"the arrows", tea.KeyPressMsg{Code: tea.KeyUp}, tea.KeyPressMsg{Code: tea.KeyDown}},
	} {
		t.Run(keys.name, func(t *testing.T) {
			m := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true}).m
			press(t, m, keyEsc)
			// An earlier choice does not matter: up is to the last row.
			press(t, m, keyCtrlG)
			press(t, m, keyEsc)
			for _, id := range []string{"s1", "s4", "w1"} {
				press(t, m, keys.up)
				if !m.strip.focused || m.lines.on || m.strip.selID != id {
					t.Fatalf("up went to %+v (the line cursor %v), want the agent %s", m.strip, m.lines.on, id)
				}
			}
			press(t, m, keys.up)
			if m.strip.focused || !m.lines.on {
				t.Fatalf("up from the first agent did not go into the transcript: %+v", m.strip)
			}

			press(t, m, keyEsc)
			press(t, m, keys.up)
			press(t, m, keys.down)
			if m.strip.focused || m.lines.on || !m.vim.normal {
				t.Fatalf("down from the last agent did not go back to the composer in normal mode: %+v", m.strip)
			}
		})
	}
}

func TestKFromTheComposerWithNoAgentRunningGoesIntoTheTranscript(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, nil)
	it := backgroundAgent("s1", "Map the lexer", time.Time{})
	it.State = harness.ItemDone
	item(c, it)
	feed(m)
	press(t, m, keyEsc)
	press(t, m, tea.KeyPressMsg{Code: 'k', Text: "k"})
	if m.strip.focused || !m.lines.on {
		t.Fatalf("k did not go into the transcript: %+v, the line cursor %v", m.strip, m.lines.on)
	}
}
