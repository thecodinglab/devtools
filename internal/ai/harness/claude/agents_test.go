package claude

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// The frames of the agent tests, cut to what the driver reads, in the
// shapes of Claude Code 2.1.336 (agents.go, frames.go). Every text and id
// is invented.

const agentInputJSON = `{"description":"List the files","subagent_type":"general-purpose","prompt":"List the files of the project."}`

// agentLaunch is the frames of an Agent call launched in the background:
// its start, its whole input and its async_launched result.
func agentLaunch(msgID, toolID, agentID string) []string {
	return []string{
		toolStart(msgID, toolID, "Agent"),
		toolUse(msgID, toolID, "Agent", agentInputJSON),
		toolResultText(toolID, "Async agent launched successfully.", false,
			fmt.Sprintf(`{"isAsync":true,"status":"async_launched","agentId":%q,"resolvedModel":"claude-haiku-5-5"}`, agentID)),
	}
}

// taskSystem is a system frame of a task with the fields given as JSON.
func taskSystem(subtype, fields string) string {
	return fmt.Sprintf(`{"type":"system","subtype":%q,%s}`, subtype, fields)
}

func textFrame(msgID, text string) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"id":%q,"content":[{"type":"text","text":%q}]},"parent_tool_use_id":null}`, msgID, text)
}

// resultSelf is the result of a turn claude started by itself to take a
// background task's end in.
const resultSelf = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","duration_ms":900,` +
	`"usage":{"input_tokens":3,"output_tokens":5},"result":"The agent is done.","origin":{"kind":"task-notification","producer":"session-task"}}`

// itemEvent returns a test of an event that is a snapshot of the item id
// in the state.
func itemEvent(id string, state harness.ItemState) func(harness.Event) bool {
	return func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == id && ev.Item.State == state }
}

// snapshots returns the snapshots of an item among the events.
func snapshots(evs []harness.Event, id string) []harness.Item {
	var out []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == id {
			out = append(out, *ev.Item)
		}
	}
	return out
}

func TestABackgroundAgentOutlivesItsTurnAndAKillEndsItOnce(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000001")...)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(ref)))
	evs := s.until("the end of the turn", endedTurn)
	card, _ := lastItem(evs, "toolu_a")
	if card.Type != harness.ItemSubagent || card.State != harness.ItemRunning || !card.Run.Background ||
		card.Run.ID != "a0000000000000001" || card.Run.Model != "claude-haiku-5-5" || card.Text != "List the files" || card.Agent != "general-purpose" {
		t.Fatalf("the card of a launched agent after its turn: %+v", card)
	}

	// task_updated names the task alone, which the launch tied to the card.
	s.w.frame(
		taskSystem("task_updated", `"task_id":"a0000000000000001","patch":{"status":"killed"}`),
		taskSystem("task_notification", `"task_id":"a0000000000000001","tool_use_id":"toolu_a","status":"completed","summary":"too late"`),
		taskSystem("task_progress", `"task_id":"a0000000000000001","tool_use_id":"toolu_a","usage":{"total_tokens":9,"tool_uses":9,"duration_ms":9}`),
	)
	ended := s.until("the kill", itemEvent("toolu_a", harness.ItemInterrupted))
	if got := ended[len(ended)-1].Item; got.Result != "" || got.Run.Tokens != 0 {
		t.Fatalf("the killed card: %+v", got)
	}
	// A turn after it shows that the later frames changed nothing.
	ref, _ = s.send("anything else?", harness.Queue)
	s.w.frame(resultOK(string(ref)))
	if evs := s.until("the next turn's end", endedTurn); len(snapshots(evs, "toolu_a")) > 0 {
		t.Fatalf("a frame after the agent's end changed its card: %s", eventsText(evs))
	}
}

