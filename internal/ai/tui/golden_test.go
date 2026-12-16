package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/clipboard"
)

// The golden screens: the frames of the view, characters and styled runs,
// at 80x24 and 160x48, in the palette tier with UTF-8 glyphs; those of
// tieredScreens at 80x24, 120x40 and 160x48 in the palette and the
// truecolor tier. Run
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

// tieredScreens runs scene at each of sizes in both tiers and compares
// each frame with its golden, named name-<tier>-<size>, such as
// diff-truecolor-120x40.
func tieredScreens(t *testing.T, name string, h harness.Name, sizes [][2]int, scene func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock)) {
	for _, tier := range tiers {
		for _, size := range sizes {
			t.Run(tier.name+"-"+sizeName(size), func(t *testing.T) {
				clk := newClock()
				c := aitest.NewConversation(fakeState(h))
				m := newModelIn(t, c, size[0], size[1], clk, tier.look)
				scene(t, c, m, clk)
				feed(m)
				assertScreen(t, name+"-"+tier.name+"-"+sizeName(size), m)
			})
		}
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
		m.expand()        // the fold of the turn opens
		m.tr.toggle("c3") // the last card, running
		m.tr.toggle("f1") // and the file change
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

func TestTheScreenOfAnApprovalOfASubagentSaysWhyAndWhatRuns(t *testing.T) {
	screens(t, "approval-agent", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "Vendor GPUI.")
		item(c, harness.Item{ID: "w1", Type: harness.ItemSubagent, Tool: "Workflow", State: harness.ItemRunning, Text: "Vendor and patch GPUI",
			Run: harness.AgentRun{Kind: harness.AgentWorkflow, ID: "wf_1", Background: true}})
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Blocked})
		c.PushHarness(harness.Event{Request: &harness.Request{ID: "a1", Kind: harness.RequestApproval,
			Title: "Bash: Clearer failure message for verify/check", Subagent: true, Agent: "w1",
			Reason:    "This command changes directory before running a version-control command, which can pick up untrusted hooks or repository configuration from the target directory. Approve only if you trust it.",
			Text:      "cd ~/dev/graphite-wt/gpui && perl -0pi -e 's/apply/verify_rev=$rev apply/' scripts/update-gpui\nbash scripts/update-gpui check",
			Decisions: []string{"allow", "deny"}}})
		feed(m)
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

// planSteps are the steps of the plans of the goldens, every one with the
// status st.
func planSteps(st ...harness.StepStatus) []harness.Step {
	steps := []harness.Step{
		{Text: "Read the lexer", Active: "Reading the lexer"},
		{Text: "Take a tab as whitespace", Active: "Taking a tab as whitespace"},
		{Text: "Add a test with tabs and spaces mixed", Active: "Adding a test"},
		{Text: "Run `go test ./internal/config`", Active: "Running the tests"},
	}
	for i := range steps {
		steps[i].Status = st[i]
	}
	return steps
}

func TestTheScreenOfALivePlanWhileTheTurnRuns(t *testing.T) {
	screens(t, "plan-live", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		userSaid(c, "u1", "The parser fails on tabs. Fix it.")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
		// The TodoWrite that wrote the plan has ended; the plan is live
		// because its turn runs, and its step in progress spins.
		item(c, harness.Item{ID: "t1/plan", Turn: "t1", Type: harness.ItemPlan, State: harness.ItemDone,
			Steps: planSteps(harness.StepCompleted, harness.StepInProgress, harness.StepPending, harness.StepPending)})
		item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./internal/config"})
		m.tr.setFold("t1", true) // the plan is a step: the turn's open fold shows it
		feed(m)
		m.Update(tickMsg{})
	})
}

func TestTheScreenOfAPlanWithEveryStepDone(t *testing.T) {
	screens(t, "plan-done", harness.Codex, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "The parser fails on tabs. Fix it.")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
		// Codex gives no active form; the explanation of the last update
		// shows above the steps.
		steps := planSteps(harness.StepCompleted, harness.StepCompleted, harness.StepCompleted, harness.StepCompleted)
		for i := range steps {
			steps[i].Active = ""
		}
		item(c, harness.Item{ID: "t1/plan", Turn: "t1", Type: harness.ItemPlan, State: harness.ItemRunning,
			Text: "The lexer now takes a **tab** as whitespace; the new test covers it.", Steps: steps})
		item(c, harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done: the tests pass."})
		item(c, harness.Item{ID: "t1/plan", Turn: "t1", Type: harness.ItemPlan, State: harness.ItemDone,
			Text: "The lexer now takes a **tab** as whitespace; the new test covers it.", Steps: steps})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
		m.tr.setFold("t1", true) // the plan is a step: the turn's open fold shows it
	})
}

func TestTheScreenOfACompactionDividerWhileItRunsAndAfter(t *testing.T) {
	before := func(c *aitest.Conversation) {
		userSaid(c, "u1", "Why does the parser test fail?")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The test feeds a tab where the lexer expects spaces."})
		userSaid(c, "u2", "/compact")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnStarted}})
	}
	screens(t, "compaction-running", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		before(c)
		item(c, harness.Item{ID: "k1", Turn: "t2", Type: harness.ItemCompaction, State: harness.ItemRunning})
	})
	screens(t, "compaction-done", harness.Claude, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		before(c)
		item(c, harness.Item{ID: "k1", Turn: "t2", Type: harness.ItemCompaction, State: harness.ItemRunning})
		feed(m)
		item(c, harness.Item{ID: "k1", Turn: "t2", Type: harness.ItemCompaction, State: harness.ItemDone, Trigger: harness.CompactManual, Before: 52340})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnEnded, Status: harness.TurnOK}})
		// A compaction of the harness's own, later, which said nothing of
		// the tokens.
		userSaid(c, "u3", "Go on with the lexer.")
		item(c, harness.Item{ID: "k2", Turn: "t3", Type: harness.ItemCompaction, State: harness.ItemDone, Trigger: harness.CompactAuto})
	})
}

