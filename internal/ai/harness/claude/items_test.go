package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// lastItem returns the last snapshot of an item among the events.
func lastItem(evs []harness.Event, id string) (harness.Item, bool) {
	var it harness.Item
	found := false
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == id {
			it, found = *ev.Item, true
		}
	}
	return it, found
}

func TestEditBecomesAFileChangeWithItsHunksAndTheOriginalFileIsDropped(t *testing.T) {
	d := testDriver()
	d.Debug = true // nothing of a known frame may end up in the ring either
	s := startWire(t, d)
	ref, _ := s.send("edit, create and rewrite", harness.Queue)
	const secret = "ORIGINAL-ONLY-LINE"
	s.w.frame(
		toolStart("msg_1", "toolu_edit", "Edit"),
		toolUse("msg_1", "toolu_edit", "Edit", `{"replace_all":false,"file_path":"/w/notes.txt","old_string":"beta","new_string":"BETA"}`),
		toolResultText("toolu_edit", "The file /w/notes.txt has been updated successfully.", false,
			`{"filePath":"/w/notes.txt","oldString":"beta","newString":"BETA","originalFile":"alpha\nbeta\ngamma\n`+secret+`\n",`+
				`"structuredPatch":[{"oldStart":1,"oldLines":3,"newStart":1,"newLines":3,"lines":[" alpha","-beta","+BETA"," gamma"]}],"userModified":false,"replaceAll":false}`),
		toolUse("msg_2", "toolu_new", "Write", `{"file_path":"/w/new.txt","content":"one\ntwo\n"}`),
		toolResultText("toolu_new", "File created successfully at: /w/new.txt", false,
			`{"type":"create","filePath":"/w/new.txt","content":"one\ntwo\n","structuredPatch":[],"originalFile":null,"userModified":false}`),
		toolUse("msg_3", "toolu_over", "Write", `{"file_path":"/w/notes.txt","content":"alpha\n"}`),
		toolResultText("toolu_over", "The file /w/notes.txt has been updated.", false,
			`{"type":"update","filePath":"/w/notes.txt","content":"alpha\n","originalFile":"alpha\nBETA\ngamma\n`+secret+`\n",`+
				`"structuredPatch":[{"oldStart":1,"oldLines":4,"newStart":1,"newLines":1,"lines":[" alpha","-BETA","-gamma","-`+secret+`"]}]}`),
		resultOK(string(ref)),
	)
	evs := s.until("the end of the turn", endedTurn)

	want := map[string]harness.File{
		"toolu_edit": {Path: "/w/notes.txt", Op: harness.FileUpdate, Diff: "@@ -1,3 +1,3 @@\n alpha\n-beta\n+BETA\n gamma\n"},
		"toolu_new":  {Path: "/w/new.txt", Op: harness.FileAdd, Diff: "@@ -0,0 +1,2 @@\n+one\n+two\n"},
		"toolu_over": {Path: "/w/notes.txt", Op: harness.FileUpdate, Diff: "@@ -1,4 +1,1 @@\n alpha\n-BETA\n-gamma\n-" + secret + "\n"},
	}
	for id, f := range want {
		it, ok := lastItem(evs, id)
		if !ok || it.Type != harness.ItemFileChange || it.State != harness.ItemDone || !reflect.DeepEqual(it.Files, []harness.File{f}) {
			t.Fatalf("%s ended %+v, want one file %+v", id, it, f)
		}
	}
	// The whole original file was in the frames; only the hunks that show
	// it removed may carry its last line, and nothing keeps the rest.
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		if ev.Item != nil && ev.Item.ID == "toolu_over" {
			continue
		}
		if strings.Contains(string(b), secret) {
			t.Fatalf("an event carries the original file: %s", b)
		}
	}
	if strings.Contains(string(s.UnknownFrames()), secret) {
		t.Fatal("the unknown-frame ring keeps the original file")
	}
	if strings.Contains(string(s.Stderr()), secret) {
		t.Fatal("the stderr ring keeps the original file")
	}
}

// askFrame is AskUserQuestion's can_use_tool with two questions, the
// second a multi-select.
const askFrame = `{"type":"control_request","request_id":"q-1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","display_name":"AskUserQuestion",` +
	`"input":{"questions":[` +
	`{"question":"Which colour do you prefer?","header":"Colour","options":[{"label":"Red","description":"Choose red."},{"label":"Blue","description":"Choose blue."}],"multiSelect":false},` +
	`{"question":"What goes with it?","header":"Side","options":[{"label":"Tea","description":""},{"label":"Cake","description":""}],"multiSelect":true}` +
	`]},"tool_use_id":"toolu_ask","requires_user_interaction":true}}`