func TestAFailedLaunchFailsTheCardAndItsTaskFramesChangeNothing(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(
		toolStart("msg_1", "toolu_a", "Agent"),
		toolUse("msg_1", "toolu_a", "Agent", `{"description":"Nope","subagent_type":"no-such-agent","prompt":"x"}`),
		toolResultText("toolu_a", "Agent type 'no-such-agent' not found.", true, `"Error: Agent type 'no-such-agent' not found."`),
		taskSystem("task_started", `"task_id":"a0000000000000002","tool_use_id":"toolu_a","task_type":"local_agent","is_backgrounded":true`),
		resultOK(string(ref)),
	)
	evs := s.until("the end of the turn", endedTurn)
	snaps := snapshots(evs, "toolu_a")
	last := snaps[len(snaps)-1]
	if last.State != harness.ItemFailed || last.Err != "Agent type 'no-such-agent' not found." || last.Run.ID != "" || last.Run.Background {
		t.Fatalf("a failed launch: %+v", last)
	}
	if snaps[len(snaps)-2].State != harness.ItemRunning {
		t.Fatalf("the failed card changed after its end: %s", eventsText(evs))
	}
}

func TestAFailedAgentFailsWithItsSummaryAndUsage(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000003")...)
	s.w.frame(resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)
	s.w.frame(taskSystem("task_notification",
		`"task_id":"a0000000000000003","tool_use_id":"toolu_a","status":"failed","summary":"The API refused the request.","usage":{"total_tokens":700,"tool_uses":2,"duration_ms":2500}`))
	evs := s.until("the failure", itemEvent("toolu_a", harness.ItemFailed))
	got := evs[len(evs)-1].Item
	if got.Err != "The API refused the request." || got.Run.Tokens != 700 || got.Run.Tools != 2 || got.Duration.Milliseconds() != 2500 {
		t.Fatalf("the failed agent: %+v", got)
	}
}

func TestTheFirstEndOfAnAgentWinsOverItsLaunchResult(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a quick helper", harness.Queue)
	launch := agentLaunch("msg_1", "toolu_a", "a0000000000000004")
	s.w.frame(launch[0], launch[1],
		taskSystem("task_started", `"task_id":"a0000000000000004","tool_use_id":"toolu_a","task_type":"local_agent","is_backgrounded":true`),
		taskSystem("task_notification", `"task_id":"a0000000000000004","tool_use_id":"toolu_a","status":"completed","summary":"Done already."`),
		launch[2],
		resultOK(string(ref)),
	)
	evs := s.until("the end of the turn", endedTurn)
	snaps := snapshots(evs, "toolu_a")
	i := slices.IndexFunc(snaps, func(it harness.Item) bool { return it.State != harness.ItemRunning })
	if i < 0 || snaps[i].State != harness.ItemDone || snaps[i].Result != "Done already." {
		t.Fatalf("the notification did not end the card: %s", eventsText(evs))
	}
	for _, it := range snaps[i:] {
		if it.State != harness.ItemDone || it.Result != "Done already." || it.Run.ID != "a0000000000000004" {
			t.Fatalf("the launch result or the turn's end changed the ended card: %+v", it)
		}
	}
}

func TestTaskFramesOfABashCommandOrAnUnknownTaskChangeNothing(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("run it", harness.Queue)
	s.w.frame(
		toolStart("msg_1", "toolu_b", "Bash"),
		toolUse("msg_1", "toolu_b", "Bash", `{"command":"sleep 1"}`),
		taskSystem("task_started", `"task_id":"b1","tool_use_id":"toolu_b","task_type":"local_bash","is_backgrounded":false,"description":"sleep 1"`),
		taskSystem("task_notification", `"task_id":"b1","tool_use_id":"toolu_b","status":"completed","summary":"sleep 1"`),
		taskSystem("task_progress", `"task_id":"nobody","tool_use_id":"toolu_nobody","usage":{"total_tokens":1,"tool_uses":1,"duration_ms":1}`),
		taskSystem("task_updated", `"task_id":"nobody","patch":{"status":"killed"}`),
		taskSystem("background_tasks_changed", `"tasks":[]`),
		toolResultText("toolu_b", "", false, `{"stdout":"","stderr":"","interrupted":false}`),
		resultOK(string(ref)),
	)
	evs := s.until("the end of the turn", endedTurn)
	snaps := snapshots(evs, "toolu_b")
	if len(snaps) != 3 || snaps[1].State != harness.ItemRunning || snaps[2].State != harness.ItemDone || snaps[2].Type != harness.ItemCommand {
		t.Fatalf("the frames of a Bash task changed its command: %s", eventsText(evs))
	}
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == "toolu_nobody" {
			t.Fatalf("a frame of an unknown task made an item: %+v", ev.Item)
		}
	}
	if c := s.Frames(); c.Unknown != 0 {
		t.Fatalf("task frames counted unknown: %+v", c)
	}
}