func TestAPlanUpdateKeepsTheReaderWhereTheyWere(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
	userSaid(c, "u1", "Fix the parser.")
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	plan := harness.Item{ID: "t1/plan", Turn: "t1", Type: harness.ItemPlan, State: harness.ItemDone,
		Steps: planSteps(harness.StepInProgress, harness.StepPending, harness.StepPending, harness.StepPending)}
	item(c, plan)
	for i := range 30 {
		item(c, harness.Item{ID: "a" + itoa(i), Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone,
			Text: "Step " + itoa(i) + " of the work, which takes a line or two to tell about."})
	}
	m.tr.setFold("t1", true) // the plan and the messages are steps of the turn: its fold shows them
	feed(m)
	m.View()
	press(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	screen := screenText(m) // the layout takes the page up in
	key, line := m.scroll.Top()
	if key == "" || key == plan.ID || !strings.Contains(screen, "Step ") || strings.Contains(screen, "Reading the lexer") {
		t.Fatalf("after a page up the view shows %q (line %d), not the messages below the plan:\n%s", key, line, screen)
	}

	// The plan above the view grows by two steps and moves on.
	plan.Steps = append(planSteps(harness.StepCompleted, harness.StepCompleted, harness.StepInProgress, harness.StepPending),
		harness.Step{Text: "Update the README", Status: harness.StepPending},
		harness.Step{Text: "Write the changelog", Status: harness.StepPending})
	plan.State = harness.ItemRunning
	item(c, plan)
	feed(m)
	got := screenText(m)
	if k, l := m.scroll.Top(); k != key || l != line {
		t.Fatalf("the plan's update moved the view from %s line %d to %s line %d", key, line, k, l)
	}
	if got != screen {
		t.Fatalf("the plan's update changed what the reader sees:\nbefore\n%s\nafter\n%s", screen, got)
	}
	if m.scroll.Following() {
		t.Fatal("the view follows the bottom again")
	}
	m.scroll.ScrollToTop()
	m.dirty = true
	if top := screenText(m); !strings.Contains(top, "Write the changelog") || !strings.Contains(top, "Adding a test") {
		t.Fatalf("the plan above did not grow:\n%s", top)
	}
}

// selectionScene is a short conversation: a question, a command card and
// an answer with markdown.
func selectionScene(c *aitest.Conversation) {
	zero := 0
	userSaid(c, "u1", "Why does the parser fail on tabs?")
	item(c, harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/parser",
		Output: "--- FAIL: TestParser (0.00s)\n    parser_test.go:12: the parser saw a tab\n", ExitCode: &zero, Duration: 800 * time.Millisecond})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone,
		Text: "The **lexer** splits on spaces only, so a tab ends up inside a token.\n\nTaking `\\t` as whitespace fixes it."})
}

func TestTheScreenOfASelection(t *testing.T) {
	tieredScreens(t, "select", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		selectionScene(c)
		feed(m)
		x0, y0 := cellOf(t, m, "parser fail")
		x1, y1 := cellOf(t, m, "inside a token")
		// The drag ends on the word token; the release copies and keeps
		// the selection.
		drag(m, x0, y0, x1+len("inside a tok"), y1)
	})
}

func TestTheScreenOfASearchWithItsCurrentMatch(t *testing.T) {
	tieredScreens(t, "search", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		selectionScene(c)
		item(c, harness.Item{ID: "a2", Type: harness.ItemAgent, State: harness.ItemDone, Text: "The parser test passes now."})
		feed(m)
		searchFor(t, m, "parser")
		// From the newest match to the last one in the closed card, which
		// opens.
		press(t, m, keyEnter)
	})
}

func TestTheScreenOfAQueueAndASteer(t *testing.T) {
	tieredScreens(t, "queue", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Working})
		userSaid(c, "u1", "Write a parser for the config format.")
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemRunning, Text: "Reading the format first."})
		feed(m)
		typeText(t, m, "Keep the old parser as a fallback.")
		press(t, m, keyCtrlS)
		c.Push(conv.Event{Kind: conv.KindQueue, Queue: []conv.Queued{
			{Ref: "ref-2", Text: "Then add tests for every error the parser reports, with the line and the column of each, and a table of the cases\nso that a new case is one line."},
			{Ref: "ref-3", Text: "Commit it."},
		}})
	})
}

func TestTheScreenOfAComposerWithImageChips(t *testing.T) {
	tieredScreens(t, "chips", harness.Claude, threeSizes, func(t *testing.T, c *aitest.Conversation, m *Model, clk *clock) {
		userSaid(c, "u1", "The login page looks wrong on a narrow window.")
		item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal,
			Text: "Send me a screenshot of it, and one of how it should look."})
		feed(m)
		paths := imageFiles(t, "Screenshot 2026-12-11 at 09.41.07.png", "mockup.png")
		typeText(t, m, "Here it is ")
		paste(t, m, clipboard.Paste(paths[:1]))
		typeText(t, m, " and the mockup ")
		paste(t, m, clipboard.Paste(paths[1:]))
		typeText(t, m, " - the button wraps under the field.")
	})
}
