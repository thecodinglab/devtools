package codex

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

func TestAnItemRunningWhenTheTurnIsInterruptedEndsInterrupted(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("run something long", turnOne)
	s.w.frame(
		turnStarted(turnOne),
		itemNotification(noteItemStarted, turnOne, `{"type":"commandExecution","id":"exec-1","command":"sleep 60","cwd":"/w","status":"inProgress","commandActions":[],"aggregatedOutput":null,"exitCode":null,"durationMs":null}`),
		itemNotification(noteItemStarted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"","phase":"commentary"}`),
		itemNotification(noteItemCompleted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"Running it.","phase":"commentary"}`),
	)
	s.until("the commentary", func(ev harness.Event) bool {
		return ev.Item != nil && ev.Item.ID == "msg_1" && ev.Item.State == harness.ItemDone
	})

	done := make(chan error, 1)
	go func() { done <- s.Interrupt(context.Background(), false) }()
	m := s.w.expect(methodTurnInterrupt)
	if m.Params["threadId"] != threadID || m.Params["turnId"] != turnOne {
		t.Fatalf("turn/interrupt = %s", m.raw)
	}
	s.w.answer(m, `{}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Codex sends no item/completed for the cut command (P0), only the
	// turn's end.
	s.w.frame(turnCompletedNote(turnOne, "interrupted"))
	evs := s.until("the end of the turn", endedTurn)
	var closed []harness.Item
	for _, ev := range evs {
		if ev.Item != nil {
			closed = append(closed, *ev.Item)
		}
	}
	if len(closed) != 1 || closed[0].ID != "exec-1" || closed[0].State != harness.ItemInterrupted || closed[0].Command != "sleep 60" {
		t.Fatalf("the items closed with the turn: %s", eventsText(evs))
	}
	end := evs[len(evs)-1].Turn
	if end.Status != harness.TurnInterrupted || end.ID != turnOne || end.Ref != turnOne {
		t.Fatalf("the end of the turn: %+v", end)
	}
}

func TestAQuestionIsAnsweredByQuestionIdAndClosesOnServerRequestResolved(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("ask me", turnOne)
	s.w.frame(turnStarted(turnOne), fmt.Sprintf(`{"method":"item/tool/requestUserInput","id":7,"params":{"threadId":%q,"turnId":%q,"itemId":"call_1","questions":[`+
		`{"id":"lang","header":"Language","question":"Which language?","isOther":true,"isSecret":false,"options":[{"label":"Go","description":"a Go script"},{"label":"Python","description":""}]},`+
		`{"id":"token","header":"Token","question":"Your token?","isOther":false,"isSecret":true,"options":null}],"isBlocking":true,"autoResolutionMs":null}}`, threadID, turnOne))
	evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	want := []harness.Question{
		{ID: "lang", Header: "Language", Text: "Which language?", Options: []harness.Option{{Label: "Go", Description: "a Go script"}, {Label: "Python"}}, Other: true, Blocking: true},
		{ID: "token", Header: "Token", Text: "Your token?", Secret: true, Blocking: true},
	}
	if req.ID != "7" || req.Kind != harness.RequestQuestion || req.Item != "call_1" || fmt.Sprint(req.Questions) != fmt.Sprint(want) {
		t.Fatalf("the question: %+v", req)
	}

	ctx := context.Background()
	if err := s.Answer(ctx, "7", harness.Answer{Answers: map[string][]string{"nope": {"x"}}}); err == nil {
		t.Fatal("an answer to a question the request does not ask was taken")
	}
	if err := s.Answer(ctx, "7", harness.Answer{Answers: map[string][]string{"lang": {"Go"}, "token": {"t0k"}}}); err != nil {
		t.Fatal(err)
	}
	m := s.w.next()
	if m.raw != `{"id":7,"result":{"answers":{"lang":{"answers":["Go"]},"token":{"answers":["t0k"]}}}}` {
		t.Fatalf("the answer = %s", m.raw)
	}
	if err := s.Answer(ctx, "7", harness.Answer{Answers: map[string][]string{"lang": {"Go"}}}); err == nil {
		t.Fatal("a question was answered twice")
	}

	// The request stays open until Codex resolves it.
	s.w.frame(itemNotification(noteItemStarted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"","phase":"final_answer"}`))
	if ev := s.event(); ev.Item == nil {
		t.Fatalf("after the answer, before serverRequest/resolved: %+v", ev)
	}
	s.w.frame(`{"method":"serverRequest/resolved","params":{"threadId":"` + threadID + `","requestId":7}}`)
	if ev := s.event(); ev.Resolved == nil || ev.Resolved.ID != "7" {
		t.Fatalf("after serverRequest/resolved: %+v", ev)
	}
}