// TestATurnClaudeStartsForAnAgentsEndLeavesAPendingMessageAlone plays a
// background agent that ends while a message steered into the turn that
// launched it waits: the result of that turn did not list it, so claude
// runs it later. The turn claude starts by itself for the agent's end
// lists no message (user_message_uuids null): before the result's origin
// was read, its content was taken for the pending message's turn, and its
// result, as a null list, covered that message, which then ran in a turn
// without its ref.
func TestATurnClaudeStartsForAnAgentsEndLeavesAPendingMessageAlone(t *testing.T) {
	s := startWire(t, testDriver())
	first, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000005")...)
	second, _ := s.send("and then tell me a joke", harness.Steer)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(first)))
	s.until("the first turn's end", endedTurn)

	s.w.frame(
		taskSystem("task_notification", `"task_id":"a0000000000000005","tool_use_id":"toolu_a","status":"completed","summary":"Three files."`),
		textFrame("msg_3", "The helper found three files."),
		resultSelf,
	)
	evs := s.until("the end of claude's own turn", endedTurn)
	started := slices.IndexFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted })
	end := evs[len(evs)-1].Turn
	if started < 0 || evs[started].Turn.Ref != "" || end.Ref != "" || len(end.Covers) != 0 || end.Status != harness.TurnOK {
		t.Fatalf("claude's own turn took the pending message: %s", eventsText(evs))
	}
	if msg, _ := lastItem(evs, "msg_3"); msg.Turn != end.ID {
		t.Fatalf("the answer of claude's own turn is in %q, not its turn %q", msg.Turn, end.ID)
	}
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == string(second) {
			t.Fatalf("claude's own turn moved the pending message: %+v", ev.Item)
		}
	}

	// The pending message runs in a turn of its own, which its result ends.
	s.w.frame(lifecycle(second, "started"), textFrame("msg_4", "A joke."), resultOK(string(second)))
	evs = s.until("the pending message's turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != second || end.ID != string(second) || end.Final != "" && end.Final != "A joke." {
		t.Fatalf("the pending message's turn ended %+v", end)
	}
	if u, _ := lastItem(evs, string(second)); u.Turn != string(second) {
		t.Fatalf("the pending message is in the turn %q", u.Turn)
	}
}

// TestATurnClaudeStartsForAnAgentsEndDoesNotEndAQueuedMessagesRef plays
// a queued message the driver writes after the turn that launched a
// background agent, while claude takes the agent's end in first: the
// content of claude's own turn lands in the queued message's turn, but
// its result, which lists no message, does not end the message's ref,
// which ends with the message's own result.
func TestATurnClaudeStartsForAnAgentsEndDoesNotEndAQueuedMessagesRef(t *testing.T) {
	s := startWire(t, testDriver())
	first, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000006")...)
	queued, err := s.Send(t.Context(), harness.Input{Text: "and then tell me a joke", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	s.w.frame(resultOK(string(first)))
	if line := s.w.next(); line["uuid"] != string(queued) {
		t.Fatalf("the queued message was not written after the turn: %v", line)
	}
	s.until("the first turn's end", endedTurn)
	s.w.frame(
		taskSystem("task_notification", `"task_id":"a0000000000000006","tool_use_id":"toolu_a","status":"completed","summary":"Three files."`),
		textFrame("msg_3", "The helper found three files."),
		resultSelf,
	)
	evs := s.until("the end of claude's own turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != "" || len(end.Covers) != 0 {
		t.Fatalf("claude's own result ended the queued message's ref: %+v", end)
	}
	s.w.frame(textFrame("msg_4", "A joke."), resultOK(string(queued)))
	evs = s.until("the queued message's turn", endedTurn)
	end := evs[len(evs)-1].Turn
	if end.Ref != queued || end.Status != harness.TurnOK {
		t.Fatalf("the queued message's turn ended %+v: %s", end, eventsText(evs))
	}
	if started := slices.IndexFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted }); started < 0 || evs[started].Turn.Ref != queued {
		t.Fatalf("the queued message's own turn did not start with its ref: %s", eventsText(evs))
	}
}