func TestTheQuestionAnswerMapsEachQuestionTextToTheChosenLabel(t *testing.T) {
	s := startWire(t, testDriver())
	s.send("ask me", harness.Queue)
	s.w.frame(askFrame)
	evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestQuestion || req.ID != "q-1" || req.Item != "toolu_ask" || len(req.Questions) != 2 {
		t.Fatalf("the question request: %+v", req)
	}
	q1, q2 := req.Questions[0], req.Questions[1]
	if q1.ID != "Which colour do you prefer?" || q1.Text != q1.ID || q1.Header != "Colour" || q1.Multi || len(q1.Options) != 2 || q1.Options[1].Label != "Blue" {
		t.Fatalf("the first question: %+v", q1)
	}
	if !q2.Multi {
		t.Fatalf("the second question is not multi-select: %+v", q2)
	}

	ctx := context.Background()
	if err := s.Answer(ctx, "q-1", harness.Answer{Answers: map[string][]string{"No such question?": {"x"}}}); err == nil {
		t.Fatal("an answer to a question the request does not ask is taken")
	}
	err := s.Answer(ctx, "q-1", harness.Answer{Answers: map[string][]string{
		q1.ID: {"Blue"},
		q2.ID: {"Tea", "Cake"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	if line["type"] != "control_response" || sub(line, "response", "subtype") != "success" || sub(line, "response", "request_id") != "q-1" {
		t.Fatalf("the answer: %v", line)
	}
	body := line["response"].(map[string]any)["response"].(map[string]any)
	if body["behavior"] != "allow" {
		t.Fatalf("the answer's behaviour: %v", body)
	}
	upd := body["updatedInput"].(map[string]any)
	var asked map[string]any
	if err := json.Unmarshal([]byte(askFrame), &asked); err != nil {
		t.Fatal(err)
	}
	if want := asked["request"].(map[string]any)["input"].(map[string]any)["questions"]; !reflect.DeepEqual(upd["questions"], want) {
		t.Fatalf("updatedInput.questions changed:\n got %v\nwant %v", upd["questions"], want)
	}
	wantAnswers := map[string]any{"Which colour do you prefer?": "Blue", "What goes with it?": "Tea, Cake"}
	if !reflect.DeepEqual(upd["answers"], wantAnswers) {
		t.Fatalf("updatedInput.answers = %v, want %v", upd["answers"], wantAnswers)
	}
	if ev := s.event(); ev.Resolved == nil || ev.Resolved.ID != "q-1" {
		t.Fatalf("after the answer: %+v", ev)
	}
	if err := s.Answer(ctx, "q-1", harness.Answer{Answers: map[string][]string{q1.ID: {"Red"}}}); err == nil {
		t.Fatal("a question is answered twice")
	}

	// An answer with nothing chosen declines the question.
	s.w.frame(strings.Replace(askFrame, `"q-1"`, `"q-2"`, 1))
	s.until("the second question", func(ev harness.Event) bool { return ev.Request != nil })
	if err := s.Answer(ctx, "q-2", harness.Answer{}); err != nil {
		t.Fatal(err)
	}
	if line := s.w.next(); sub(line, "response", "response", "behavior") != "deny" || sub(line, "response", "response", "message") != denyQuestion {
		t.Fatalf("a declined question is answered %v", line)
	}

	// A reason given with the decline goes after the deny's words, on one
	// line.
	s.w.frame(strings.Replace(askFrame, `"q-1"`, `"q-3"`, 1))
	s.until("the third question", func(ev harness.Event) bool { return ev.Request != nil && ev.Request.ID == "q-3" })
	if err := s.Answer(ctx, "q-3", harness.Answer{Message: "  not now,\nlater "}); err != nil {
		t.Fatal(err)
	}
	if line := s.w.next(); sub(line, "response", "response", "message") != denyQuestion+" Their reason: not now, later" {
		t.Fatalf("a question declined with a reason is answered %v", line)
	}
}

func TestAnApprovalDespiteBypassIsShownWithTheHarnessesOptionsAndCounted(t *testing.T) {
	s := startWire(t, testDriver())
	s.send("write a hook", harness.Queue)
	approval := `{"type":"control_request","request_id":"p-1","request":{"subtype":"can_use_tool","tool_name":"Write","display_name":"Write",` +
		`"input":{"file_path":"/w/.git/hooks/pre-commit","content":"exit 0"},"tool_use_id":"toolu_w"}}`
	s.w.frame(approval)
	evs := s.until("the approval", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestApproval || req.ID != "p-1" || req.Title != "Write" || req.Item != "toolu_w" ||
		!slices.Equal(req.Decisions, []string{"allow", "deny"}) || !strings.Contains(req.Text, "pre-commit") {
		t.Fatalf("the approval request: %+v", req)
	}
	if s.Approvals() != 1 {
		t.Fatalf("Approvals = %d, want 1", s.Approvals())
	}
	s.w.quiet(50*time.Millisecond, "an approval is never answered by the driver")

	ctx := context.Background()
	if err := s.Answer(ctx, "p-1", harness.Answer{Decision: "allowAlways"}); err == nil {
		t.Fatal("a decision the request does not offer is taken")
	}
	if err := s.Answer(ctx, "p-1", harness.Answer{Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	body := line["response"].(map[string]any)["response"].(map[string]any)
	if body["behavior"] != "allow" || sub(body, "updatedInput", "file_path") != "/w/.git/hooks/pre-commit" {
		t.Fatalf("the allow: %v", line)
	}

	s.w.frame(strings.Replace(approval, `"p-1"`, `"p-2"`, 1))
	s.until("the second approval", func(ev harness.Event) bool { return ev.Request != nil })
	if s.Approvals() != 2 {
		t.Fatalf("Approvals = %d, want 2", s.Approvals())
	}
	if err := s.Answer(ctx, "p-2", harness.Answer{Decision: "deny", Message: "it is mine"}); err != nil {
		t.Fatal(err)
	}
	if line := s.w.next(); sub(line, "response", "response", "behavior") != "deny" || sub(line, "response", "response", "message") != denyApproval+" Their reason: it is mine" {
		t.Fatalf("the deny: %v", line)
	}

	// claude may withdraw a request; it is resolved without an answer.
	s.w.frame(strings.Replace(approval, `"p-1"`, `"p-3"`, 1), `{"type":"control_cancel_request","request_id":"p-3"}`)
	s.until("the withdrawn request's resolution", func(ev harness.Event) bool { return ev.Resolved != nil && ev.Resolved.ID == "p-3" })
	if err := s.Answer(ctx, "p-3", harness.Answer{Decision: "allow"}); err == nil {
		t.Fatal("a withdrawn request is answered")
	}
}

// planSnapshots returns the snapshots of plan items among the events, in
// their order.
func planSnapshots(evs []harness.Event) []harness.Item {
	var out []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.Type == harness.ItemPlan {
			out = append(out, *ev.Item)
		}
	}
	return out
}

// statuses returns the status of every step.
func statuses(steps []harness.Step) []harness.StepStatus {
	var out []harness.StepStatus
	for _, s := range steps {
		out = append(out, s.Status)
	}
	return out
}

func TestTodoWriteBecomesAPlanItemThatUpdatesInPlace(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "todo-write.ndjson"))
	for _, id := range []string{"toolu_0002", "toolu_0003"} {
		if it, ok := lastItem(evs, id); ok {
			t.Fatalf("the TodoWrite call %s became an item of its own: %+v", id, it)
		}
	}
	plans := planSnapshots(evs)
	if len(plans) == 0 {
		t.Fatal("no plan item")
	}
	turn := plans[0].Turn
	for _, p := range plans {
		if p.ID != planID(turn) || p.Turn != turn {
			t.Fatalf("a plan snapshot of another id or turn: %+v, want the one plan %s", p, planID(turn))
		}
	}
	first, last := plans[0], plans[len(plans)-1]
	want := []harness.StepStatus{harness.StepInProgress, harness.StepPending}
	if first.State != harness.ItemRunning || !slices.Equal(statuses(first.Steps), want) {
		t.Fatalf("the first plan is %+v, want running with %v", first, want)
	}
	if s := first.Steps[0]; s.Text != "Say hello" || s.Active != "Saying hello" {
		t.Fatalf("the step in progress is %+v", s)
	}
	want = []harness.StepStatus{harness.StepCompleted, harness.StepCompleted}
	if last.State != harness.ItemDone || !slices.Equal(statuses(last.Steps), want) {
		t.Fatalf("the last plan is %+v, want done with %v", last, want)
	}
	// Each call's result ends the item it set running.
	var states []harness.ItemState
	for _, p := range plans {
		if len(states) == 0 || states[len(states)-1] != p.State {
			states = append(states, p.State)
		}
	}
	if !slices.Equal(states, []harness.ItemState{harness.ItemRunning, harness.ItemDone, harness.ItemRunning, harness.ItemDone}) {
		t.Fatalf("the plan went through %v", states)
	}

	t.Run("a call claude refuses leaves the steps before it", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("plan it", harness.Queue)
		one := `{"todos":[{"content":"Read","status":"in_progress","activeForm":"Reading"}]}`
		s.w.frame(
			toolStart("msg_1", "toolu_a", todoWrite), toolUse("msg_1", "toolu_a", todoWrite, one),
			toolResultText("toolu_a", "Todos have been modified successfully.", false, `{"oldTodos":[],"newTodos":[]}`),
			toolStart("msg_2", "toolu_b", todoWrite), toolUse("msg_2", "toolu_b", todoWrite, `{"todos":[{"content":"","status":"done"}]}`),
			toolResultText("toolu_b", "InputValidationError: content cannot be empty", true, `"InputValidationError: content cannot be empty"`),
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		ps := planSnapshots(evs)
		last := ps[len(ps)-1]
		if last.State != harness.ItemDone || len(last.Steps) != 1 || last.Steps[0] != (harness.Step{Text: "Read", Status: harness.StepInProgress, Active: "Reading"}) {
			t.Fatalf("after the refused call the plan is %+v", last)
		}
	})

	t.Run("a call an interrupt cuts leaves the plan interrupted", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("plan it", harness.Queue)
		s.w.frame(toolStart("msg_1", "toolu_a", todoWrite),
			toolUse("msg_1", "toolu_a", todoWrite, `{"todos":[{"content":"Read","status":"pending","activeForm":"Reading"}]}`))
		s.until("the plan", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.Type == harness.ItemPlan })
		s.w.frame(resultFrameText("error_during_execution", "aborted_tools", []string{string(ref)}))
		evs := s.until("the end of the turn", endedTurn)
		ps := planSnapshots(evs)
		if len(ps) != 1 || ps[0].State != harness.ItemInterrupted {
			t.Fatalf("the plan at the turn's end: %+v", ps)
		}
	})
}

func TestTwoTodoWritesAtOnceEachCommitOnlyTheirOwnList(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("plan it", harness.Queue)
	todos := func(texts ...string) string {
		var parts []string
		for _, x := range texts {
			parts = append(parts, `{"content":"`+x+`","status":"pending","activeForm":"`+x+`ing"}`)
		}
		return `{"todos":[` + strings.Join(parts, ",") + `]}`
	}
	ok := `{"oldTodos":[],"newTodos":[]}`
	// The checklist P is in place; then claude announces A, which it
	// will refuse, and B before the result of either.
	s.w.frame(
		toolUse("msg_1", "toolu_p", todoWrite, todos("P")),
		toolResultText("toolu_p", "Todos have been modified successfully.", false, ok),
		toolUse("msg_2", "toolu_a", todoWrite, todos("A")),
		toolUse("msg_2", "toolu_b", todoWrite, todos("B1", "B2")),
		toolResultText("toolu_a", "InputValidationError: a todo is not valid", true, `"InputValidationError: a todo is not valid"`),
	)
	evs := s.until("the refusal of A", func(ev harness.Event) bool {
		return ev.Item != nil && ev.Item.Type == harness.ItemPlan && len(ev.Item.Steps) == 2 && ev.Item.State == harness.ItemRunning
	})
	// While B runs, the plan shows B's list, not P.
	if last := planSnapshots(evs); last[len(last)-1].Steps[0].Text != "B1" {
		t.Fatalf("after A's refusal the plan shows %+v", last[len(last)-1].Steps)
	}
	s.w.frame(toolResultText("toolu_b", "Todos have been modified successfully.", false, ok), resultOK(string(ref)))
	evs = s.until("the end of the turn", endedTurn)
	ps := planSnapshots(evs)
	last := ps[len(ps)-1]
	if last.State != harness.ItemDone || len(last.Steps) != 2 || last.Steps[0].Text != "B1" || last.Steps[1].Text != "B2" {
		t.Fatalf("after B's success the plan is %+v, want B's list, done", last)
	}
}

func TestTheTaskToolsMakeALivePlanKeyedByTaskID(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "task-tools.ndjson"))
	for _, id := range []string{"toolu_0002", "toolu_0003", "toolu_0004", "toolu_0005"} {
		if it, ok := lastItem(evs, id); ok {
			t.Fatalf("the task call %s became an item of its own: %+v", id, it)
		}
	}
	plans := planSnapshots(evs)
	if len(plans) == 0 {
		t.Fatal("no plan item")
	}
	last := plans[len(plans)-1]
	// The model gave no activeForm.
	want := []harness.Step{
		{Text: "Say hello", Status: harness.StepCompleted},
		{Text: "Say goodbye", Status: harness.StepPending},
	}
	if last.ID != planID(last.Turn) || last.State != harness.ItemDone || !reflect.DeepEqual(last.Steps, want) {
		t.Fatalf("the last plan is %+v, want done with %+v", last, want)
	}
	// The first task shows as soon as its call's input is whole.
	if first := plans[0]; first.State != harness.ItemRunning || len(first.Steps) != 1 || first.Steps[0].Status != harness.StepPending {
		t.Fatalf("the first plan is %+v", first)
	}

	create := func(id, subject string) []string {
		return []string{
			toolUse("msg_c"+id, "toolu_c"+id, taskCreate, `{"subject":"`+subject+`","description":"`+subject+`"}`),
			toolResultText("toolu_c"+id, "Task #"+id+" created successfully: "+subject, false, `{"task":{"id":"`+id+`","subject":"`+subject+`","description":"`+subject+`"}}`),
		}
	}
	update := func(call, id, status string, success bool) []string {
		text, res := "Updated task #"+id+" status", fmt.Sprintf(`{"success":true,"taskId":%q,"updatedFields":["status"]}`, id)
		if !success {
			text, res = "Task not found", fmt.Sprintf(`{"success":false,"taskId":%q,"updatedFields":[],"error":"Task not found"}`, id)
		}
		return []string{
			toolUse("msg_"+call, "toolu_"+call, taskUpdate, fmt.Sprintf(`{"taskId":%q,"status":%q}`, id, status)),
			toolResultText("toolu_"+call, text, false, res),
		}
	}

	t.Run("the list carries over to the next turn", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("plan it", harness.Queue)
		s.w.frame(append(create("1", "Read"), resultOK(string(ref)))...)
		s.until("the end of the first turn", endedTurn)
		ref2, _ := s.send("go on", harness.Queue)
		s.w.frame(append(update("u1", "1", "completed", true), resultOK(string(ref2)))...)
		evs := s.until("the end of the second turn", endedTurn)
		it, ok := lastItem(evs, planID(string(ref2)))
		if !ok || it.State != harness.ItemDone || len(it.Steps) != 1 || it.Steps[0].Text != "Read" || it.Steps[0].Status != harness.StepCompleted {
			t.Fatalf("the second turn's plan: %+v, %v", it, ok)
		}
	})

	t.Run("an update claude could not apply and a deleted task", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("plan it", harness.Queue)
		frames := append(create("1", "Read"), create("2", "Write")...)
		frames = append(frames, update("u1", "1", "completed", false)...)
		frames = append(frames, update("u2", "2", "deleted", true)...)
		frames = append(frames, update("u3", "9", "completed", true)...)
		s.w.frame(append(frames, resultOK(string(ref)))...)
		evs := s.until("the end of the turn", endedTurn)
		ps := planSnapshots(evs)
		last := ps[len(ps)-1]
		if last.State != harness.ItemDone || !reflect.DeepEqual(last.Steps, []harness.Step{{Text: "Read", Status: harness.StepPending}}) {
			t.Fatalf("the plan is %+v, want task 1 pending alone", last)
		}
	})

	t.Run("a refused TaskCreate fails the session's first plan", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("plan it", harness.Queue)
		s.w.frame(
			toolUse("msg_1", "toolu_c", taskCreate, `{"subject":"Read","description":"Read"}`),
			toolResultText("toolu_c", "TaskCreated hook blocked it", true, `"TaskCreated hook blocked it"`),
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		ps := planSnapshots(evs)
		if len(ps) != 2 || ps[1].State != harness.ItemFailed || ps[1].Err != "TaskCreated hook blocked it" {
			t.Fatalf("the plan's snapshots: %+v, want the task asked for, then failed", ps)
		}
	})

	t.Run("an update of a task the driver never saw shows nothing", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(append(update("u1", "4", "completed", true), resultOK(string(ref)))...)
		evs := s.until("the end of the turn", endedTurn)
		if ps := planSnapshots(evs); len(ps) != 0 {
			t.Fatalf("the plan's snapshots: %+v", ps)
		}
		if _, ok := lastItem(evs, "toolu_u1"); ok {
			t.Fatal("the update became an item of its own")
		}
	})
}

