package claude

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

func TestATurnIsDoneWhenItsUuidIsInAResultNotAtTheNextResult(t *testing.T) {
	s := startWire(t, testDriver())

	// A message steered in while text streams, with no tool call after,
	// is not covered by the running turn's result: it runs as the next
	// turn and is done only at the result that lists it.
	one, _ := s.send("one", harness.Queue)
	two, line := s.send("two", harness.Steer)
	if _, ok := line["priority"]; ok {
		t.Fatalf("a steered message carries a priority: %v", line)
	}
	s.w.frame(resultOK(string(one)))
	evs := s.until("the end of the first turn", endedTurn)
	end := evs[len(evs)-1].Turn
	if end.Ref != one || len(end.Covers) != 0 {
		t.Fatalf("the first result ended %+v, want %s alone", end, one)
	}
	s.w.frame(lifecycle(two, "started"))
	evs = s.until("the start of the second turn", func(ev harness.Event) bool { return ev.Turn != nil })
	if start := evs[len(evs)-1].Turn; start.Phase != harness.TurnStarted || start.Ref != two {
		t.Fatalf("after the first result: %+v, want %s to start", start, two)
	}
	if ev := s.event(); ev.Item == nil || ev.Item.ID != string(two) || ev.Item.Turn != string(two) {
		t.Fatalf("the steered message does not move to its own turn: %+v", ev)
	}
	s.w.frame(resultOK(string(two)))
	evs = s.until("the end of the second turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != two {
		t.Fatalf("the second result ended %+v", end)
	}

	// One result that lists two uuids completes both refs: the second is
	// covered by the turn of the first.
	three, _ := s.send("three", harness.Queue)
	four, _ := s.send("four", harness.Steer)
	s.w.frame(resultOK(string(three), string(four)))
	evs = s.until("the end of the third turn", endedTurn)
	end = evs[len(evs)-1].Turn
	if end.Ref != three || !slices.Equal(end.Covers, []harness.TurnRef{four}) || end.Status != harness.TurnOK {
		t.Fatalf("the result of two uuids ended %+v, want %s covering %s", end, three, four)
	}
	// Nothing is pending: the next message starts a turn at once.
	five, _ := s.send("five", harness.Queue)
	if ev := s.event(); ev.Turn == nil || ev.Turn.Phase != harness.TurnStarted || ev.Turn.Ref != five {
		t.Fatalf("a message after every ref is done: %+v", ev)
	}
}