func TestAWorkflowCardIsNamedByItsScriptAndThenByItsResult(t *testing.T) {
	for _, tc := range []struct{ script, want string }{
		{"export const meta = {\n  name: 'tidy-docs',\n  phases: [],\n}\n", "tidy-docs"},
		{`export const meta = {"name": "two words", "description": "x"}`, "two words"},
		{"export const meta = {\n  rename: 'not this',\n  name: `ticked`,\n}", "ticked"},
		{"export const meta = { description: 'no name' }\nconst name = 'later'", ""},
		{"const name = 'no meta before it'", ""},
		{"export const meta = { name: 'broken", ""},
	} {
		if got := scriptName(tc.script); got != tc.want {
			t.Errorf("scriptName(%q) = %q, want %q", tc.script, got, tc.want)
		}
	}
	it := toolItem("t", contentBlock{ID: "toolu_w", Name: "Workflow"})
	fillInput(&it, "Workflow", []byte(`{"script":"export const meta = { name: 'from-script' }"}`))
	if it.Type != harness.ItemSubagent || it.Run.Kind != harness.AgentWorkflow || it.Text != "from-script" {
		t.Fatalf("a Workflow call before its result: %+v", it)
	}
	got, launched, task := finishAgent(it, toolResult{ToolUseID: "toolu_w"},
		[]byte(`{"status":"async_launched","taskId":"w1","taskType":"local_workflow","workflowName":"from-result","runId":"wf_1"}`), false)
	if !launched || task != "w1" || got.State != harness.ItemRunning || got.Text != "from-result" || got.Run.ID != "wf_1" || !got.Run.Background {
		t.Fatalf("a Workflow call after its launch: %+v, %v, %q", got, launched, task)
	}
	// A Task call is an agent's too, its title the first line of its
	// prompt when it gives no description.
	old := toolItem("t", contentBlock{ID: "toolu_t", Name: "Task"})
	fillInput(&old, "Task", []byte(`{"subagent_type":"Explore","prompt":"\n  Find the tests.\nThen stop."}`))
	if old.Type != harness.ItemSubagent || old.Run.Kind != harness.AgentTask || old.Text != "Find the tests." || old.Agent != "Explore" {
		t.Fatalf("a Task call: %+v", old)
	}
}

func TestTheLastStepOfAnAgentIsOneBoundedLine(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000007")...)
	s.w.frame(resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)
	long := "Reading\tthe\nfiles " + strings.Repeat("0", 300) + "ü"
	s.w.frame(taskSystem("task_progress", fmt.Sprintf(`"task_id":"a0000000000000007","tool_use_id":"toolu_a","summary":%q`, long)))
	evs := s.until("the progress", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.Run.Last != "" })
	last := evs[len(evs)-1].Item.Run.Last
	if len(last) > harness.MaxAgentLast || last[:18] != "Reading the files " {
		t.Fatalf("the last step is %q (%d bytes)", last, len(last))
	}
}

