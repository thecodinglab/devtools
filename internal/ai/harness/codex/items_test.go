package codex

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

func TestEveryItemTypeMapsOneToOne(t *testing.T) {
	zero := 0
	for _, c := range []struct {
		name      string
		item      string
		completed bool
		want      harness.Item
	}{
		{"a user message with an image", `{"type":"userMessage","id":"u1","content":[{"type":"text","text":"look","text_elements":[]},{"type":"localImage","path":"/a.png"}]}`, true,
			harness.Item{Type: harness.ItemUser, State: harness.ItemDone, Text: "look", Images: 1, ImagePaths: []string{"/a.png"}}},
		{"commentary", `{"type":"agentMessage","id":"m1","text":"working on it","phase":"commentary"}`, false,
			harness.Item{Type: harness.ItemAgent, State: harness.ItemRunning, Text: "working on it", Phase: harness.PhaseCommentary}},
		{"an answer of no phase", `{"type":"agentMessage","id":"m2","text":"hi","phase":null}`, true,
			harness.Item{Type: harness.ItemAgent, State: harness.ItemDone, Text: "hi"}},
		{"reasoning with a summary", `{"type":"reasoning","id":"r1","summary":["first","second"],"content":["raw"]}`, true,
			harness.Item{Type: harness.ItemReasoning, State: harness.ItemDone, Text: "first\n\nsecond"}},
		{"reasoning without one", `{"type":"reasoning","id":"r2","summary":[],"content":["raw"]}`, true,
			harness.Item{Type: harness.ItemReasoning, State: harness.ItemDone, Text: "raw"}},
		{"a failed command", `{"type":"commandExecution","id":"c1","command":"false","cwd":"/w","status":"failed","commandActions":[],"aggregatedOutput":"","exitCode":0,"durationMs":12}`, true,
			harness.Item{Type: harness.ItemCommand, State: harness.ItemFailed, Command: "false", Cwd: "/w", ExitCode: &zero, Duration: 12 * time.Millisecond}},
		{"a declined file change", `{"type":"fileChange","id":"f1","status":"declined","changes":[` +
			`{"path":"/w/a","kind":{"type":"update","move_path":"/w/b"},"diff":"@@ -1 +1 @@\n-a\n+b\n"},` +
			`{"path":"/w/gone","kind":{"type":"delete"},"diff":"x\ny"}]}`, true,
			harness.Item{Type: harness.ItemFileChange, State: harness.ItemDeclined, Files: []harness.File{
				{Path: "/w/a", Op: harness.FileUpdate, MovePath: "/w/b", Diff: "@@ -1 +1 @@\n-a\n+b\n"},
				{Path: "/w/gone", Op: harness.FileDelete, Diff: "@@ -1,2 +0,0 @@\n-x\n-y\n\\ No newline at end of file\n"},
			}}},
		{"a failed MCP call", `{"type":"mcpToolCall","id":"p1","server":"devtools","tool":"sleep","status":"failed","arguments":{"seconds": 30},"result":null,"error":{"message":"timed out awaiting tools/call after 20s"},"durationMs":20000}`, true,
			harness.Item{Type: harness.ItemMCP, State: harness.ItemFailed, Server: "devtools", Tool: "sleep", Input: `{"seconds":30}`, Err: "timed out awaiting tools/call after 20s", Duration: 20 * time.Second}},
		{"a dynamic tool", `{"type":"dynamicToolCall","id":"d1","tool":"lookup","arguments":{"q":1},"status":"completed","contentItems":[{"type":"inputText","text":"found"}],"success":true,"durationMs":null}`, true,
			harness.Item{Type: harness.ItemTool, State: harness.ItemDone, Tool: "lookup", Input: `{"q":1}`, Result: "found"}},
		{"a spawn before its child", `{"type":"collabAgentToolCall","id":"s1","tool":"spawnAgent","status":"inProgress","prompt":"look around","senderThreadId":"t","receiverThreadIds":[],"model":null,"reasoningEffort":null,"agentsStates":{}}`, false,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemRunning, Tool: "spawnAgent", Text: "look around", Run: harness.AgentRun{Kind: harness.AgentThread}}},
		{"a spawn with its child", `{"type":"collabAgentToolCall","id":"s1","tool":"spawnAgent","status":"completed","prompt":"look around","senderThreadId":"t","receiverThreadIds":["` + childOne + `"],"model":"gpt-6-luna","reasoningEffort":"low",` +
			`"agentsStates":{"` + childOne + `":{"status":"pendingInit","message":null}}}`, true,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemDone, Tool: "spawnAgent", Text: "look around", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childOne, Model: "gpt-6-luna"}}},
		{"a wait whose agent completed", `{"type":"collabAgentToolCall","id":"s2","tool":"wait","status":"completed","prompt":null,"senderThreadId":"t","receiverThreadIds":["` + childOne + `","` + childTwo + `"],"model":null,"reasoningEffort":null,` +
			`"agentsStates":{"` + childOne + `":{"status":"completed","message":"Found three callers."},"` + childTwo + `":{"status":"errored","message":"not this one"}}}`, true,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemDone, Tool: "wait", Result: "Found three callers.", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childOne}}},
		{"a wait whose agent errored", `{"type":"collabAgentToolCall","id":"s3","tool":"wait","status":"completed","prompt":null,"senderThreadId":"t","receiverThreadIds":["` + childTwo + `"],"model":null,"reasoningEffort":null,` +
			`"agentsStates":{"` + childTwo + `":{"status":"errored","message":"the sandbox refused it"}}}`, true,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemDone, Tool: "wait", Err: "the sandbox refused it", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childTwo}}},
		{"a message to a running agent", `{"type":"collabAgentToolCall","id":"s4","tool":"sendInput","status":"inProgress","prompt":"also check the tests","senderThreadId":"t","receiverThreadIds":["` + childOne + `"],"model":null,"reasoningEffort":null,` +
			`"agentsStates":{"` + childOne + `":{"status":"running","message":"Reading lex.go"}}}`, false,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemRunning, Tool: "sendInput", Text: "also check the tests", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childOne}}},
		{"a close that names its agent only in its states", `{"type":"collabAgentToolCall","id":"s5","tool":"closeAgent","status":"completed","prompt":null,"senderThreadId":"t","receiverThreadIds":[],"model":null,"reasoningEffort":null,` +
			`"agentsStates":{"` + childTwo + `":{"status":"shutdown","message":null}}}`, true,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemDone, Tool: "closeAgent", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childTwo}}},
		{"an agent's activity", `{"type":"subAgentActivity","id":"a1","kind":"completed","agentThreadId":"` + childOne + `","agentPath":"/root/scout","model":null,"reasoningEffort":null}`, true,
			harness.Item{Type: harness.ItemTool, State: harness.ItemDone, Tool: "subAgentActivity"}},
		{"an agent's start, its spawn card", `{"type":"subAgentActivity","id":"a2","kind":"started","agentThreadId":"` + childOne + `","agentPath":"/root/scout","model":"gpt-6-luna","reasoningEffort":"high"}`, true,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemDone, Tool: "spawnAgent", Text: "scout", Run: harness.AgentRun{Kind: harness.AgentThread, ID: childOne, Model: "gpt-6-luna"}}},
		{"a web search", `{"type":"webSearch","id":"w1","query":"codex app-server"}`, true,
			harness.Item{Type: harness.ItemWebSearch, State: harness.ItemDone, Query: "codex app-server"}},
		{"a plan", `{"type":"plan","id":"pl1","text":"1. read\n2. write"}`, false,
			harness.Item{Type: harness.ItemPlan, State: harness.ItemRunning, Text: "1. read\n2. write"}},
		{"a compaction", `{"type":"contextCompaction","id":"cc1"}`, true,
			harness.Item{Type: harness.ItemCompaction, State: harness.ItemDone}},
		{"a type the driver does not know", `{"type":"imageGeneration","id":"g1","status":"generating"}`, false,
			harness.Item{Type: harness.ItemTool, State: harness.ItemRunning, Tool: "imageGeneration"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ti threadItem
			if err := json.Unmarshal([]byte(c.item), &ti); err != nil {
				t.Fatal(err)
			}
			got := mapItem(ti, "turn-9", c.completed)
			c.want.ID, c.want.Turn = ti.ID, "turn-9"
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("mapItem\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestAnAddedFileIsAllAdditions(t *testing.T) {
	f := fileOf(change{Path: "/w/new", Kind: changeKind{Type: "add"}, Diff: "one\ntwo\n"})
	if f.Op != harness.FileAdd || f.Diff != "@@ -0,0 +1,2 @@\n+one\n+two\n" {
		t.Fatalf("fileOf = %+v", f)
	}
	if f := fileOf(change{Path: "/w/empty", Kind: changeKind{Type: "add"}}); f.Diff != "" {
		t.Fatalf("an empty new file has the diff %q", f.Diff)
	}
}

func TestDeltasAppendToTheirField(t *testing.T) {
	for method, want := range map[string]harness.DeltaField{
		noteAgentDelta:      harness.FieldText,
		notePlanDelta:       harness.FieldText,
		noteCommandDelta:    harness.FieldOutput,
		noteFileChangeDelta: harness.FieldOutput,
		noteReasoningDelta:  harness.FieldThinking,
		noteSummaryDelta:    harness.FieldThinking,
	} {
		if got := deltaField(method); got != want {
			t.Errorf("deltaField(%s) = %s, want %s", method, got, want)
		}
	}
}

// itemsOf returns the snapshots of the items of type tp among the events,
// in their order.
func itemsOf(evs []harness.Event, tp harness.ItemType) []harness.Item {
	var out []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.Type == tp {
			out = append(out, *ev.Item)
		}
	}
	return out
}

func TestTurnPlanUpdatedBecomesAPlanItemWithSteps(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "plan-updated.ndjson"))
	plans := itemsOf(evs, harness.ItemPlan)
	if len(plans) != 3 {
		t.Fatalf("the plan's snapshots: %+v, want two updates and the end", plans)
	}
	const turn = "00000000-0000-4000-8000-000000000003"
	for _, p := range plans {
		if p.ID != planID(turn) || p.Turn != turn {
			t.Fatalf("a plan snapshot of another id or turn: %+v", p)
		}
	}
	want := []harness.Step{
		{Text: "Pick a word", Status: harness.StepInProgress},
		{Text: "Reply with it", Status: harness.StepPending},
	}
	// Codex 0.174.0 sent both updates without an explanation.
	if p := plans[0]; p.State != harness.ItemRunning || p.Text != "" || !reflect.DeepEqual(p.Steps, want) {
		t.Fatalf("the first update: %+v", p)
	}
	want[0].Status, want[1].Status = harness.StepCompleted, harness.StepInProgress
	if p := plans[1]; p.State != harness.ItemRunning || p.Text != "" || !reflect.DeepEqual(p.Steps, want) {
		t.Fatalf("the second update: %+v", p)
	}
	// The plan ends with its turn, which ended well.
	if p := plans[2]; p.State != harness.ItemDone || !reflect.DeepEqual(p.Steps, want) {
		t.Fatalf("the plan at the turn's end: %+v", p)
	}

	t.Run("a turn that is interrupted leaves its plan interrupted", func(t *testing.T) {
		s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
		s.start("plan", turnOne)
		s.w.frame(turnStarted(turnOne),
			`{"method":"turn/plan/updated","params":{"threadId":"`+threadID+`","turnId":"`+turnOne+`","explanation":"Read first.","plan":[{"step":"Read","status":"inProgress"},{"step":"Write","status":"later"}]}}`,
			turnCompletedNote(turnOne, "interrupted"))
		evs := s.until("the end of the turn", endedTurn)
		plans := itemsOf(evs, harness.ItemPlan)
		if len(plans) != 2 || plans[0].Text != "Read first." || plans[1].State != harness.ItemInterrupted || plans[1].Steps[1].Status != harness.StepPending {
			t.Fatalf("the plan of the interrupted turn: %+v", plans)
		}
		// An update for the turn that has ended joins no turn.
		s.w.frame(`{"method":"turn/plan/updated","params":{"threadId":"` + threadID + `","turnId":"` + turnOne + `","explanation":null,"plan":[]}}`)
		s.w.quiet(50*time.Millisecond, "a late plan update")
		s.Close()
		if evs := s.rest(); len(itemsOf(evs, harness.ItemPlan)) != 0 || slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil }) {
			t.Fatalf("a late plan update made %s", eventsText(evs))
		}
	})
}