func TestAQueuedMessageIsNotWrittenBeforeTheRunningTurnsResult(t *testing.T) {
	s := startWire(t, testDriver())
	one, _ := s.send("one", harness.Queue)
	two, err := s.Send(context.Background(), harness.Input{Text: "two"})
	if err != nil || two == "" {
		t.Fatalf("Send of a queued message = %q, %v", two, err)
	}
	three, _ := s.Send(context.Background(), harness.Input{Text: "three"})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")
	s.w.frame(
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"command_lifecycle","command_uuid":"`+string(one)+`","state":"completed"}`,
	)
	s.w.quiet(50*time.Millisecond, "the running turn streams and its message completes before its result")

	// The result ends the turn; only then is the first held message
	// written, as a plain message that starts the next turn.
	s.w.frame(resultOK(string(one)))
	line := s.w.next()
	if line["uuid"] != string(two) || sub(line, "message", "content") != "two" {
		t.Fatalf("after the result the driver wrote %v, want the message %s", line, two)
	}
	if _, ok := line["priority"]; ok {
		t.Fatalf("a held message is written with a priority: %v", line)
	}
	evs := s.until("the start of the held message's turn", func(ev harness.Event) bool {
		return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted && ev.Turn.Ref == two
	})
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool { return endedTurn(ev) && ev.Turn.Ref == one }) {
		t.Fatalf("the held message's turn starts before the running one ended: %s", eventsText(evs))
	}
	s.w.quiet(50*time.Millisecond, "the second held message waits for the next result")

	// An interrupt that cancels the queue drops what is still held.
	done := make(chan error, 1)
	go func() { done <- s.Interrupt(context.Background(), true) }()
	req := s.w.next()
	if sub(req, "request", "subtype") != "interrupt" {
		t.Fatalf("Interrupt wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{"still_queued":[]}}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.w.frame(resultFrameText("error_during_execution", "aborted_streaming", []string{string(two)}))
	s.w.quiet(50*time.Millisecond, "the queue was cancelled with the interrupt, so "+string(three)+" is dropped")
}

func TestAnInterruptEndsTheTurnAsInterruptedAndItsRunningToolToo(t *testing.T) {
	s := startWire(t, testDriver())
	one, _ := s.send("run two tools", harness.Queue)
	s.w.frame(
		toolStart("msg_1", "toolu_bash", "Bash"),
		toolUse("msg_1", "toolu_bash", "Bash", `{"command":"sleep 60"}`),
		toolUse("msg_1", "toolu_read", "Read", `{"file_path":"/w/a"}`),
	)
	s.until("the running command", func(ev harness.Event) bool {
		return ev.Item != nil && ev.Item.ID == "toolu_bash" && ev.Item.Command == "sleep 60"
	})
	done := make(chan error, 1)
	go func() { done <- s.Interrupt(context.Background(), false) }()
	req := s.w.next()
	if req["type"] != "control_request" || sub(req, "request", "subtype") != "interrupt" {
		t.Fatalf("Interrupt wrote %v", req)
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{"still_queued":[]}}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Claude ends the running tool with an error result, sends the
	// synthetic user frame, and ends the turn; the Read got no result.
	s.w.frame(
		toolResultText("toolu_bash", "The user doesn't want to proceed with this tool use.", true, `"User rejected tool use"`),
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]},"parent_tool_use_id":null}`,
		resultFrameText("error_during_execution", "aborted_tools", []string{string(one)}),
	)
	evs := s.until("the end of the turn", endedTurn)
	end := evs[len(evs)-1].Turn
	if end.Status != harness.TurnInterrupted || end.Ref != one {
		t.Fatalf("the interrupted turn ended %+v", end)
	}
	last := map[string]harness.Item{}
	for _, ev := range evs {
		if ev.Item != nil {
			last[ev.Item.ID] = *ev.Item
			if ev.Item.Type == harness.ItemUser && strings.Contains(ev.Item.Text, "interrupted") {
				t.Fatalf("the synthetic user frame became an item: %+v", ev.Item)
			}
		}
	}
	for _, id := range []string{"toolu_bash", "toolu_read"} {
		if last[id].State != harness.ItemInterrupted {
			t.Fatalf("the tool %s ended %s, want interrupted: %+v", id, last[id].State, last[id])
		}
	}

	// Without an interrupt of the driver's, a tool's error result is a
	// failure.
	two, _ := s.send("fail", harness.Queue)
	s.w.frame(
		toolUse("msg_2", "toolu_x", "Bash", `{"command":"false"}`),
		toolResultText("toolu_x", "Exit code 1", true, `"Error: Exit code 1"`),
		resultOK(string(two)),
	)
	evs = s.until("the end of the second turn", endedTurn)
	for _, ev := range evs {
		if ev.Item != nil && ev.Item.ID == "toolu_x" && ev.Item.State != harness.ItemRunning {
			if ev.Item.State != harness.ItemFailed || ev.Item.Err != "Exit code 1" {
				t.Fatalf("a failed command ended %+v", ev.Item)
			}
		}
	}
}

// interruptedTurn runs one turn that an interrupt ends.
func interruptedTurn(t *testing.T, s *session) {
	t.Helper()
	ref, _ := s.send("long", harness.Queue)
	go s.Interrupt(context.Background(), false)
	req := s.w.next()
	s.w.frame(
		`{"type":"control_response","response":{"subtype":"success","request_id":"`+req["request_id"].(string)+`","response":{"still_queued":[]}}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"parent_tool_use_id":null}`,
		resultFrameText("error_during_execution", "aborted_streaming", []string{string(ref)}),
	)
	s.until("the end of the interrupted turn", endedTurn)
}

func noticeOf(evs []harness.Event, code string) *harness.Notice {
	for _, ev := range evs {
		if ev.Notice != nil && ev.Notice.Code == code {
			return ev.Notice
		}
	}
	return nil
}

func TestAnExitCodeOfOneAfterAnInterruptedTurnIsNotACrash(t *testing.T) {
	s := startWire(t, testDriver())
	interruptedTurn(t, s)
	s.w.exitOnEOF(1)
	s.Close()
	if n := noticeOf(s.rest(), NoticeExited); n != nil {
		t.Fatalf("exit code 1 after an interrupted turn is reported: %+v", n)
	}

	// The same exit after a turn that ended well is a crash.
	s = startWire(t, testDriver())
	ref, _ := s.send("hi", harness.Queue)
	s.w.frame(resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)
	s.w.exitOnEOF(1)
	s.Close()
	if n := noticeOf(s.rest(), NoticeExited); n == nil || n.Level != harness.NoticeError || !strings.Contains(n.Text, "exit code 1") {
		t.Fatalf("exit code 1 after a good turn: %+v", n)
	}

	// So is any exit while a turn runs; the turn fails.
	s = startWire(t, testDriver())
	interruptedTurn(t, s)
	s.send("again", harness.Queue)
	s.w.end(1)
	evs := s.rest()
	if n := noticeOf(evs, NoticeExited); n == nil {
		t.Fatalf("an exit during a turn is not reported: %s", eventsText(evs))
	}
	if i := slices.IndexFunc(evs, endedTurn); i < 0 || evs[i].Turn.Status != harness.TurnFailed {
		t.Fatalf("the running turn does not fail: %s", eventsText(evs))
	}

	// And a harness the driver killed did not crash.
	s = startWire(t, testDriver())
	s.kill()
	if n := noticeOf(s.rest(), NoticeExited); n != nil {
		t.Fatalf("a kill is reported as a crash: %+v", n)
	}
}

