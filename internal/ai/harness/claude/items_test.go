package claude

import (
	"context"
	"encoding/json"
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
	if line := s.w.next(); sub(line, "response", "response", "behavior") != "deny" {
		t.Fatalf("a declined question is answered %v", line)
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
	if err := s.Answer(ctx, "p-2", harness.Answer{Decision: "deny"}); err != nil {
		t.Fatal(err)
	}
	if line := s.w.next(); sub(line, "response", "response", "behavior") != "deny" {
		t.Fatalf("the deny: %v", line)
	}

	// claude may withdraw a request; it is resolved without an answer.
	s.w.frame(strings.Replace(approval, `"p-1"`, `"p-3"`, 1), `{"type":"control_cancel_request","request_id":"p-3"}`)
	s.until("the withdrawn request's resolution", func(ev harness.Event) bool { return ev.Resolved != nil && ev.Resolved.ID == "p-3" })
	if err := s.Answer(ctx, "p-3", harness.Answer{Decision: "allow"}); err == nil {
		t.Fatal("a withdrawn request is answered")
	}
}