func TestAnIdleCompactGivesOneCompactionItem(t *testing.T) {
	path := filepath.Join("testdata", "compact.ndjson")
	// Codex 0.174.0 sends no thread/compacted for a compaction asked for:
	// the recording brings the contextCompaction item alone, and the item
	// keeps Codex's id, since no notification made one before it.
	tr, err := aitest.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tr.Lines {
		if l.Kind == aitest.Harness && strings.Contains(l.Text, `"method":"`+noteCompacted+`"`) {
			t.Fatalf("line %d of the recording is a %s: %s", l.N, noteCompacted, l.Text)
		}
	}
	evs := playScenario(t, path)
	snaps := itemsOf(evs, harness.ItemCompaction)
	if len(snaps) != 2 || snaps[0].ID != snaps[1].ID || snaps[0].State != harness.ItemRunning || snaps[1].State != harness.ItemDone {
		t.Fatalf("the compaction's snapshots: %+v, want one item running, then done", snaps)
	}
	if id := snaps[0].ID; id != "00000000-0000-4000-8000-000000000008" {
		t.Fatalf("the compaction's id: %s, want the contextCompaction item's", id)
	}
	// The user asked for it, and the turn before took 15593 tokens.
	if c := snaps[1]; c.Trigger != harness.CompactManual || c.Before != 15593 {
		t.Fatalf("the compaction: %+v", c)
	}

	t.Run("thread/compacted before its item", func(t *testing.T) {
		s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
		done := make(chan error, 1)
		go func() { done <- s.Compact(context.Background()) }()
		s.w.answer(s.w.expect(methodCompact), `{}`)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		item := `{"type":"contextCompaction","id":"cc-1"}`
		s.w.frame(turnStarted(turnOne),
			`{"method":"thread/compacted","params":{"threadId":"`+threadID+`","turnId":"`+turnOne+`"}}`,
			itemNotification(noteItemStarted, turnOne, item),
			itemNotification(noteItemCompleted, turnOne, item),
			turnCompletedNote(turnOne, "completed"))
		evs := s.until("the end of the turn", endedTurn)
		snaps := itemsOf(evs, harness.ItemCompaction)
		for _, c := range snaps {
			if c.ID != compactedID(turnOne, 1) || c.State != harness.ItemDone || c.Trigger != harness.CompactManual {
				t.Fatalf("the compaction's snapshots: %+v, want one item, done, manual", snaps)
			}
		}
		if len(snaps) == 0 {
			t.Fatal("no compaction item")
		}
	})

	t.Run("two compactions of Codex's own in one turn", func(t *testing.T) {
		s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
		s.start("a long task", turnOne)
		compacted := `{"method":"thread/compacted","params":{"threadId":"` + threadID + `","turnId":"` + turnOne + `"}}`
		s.w.frame(turnStarted(turnOne),
			itemNotification(noteItemCompleted, turnOne, `{"type":"contextCompaction","id":"cc-1"}`), compacted,
			compacted, itemNotification(noteItemCompleted, turnOne, `{"type":"contextCompaction","id":"cc-2"}`),
			turnCompletedNote(turnOne, "completed"))
		evs := s.until("the end of the turn", endedTurn)
		ids := map[string]harness.CompactTrigger{}
		for _, c := range itemsOf(evs, harness.ItemCompaction) {
			ids[c.ID] = c.Trigger
		}
		want := map[string]harness.CompactTrigger{"cc-1": harness.CompactAuto, compactedID(turnOne, 2): harness.CompactAuto}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("the compaction items: %v, want %v", ids, want)
		}
	})
}