func TestUnknownFramesAreCountedAndNeverFatal(t *testing.T) {
	d := testDriver()
	d.Debug = true
	s := startWire(t, d)
	s.w.frame(
		`{"type":"system","subtype":"status","status":"requesting"}`,
		`{"type":"system","subtype":"hook_started","hook_id":"h"}`,
		`{"type":"system","subtype":"task_notification","task_id":"t"}`,
		`{"type":"brand_new","payload":[1,2,3]}`,
		`this is not json`,
		`{"type":"control_request","request_id":"r1","request":{"subtype":"mcp_message","server_name":"x","message":{}}}`,
	)
	// A request the driver does not serve is refused, so claude does not
	// wait on it.
	refusal := s.w.next()
	if sub(refusal, "response", "subtype") != "error" || sub(refusal, "response", "request_id") != "r1" {
		t.Fatalf("an unserved request is answered %v", refusal)
	}
	evs := s.until("the bad frame's notice", func(ev harness.Event) bool { return ev.Notice != nil })
	if n := evs[len(evs)-1].Notice; n.Code != harness.NoticeBadFrame || !strings.Contains(n.Text, "this is not json") {
		t.Fatalf("the notice of a bad frame: %+v", n)
	}

	// The session goes on.
	ref, _ := s.send("still there?", harness.Queue)
	s.w.frame(resultOK(string(ref)))
	evs = s.until("the end of the turn", endedTurn)
	if evs[len(evs)-1].Turn.Status != harness.TurnOK {
		t.Fatalf("the turn after unknown frames: %+v", evs[len(evs)-1].Turn)
	}

	c := s.Frames()
	if c.Unknown != 6 {
		t.Fatalf("%d unknown frames counted, want 6: %+v", c.Unknown, c)
	}
	for _, kind := range []string{"system/status", "system/hook_started", "brand_new", "bad", "control_request"} {
		if !slices.ContainsFunc(c.Kinds, func(k harness.KindCount) bool { return k.Kind == kind }) {
			t.Fatalf("the kind %s is not counted: %+v", kind, c.Kinds)
		}
	}
	kept := string(s.UnknownFrames())
	if !strings.Contains(kept, `"brand_new"`) || !strings.Contains(kept, "this is not json") {
		t.Fatalf("under DEVTOOLS_AI_DEBUG the unknown frames are not kept: %q", kept)
	}

	// Without the debug switch they are counted, not kept.
	plain := startWire(t, testDriver())
	plain.w.frame(`{"type":"brand_new"}`)
	ref, _ = plain.send("hi", harness.Queue)
	plain.w.frame(resultOK(string(ref)))
	plain.until("the end of the turn", endedTurn)
	if plain.Frames().Unknown != 1 || plain.UnknownFrames() != nil {
		t.Fatalf("without debug: %+v, kept %q", plain.Frames(), plain.UnknownFrames())
	}
}

func TestStderrIsKeptInABoundedRingAndShownAsADebugNotice(t *testing.T) {
	s := startWire(t, testDriver())
	s.w.stderr("warning: settings.json is not valid JSON\n")
	evs := s.until("the stderr notice", func(ev harness.Event) bool { return ev.Notice != nil })
	n := evs[len(evs)-1].Notice
	if n.Level != harness.NoticeDebug || n.Code != harness.NoticeStderr || n.Text != "warning: settings.json is not valid JSON" {
		t.Fatalf("the stderr notice: %+v", n)
	}

	// More than the ring holds: the newest bytes are kept, and a notice's
	// text is bounded.
	line := strings.Repeat("x", 3000)
	go func() {
		for range 40 {
			s.w.stderr(line + "\n")
		}
		s.w.stderr("the last line\n")
	}()
	for {
		ev := s.event()
		if ev.Notice == nil {
			continue
		}
		if len(ev.Notice.Text) > noticeText+len("…") {
			t.Fatalf("a stderr notice of %d bytes", len(ev.Notice.Text))
		}
		if ev.Notice.Text == "the last line" {
			break
		}
	}
	kept := s.Stderr()
	if len(kept) != harness.StderrRing || !strings.HasSuffix(string(kept), "the last line\n") {
		t.Fatalf("the ring holds %d bytes ending %q", len(kept), kept[max(0, len(kept)-20):])
	}
}
