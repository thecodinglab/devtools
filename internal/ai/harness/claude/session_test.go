package claude

import (
	"context"
	"encoding/json"
	"fmt"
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
	// The message dropped is named by a debug notice, for the host to end
	// its turn.
	evs = s.until("the notice of the dropped message", func(ev harness.Event) bool { return ev.Notice != nil })
	if n := evs[len(evs)-1].Notice; n.Code != harness.NoticeDropped || n.Level != harness.NoticeDebug || n.Ref != three {
		t.Fatalf("the notice of the dropped message is %+v, want the ref %s", n, three)
	}
	s.w.frame(resultFrameText("error_during_execution", "aborted_streaming", []string{string(two)}))
	s.w.quiet(50*time.Millisecond, "the queue was cancelled with the interrupt, so "+string(three)+" is dropped")
}

func TestTheResultTextOfATurnThatEndedOkIsItsFinal(t *testing.T) {
	s := startWire(t, testDriver())
	one, _ := s.send("ping", harness.Queue)
	// The result alone, without an assistant frame or a stream before it.
	s.w.frame(strings.Replace(resultOK(string(one)), `"result":""`, `"result":"pong"`, 1))
	evs := s.until("the end of the turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != one || end.Status != harness.TurnOK || end.Final != "pong" {
		t.Fatalf("the turn ended %+v, want ok with the final pong", end)
	}

	// The text of a result that is not a success is its error, not a
	// final; one longer than harness.TurnFinalMax is cut.
	two, _ := s.send("again", harness.Queue)
	s.w.frame(strings.Replace(resultFrameText("error_during_execution", "completed", []string{string(two)}), `"result":""`, `"result":"it broke"`, 1))
	evs = s.until("the end of the failed turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Status != harness.TurnFailed || end.Final != "" || end.Err != "it broke" {
		t.Fatalf("the failed turn ended %+v", end)
	}
	three, _ := s.send("a lot", harness.Queue)
	long := strings.Repeat("ü", harness.TurnFinalMax) // twice the bound in bytes
	s.w.frame(strings.Replace(resultOK(string(three)), `"result":""`, `"result":"`+long+`"`, 1))
	evs = s.until("the end of the long turn", endedTurn)
	if f := evs[len(evs)-1].Turn.Final; len(f) != harness.TurnFinalMax || !strings.HasPrefix(long, f) {
		t.Fatalf("the long final keeps %d bytes", len(f))
	}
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

func TestAnExitCodeOfOneAfterAnInterruptedOrFailedTurnIsNotACrash(t *testing.T) {
	s := startWire(t, testDriver())
	interruptedTurn(t, s)
	s.w.exitOnEOF(1)
	s.Close()
	if n := noticeOf(s.rest(), NoticeExited); n != nil {
		t.Fatalf("exit code 1 after an interrupted turn is reported: %+v", n)
	}

	// So is the same exit after a turn an API error failed.
	s = startWire(t, testDriver())
	ref, _ := s.send("hi", harness.Queue)
	s.w.frame(`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","user_message_uuids":["` + string(ref) + `"],` +
		`"duration_ms":1200,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"result":"API Error: 529 Overloaded."}`)
	s.until("the end of the failed turn", endedTurn)
	s.w.exitOnEOF(1)
	s.Close()
	if n := noticeOf(s.rest(), NoticeExited); n != nil {
		t.Fatalf("exit code 1 after a failed turn is reported: %+v", n)
	}

	// But claude exiting by itself, while the driver keeps stdin open, is
	// a crash, whatever the last turn was.
	s = startWire(t, testDriver())
	ref, _ = s.send("hi", harness.Queue)
	s.w.frame(`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","user_message_uuids":["` + string(ref) + `"],` +
		`"duration_ms":1200,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"result":"API Error: 529 Overloaded."}`)
	s.until("the end of the failed turn", endedTurn)
	s.w.end(1)
	if n := noticeOf(s.rest(), NoticeExited); n == nil || n.Level != harness.NoticeError || !strings.Contains(n.Text, "exit code 1") {
		t.Fatalf("exit code 1 of its own after a failed turn: %+v", n)
	}
	s = startWire(t, testDriver())
	interruptedTurn(t, s)
	s.w.end(1)
	if n := noticeOf(s.rest(), NoticeExited); n == nil || n.Level != harness.NoticeError || !strings.Contains(n.Text, "exit code 1") {
		t.Fatalf("exit code 1 of its own after an interrupted turn: %+v", n)
	}

	// The same exit after a turn that ended well is a crash.
	s = startWire(t, testDriver())
	ref, _ = s.send("hi", harness.Queue)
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
	if i := slices.IndexFunc(evs, endedTurn); i < 0 || evs[i].Turn.Status != harness.TurnFailed || !evs[i].Turn.Exited {
		t.Fatalf("the running turn does not fail as one the exit ended: %s", eventsText(evs))
	}

	// And a harness the driver killed did not crash.
	s = startWire(t, testDriver())
	s.kill()
	if n := noticeOf(s.rest(), NoticeExited); n != nil {
		t.Fatalf("a kill is reported as a crash: %+v", n)
	}

	// Nor one the host had killed during a turn (harness.Killer): the
	// turn ends as one the exit cut short, with no exited notice.
	s = startWire(t, testDriver())
	s.send("long", harness.Queue)
	if err := s.Session.Kill(); err != nil {
		t.Fatal(err)
	}
	evs = s.rest()
	if n := noticeOf(evs, NoticeExited); n != nil {
		t.Fatalf("a kill during a turn is reported as a crash: %+v", n)
	}
	if i := slices.IndexFunc(evs, endedTurn); i < 0 || !evs[i].Turn.Exited {
		t.Fatalf("the killed turn does not end as one the exit cut short: %s", eventsText(evs))
	}
}

func TestUnknownFramesAreCountedAndNeverFatal(t *testing.T) {
	d := testDriver()
	d.Debug = true
	s := startWire(t, d)
	s.w.frame(
		`{"type":"system","subtype":"status","status":"requesting"}`,
		`{"type":"system","subtype":"hook_started","hook_id":"h"}`,
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":50}`,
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

func TestCommandsChangedReplacesTheCommandsOfTheSessionInfo(t *testing.T) {
	s := startWire(t, testDriver())
	// The same list as the answer to initialize: nothing to tell.
	same := `{"type":"system","subtype":"commands_changed","commands":[{"name":"compact","description":"Clear history but keep a summary","argumentHint":"<instructions>"}]}`
	// A whole new list, as claude sends it once an MCP server has added
	// its prompts.
	grown := `{"type":"system","subtype":"commands_changed","commands":[{"name":"compact","description":"Clear history but keep a summary","argumentHint":"<instructions>","builtin":true},` +
		`{"name":"review","description":"Review the diff","argumentHint":""},{"name":"rea:trace (MCP)","description":"Trace a call","aliases":["t"]}]}`
	s.w.frame(same, grown)
	evs := s.until("the session's new commands", func(ev harness.Event) bool { return ev.Session != nil })
	if n := len(evs); n != 1 {
		t.Fatalf("%d events before the session's, want none: %s", n-1, eventsText(evs))
	}
	want := []harness.Command{
		{Name: "compact", Description: "Clear history but keep a summary", Args: "<instructions>"},
		{Name: "review", Description: "Review the diff"},
		{Name: "rea:trace (MCP)", Description: "Trace a call"},
	}
	if got := evs[0].Session.Commands; !slices.Equal(got, want) {
		t.Fatalf("the commands are %+v, want %+v", got, want)
	}
	if got := s.Info().Commands; !slices.Equal(got, want) {
		t.Fatalf("Info holds the commands %+v, want %+v", got, want)
	}
	if evs[0].Session.Version != TestedVersion || evs[0].Session.Pid != 4243 {
		t.Fatalf("the session event lost the rest of the info: %+v", evs[0].Session)
	}
	if c := s.Frames(); c.Unknown != 0 {
		t.Fatalf("commands_changed is counted unknown: %+v", c)
	}
}

func TestAnOversizedCommandsChangedIsCutToTheBoundsOfTheSessionInfo(t *testing.T) {
	s := startWire(t, testDriver())
	// More commands than a driver keeps, each of fields longer than its
	// bounds and spelled in six bytes by JSON: some 9 MiB of a line,
	// within claude's line limit but more than a message of the wire.
	var b strings.Builder
	b.WriteString(`{"type":"system","subtype":"commands_changed","commands":[`)
	for i := range 2 * harness.MaxCommands {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"name":"c%d%s","description":"%s","argumentHint":"<%s>"}`,
			i, strings.Repeat(`\u0001`, 200), strings.Repeat("<", 8000), strings.Repeat(`\u0001`, 200))
	}
	b.WriteString(`]}`)
	s.w.frame(b.String())
	evs := s.until("the session's new commands", func(ev harness.Event) bool { return ev.Session != nil })
	cs := evs[len(evs)-1].Session.Commands
	if len(cs) != harness.MaxCommands || cs[0].Name[:2] != "c0" || !strings.HasPrefix(cs[len(cs)-1].Name, fmt.Sprintf("c%d", harness.MaxCommands-1)) {
		t.Fatalf("the session keeps %d commands, want the first %d", len(cs), harness.MaxCommands)
	}
	for _, c := range cs {
		if len(c.Name) > harness.MaxCommandName || len(c.Args) > harness.MaxCommandArgs || len(c.Description) > harness.MaxCommandDesc {
			t.Fatalf("a command is not cut to the bounds: %d, %d and %d bytes", len(c.Name), len(c.Args), len(c.Description))
		}
	}
	info := s.Info()
	j, err := json.Marshal(info.Commands)
	if err != nil {
		t.Fatal(err)
	}
	if len(j) > harness.MaxCommandsJSON {
		t.Fatalf("the commands of the session info take %d bytes of JSON, more than the bound of %d", len(j), harness.MaxCommandsJSON)
	}
	if !slices.Equal(info.Commands, cs) {
		t.Fatal("Info holds other commands than the session event")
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

func TestTheCatchUpGoesBeforeTheFirstMessageOnly(t *testing.T) {
	since := []harness.Item{
		{Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Rename internal/foo.go to internal/bar.go."},
		{Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Renamed."},
	}
	o := harness.Options{Cwd: "/w", Resume: "00000000-0000-4000-8000-000000000004", CatchUp: since, From: harness.Codex}
	s := startWireWith(t, testDriver(), o)
	defer s.end()
	block := harness.RenderCatchUp(since, harness.Codex, 0)

	// A Send that fails before its message is written keeps the block.
	if _, err := s.Send(context.Background(), harness.Input{}); err == nil {
		t.Fatal("an empty message was sent")
	}
	if _, err := s.Send(context.Background(), harness.Input{Text: "x", Delivery: "later"}); err == nil {
		t.Fatal("a message of an unknown delivery was sent")
	}
	s.w.quiet(50*time.Millisecond, "the failed Sends write nothing")

	ref, err := s.Send(context.Background(), harness.Input{Text: "What did you rename?"})
	if err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	text := sub(line, "message", "content")
	if text != harness.PrependCatchUp(block, "What did you rename?") || !strings.HasSuffix(text, "\n\nWhat did you rename?") {
		t.Fatalf("the first message is\n%s", text)
	}
	if strings.Contains(strings.Join(s.argv, " "), "Rename") {
		t.Errorf("the catch-up is on argv: %q", s.argv)
	}
	evs := s.until("the user item", func(ev harness.Event) bool { return ev.Item != nil })
	if it := evs[len(evs)-1].Item; it.Type != harness.ItemUser || it.Text != "What did you rename?" {
		t.Fatalf("the user item shows %+v, not the user's own text", it)
	}
	s.w.frame(resultOK(string(ref)))
	s.until("the end of the turn", endedTurn)

	_, line = s.send("And then?", harness.Queue)
	if c := sub(line, "message", "content"); c != "And then?" {
		t.Fatalf("the second message carries the catch-up again: %q", c)
	}
}

func TestASlashCommandLeavesTheCatchUpForTheNextMessage(t *testing.T) {
	since := []harness.Item{
		{Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Rename internal/foo.go to internal/bar.go."},
		{Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Renamed."},
	}
	o := harness.Options{Cwd: "/w", Resume: "00000000-0000-4000-8000-000000000004", CatchUp: since, From: harness.Codex}
	s := startWireWith(t, testDriver(), o)
	defer s.end()
	block := harness.RenderCatchUp(since, harness.Codex, 0)

	// Compact right after the resume: claude must get /compact at the
	// start of the text, or it runs it as a prompt.
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	line := s.w.next()
	if c := sub(line, "message", "content"); c != "/compact" {
		t.Fatalf("the command is sent as\n%s", c)
	}
	s.w.frame(resultOK(line["uuid"].(string)))
	s.until("the end of the command's turn", endedTurn)

	if _, err := s.Send(context.Background(), harness.Input{Text: "What did you rename?"}); err != nil {
		t.Fatal(err)
	}
	line = s.w.next()
	if c := sub(line, "message", "content"); c != harness.PrependCatchUp(block, "What did you rename?") {
		t.Fatalf("the first message after the command is\n%s", c)
	}
}

func TestAnInjectedMCPServerThatDidNotStartIsToldOncePerState(t *testing.T) {
	devtools := harness.MCPServer{Name: "devtools", Command: "/bin/devtools", Args: []string{"ai", "mcp"}}
	s := startWireWith(t, testDriver(), harness.Options{Cwd: "/w", MCP: []harness.MCPServer{devtools}, Files: &memFiles{}})
	defer s.end()
	init := func(servers string) string {
		return `{"type":"system","subtype":"init","cwd":"/w","session_id":"s1","model":"haiku","mcp_servers":` + servers + `}`
	}
	// system/init comes with every turn: the user's own server that failed
	// is claude's to tell, and the devtools server is told once while it
	// stays failed, and again when it fails anew after it came up.
	var told []string
	for _, servers := range []string{
		`[{"name":"devtools","status":"pending"},{"name":"mine","status":"failed"}]`,
		`[{"name":"devtools","status":"failed"},{"name":"mine","status":"failed"}]`,
		`[{"name":"devtools","status":"failed"}]`,
		`[{"name":"devtools","status":"connected"}]`,
		`[{"name":"devtools","status":"needs-auth"}]`,
	} {
		ref, _ := s.send("hi", harness.Queue)
		s.w.frame(init(servers), resultOK(string(ref)))
		for _, ev := range s.until("the end of the turn", endedTurn) {
			if n := ev.Notice; n != nil && n.Code == harness.NoticeMCPFailed {
				if n.Level != harness.NoticeWarn {
					t.Fatalf("the notice is %+v, not a warning", n)
				}
				told = append(told, n.Text)
			}
		}
	}
	if !slices.Equal(told, []string{"failed", "needs-auth"}) {
		t.Fatalf("the notices of the devtools server say %q", told)
	}
}

func TestACommandHeldDuringATurnIsWithdrawnMarkedAsTheCommandItIs(t *testing.T) {
	s := startWire(t, testDriver())
	ctx := context.Background()
	s.send("one", harness.Queue)
	if err := s.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Command(ctx, "review", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, harness.Input{Text: "/typed"}); err != nil {
		t.Fatal(err)
	}
	s.w.quiet(50*time.Millisecond, "three messages are queued during a turn")
	held, err := s.Withdraw()
	if err != nil || len(held) != 3 {
		t.Fatalf("Withdraw = %+v, %v", held, err)
	}
	// A slash command the user typed is a message as sent: only Command
	// and Compact mark theirs.
	got := [][3]string{}
	for _, h := range held {
		got = append(got, [3]string{h.Input.Text, h.Command, h.Args})
	}
	want := [][3]string{{"/compact", "compact", ""}, {"/review main", "review", "main"}, {"/typed", "", ""}}
	if !slices.Equal(got, want) {
		t.Fatalf("the held messages are %q, want %q", got, want)
	}
}

func TestWithdrawTakesTheHeldMessagesBackAndTheResultStartsNone(t *testing.T) {
	s := startWire(t, testDriver())
	ctx := context.Background()
	one, _ := s.send("one", harness.Queue)
	two, _ := s.Send(ctx, harness.Input{Text: "two"})
	three, _ := s.Send(ctx, harness.Input{Text: "three"})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")

	held, err := s.Withdraw()
	if err != nil || len(held) != 2 || held[0].Ref != two || held[0].Input.Text != "two" || held[1].Ref != three {
		t.Fatalf("Withdraw = %+v, %v", held, err)
	}
	// The result ends the running turn, which goes on until then, and
	// nothing held is left to write.
	s.w.frame(resultOK(string(one)))
	s.until("the end of the running turn", endedTurn)
	s.w.quiet(50*time.Millisecond, "the messages taken back are not written")
	if held, err := s.Withdraw(); err != nil || len(held) != 0 {
		t.Fatalf("a second Withdraw = %+v, %v", held, err)
	}
}

func TestWithdrawOfARefTakesThatMessageAloneAndTheOthersRunInOrder(t *testing.T) {
	s := startWire(t, testDriver())
	ctx := context.Background()
	one, _ := s.send("one", harness.Queue)
	two, _ := s.Send(ctx, harness.Input{Text: "two"})
	three, _ := s.Send(ctx, harness.Input{Text: "three"})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")

	held, err := s.Withdraw(three)
	if err != nil || len(held) != 1 || held[0].Ref != three || held[0].Input.Text != "three" {
		t.Fatalf("Withdraw(three) = %+v, %v", held, err)
	}
	// A ref that is not held any more gives nothing back.
	if held, err := s.Withdraw(three); err != nil || len(held) != 0 {
		t.Fatalf("a second Withdraw(three) = %+v, %v", held, err)
	}
	// The result of the running turn writes the message left held, and
	// only that one.
	s.w.frame(resultOK(string(one)))
	line := s.w.next()
	if line["uuid"] != string(two) {
		t.Fatalf("after the turn the driver wrote %v, want the message two", line)
	}
	s.w.frame(resultOK(string(two)))
	s.until("the end of the turn of two", endedTurn)
	s.w.quiet(50*time.Millisecond, "the message taken back is not written")
}
