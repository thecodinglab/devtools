package tui

import (
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// The golden screens: the frames of the view, characters and styled runs,
// at 80x24 and 160x48, in the palette tier with UTF-8 glyphs. Run
// go test ./internal/ai/tui -update to write them anew, and read the
// diff.

// screens runs scene at both sizes and compares each frame with its
// golden, named name-80x24 and name-160x48.
func screens(t *testing.T, name string, h harness.Name, scene func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock)) {
	for _, size := range sizes {
		t.Run(sizeName(size), func(t *testing.T) {
			clk := newClock()
			c := aitest.NewConversation(fakeState(h))
			m := newModel(t, c, size[0], size[1], clk)
			scene(t, c, m, clk)
			feed(m)
			assertScreen(t, name+"-"+sizeName(size), m)
		})
	}
}

// userSaid pushes a message of the user.
func userSaid(c *aitest.Conversation, id, text string) {
	item(c, harness.Item{ID: id, Type: harness.ItemUser, State: harness.ItemDone, Text: text})
}

const streamed = "Here is the plan for the parser. It reads the input once, and keeps " +
	"the positions of every token so the errors can point at them.\n\n" +
	"1. Split the input into tokens\n2. Build the tree from the tokens\n\n" +
	"```go\nfunc parse(src string) (*Node, error) {\n\ttoks := lex(src)\n"

func TestTheScreenOfAStreamingAgentMessage(t *testing.T) {
	screens(t, "streaming", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		userSaid(c, "u1", "Write a parser for the config format.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemRunning})
		for _, piece := range []string{streamed[:40], streamed[40:150], streamed[150:]} {
			delta(c, "a1", piece)
			feed(m)
		}
	})
}

const markdownText = "## Results\n\n" +
	"The **parser** now handles `include` lines and [the spec](https://example.com/spec) is *complete*.\n\n" +
	"> Benchmarks ran on the machine with nothing else open.\n\n" +
	"| Case | Before | After |\n|:-----|-------:|------:|\n| small | 1.2ms | 0.8ms |\n| large | 140ms | 61ms |\n\n" +
	"- fewer allocations\n- one pass\n  - nested item\n\n" +
	"```go\n// Parse reads a config.\nfunc Parse(src string) (*Config, error) {\n\tif src == \"\" {\n\t\treturn nil, errEmpty\n\t}\n\treturn parse(src, 0)\n}\n```\n\n" +
	"---\n\nDone."

func TestTheScreenOfMarkdownWithATableAndAHighlightedGoBlock(t *testing.T) {
	screens(t, "markdown", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "How did the parser do?")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: markdownText})
	})
}

func TestTheScreenOfToolCardsInEveryState(t *testing.T) {
	screens(t, "toolcards", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		zero, one := 0, 1
		userSaid(c, "u1", "Fix the failing test.")
		item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/config", Output: "ok  \tdevtools/internal/config\t0.31s\n", ExitCode: &zero, Duration: 1400 * time.Millisecond})
		item(c, harness.Item{ID: "c2", Type: harness.ItemCommand, State: harness.ItemFailed, Command: "go vet ./...", Output: "internal/config/parse.go:12:2: unreachable code\n", ExitCode: &one, Duration: 3200 * time.Millisecond})
		item(c, harness.Item{ID: "t1", Type: harness.ItemTool, Tool: "WebFetch", State: harness.ItemInterrupted, Input: `{"url":"https://example.com/spec"}`, Duration: 12 * time.Second})
		item(c, harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{Path: "internal/config/parse.go", Op: harness.FileUpdate,
			Diff: "@@ -10,4 +10,3 @@\n func parse(src string) error {\n-\treturn nil\n-\tpanic(\"unreachable\")\n+\treturn nil\n }\n"}}})
		item(c, harness.Item{ID: "c3", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./..."})
		feed(m)
		m.expand() // the last card, running, opens
		m.selected = "f1"
		m.expand() // and the file change
		clk.advance(4 * time.Second)
		m.Update(tickMsg{})
	})
}

func TestTheScreenOfAMultiSelectQuestionWithFreeText(t *testing.T) {
	screens(t, "question", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Set up the release.")
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
		c.PushHarness(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{
			ID: "targets", Header: "Targets", Text: "Which platforms should the release build?", Multi: true, Other: true,
			Options: []harness.Option{{Label: "macOS", Description: "arm64 and amd64"}, {Label: "Linux", Description: "glibc and musl"}, {Label: "Windows"}},
		}}}})
		feed(m)
		press(t, m, keySpace)
		press(t, m, keyDown)
		press(t, m, keyDown)
		press(t, m, keySpace)
		press(t, m, keyDown)
		typeText(t, m, "FreeBSD")
	})
}

func TestTheScreenOfAnApprovalDialog(t *testing.T) {
	screens(t, "approval", harness.Codex, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
		c.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval, Title: "Run a command", Text: "git push --force origin main",
			Decisions: []string{"accept", "acceptForSession", "decline", "cancel"}}})
		feed(m)
		press(t, m, keyRight)
	})
}

func TestTheScreenOfTheStatusBarOfClaudeCodeShowsTheCost(t *testing.T) {
	screens(t, "status-claude", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Hello.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Hello. What should we work on?"})
		c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{{Ref: "r2", Text: "later"}}})
	})
}

func TestTheScreenOfTheStatusBarOfCodexHasNoCost(t *testing.T) {
	screens(t, "status-codex", harness.Codex, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Hello.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Hello. What should we work on?"})
	})
}

func TestTheScreenOfAResizeWhileStreaming(t *testing.T) {
	screens(t, "resize", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		w, h := m.w, m.h
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		userSaid(c, "u1", "Write a parser for the config format.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemRunning})
		delta(c, "a1", streamed[:150])
		feed(m)
		m.View()
		// The other size, a frame there, and back with more text.
		m.Update(sizeMsg(160+80-w, 48+24-h))
		delta(c, "a1", streamed[150:])
		feed(m)
		m.View()
		m.Update(sizeMsg(w, h))
		delta(c, "a1", "\treturn build(toks)\n}\n```\n\nThat is all of it.")
	})
}

func TestTheScreenOfADividerAtASwitchOfHarness(t *testing.T) {
	screens(t, "switch-divider", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Why does the parser test fail?")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The test feeds a tab where the lexer expects spaces."})
		c.Push(conv.Event{Kind: conv.KindSegment, Segment: &conv.Segment{Harness: harness.Codex, Model: "gpt-6-sol", AtItem: 2}})
		userSaid(c, "u2", "Fix the lexer, then.")
		item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done: the lexer now takes a tab as whitespace."})
	})
}

func TestTheScreenOfTheHarnessPicker(t *testing.T) {
	screens(t, "harness-picker", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		m.o.Harnesses = fakeHarnesses
		userSaid(c, "u1", "Hello.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Hello. What should we work on?"})
		feed(m)
		typeText(t, m, "/harness")
		press(t, m, keyEnter)
		press(t, m, keyDown)
	})
}

func TestTheScreenOfTheDialogOfASwitchWhileATurnRuns(t *testing.T) {
	screens(t, "switch-dialog", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		userSaid(c, "u1", "Write a parser for the config format.")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemRunning, Text: "Reading the format first."})
		feed(m)
		typeText(t, m, "/harness codex gpt-6-sol")
		press(t, m, keyEnter)
	})
}