func TestACompactBoundaryBecomesACompactionItem(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "compact.ndjson"))
	var snaps []harness.Item
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.Type == harness.ItemCompaction {
			snaps = append(snaps, *ev.Item)
		}
	}
	// Claude ends the compaction with its status, then writes a
	// system/init and the boundary: the item runs on until the boundary,
	// and is done only once, with its trigger and size.
	if len(snaps) != 2 || snaps[0].ID != snaps[1].ID || snaps[0].State != harness.ItemRunning {
		t.Fatalf("the compaction's snapshots: %+v, want one item running, then done with its boundary", snaps)
	}
	if done := snaps[1]; done.State != harness.ItemDone || done.Trigger != harness.CompactManual || done.Before != 21290 {
		t.Fatalf("the compaction ended %+v, want done, manual, 21290 tokens before", done)
	}

	t.Run("a boundary without a status before it, inside a turn", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"compact_boundary","uuid":"00000000-0000-4000-8000-000000000077","compact_metadata":{"trigger":"auto","pre_tokens":180000}}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		it, ok := lastItem(evs, "00000000-0000-4000-8000-000000000077")
		if !ok || it.Type != harness.ItemCompaction || it.State != harness.ItemDone || it.Trigger != harness.CompactAuto || it.Before != 180000 || it.Turn != string(ref) {
			t.Fatalf("the auto compaction: %+v, %v", it, ok)
		}
	})

	t.Run("an automatic compaction whose status ends it before its boundary", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000080"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"success","uuid":"00000000-0000-4000-8000-000000000081"}`,
			`{"type":"system","subtype":"compact_boundary","uuid":"00000000-0000-4000-8000-000000000082","compact_metadata":{"trigger":"auto","pre_tokens":170000}}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		var ids []string
		for _, ev := range evs {
			if ev.Item != nil && ev.Item.Type == harness.ItemCompaction && !slices.Contains(ids, ev.Item.ID) {
				ids = append(ids, ev.Item.ID)
			}
		}
		it, _ := lastItem(evs, "00000000-0000-4000-8000-000000000080")
		if len(ids) != 1 || it.State != harness.ItemDone || it.Trigger != harness.CompactAuto || it.Before != 170000 {
			t.Fatalf("the compaction items %v end %+v, want one, done, auto, 170000 tokens before", ids, it)
		}
	})

	t.Run("a compaction that succeeds without a boundary before the turn ends", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000083"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"success","uuid":"00000000-0000-4000-8000-000000000084"}`,
			`{"type":"system","subtype":"status","status":null,"uuid":"00000000-0000-4000-8000-000000000085"}`,
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000086"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"success","uuid":"00000000-0000-4000-8000-000000000087"}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		for _, id := range []string{"00000000-0000-4000-8000-000000000083", "00000000-0000-4000-8000-000000000086"} {
			var states []harness.ItemState
			for _, ev := range evs {
				if ev.Item != nil && ev.Item.ID == id {
					states = append(states, ev.Item.State)
				}
			}
			if !slices.Equal(states, []harness.ItemState{harness.ItemRunning, harness.ItemDone}) {
				t.Fatalf("the compaction %s went %v, want running, then done", id, states)
			}
		}
	})

	t.Run("a compaction claude skips, then one that runs", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000090"}`,
			// A PreCompact hook blocked it: the status ends without a result.
			`{"type":"system","subtype":"status","status":null,"uuid":"00000000-0000-4000-8000-000000000091"}`,
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000092"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"success","uuid":"00000000-0000-4000-8000-000000000093"}`,
			`{"type":"system","subtype":"compact_boundary","uuid":"00000000-0000-4000-8000-000000000094","compact_metadata":{"trigger":"auto","pre_tokens":160000}}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		skipped, ok := lastItem(evs, "00000000-0000-4000-8000-000000000090")
		if !ok || skipped.State != harness.ItemDeclined || skipped.Trigger != "" {
			t.Fatalf("the skipped compaction: %+v, %v", skipped, ok)
		}
		done, ok := lastItem(evs, "00000000-0000-4000-8000-000000000092")
		if !ok || done.State != harness.ItemDone || done.Trigger != harness.CompactAuto || done.Before != 160000 {
			t.Fatalf("the compaction after it: %+v, %v", done, ok)
		}
	})

	t.Run("a compaction that fails", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("/compact", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000078"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"Not enough messages to compact.","uuid":"00000000-0000-4000-8000-000000000079"}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		it, ok := lastItem(evs, "00000000-0000-4000-8000-000000000078")
		if !ok || it.State != harness.ItemFailed || it.Err != "Not enough messages to compact." {
			t.Fatalf("the failed compaction: %+v, %v", it, ok)
		}
	})
}

// A /compact in a new session (recorded live): claude refuses with
// compact_result failed, then repeats the error as a synthetic assistant
// message and as the result's text. The failed compaction item tells it
// once; the repeats are no agent item and no final text.
func TestARefusedCompactionShowsOnce(t *testing.T) {
	evs := playScenario(t, filepath.Join("testdata", "compact-not-enough.ndjson"))
	var failed int
	var end *harness.Turn
	for _, ev := range evs {
		switch {
		case ev.Item != nil && ev.Item.Type == harness.ItemAgent:
			t.Fatalf("the refusal became an agent item: %+v", *ev.Item)
		case ev.Item != nil && ev.Item.Type == harness.ItemCompaction && ev.Item.State == harness.ItemFailed:
			failed++
			if ev.Item.Err != "Not enough messages to compact." {
				t.Fatalf("the failed compaction: %+v", *ev.Item)
			}
		case ev.Turn != nil && ev.Turn.Phase == harness.TurnEnded:
			end = ev.Turn
		}
	}
	if failed != 1 {
		t.Fatalf("%d failed compaction snapshots, want 1", failed)
	}
	// The /compact asked for failed, and its turn says so to a caller that
	// sees only the turn's outcome.
	if end == nil || end.Status != harness.TurnFailed || end.Err != "Not enough messages to compact." || end.Final != "" {
		t.Fatalf("the turn ended %+v, want failed with the refusal and without a final text", end)
	}

	t.Run("a prompt whose automatic compaction fails still ends ok", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("go on", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000093"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"Conversation too long.","uuid":"00000000-0000-4000-8000-000000000094"}`,
			`{"type":"assistant","message":{"id":"msg_1","model":"claude-haiku-5-5","content":[{"type":"text","text":"done"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","user_message_uuids":["`+string(ref)+`"],`+
				`"duration_ms":1200,"total_cost_usd":0.01,"usage":{"input_tokens":3,"output_tokens":5},"result":"done"}`,
		)
		evs := s.until("the end of the turn", endedTurn)
		if end := evs[len(evs)-1].Turn; end.Status != harness.TurnOK || end.Err != "" || end.Final != "done" {
			t.Fatalf("the prompt's turn ended %+v, want ok with its answer", end)
		}
	})

	t.Run("a synthetic message with other text stays an agent item", func(t *testing.T) {
		s := startWire(t, testDriver())
		ref, _ := s.send("/compact", harness.Queue)
		s.w.frame(
			`{"type":"system","subtype":"status","status":"compacting","uuid":"00000000-0000-4000-8000-000000000090"}`,
			`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"Not enough messages to compact.","uuid":"00000000-0000-4000-8000-000000000091"}`,
			`{"type":"assistant","message":{"id":"00000000-0000-4000-8000-000000000092","model":"<synthetic>","content":[{"type":"text","text":"API Error: 500"}]}}`,
			resultOK(string(ref)),
		)
		evs := s.until("the end of the turn", endedTurn)
		if it, ok := lastItem(evs, "00000000-0000-4000-8000-000000000092"); !ok || it.Type != harness.ItemAgent || it.Text != "API Error: 500" {
			t.Fatalf("the synthetic message: %+v, %v", it, ok)
		}
	})
}
