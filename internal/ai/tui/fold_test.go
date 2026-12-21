package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
)

// rowKeys are the keys of the transcript's rows, in order.
func rowKeys(m *Model) []string {
	keys := make([]string, m.tr.Len())
	for i := range keys {
		keys[i] = m.tr.Key(i)
	}
	return keys
}

// foldedTurn pushes a turn t1 that did everything once: reasoning,
// commentary, a command, a file change of two files, a plan, an agent and
// its final answer.
func foldedTurn(c *aitest.Conversation) {
	zero := 0
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	for _, it := range []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."},
		{ID: "r1", Turn: "t1", Type: harness.ItemReasoning, State: harness.ItemDone, Text: "The lexer splits on spaces only."},
		{ID: "m1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "I'll run the tests first."},
		{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/lex", ExitCode: &zero},
		{ID: "f1", Turn: "t1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{
			{Path: "internal/lex/lexer.go", Op: harness.FileUpdate}, {Path: "internal/lex/lexer_test.go", Op: harness.FileUpdate}}},
		{ID: "p1", Turn: "t1", Type: harness.ItemPlan, State: harness.ItemDone, Steps: []harness.Step{{Text: "Take tabs", Status: harness.StepCompleted}}},
		{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemDone, Agent: "Explore", Text: "find the callers of lex",
			Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1b2", Tools: 4, Last: "Grep lex("}},
		{ID: "m2", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "The tests pass now."},
		{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "The lexer takes tabs as whitespace."},
	} {
		item(c, it)
	}
}

// A turn that ended shows its prompt, one fold line, the cards of its
// agents and its final answer; the steps are folded away, and the fold
// line counts them and names the files changed, nothing else.
func TestATurnThatEndedShowsItsPromptAFoldLineItsAgentsAndItsResult(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	foldedTurn(c)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if got, want := rowKeys(m), []string{"u1", keyFold + "t1", "s1", "a1"}; !slices.Equal(got, want) {
		t.Fatalf("the rows are %q, want %q", got, want)
	}
	g := m.tr.groups[m.tr.groupIdx["t1"]]
	fold := ui.AI("fold-commands", "1") + foldSep + ui.AI("fold-agents", "1") + foldSep + "lexer.go, lexer_test.go" + foldSep + ui.AI("fold-files", "2")
	if want := fold; m.tr.foldText(&g) != want {
		t.Fatalf("the fold line says %q, want %q", m.tr.foldText(&g), want)
	}
	s := screenText(m)
	for _, gone := range []string{"go test", "I'll run the tests", "The tests pass now.", "splits on spaces", "Take tabs", "Grep lex("} {
		if strings.Contains(s, gone) {
			t.Errorf("the folded turn shows %q:\n%s", gone, s)
		}
	}
	for _, want := range []string{"Fix the lexer.", fold, "find the callers of lex", "The lexer takes tabs as whitespace."} {
		if !strings.Contains(s, want) {
			t.Errorf("the folded turn lacks %q:\n%s", want, s)
		}
	}
	// open, it shows every item as before, in order, the fold line still
	// under the prompt
	if !m.tr.toggleFold("t1") {
		t.Fatal("the fold did not open")
	}
	m.dirty = true
	want := []string{"u1", keyFold + "t1", "r1", "m1", "c1", "f1", "p1", "s1", "m2", "a1"}
	if got := rowKeys(m); !slices.Equal(got, want) {
		t.Fatalf("the open fold's rows are %q, want %q", got, want)
	}
	if s := screenText(m); !strings.Contains(s, "I'll run the tests first.") || !strings.Contains(s, "go test ./internal/lex") {
		t.Fatalf("the open fold does not show the steps:\n%s", s)
	}
}

// A turn cut short has no final answer: its last message is its result.
func TestAnInterruptedTurnShowsItsLastMessage(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Rename the package."})
	item(c, harness.Item{ID: "m1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "Looking at the imports."})
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemInterrupted, Command: "gofmt -l ."})
	item(c, harness.Item{ID: "m2", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemInterrupted, Phase: harness.PhaseCommentary, Text: "Half of the files are renamed."})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	feed(m)
	if got, want := rowKeys(m), []string{"u1", keyFold + "t1", "m2"}; !slices.Equal(got, want) {
		t.Fatalf("the rows are %q, want %q", got, want)
	}
}

// A failed turn keeps its error row, whatever it follows: the results of
// a turn include its failure.
func TestAFailedTurnKeepsItsErrorRow(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	one := 1
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Ship it."})
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemFailed, Command: "make release", ExitCode: &one})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "rate limited"}})
	feed(m)
	keys := rowKeys(m)
	if len(keys) != 3 || keys[0] != "u1" || keys[1] != keyFold+"t1" || !strings.HasPrefix(keys[2], keyTurnFail) {
		t.Fatalf("the rows are %q", keys)
	}
	if s := screenText(m); !strings.Contains(s, ui.AI("turn-failed", "rate limited")) || strings.Contains(s, "make release") {
		t.Fatalf("the failed turn:\n%s", s)
	}
	if g := m.tr.groups[0]; !g.up || !g.down || !m.tr.fails[0].up {
		t.Fatalf("the fold line and the error row are off the rail: %+v, %+v", g, m.tr.fails[0])
	}
}

