package codex

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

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
			harness.Item{Type: harness.ItemUser, State: harness.ItemDone, Text: "look", Images: 1}},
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
		{"a subagent", `{"type":"collabAgentToolCall","id":"s1","tool":"spawnAgent","status":"inProgress","prompt":"look around","senderThreadId":"t","receiverThreadIds":[],"agentsStates":{}}`, false,
			harness.Item{Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: "spawnAgent", Text: "look around"}},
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