func TestANonBlockingQuestionIsShownAndDoesNotStopTheTurn(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("ask me, but go on", turnOne)
	s.w.frame(turnStarted(turnOne), fmt.Sprintf(`{"method":"item/tool/requestUserInput","id":0,"params":{"threadId":%q,"turnId":%q,"itemId":"call_2",`+
		`"questions":[{"id":"indentation","header":"Indentation","question":"Tabs or spaces?","isOther":true,"isSecret":false,"options":[{"label":"Tabs","description":""}]}],"isBlocking":false,"autoResolutionMs":null}}`, threadID, turnOne))
	evs := s.until("the question", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestQuestion || len(req.Questions) != 1 || req.Questions[0].Blocking || req.Questions[0].Text != "Tabs or spaces?" {
		t.Fatalf("the non-blocking question: %+v", req)
	}
	// The turn goes on without an answer and ends; the question it left
	// open closes with it.
	s.w.frame(
		itemNotification(noteItemStarted, turnOne, `{"type":"agentMessage","id":"msg_2","text":"","phase":"final_answer"}`),
		`{"method":"item/agentMessage/delta","params":{"threadId":"`+threadID+`","turnId":"`+turnOne+`","itemId":"msg_2","delta":"Spaces."}}`,
		itemNotification(noteItemCompleted, turnOne, `{"type":"agentMessage","id":"msg_2","text":"Spaces.","phase":"final_answer"}`),
		turnCompletedNote(turnOne, "completed"),
	)
	evs = s.until("the end of the turn", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Status != harness.TurnOK {
		t.Fatalf("the turn ended %+v", end)
	}
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Resolved != nil && ev.Resolved.ID == "0" }) {
		t.Fatalf("the open question did not close with its turn: %s", eventsText(evs))
	}
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool {
		return ev.Item != nil && ev.Item.Text == "Spaces." && ev.Item.Phase == harness.PhaseFinal
	}) {
		t.Fatalf("no final answer: %s", eventsText(evs))
	}
	if err := s.Answer(context.Background(), "0", harness.Answer{Answers: map[string][]string{"indentation": {"Tabs"}}}); err == nil {
		t.Fatal("a question was answered after its turn ended")
	}
}

func TestAnApprovalArrivesWithExactlyItsAvailableDecisions(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("run it", turnOne)
	s.w.frame(turnStarted(turnOne), fmt.Sprintf(`{"method":"item/commandExecution/requestApproval","id":3,"params":{"threadId":%q,"turnId":%q,"itemId":"exec-1","startedAtMs":1,`+
		`"command":"rm -rf build","reason":"it deletes files","availableDecisions":["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["rm"]}},"decline"]}}`, threadID, turnOne))
	evs := s.until("the approval", func(ev harness.Event) bool { return ev.Request != nil })
	req := evs[len(evs)-1].Request
	if req.Kind != harness.RequestApproval || req.ID != "3" || req.Item != "exec-1" || req.Title != "rm -rf build" || req.Text != "it deletes files" ||
		!slices.Equal(req.Decisions, []string{"accept", "acceptWithExecpolicyAmendment", "decline"}) {
		t.Fatalf("the approval: %+v", req)
	}
	// It is never answered by the driver, and counted.
	s.w.quiet(50*time.Millisecond, "an approval arrived")
	if s.Approvals() != 1 {
		t.Fatalf("Approvals = %d", s.Approvals())
	}
	ctx := context.Background()
	if err := s.Answer(ctx, "3", harness.Answer{Decision: "acceptForSession"}); err == nil {
		t.Fatal("a decision the approval does not offer was taken")
	}
	if err := s.Answer(ctx, "3", harness.Answer{Decision: "acceptWithExecpolicyAmendment"}); err != nil {
		t.Fatal(err)
	}
	if m := s.w.next(); m.raw != `{"id":3,"result":{"decision":{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["rm"]}}}}` {
		t.Fatalf("the answer = %s", m.raw)
	}

	// An approval that lists no decisions offers those its schema allows.
	s.w.frame(fmt.Sprintf(`{"method":"item/fileChange/requestApproval","id":4,"params":{"threadId":%q,"turnId":%q,"itemId":"exec-2","startedAtMs":1,"reason":null}}`, threadID, turnOne))
	evs = s.until("the second approval", func(ev harness.Event) bool { return ev.Request != nil })
	if req := evs[len(evs)-1].Request; !slices.Equal(req.Decisions, []string{"accept", "acceptForSession", "decline", "cancel"}) {
		t.Fatalf("the file approval: %+v", req)
	}
	if err := s.Answer(ctx, "4", harness.Answer{Decision: "decline"}); err != nil {
		t.Fatal(err)
	}
	if m := s.w.next(); m.raw != `{"id":4,"result":{"decision":"decline"}}` {
		t.Fatalf("the answer = %s", m.raw)
	}
	if s.Approvals() != 2 {
		t.Fatalf("Approvals = %d", s.Approvals())
	}
}