// While a turn runs its fold line is its activity, what runs now; the
// cards of its running agents keep their line of what the agent does, and
// its newest message streams. Once it ends it folds.
func TestARunningTurnShowsItsActivityAndFoldsOnceItEnds(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, clk)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	feed(m)
	g := m.tr.groups[0]
	if !g.running || g.activity != ui.AI("activity-thinking") || !slices.Contains(rowKeys(m), keyFold+"t1") {
		t.Fatalf("a turn without items does not think: %+v, rows %q", g, rowKeys(m))
	}
	item(c, harness.Item{ID: "m1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "First the tests."})
	item(c, harness.Item{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "Explore", Text: "find the callers of lex",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1b2", Last: "Grep lex("}, Started: clk.now()})
	item(c, harness.Item{ID: "m2", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning, Phase: harness.PhaseCommentary, Text: "Running them while the agent"})
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./internal/lex", Started: clk.now()})
	feed(m)
	if got, want := rowKeys(m), []string{"u1", keyFold + "t1", "s1", "m2"}; !slices.Equal(got, want) {
		t.Fatalf("the running turn's rows are %q, want %q", got, want)
	}
	s := screenText(m)
	for _, want := range []string{"Run go test ./internal/lex", "Grep lex(", "Running them while the agent"} {
		if !strings.Contains(s, want) {
			t.Errorf("the running turn lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "First the tests.") || strings.Contains(s, header("Run", "go test")) {
		t.Errorf("the running turn shows its steps:\n%s", s)
	}
	if v := m.tr.foldVersion(&m.tr.groups[0]); !m.tr.tick() || v == m.tr.foldVersion(&m.tr.groups[0]) {
		t.Error("the activity line does not spin with the tick")
	}

	// The turn ends: the activity goes, the steps fold, the final answer
	// stays.
	for _, it := range []harness.Item{
		{ID: "m2", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "Running them while the agent looks."},
		{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/lex"},
		{ID: "s1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemDone, Agent: "Explore", Text: "find the callers of lex",
			Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1b2", Last: "Grep lex("}},
		{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Done."},
	} {
		item(c, it)
	}
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if got, want := rowKeys(m), []string{"u1", keyFold + "t1", "s1", "a1"}; !slices.Equal(got, want) {
		t.Fatalf("the ended turn's rows are %q, want %q", got, want)
	}
	s = screenText(m)
	if !strings.Contains(s, ui.AI("fold-commands", "1")+foldSep+ui.AI("fold-agents", "1")) || strings.Contains(s, "Grep lex(") || strings.Contains(s, "go test") {
		t.Fatalf("the ended turn did not fold:\n%s", s)
	}
}

// A turn that hid nothing has no fold line; nor does a conversation's
// talk without turn ids that only talked.
func TestATurnWithoutStepsHasNoFoldLine(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	userSaid(c, "u1", "Hello.")
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Hello. What should we work on?"})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnStarted}})
	item(c, harness.Item{ID: "u2", Turn: "t2", Type: harness.ItemUser, State: harness.ItemDone, Text: "Nothing, thanks."})
	item(c, harness.Item{ID: "a2", Turn: "t2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Bye."})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t2", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	feed(m)
	if got, want := rowKeys(m), []string{"u1", "a1", "u2", "a2"}; !slices.Equal(got, want) {
		t.Fatalf("the rows are %q, want %q", got, want)
	}
	if m.tr.newestFold() != "" || m.tr.toggleFold("t2") {
		t.Fatal("a turn without steps has a fold")
	}
}

// foldSep is what goes between two parts of a fold line in the UTF-8
// glyphs of the tests.
const foldSep = " · "

// The fold line names the files a turn changed by their base names, the
// first few and how many more; a file change that failed changed nothing,
// and counts as failed.
func TestTheFoldLineNamesTheFilesChanged(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 100, 30, nil)
	g := turnGroup{steps: 7}
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go", "e.go"} {
		g.files = append(g.files, foldFile{path: name, name: name})
	}
	if got, want := m.tr.foldText(&g), "a.go, b.go, c.go "+ui.AI("fold-more", "2")+foldSep+ui.AI("fold-files", "5"); got != want {
		t.Fatalf("the fold line says %q, want %q", got, want)
	}
	userSaid(c, "u1", "Tidy up.")
	item(c, harness.Item{ID: "f1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{Path: "cmd/x/main.go", Op: harness.FileAdd}}})
	item(c, harness.Item{ID: "f2", Type: harness.ItemFileChange, State: harness.ItemFailed, Files: []harness.File{{Path: "cmd/y/main.go", Op: harness.FileUpdate}}})
	item(c, harness.Item{ID: "f3", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{{Path: "cmd/x/main.go", Op: harness.FileUpdate}, {Path: "README.md", Op: harness.FileUpdate}}})
	item(c, harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Tidied."})
	feed(m)
	if got, want := m.tr.foldText(&m.tr.groups[0]), ui.AI("fold-failed", "1")+foldSep+"main.go, README.md"+foldSep+ui.AI("fold-files", "2"); got != want {
		t.Fatalf("the fold line says %q, want %q", got, want)
	}
}

// The fold line says what a turn did: its cards by what they did, the
// failed ones in the error colour, the files with the lines their diffs
// added and removed, summed over the turn's changes of a file, the total
// of the files, and how long the turn took. The file's card says its
// lines too.
func TestTheFoldLineSaysWhatTheTurnDid(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 160, 30, clk)
	one := 1
	runTurn(t, c, m)
	for _, it := range []harness.Item{
		{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."},
		{ID: "r1", Turn: "t1", Type: harness.ItemTool, State: harness.ItemDone, Tool: "Read", Input: `{"file_path":"lex.go"}`},
		{ID: "r2", Turn: "t1", Type: harness.ItemTool, State: harness.ItemDone, Tool: "Grep", Input: `{"pattern":"lex("}`},
		{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemFailed, Command: "go test ./...", ExitCode: &one},
		{ID: "c2", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go vet ./..."},
		{ID: "w1", Turn: "t1", Type: harness.ItemTool, State: harness.ItemDone, Tool: "WebFetch", Input: `{"url":"https://go.dev"}`},
		{ID: "x1", Turn: "t1", Type: harness.ItemMCP, State: harness.ItemDone, Server: "devtools", Tool: "worktrees_list"},
		{ID: "f1", Turn: "t1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{
			{Path: "internal/lex/lex.go", Op: harness.FileUpdate, Diff: "@@ -1,2 +1,3 @@\n a\n-b\n+c\n+d\n"}}},
		{ID: "f2", Turn: "t1", Type: harness.ItemFileChange, State: harness.ItemDone, Files: []harness.File{
			{Path: "internal/lex/lex.go", Op: harness.FileUpdate, Diff: "@@ -5 +5 @@\n-e\n+f\n"},
			{Path: "internal/lex/lex_test.go", Op: harness.FileAdd, Diff: "@@ -0,0 +1,2 @@\n+g\n+h\n"}}},
		{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Fixed."},
	} {
		item(c, it)
	}
	feed(m)
	clk.advance(134 * time.Second)
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK, Duration: 134 * time.Second}})
	feed(m)
	g := &m.tr.groups[m.tr.groupIdx["t1"]]
	want := ui.AI("fold-read", "2") + foldSep + ui.AI("fold-commands", "2") + foldSep + ui.AI("fold-tools", "1") + foldSep +
		ui.AI("fold-web", "1") + foldSep + ui.AI("fold-failed", "1") + foldSep +
		"lex.go " + ui.AI("fold-lines", "3", "2") + ", lex_test.go " + ui.AI("fold-lines", "2", "0") + foldSep +
		ui.AI("fold-files", "2") + " " + ui.AI("fold-lines", "5", "2") + foldSep + "2m 14s"
	if got := m.tr.foldText(g); got != want {
		t.Fatalf("the fold line says\n%q, want\n%q", got, want)
	}
	if s := screenText(m); !strings.Contains(s, want) {
		t.Fatalf("the screen lacks the fold line %q:\n%s", want, s)
	}
	// The failures are drawn in the error colour.
	var failed bool
	for _, sp := range m.tr.foldElement(g).Children[0].Children[1].Spans {
		failed = failed || sp.Text == ui.AI("fold-failed", "1") && sp.Style == m.styles.err
	}
	if !failed {
		t.Error("the failed count is not in the error colour")
	}
	// Narrower, the least telling parts go first: the reads, the tools,
	// the web, the names one by one, the commands, the time; the
	// failures and the total stay.
	total := ui.AI("fold-files", "2") + " " + ui.AI("fold-lines", "5", "2")
	for _, w := range []struct {
		width int
		want  string
	}{
		{80, ui.AI("fold-commands", "2") + foldSep + ui.AI("fold-failed", "1") + foldSep + "lex.go " + ui.AI("fold-lines", "3", "2") +
			", lex_test.go " + ui.AI("fold-lines", "2", "0") + foldSep + total + foldSep + "2m 14s"},
		{70, ui.AI("fold-commands", "2") + foldSep + ui.AI("fold-failed", "1") + foldSep + "lex.go " + ui.AI("fold-lines", "3", "2") + " " + ui.AI("fold-more", "1") +
			foldSep + total + foldSep + "2m 14s"},
		{45, ui.AI("fold-failed", "1") + foldSep + total + foldSep + "2m 14s"},
		{30, ui.AI("fold-failed", "1") + foldSep + total},
	} {
		var texts []string
		for _, p := range m.tr.foldParts(g, w.width) {
			texts = append(texts, p.text)
		}
		if got := strings.Join(texts, foldSep); got != w.want {
			t.Errorf("at %d cells the fold line says\n%q, want\n%q", w.width, got, w.want)
		}
	}
	// The card of the change of two files says their lines.
	e := m.tr.entries["f2"]
	if got := m.tr.cardTail(e); !strings.Contains(got, ui.AI("fold-lines", "3", "1")) {
		t.Errorf("the file's card says %q", got)
	}
}

// While a turn runs its fold line counts the time it has run, from when
// the view saw it start, with the tick; a view that attached later counts
// it from the oldest running item.
func TestTheFoldLineOfARunningTurnCountsItsTime(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, clk)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	feed(m)
	clk.advance(75 * time.Second)
	if !m.animating() {
		t.Fatal("a turn that runs asks for no ticks")
	}
	m.tick()
	if s := screenText(m); !strings.Contains(s, ui.AI("activity-thinking")+foldSep+"1m 15s") {
		t.Fatalf("the running turn does not count its time:\n%s", s)
	}

	c2 := aitest.NewConversation(fakeState(harness.Claude))
	started := clk.now().Add(-42 * time.Second)
	c2.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t9", Phase: harness.TurnStarted}})
	item(c2, harness.Item{ID: "u9", Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Go on."})
	item(c2, harness.Item{ID: "c9", Turn: "t9", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "make", Started: started})
	late := newModel(t, c2, 100, 30, clk)
	feed(late)
	if s := screenText(late); !strings.Contains(s, foldSep+"42s") {
		t.Fatalf("a view attached later does not count from the running item:\n%s", s)
	}
}

// A fold opens and closes per turn, by its key, from any row of its turn,
// all at once, and keeps its state across a resize and new items; a new
// turn starts folded.
func TestFoldsToggleOneByOneAndAllAtOnce(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	zero := 0
	for _, n := range []string{"1", "2"} {
		userSaid(c, "u"+n, "Turn "+n+".")
		item(c, harness.Item{ID: "c" + n, Type: harness.ItemCommand, State: harness.ItemDone, Command: "make " + n, ExitCode: &zero})
		item(c, harness.Item{ID: "a" + n, Type: harness.ItemAgent, State: harness.ItemDone, Text: "Made " + n + "."})
	}
	feed(m)
	if m.tr.newestFold() != anonTurn+"u2" {
		t.Fatalf("the newest fold is %q", m.tr.newestFold())
	}
	// from the row of the first turn's result
	if !m.tr.toggleFoldAt(m.rowIndex("a1")) || !m.tr.foldOpen(anonTurn+"u1") || m.tr.foldOpen(anonTurn+"u2") {
		t.Fatal("the fold of the row's turn did not open alone")
	}
	m.Update(sizeMsg(60, 20))
	userSaid(c, "u3", "Turn 3.")
	item(c, harness.Item{ID: "c3", Type: harness.ItemCommand, State: harness.ItemDone, Command: "make 3", ExitCode: &zero})
	item(c, harness.Item{ID: "a3", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Made 3."})
	feed(m)
	if m.rowIndex("c1") < 0 || m.rowIndex("c3") >= 0 {
		t.Fatalf("after a resize and a new turn the rows are %q", rowKeys(m))
	}
	m.tr.openFolds()
	for _, id := range []string{"c1", "c2", "c3"} {
		if m.rowIndex(id) < 0 {
			t.Fatalf("all folds open, %s is hidden: %q", id, rowKeys(m))
		}
	}
	m.tr.closeFolds()
	for _, id := range []string{"c1", "c2", "c3"} {
		if m.rowIndex(id) >= 0 {
			t.Fatalf("all folds closed, %s is shown: %q", id, rowKeys(m))
		}
	}
	// enter on the band of a message, with the line cursor, folds its turn
	// open; the cursor stays on the message
	m.View()
	press(t, m, keyMsg(t, "alt+up"))
	for range 10 {
		if m.lines.key == "u3" {
			break
		}
		press(t, m, keyMsg(t, "{"))
	}
	press(t, m, keyEnter)
	if !m.tr.foldOpen(anonTurn+"u3") || m.lines.key != "u3" {
		t.Fatalf("enter on the message did not open its fold (cursor %+v)", m.lines)
	}
}

// The search finds the text of a folded step, opens its fold, and closes
// it again once it moves on to another turn.
func TestTheSearchOpensTheFoldOfItsMatch(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	zero := 0
	for _, n := range []string{"1", "2"} {
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t" + n, Phase: harness.TurnStarted}})
		item(c, harness.Item{ID: "u" + n, Turn: "t" + n, Type: harness.ItemUser, State: harness.ItemDone, Text: "Turn " + n + "."})
		item(c, harness.Item{ID: "c" + n, Turn: "t" + n, Type: harness.ItemCommand, State: harness.ItemDone, Command: "grep needle" + n, ExitCode: &zero})
		item(c, harness.Item{ID: "a" + n, Turn: "t" + n, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Done " + n + "."})
		c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t" + n, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	}
	feed(m)
	searchFor(t, m, "needle")
	if m.find.total != 4 || m.find.cur != "c2" || !m.tr.foldOpen("t2") || m.rowIndex("c2") < 0 {
		t.Fatalf("the search found %d, the current %q, the rows %q", m.find.total, m.find.cur, rowKeys(m))
	}
	if !strings.Contains(screenText(m), "grep needle2") {
		t.Fatalf("the match is not shown:\n%s", screenText(m))
	}
	press(t, m, keyUp) // the card's other match: its header and its command each have one
	press(t, m, keyUp)
	if m.find.cur != "c1" || !m.tr.foldOpen("t1") || m.tr.foldOpen("t2") {
		t.Fatalf("the search moved to %q; open: t1 %v, t2 %v", m.find.cur, m.tr.foldOpen("t1"), m.tr.foldOpen("t2"))
	}
}

// The view of an agent folds its transcript too: one prompt, its steps,
// its result; while the agent runs its fold line is what it does.
func TestAnAgentsViewIsFolded(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	done := openAgentOf(t, r.m, "s2")
	if got, want := rowKeys(done), []string{"p1", keyFold + anonTurn + "p1", "m2"}; !slices.Equal(got, want) {
		t.Fatalf("the done agent's rows are %q, want %q", got, want)
	}
	if s := screenText(done); !strings.HasPrefix(done.tr.foldText(&done.tr.groups[0]), "tokens.go") || !strings.Contains(s, "tokens.go") || strings.Contains(s, "COMMA") {
		t.Fatalf("the done agent's view:\n%s", s)
	}
	press(t, r.m, keyEsc)
	running := openAgentOf(t, r.m, "s1")
	if got, want := rowKeys(running), []string{"p1", keyFold + anonTurn + "p1", "m1"}; !slices.Equal(got, want) {
		t.Fatalf("the running agent's rows are %q, want %q", got, want)
	}
	if s := screenText(running); !strings.Contains(s, "Grep internal/") || strings.Contains(s, `rg -n`) {
		t.Fatalf("the running agent's view:\n%s", s)
	}
	press(t, r.m, keyCtrlO)
	if s := screenText(running); !strings.Contains(s, `rg -n`) {
		t.Fatalf("ctrl+o in the agent's view did not open its fold:\n%s", s)
	}
}

// A workflow's overview is no transcript: it has no folds.
func TestAWorkflowsOverviewHasNoFolds(t *testing.T) {
	r := newAgentRig(t, 120, 40, ui.ThemeOptions{UTF8: true})
	v := openAgentOf(t, r.m, "w1")
	if len(v.tr.groups) != 0 || v.tr.newestFold() != "" {
		t.Fatalf("the overview has folds: %+v", v.tr.groups)
	}
}

// A command that finishes in place, with no item added and the turn still
// running, is no longer the fold's activity.
func TestTheFoldOfARunningTurnFollowsAnItemThatChangesInPlace(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, clk)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "go test ./internal/lex", Started: clk.now()})
	feed(m)
	if a := m.tr.groups[0].activity; !strings.Contains(a, "go test") {
		t.Fatalf("the fold of the running command says %q", a)
	}
	zero := 0
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./internal/lex", ExitCode: &zero})
	feed(m)
	if !m.busy() {
		t.Fatal("the turn ended")
	}
	if a := m.tr.groups[0].activity; a != ui.AI("activity-thinking") {
		t.Fatalf("the fold after the command finished says %q", a)
	}
	if s := screenText(m); strings.Contains(s, "go test") {
		t.Fatalf("the finished command is still shown:\n%s", s)
	}
}

// The line cursor on the newest message of a running turn stays in the
// transcript when a newer message folds the one it was on away: it goes
// onto the turn's fold line, and j and k go on from there.
func TestTheLineCursorStaysInTheTranscriptWhenItsRowFoldsAway(t *testing.T) {
	clk := newClock()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, clk)
	runTurn(t, c, m)
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	item(c, harness.Item{ID: "m1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseCommentary, Text: "First the tests."})
	feed(m)
	m.View()
	press(t, m, tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	if !m.lines.on || m.lines.key != "m1" {
		t.Fatalf("alt+up put the cursor on %+v", m.lines)
	}
	item(c, harness.Item{ID: "m2", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning, Phase: harness.PhaseCommentary, Text: "Now the parser."})
	feed(m)
	m.View()
	if !m.lines.on || m.lines.key != keyFold+"t1" {
		t.Fatalf("the cursor after m1 folded away is %+v", m.lines)
	}
	typeText(t, m, "k")
	if !m.lines.on || m.lines.key != "u1" {
		t.Fatalf("k from the fold line went to %+v", m.lines)
	}
	typeText(t, m, "j")
	if !m.lines.on || m.lines.key != keyFold+"t1" {
		t.Fatalf("j went to %+v", m.lines)
	}
	if m.comp.Text() != "" {
		t.Fatalf("the keys reached the draft: %q", m.comp.Text())
	}
}

// A turn that ended without a message of the agent (it failed after a
// command, before an answer) shows its last item as its result, in a view
// attached after it ended too, which never saw the turn's end.
func TestATurnThatEndedWithoutAnAnswerShowsItsLastItem(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 100, 30, nil)
	runTurn(t, c, m)
	one := 1
	item(c, harness.Item{ID: "u1", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the lexer."})
	item(c, harness.Item{ID: "r1", Turn: "t1", Type: harness.ItemReasoning, State: harness.ItemDone, Text: "The tests first."})
	item(c, harness.Item{ID: "c1", Turn: "t1", Type: harness.ItemCommand, State: harness.ItemFailed, Command: "go test ./internal/lex", Output: "FAIL\n", ExitCode: &one})
	c.PushHarness(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "overloaded"}})
	c.Push(conv.Event{Kind: conv.KindStatus, Status: conv.Idle})
	feed(m)
	fresh := newModel(t, c, 100, 30, nil)
	feed(fresh)
	// The view that saw the turn fail says its error; the one attached
	// later, which never saw it, shows the failed command.
	if keys := rowKeys(m); len(keys) != 3 || keys[1] != keyFold+"t1" || !strings.HasPrefix(keys[2], keyTurnFail) {
		t.Errorf("the attached view's rows are %q", keys)
	}
	if keys := rowKeys(fresh); !slices.Equal(keys, []string{"u1", keyFold + "t1", "c1"}) {
		t.Errorf("the fresh view's rows are %q", keys)
	}
}