// compactionTriggers returns the last trigger of every compaction item
// among the events, by id.
func compactionTriggers(evs []harness.Event) map[string]harness.CompactTrigger {
	out := map[string]harness.CompactTrigger{}
	for _, c := range itemsOf(evs, harness.ItemCompaction) {
		out[c.ID] = c.Trigger
	}
	return out
}

func TestACompactAskedDuringATurnDoesNotClaimThatTurnsOwnCompaction(t *testing.T) {
	compacted := func(turn, id string) []string {
		return []string{
			itemNotification(noteItemCompleted, turn, `{"type":"contextCompaction","id":"`+id+`"}`),
			`{"method":"thread/compacted","params":{"threadId":"` + threadID + `","turnId":"` + turn + `"}}`,
		}
	}
	// ask calls Compact and returns the request Codex got and the
	// channel of Compact's error.
	ask := func(s *session) (message, chan error) {
		done := make(chan error, 1)
		go func() { done <- s.Compact(context.Background()) }()
		return s.w.expect(methodCompact), done
	}

	t.Run("a Compact Codex refuses", func(t *testing.T) {
		s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
		s.start("a long task", turnOne)
		s.w.frame(turnStarted(turnOne))
		m, done := ask(s)
		// The running turn compacts by itself before Codex answers.
		s.w.frame(compacted(turnOne, "cc-1")...)
		s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"a turn is running"}}`)
		if err := <-done; err == nil {
			t.Fatal("Compact did not fail")
		}
		s.w.frame(turnCompletedNote(turnOne, "completed"))
		evs := s.until("the end of the turn", endedTurn)
		s.start("go on", turnTwo)
		s.w.frame(append([]string{turnStarted(turnTwo)}, append(compacted(turnTwo, "cc-2"), turnCompletedNote(turnTwo, "completed"))...)...)
		evs = append(evs, s.until("the end of the second turn", endedTurn)...)
		// The first was Codex's or the user's, which the driver cannot
		// tell; the second came after the refusal, so it is Codex's.
		want := map[string]harness.CompactTrigger{"cc-1": "", "cc-2": harness.CompactAuto}
		if got := compactionTriggers(evs); !reflect.DeepEqual(got, want) {
			t.Fatalf("the compactions: %v, want %v", got, want)
		}
	})

	t.Run("a Compact Codex accepts and runs after the turn", func(t *testing.T) {
		s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
		s.start("a long task", turnOne)
		s.w.frame(turnStarted(turnOne))
		m, done := ask(s)
		s.w.frame(compacted(turnOne, "cc-1")...)
		s.w.answer(m, `{}`)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		s.w.frame(turnCompletedNote(turnOne, "completed"))
		evs := s.until("the end of the turn", endedTurn)
		// Codex's own turn for the compaction asked for.
		s.w.frame(append([]string{turnStarted(turnTwo)}, append(compacted(turnTwo, "cc-2"), turnCompletedNote(turnTwo, "completed"))...)...)
		evs = append(evs, s.until("the end of the compaction's turn", endedTurn)...)
		want := map[string]harness.CompactTrigger{"cc-1": "", "cc-2": harness.CompactManual}
		if got := compactionTriggers(evs); !reflect.DeepEqual(got, want) {
			t.Fatalf("the compactions: %v, want %v", got, want)
		}
	})
}