func TestIgnoredNotificationsAreCountedAndNeverFatal(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	for _, method := range ignoredNotes {
		s.w.frame(`{"method":"` + method + `","params":{"threadId":"` + threadID + `","anything":[1,2,3]}}`)
	}
	s.w.frame(
		`{"method":"thread/somethingNew","params":{}}`,
		`not json at all`,
		`{"method":"item/tool/call","id":9,"params":{"tool":"x"}}`,
	)
	// A request the driver does not serve is refused at once, so that
	// Codex does not wait for it.
	if m := s.w.next(); string(m.ID) != "9" || m.Error["code"] != float64(codeMethodNotFound) {
		t.Fatalf("the unserved request was answered with %s", m.raw)
	}
	if ev := s.event(); ev.Notice == nil || ev.Notice.Code != harness.NoticeBadFrame {
		t.Fatalf("the line that is not JSON: %+v", ev)
	}
	// The session goes on.
	s.start("still there?", turnOne)
	c := s.Frames()
	if c.Unknown != int64(len(ignoredNotes))+3 {
		t.Fatalf("%d unknown messages, want %d: %+v", c.Unknown, len(ignoredNotes)+3, c)
	}
	for _, method := range append(slices.Clone(ignoredNotes), "thread/somethingNew", "item/tool/call", "bad") {
		if !slices.ContainsFunc(c.Kinds, func(k harness.KindCount) bool { return k.Kind == method && k.Count == 1 }) {
			t.Errorf("%s is not counted once: %+v", method, c.Kinds)
		}
	}
}

func TestAQueuedMessageWaitsForTurnCompleted(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne))
	ctx := context.Background()
	two, err := s.Send(ctx, harness.Input{Text: "two"})
	if err != nil || two == "" || two == turnOne {
		t.Fatalf("Send of a queued message = %q, %v", two, err)
	}
	three, _ := s.Send(ctx, harness.Input{Text: "three"})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")
	s.w.frame(
		itemNotification(noteItemCompleted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"done","phase":"final_answer"}`),
		`{"method":"thread/status/changed","params":{"threadId":"`+threadID+`","status":{"type":"idle"}}}`,
	)
	s.w.quiet(50*time.Millisecond, "the running turn's last item is out, but it has not completed")

	// turn/completed ends the turn; only then is the first held message
	// started, and its turn carries the ref Send returned.
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	m := s.w.expect(methodTurnStart)
	if sub(m.Params, "input") == nil || !strings.Contains(m.raw, `"text":"two"`) {
		t.Fatalf("after turn/completed the driver wrote %s, want the message two", m.raw)
	}
	s.w.answer(m, `{"turn":{"id":"`+turnTwo+`","status":"inProgress","error":null,"durationMs":null}}`)
	evs := s.until("the start of the held message's turn", func(ev harness.Event) bool {
		return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted && ev.Turn.ID == turnTwo
	})
	if start := evs[len(evs)-1].Turn; start.Ref != two {
		t.Fatalf("the held message's turn: %+v, want the ref %s", start, two)
	}
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool { return endedTurn(ev) && ev.Turn.ID == turnOne }) {
		t.Fatalf("the held message's turn starts before the running one ended: %s", eventsText(evs))
	}

	// An interrupt that cancels the queue drops what is still held.
	done := make(chan error, 1)
	go func() { done <- s.Interrupt(ctx, true) }()
	s.w.answer(s.w.expect(methodTurnInterrupt), `{}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.w.frame(turnCompletedNote(turnTwo, "interrupted"))
	s.w.quiet(50*time.Millisecond, "the queue was cancelled with the interrupt, so "+string(three)+" is dropped")
}

