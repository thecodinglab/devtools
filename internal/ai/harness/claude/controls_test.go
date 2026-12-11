package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
	if ev := s.event(); ev.Item == nil || ev.Item.Images != 1 || ev.Item.Text != "what is this?" || len(ev.Item.ImagePaths) != 1 || ev.Item.ImagePaths[0] != "/w/a.png" {
		t.Fatalf("the user item: %+v", ev)
	}
}

func TestSetModelSendsSetModelAndReportsTheModel(t *testing.T) {
	s := startWire(t, testDriver())
	done := make(chan error, 1)
	go func() { done <- s.SetModel(context.Background(), "sonnet", "") }()
	req := s.w.next()
	if req["type"] != "control_request" || sub(req, "request", "subtype") != "set_model" || sub(req, "request", "model") != "sonnet" {
		t.Fatalf("SetModel wrote %v", req)
	}
	// Claude 2.1.336 answers an alias with the id it resolves it to, and
	// that id, which system/init reports too, is the session's model.
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{"model":"claude-sonnet-5-5"}}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ev := s.event(); ev.Session == nil || ev.Session.Model != "claude-sonnet-5-5" || ev.Session.Effort != "" || s.Info().Model != "claude-sonnet-5-5" {
		t.Fatalf("after SetModel: %+v", ev)
	}
	s.w.quiet(50*time.Millisecond, "SetModel without an effort")

	// An answer that names no model leaves the model asked for.
	go func() { done <- s.SetModel(context.Background(), "opus", "") }()
	req = s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `"}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ev := s.event(); ev.Session == nil || ev.Session.Model != "opus" || s.Info().Model != "opus" {
		t.Fatalf("after a SetModel answered without a model: %+v", ev)
	}

	// A refusal is SetModel's error, and the effort is not sent after it.
	go func() { done <- s.SetModel(context.Background(), "nope", "high") }()
	req = s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"error","request_id":"` + req["request_id"].(string) + `","error":"unknown model nope"}}`)
	if err := <-done; err == nil || s.Info().Model != "opus" || s.Info().Effort != "" {
		t.Fatalf("a refused SetModel = %v, info %+v", err, s.Info())
	}
	s.w.quiet(50*time.Millisecond, "a refused set_model")
}

func TestAnEffortAloneAppliesTheEffortLevelAndAnUnknownOneSendsNothing(t *testing.T) {
	s := startWire(t, testDriver())
	if err := s.SetModel(context.Background(), "opus", "extreme"); err == nil {
		t.Fatal("SetModel took an effort claude does not list")
	}
	s.w.quiet(50*time.Millisecond, "SetModel with an unknown effort")

	done := make(chan error, 1)
	go func() { done <- s.SetModel(context.Background(), "", "low") }()
	req := s.w.next()
	if sub(req, "request", "subtype") != "apply_flag_settings" || sub(req, "request", "settings", "effortLevel") != "low" {
		t.Fatalf("SetModel of an effort alone wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `"}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ev := s.event(); ev.Session == nil || ev.Session.Effort != "low" || ev.Session.Model != "" {
		t.Fatalf("after the effort: %+v", ev)
	}
	// Every level claude 2.1.336 lists is one SetModel takes.
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		if err := checkEffort(level); err != nil {
			t.Error(err)
		}
	}
}

func TestClaudePassesTheEffortOnItsCommandLine(t *testing.T) {
	argv := Argv("claude", harness.Options{Model: "opus", Effort: "xhigh"}, Paths{})
	if i := slices.Index(argv, "--effort"); i < 0 || i+1 >= len(argv) || argv[i+1] != "xhigh" {
		t.Fatalf("argv with an effort: %q", argv)
	}
	for _, o := range []harness.Options{{}, {Model: "opus"}, {Resume: "s"}} {
		if argv := Argv("claude", o, Paths{}); slices.Contains(argv, "--effort") {
			t.Fatalf("argv of %+v holds --effort: %q", o, argv)
		}
	}
	// The session starts with the effort it was given.
	s := startWireWith(t, testDriver(), harness.Options{Cwd: "/w", Effort: "high"})
	if i := slices.Index(s.argv, "--effort"); i < 0 || s.argv[i+1] != "high" || s.Info().Effort != "high" {
		t.Fatalf("a session started with the effort high ran %q, info %+v", s.argv, s.Info())
	}
}

// TestAFailedSuggestionRequestIsAnErrorNotAHang is the claude half; the
// codex package has the other. A control error answering file_suggestions
// is Complete's error, and so is an answer that is not the suggestions.
func TestAFailedSuggestionRequestIsAnErrorNotAHang(t *testing.T) {
	s := startWire(t, testDriver())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		paths []string
		err   error
	}
	done := make(chan result, 1)
	complete := func(prefix string) {
		paths, err := s.Complete(ctx, prefix)
		done <- result{paths, err}
	}
	go complete("src/ma")
	req := s.w.next()
	if sub(req, "request", "subtype") != "file_suggestions" || sub(req, "request", "query") != "src/ma" {
		t.Fatalf("Complete wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"error","request_id":"` + req["request_id"].(string) + `","error":"file_suggestions is not supported in this context"}}`)
	if r := <-done; r.err == nil || !strings.Contains(r.err.Error(), "file_suggestions is not supported") || r.paths != nil {
		t.Fatalf("Complete after a control error = %q, %v", r.paths, r.err)
	}

	go complete("x")
	req = s.w.next()
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{"suggestions":"none"}}}`)
	if r := <-done; r.err == nil {
		t.Fatalf("Complete took suggestions that are a string: %q", r.paths)
	}

	// A claude that ends while a request waits ends the call too.
	go complete("y")
	s.w.next()
	s.w.end(0)
	if r := <-done; !errors.Is(r.err, harness.ErrClosed) {
		t.Fatalf("Complete when claude ended = %v", r.err)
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

func TestCommandsGoInAsMessages(t *testing.T) {
	s := startWire(t, testDriver())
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
