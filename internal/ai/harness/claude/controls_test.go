package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func TestAHeartbeatUpdatesOnlyTheElapsedTimeOfTheRunningTool(t *testing.T) {
	s := startWire(t, testDriver())
	ref, _ := s.send("call the slow tool", harness.Queue)
	s.w.frame(
		toolUse("msg_1", "toolu_mcp", "mcp__p0__probe", `{"sleep_s":130}`),
		// As claude sends it for an MCP call: a heartbeat id of its own,
		// the call's id as the parent.
		`{"type":"tool_progress","tool_use_id":"toolu_mcp-heartbeat-0","tool_name":"mcp__p0__probe","parent_tool_use_id":"toolu_mcp","elapsed_time_seconds":30,"heartbeat":true}`,
	)
	evs := s.until("the heartbeat", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.Duration != 0 })
	it := evs[len(evs)-1].Item
	if it.ID != "toolu_mcp" || it.Duration != 30*time.Second || it.State != harness.ItemRunning ||
		it.Type != harness.ItemMCP || it.Server != "p0" || it.Tool != "probe" || it.Input != `{"sleep_s":130}` {
		t.Fatalf("after the heartbeat: %+v", it)
	}
	// An MCP error is a plain string.
	s.w.frame(
		toolResultText("toolu_mcp", `MCP server "p0" tool "probe" timed out after 5s`, true, `"Error: MCP server \"p0\" tool \"probe\" timed out after 5s"`),
		resultOK(string(ref)),
	)
	evs = s.until("the end of the turn", endedTurn)
	if it, _ := lastItem(evs, "toolu_mcp"); it.State != harness.ItemFailed || it.Err != `MCP server "p0" tool "probe" timed out after 5s` || it.Result != "" {
		t.Fatalf("the failed MCP call: %+v", it)
	}
	// Every item had its own events: the heartbeat made none.
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == "toolu_mcp-heartbeat-0" {
			t.Fatalf("a heartbeat became an item: %+v", ev.Item)
		}
	}
}

func TestImagesGoInAsBase64BlocksBeforeTheText(t *testing.T) {
	s := startWire(t, testDriver())
	png := []byte{0x89, 'P', 'N', 'G'}
	ref, err := s.Send(context.Background(), harness.Input{
		Text:   "what is this?",
		Images: []harness.Image{{Path: "/w/a.png", MediaType: "image/png", Data: png}},
	})
	if err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	blocks, _ := line["message"].(map[string]any)["content"].([]any)
	if line["uuid"] != string(ref) || len(blocks) != 2 {
		t.Fatalf("a message with an image: %v", line)
	}
	img := blocks[0].(map[string]any)
	src := img["source"].(map[string]any)
	if img["type"] != "image" || src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("the image block: %v", img)
	}
	if txt := blocks[1].(map[string]any); txt["type"] != "text" || txt["text"] != "what is this?" {
		t.Fatalf("the text block: %v", txt)
	}
	s.event() // the turn
	if ev := s.event(); ev.Item == nil || ev.Item.Images != 1 || ev.Item.Text != "what is this?" {
		t.Fatalf("the user item: %+v", ev)
	}
}

func TestSetModelSendsSetModelAndReportsTheModel(t *testing.T) {
	s := startWire(t, testDriver())
	done := make(chan error, 1)
	go func() { done <- s.SetModel(context.Background(), "sonnet", "high") }()
	req := s.w.next()
	if req["type"] != "control_request" || sub(req, "request", "subtype") != "set_model" || sub(req, "request", "model") != "sonnet" {
		t.Fatalf("SetModel wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{}}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ev := s.event(); ev.Session == nil || ev.Session.Model != "sonnet" || s.Info().Model != "sonnet" {
		t.Fatalf("after SetModel: %+v", ev)
	}

	// A refusal is SetModel's error.
	go func() { done <- s.SetModel(context.Background(), "nope", "") }()
	req = s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"error","request_id":"` + req["request_id"].(string) + `","error":"unknown model nope"}}`)
	if err := <-done; err == nil || s.Info().Model != "sonnet" {
		t.Fatalf("a refused SetModel = %v, model %q", err, s.Info().Model)
	}
}

func TestAnElicitationIsShownAndAnsweredWithItsAction(t *testing.T) {
	s := startWire(t, testDriver())
	s.w.frame(`{"type":"control_request","request_id":"e-1","request":{"subtype":"elicitation","mcp_server_name":"devtools","message":"Which branch?","requested_schema":{"type":"object","properties":{"branch":{"type":"string"}}}}}`)
	evs := s.until("the elicitation", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestElicitation || req.Title != "devtools" || req.Text != "Which branch?" ||
		!slices.Equal(req.Decisions, []string{"accept", "decline", "cancel"}) || req.Schema == "" {
		t.Fatalf("the elicitation: %+v", req)
	}
	if err := s.Answer(context.Background(), "e-1", harness.Answer{Decision: "accept", Content: json.RawMessage(`{"branch":"main"}`)}); err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	if sub(line, "response", "response", "action") != "accept" || sub(line, "response", "response", "content", "branch") != "main" {
		t.Fatalf("the answer: %v", line)
	}
}

func TestCompleteIsNotServedAndCommandsGoInAsMessages(t *testing.T) {
	s := startWire(t, testDriver())
	if _, err := s.Complete(context.Background(), "src/"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Complete = %v", err)
	}
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if line := s.w.next(); sub(line, "message", "content") != "/compact" {
		t.Fatalf("Compact wrote %v", line)
	}
	if _, err := s.Send(context.Background(), harness.Input{Text: "x", Delivery: "later"}); err == nil {
		t.Fatal("an unknown delivery is taken")
	}
}

func TestAClosedSessionRefusesEveryCall(t *testing.T) {
	s := startWire(t, testDriver())
	s.w.exitOnEOF(0)
	s.Close()
	s.rest()
	ctx := context.Background()
	if _, err := s.Send(ctx, harness.Input{Text: "hi"}); !errors.Is(err, harness.ErrClosed) {
		t.Fatalf("Send after Close = %v", err)
	}
	if err := s.Interrupt(ctx, true); !errors.Is(err, harness.ErrClosed) {
		t.Fatalf("Interrupt after Close = %v", err)
	}
	if err := s.SetModel(ctx, "haiku", ""); !errors.Is(err, harness.ErrClosed) {
		t.Fatalf("SetModel after Close = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("a second Close = %v", err)
	}
}