func TestAHeldMessageCodexRefusesIsDroppedWithANoticeThatNamesIt(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne))
	two, err := s.Send(context.Background(), harness.Input{Text: "two"})
	if err != nil {
		t.Fatal(err)
	}
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	m := s.w.expect(methodTurnStart)
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"the thread is busy"}}`)
	evs := s.until("the notice of the refused message", func(ev harness.Event) bool {
		return ev.Notice != nil && ev.Notice.Code == NoticeHeldFailed
	})
	if n := evs[len(evs)-1].Notice; n.Ref != two || !strings.Contains(n.Text, "the thread is busy") {
		t.Fatalf("the notice of the refused message is %+v, want the ref %s", n, two)
	}
	if slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil && ev.Turn.Ref == two }) {
		t.Fatalf("a turn carries the ref of the refused message: %s", eventsText(evs))
	}
}

func TestASteeredMessageJoinsTheRunningTurn(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	type sent struct {
		ref harness.TurnRef
		err error
	}
	ch := make(chan sent, 1)
	go func() {
		ref, err := s.Send(context.Background(), harness.Input{Text: "also this", Delivery: harness.Steer})
		ch <- sent{ref, err}
	}()
	m := s.w.expect(methodTurnSteer)
	if m.Params["threadId"] != threadID || m.Params["expectedTurnId"] != turnOne || !strings.Contains(m.raw, `"text":"also this"`) {
		t.Fatalf("turn/steer = %s", m.raw)
	}
	s.w.answer(m, `{"turnId":"`+turnOne+`"}`)
	if r := <-ch; r.err != nil || r.ref != turnOne {
		t.Fatalf("Send with steer = %q, %v; want the running turn", r.ref, r.err)
	}
	// Now holds the message first and interrupts the turn.
	go func() {
		ref, err := s.Send(context.Background(), harness.Input{Text: "instead", Delivery: harness.Now})
		ch <- sent{ref, err}
	}()
	s.w.answer(s.w.expect(methodTurnInterrupt), `{}`)
	now := <-ch
	if now.err != nil || now.ref == turnOne {
		t.Fatalf("Send with now = %q, %v", now.ref, now.err)
	}
	s.w.frame(turnCompletedNote(turnOne, "interrupted"))
	if m := s.w.expect(methodTurnStart); !strings.Contains(m.raw, `"text":"instead"`) {
		t.Fatalf("after the interrupt the driver started %s", m.raw)
	}
}

func TestStderrIsKeptAndShownAsADebugNotice(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.w.stderr("ERROR codex_core::tools::router: rm -f style commands are not permitted\n")
	ev := s.event()
	if ev.Notice == nil || ev.Notice.Level != harness.NoticeDebug || ev.Notice.Code != harness.NoticeStderr || !strings.Contains(ev.Notice.Text, "rm -f") {
		t.Fatalf("the stderr line: %+v", ev)
	}
	if !strings.Contains(string(s.Stderr()), "not permitted") {
		t.Fatalf("the ring holds %q", s.Stderr())
	}
}

func TestAnExitDuringATurnFailsItAndAnExitAfterCloseDoesNot(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne), itemNotification(noteItemStarted, turnOne, `{"type":"mcpToolCall","id":"exec-1","server":"devtools","tool":"sleep","status":"inProgress","arguments":{}}`))
	s.until("the call", func(ev harness.Event) bool { return ev.Item != nil })
	s.w.end(1)
	evs := s.rest()
	i := slices.IndexFunc(evs, endedTurn)
	if i < 0 || evs[i].Turn.Status != harness.TurnFailed {
		t.Fatalf("a crash during a turn: %s", eventsText(evs))
	}
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.State == harness.ItemInterrupted }) ||
		!slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Notice != nil && ev.Notice.Code == NoticeExited }) {
		t.Fatalf("a crash during a turn: %s", eventsText(evs))
	}
	if _, err := s.Send(context.Background(), harness.Input{Text: "x"}); !errors.Is(err, harness.ErrClosed) {
		t.Fatalf("Send after the end = %v", err)
	}

	// Close during a turn: Codex exits 0 on EOF and the turn was cut.
	s, _ = startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.Close()
	evs = s.rest()
	i = slices.IndexFunc(evs, endedTurn)
	if i < 0 || evs[i].Turn.Status != harness.TurnInterrupted || slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Notice != nil }) {
		t.Fatalf("Close during a turn: %s", eventsText(evs))
	}
}

func TestCommandAndCompleteAreNotServed(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	ctx := context.Background()
	if err := s.Command(ctx, "review", ""); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Command = %v", err)
	}
	if _, err := s.Complete(ctx, "src/"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Complete = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Compact(ctx) }()
	m := s.w.expect(methodCompact)
	if m.Params["threadId"] != threadID {
		t.Fatalf("thread/compact/start = %s", m.raw)
	}
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"nothing to compact"}}`)
	var rerr *RPCError
	if err := <-done; !errors.As(err, &rerr) || rerr.Message != "nothing to compact" || rerr.Method != methodCompact {
		t.Fatalf("Compact = %v, want the RPC error", err)
	}
}