func TestAnApprovalOfASubagentShowsWhatRunsWhyClaudeAsksAndWhichAgentAsks(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000007")...)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)

	approval := func(id, agentID string) string {
		return `{"type":"control_request","request_id":"` + id + `","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash",` +
			`"input":{"command":"cd /w/sub && git status","description":"Show the status"},"description":"Show the status",` +
			`"decision_reason":"This command changes directory before running a version-control command.",` +
			`"tool_use_id":"toolu_b","agent_id":"` + agentID + `"}}`
	}
	s.w.frame(approval("p-1", "a0000000000000007"))
	evs := s.until("the approval", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Title != "Bash: Show the status" || req.Text != "cd /w/sub && git status" ||
		req.Reason != "This command changes directory before running a version-control command." ||
		!req.Subagent || req.Agent != "toolu_a" {
		t.Fatalf("the approval of the agent: %+v", req)
	}

	// An agent no item holds (one of a workflow, or nested) is the only
	// running agent's.
	s.w.frame(approval("p-2", "a00000000000000ff"))
	evs = s.until("the second approval", func(ev harness.Event) bool { return ev.Request != nil && ev.Request.ID == "p-2" })
	if req := evs[len(evs)-1].Request; !req.Subagent || req.Agent != "toolu_a" {
		t.Fatalf("the approval of a nested agent: %+v", req)
	}
}

func TestAQuestionOfASubagentNamesWhichAgentAsks(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000007")...)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)

	ask := strings.Replace(askFrame, `"requires_user_interaction":true`, `"requires_user_interaction":true,"agent_id":"a0000000000000007"`, 1)
	s.w.frame(ask)
	evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestQuestion || len(req.Questions) != 2 || !req.Subagent || req.Agent != "toolu_a" {
		t.Fatalf("the question of the agent: %+v", req)
	}

	// The session's own question names no agent.
	s.w.frame(strings.Replace(askFrame, `"request_id":"q-1"`, `"request_id":"q-2"`, 1))
	evs = s.until("the second question", func(ev harness.Event) bool { return ev.Request != nil && ev.Request.ID == "q-2" })
	if req := evs[len(evs)-1].Request; req.Subagent || req.Agent != "" {
		t.Fatalf("the session's own question: %+v", req)
	}
}

func TestAnApprovalOfTheSessionsOwnTurnNamesNoAgent(t *testing.T) {
	s := startWire(t, testDriver())
	s.send("look", harness.Queue)
	s.w.frame(`{"type":"control_request","request_id":"p-1","request":{"subtype":"can_use_tool","tool_name":"WebFetch",` +
		`"input":{"url":"https://example.com","prompt":"read it"},"tool_use_id":"toolu_f"}}`)
	evs := s.until("the approval", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Title != "WebFetch" || req.Text != "https://example.com" || req.Reason != "" || req.Subagent || req.Agent != "" {
		t.Fatalf("the approval: %+v", req)
	}
}

// sendMessage is the frames of a SendMessage call that resumes the agent
// agentID, as Claude Code 2.1.332 sends them: the call, and the
// task_started claude sends again for the agent, which names the call;
// awaited is set when the call waits for the agent's end.
func sendMessage(msgID, toolID, agentID string, awaited bool) []string {
	return []string{
		toolStart(msgID, toolID, "SendMessage"),
		toolUse(msgID, toolID, "SendMessage", fmt.Sprintf(`{"to":%q,"message":"Now count the tests too."}`, agentID)),
		taskSystem("task_started", fmt.Sprintf(`"task_id":%q,"tool_use_id":%q,"task_type":"local_agent","is_backgrounded":true,"awaited":%t`,
			agentID, toolID, awaited)),
	}
}

func TestASendMessageThatResumesABackgroundAgentRunsItsCardAgain(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000010")...)
	s.w.frame(resultOK(string(ref)))
	s.until("the first turn's end", endedTurn)
	s.w.frame(
		taskSystem("task_notification", `"task_id":"a0000000000000010","tool_use_id":"toolu_a","status":"completed","summary":"Three files."`),
		textFrame("msg_2", "The helper found three files."),
		resultSelf,
	)
	s.until("the end of claude's own turn", endedTurn)

	ref, _ = s.send("ask it to count the tests", harness.Queue)
	s.w.frame(sendMessage("msg_3", "toolu_s", "a0000000000000010", false)...)
	s.w.frame(
		toolResultText("toolu_s", "Resumed agent. Its final report is not in this message.", false,
			`{"message":"Resumed agent. Its final report is not in this message."}`),
		textFrame("msg_4", "It counts them."),
		resultOK(string(ref)),
	)
	evs := s.until("the resuming turn's end", endedTurn)
	card, _ := lastItem(evs, "toolu_a")
	if card.State != harness.ItemRunning || !card.Run.Background || card.Result != "" || card.Run.ID != "a0000000000000010" ||
		card.Text != "List the files" {
		t.Fatalf("the card of a resumed agent after the turn that resumed it: %+v", card)
	}
	if send, _ := lastItem(evs, "toolu_s"); send.Type == harness.ItemSubagent || send.State != harness.ItemDone {
		t.Fatalf("the SendMessage call: %+v", send)
	}

	// The frames of the run name the SendMessage call; the end comes in a
	// turn of claude's own, as any background agent's.
	s.w.frame(
		taskSystem("task_progress", `"task_id":"a0000000000000010","tool_use_id":"toolu_s","summary":"Counting the tests","usage":{"total_tokens":50,"tool_uses":2,"duration_ms":800}`),
		taskSystem("task_notification", `"task_id":"a0000000000000010","tool_use_id":"toolu_s","status":"completed","summary":"Four tests."`),
		textFrame("msg_5", "The helper counted four tests."),
		resultSelf,
	)
	evs = s.until("the end of claude's own turn", endedTurn)
	snaps := snapshots(evs, "toolu_a")
	if len(snaps) != 2 || snaps[0].State != harness.ItemRunning || snaps[0].Run.Last != "Counting the tests" ||
		snaps[1].State != harness.ItemDone || snaps[1].Result != "Four tests." || snaps[1].Run.Tokens != 50 {
		t.Fatalf("the resumed agent's run: %s", eventsText(evs))
	}
	if end := evs[len(evs)-1].Turn; end.Ref != "" {
		t.Fatalf("claude's own turn ended a message's ref: %+v", end)
	}
}

func TestASendMessageThatWaitsForTheAgentItResumedEndsItsCardWithTheReport(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("run a helper", harness.Queue)
	s.w.frame(
		toolStart("msg_1", "toolu_a", "Agent"),
		toolUse("msg_1", "toolu_a", "Agent", agentInputJSON),
		taskSystem("task_started", `"task_id":"a0000000000000011","tool_use_id":"toolu_a","task_type":"local_agent","is_backgrounded":false`),
		toolResultText("toolu_a", "Three files.", false,
			`{"status":"completed","agentId":"a0000000000000011","content":[{"type":"text","text":"Three files."}],"totalTokens":10,"totalToolUseCount":1,"totalDurationMs":900}`),
		resultOK(string(ref)),
	)
	evs := s.until("the first turn's end", endedTurn)
	if card, _ := lastItem(evs, "toolu_a"); card.State != harness.ItemDone || card.Result != "Three files." {
		t.Fatalf("the card of an agent that ran to its end: %+v", card)
	}

	ref, _ = s.send("ask it to count the tests", harness.Queue)
	s.w.frame(sendMessage("msg_2", "toolu_s", "a0000000000000011", true)...)
	evs = s.until("the card running again", itemEvent("toolu_a", harness.ItemRunning))
	if card := evs[len(evs)-1].Item; card.Result != "" || card.Run.ID != "a0000000000000011" || card.Turn == "" {
		t.Fatalf("the reopened card: %+v", card)
	}
	pending, err := s.Send(t.Context(), harness.Input{Text: "and then tell me a joke", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	s.w.frame(
		taskSystem("task_notification", `"task_id":"a0000000000000011","tool_use_id":"toolu_s","status":"completed","summary":"Four tests."`),
		toolResultText("toolu_s", "Resumed agent. Its final report follows this JSON, framed by the harness.", false,
			`{"message":"Resumed agent. Its final report follows this JSON, framed by the harness.","inlineHandback":{"displayName":"helper","content":[{"type":"text","text":"Four tests, all green."}]}}`),
		textFrame("msg_3", "Four tests."),
		resultOK(string(ref)),
	)
	if line := s.w.next(); line["uuid"] != string(pending) {
		t.Fatalf("the queued message was not written after the turn: %v", line)
	}
	evs = s.until("the resuming turn's end", endedTurn)
	snaps := snapshots(evs, "toolu_a")
	if len(snaps) != 1 || snaps[0].State != harness.ItemDone || snaps[0].Result != "Four tests." {
		t.Fatalf("the waited-for agent's end: %s", eventsText(evs))
	}
	if end := evs[len(evs)-1].Turn; end.Ref != ref {
		t.Fatalf("the resuming turn ended %+v", end)
	}

	// The end of an agent the call waited for starts no turn of claude's
	// own: the queued message runs in its turn.
	s.w.frame(textFrame("msg_4", "A joke."), resultOK(string(pending)))
	evs = s.until("the queued message's turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != pending {
		t.Fatalf("the queued message's turn ended %+v", end)
	}
}

func TestTheReportOfASendMessageThatWaitedEndsTheCardWhenNoFrameDid(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000012")...)
	s.w.frame(
		taskSystem("task_notification", `"task_id":"a0000000000000012","tool_use_id":"toolu_a","status":"stopped"`),
		sendMessage("msg_2", "toolu_s", "a0000000000000012", true)[0],
	)
	s.w.frame(sendMessage("msg_2", "toolu_s", "a0000000000000012", true)[1:]...)
	s.w.frame(
		toolResultText("toolu_s", "Resumed agent a0000000000000012. Result:\n\nFour tests.", false,
			`{"inlineHandback":{"displayName":"helper","content":[{"type":"text","text":"Four tests."}]}}`),
		resultOK(string(ref)),
	)
	evs := s.until("the turn's end", endedTurn)
	snaps := snapshots(evs, "toolu_a")
	var states []harness.ItemState
	for _, it := range snaps {
		states = append(states, it.State)
	}
	last := snaps[len(snaps)-1]
	if !slices.Equal(states[len(states)-3:], []harness.ItemState{harness.ItemInterrupted, harness.ItemRunning, harness.ItemDone}) ||
		last.Result != "Four tests." || last.Run.ID != "a0000000000000012" {
		t.Fatalf("a stopped agent resumed in its own turn: %v %s", states, eventsText(evs))
	}
}

func TestStopAgentSendsStopTaskForTheAgentsTaskAndItsNotificationInterruptsIt(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000001")...)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)

	// No such item, or one that is no agent, asks nothing of claude.
	if err := s.StopAgent(context.Background(), "toolu_none"); !errors.Is(err, harness.ErrNoAgent) {
		t.Fatalf("StopAgent of no item = %v", err)
	}
	s.w.quiet(50*time.Millisecond, "a StopAgent of no agent")

	done := make(chan error, 1)
	go func() { done <- s.StopAgent(context.Background(), "toolu_a") }()
	req := s.w.next()
	if req["type"] != "control_request" || sub(req, "request", "subtype") != "stop_task" || sub(req, "request", "task_id") != "a0000000000000001" {
		t.Fatalf("StopAgent wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `"}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.w.frame(taskSystem("task_notification", `"task_id":"a0000000000000001","tool_use_id":"toolu_a","status":"stopped","summary":"stopped"`))
	s.until("the stop", itemEvent("toolu_a", harness.ItemInterrupted))

	// The agent has ended: a second stop asks nothing of claude.
	if err := s.StopAgent(context.Background(), "toolu_a"); !errors.Is(err, harness.ErrNoAgent) {
		t.Fatalf("StopAgent of an agent that ended = %v", err)
	}
}

func TestStopAgentReturnsClaudesRefusal(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("start a helper", harness.Queue)
	s.w.frame(agentLaunch("msg_1", "toolu_a", "a0000000000000001")...)
	s.w.frame(textFrame("msg_2", "It runs."), resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)
	done := make(chan error, 1)
	go func() { done <- s.StopAgent(context.Background(), "toolu_a") }()
	req := s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"error","request_id":"` + req["request_id"].(string) + `","error":"Unsupported control request subtype: stop_task"}}`)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "stop_task") {
		t.Fatalf("a refused StopAgent = %v", err)
	}
}
