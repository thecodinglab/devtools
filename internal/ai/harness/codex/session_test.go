package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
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
	evs = s.until("the notice of the dropped message", func(ev harness.Event) bool { return ev.Notice != nil })
	if n := evs[len(evs)-1].Notice; n.Code != harness.NoticeDropped || n.Level != harness.NoticeDebug || n.Ref != three {
		t.Fatalf("the notice of the dropped message is %+v, want the ref %s", n, three)
	}
	s.w.frame(turnCompletedNote(turnTwo, "interrupted"))
	s.w.quiet(50*time.Millisecond, "the queue was cancelled with the interrupt, so "+string(three)+" is dropped")
}

func TestAMessageHeldWhileATurnStartsIsNamedWhenTheQueueIsCancelled(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	ctx := context.Background()
	go s.Send(ctx, harness.Input{Text: "one"})
	m := s.w.expect(methodTurnStart)
	// While turn/start waits for its answer, a message is held whatever
	// its delivery, and the views' queue holds only those of Queue.
	now, err := s.Send(ctx, harness.Input{Text: "instead", Delivery: harness.Now})
	if err != nil || now == "" {
		t.Fatalf("Send with now while a turn starts = %q, %v", now, err)
	}
	if err := s.Interrupt(ctx, true); err != nil {
		t.Fatal(err)
	}
	evs := s.until("the notice of the dropped message", func(ev harness.Event) bool { return ev.Notice != nil })
	if n := evs[len(evs)-1].Notice; n.Code != harness.NoticeDropped || n.Ref != now {
		t.Fatalf("the notice of the dropped message is %+v, want the ref %s", n, now)
	}
	s.w.answer(m, `{"turn":{"id":"`+turnOne+`","status":"inProgress","error":null,"durationMs":null}}`)
	s.w.frame(turnStarted(turnOne))
	s.w.answer(s.w.expect(methodTurnInterrupt), `{}`)
	s.w.frame(turnCompletedNote(turnOne, "interrupted"))
	s.until("the end of the interrupted turn", endedTurn)
	s.w.quiet(50*time.Millisecond, "the dropped message is not started")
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

func TestARecordedSteerJoinsTheRunningTurnAsAUserItem(t *testing.T) {
	path := filepath.Join("testdata", "steer.ndjson")
	// Codex 0.174.0 answers turn/steer with the running turn's id, the
	// one its expectedTurnId named.
	tr, err := aitest.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var steer *rpcMessage
	answered := 0
	for _, l := range tr.Lines {
		var f rpcMessage
		if json.Unmarshal([]byte(l.Text), &f) != nil {
			continue
		}
		switch {
		case l.Kind == aitest.Client && f.Method == methodTurnSteer:
			steer = &f
		case l.Kind == aitest.Harness && steer != nil && string(f.ID) == string(steer.ID):
			var p struct {
				ExpectedTurnID string `json:"expectedTurnId"`
			}
			var r struct {
				TurnID string `json:"turnId"`
			}
			if json.Unmarshal(steer.Params, &p) != nil || json.Unmarshal(f.Result, &r) != nil || r.TurnID == "" || r.TurnID != p.ExpectedTurnID {
				t.Fatalf("line %d answers the turn/steer with %s, want the turn it named", l.N, l.Text)
			}
			steer, answered = nil, answered+1
		}
	}
	if answered != 1 {
		t.Fatalf("the recording answers %d turn/steer, want 1", answered)
	}

	// The steered text is a second user item of the one turn, done before
	// the command it was sent during, and the turn ends once.
	evs := playScenario(t, path)
	const turn = "00000000-0000-4000-8000-000000000003"
	var turns []harness.Turn
	for _, ev := range evs {
		if ev.Turn != nil {
			turns = append(turns, *ev.Turn)
		}
	}
	if len(turns) != 2 || turns[0].ID != turn || turns[1].ID != turn || turns[1].Phase != harness.TurnEnded || turns[1].Status != harness.TurnOK {
		t.Fatalf("the turns of the steered scenario: %+v", turns)
	}
	var steered, command int
	for i, ev := range evs {
		it := ev.Item
		if it == nil || it.State != harness.ItemDone {
			continue
		}
		switch {
		case it.Type == harness.ItemUser && it.Text == "After the output, add the word steered on the same line.":
			if it.Turn != turn {
				t.Fatalf("the steered message joined the turn %q", it.Turn)
			}
			steered = i
		case it.Type == harness.ItemCommand:
			command = i
		}
	}
	if steered == 0 || command == 0 || steered > command {
		t.Fatalf("the steered message is event %d, the command's end %d: %s", steered, command, eventsText(evs))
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
	if i < 0 || evs[i].Turn.Status != harness.TurnFailed || !evs[i].Turn.Exited {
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
	if i < 0 || evs[i].Turn.Status != harness.TurnInterrupted || !evs[i].Turn.Exited || slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Notice != nil }) {
		t.Fatalf("Close during a turn: %s", eventsText(evs))
	}
}

func TestCommandIsNotServedAndARefusedCompactIsItsRPCError(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	ctx := context.Background()
	if err := s.Command(ctx, "review", ""); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Command = %v", err)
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

func TestAControlCallWithAnEndedContextChangesNothingAndWritesNothing(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := s.Info()
	if err := s.SetModel(ctx, "gpt-6-sol", "high"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetModel with an ended context = %v", err)
	}
	if after := s.Info(); after.Model != before.Model || after.Effort != before.Effort {
		t.Fatalf("SetModel with an ended context changed the session from %+v to %+v", before, after)
	}
	if err := s.Compact(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Compact with an ended context = %v", err)
	}
	if _, err := s.Complete(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Complete with an ended context = %v", err)
	}
	s.w.quiet(50*time.Millisecond, "control calls with an ended context")
}

func TestDeveloperInstructionsGoOnThreadStartOnly(t *testing.T) {
	o := harness.Options{
		Cwd:          "/w",
		Instructions: "Use the devtools tools to read other panes.",
		Preamble: []harness.Item{
			{Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "My cat is called Tofu."},
			{Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Noted."},
		},
		From: harness.Claude,
	}
	s, thread := startWire(t, testDriver(), o)
	defer s.Close()
	got, _ := thread.Params["developerInstructions"].(string)
	want := "Use the devtools tools to read other panes.\n\n" + harness.RenderPreamble(o.Preamble, harness.Claude, 0)
	if got != want {
		t.Fatalf("thread/start's developerInstructions are\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(got, "another assistant, Claude Code") || !strings.Contains(got, "[user] My cat is called Tofu.") {
		t.Fatalf("the preamble is not rendered into the instructions:\n%s", got)
	}

	// A resume sends neither the instructions nor the preamble.
	o.Resume = "00000000-0000-4000-8000-000000000001"
	r, resume := startWire(t, testDriver(), o)
	defer r.Close()
	if _, ok := resume.Params["developerInstructions"]; ok || strings.Contains(resume.raw, "Tofu") || strings.Contains(resume.raw, "devtools tools") {
		t.Fatalf("thread/resume carries instructions: %s", resume.raw)
	}

	// A session without either sends no key at all.
	p, plain := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	defer p.Close()
	if _, ok := plain.Params["developerInstructions"]; ok {
		t.Fatalf("a plain thread/start carries developerInstructions: %s", plain.raw)
	}
}

func TestTheCatchUpGoesIntoTheFirstTurnStart(t *testing.T) {
	since := []harness.Item{
		{Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add a doc comment to Bar."},
		{Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done."},
	}
	o := harness.Options{Cwd: "/w", Resume: threadID, CatchUp: since, From: harness.Claude}
	s, resume := startWire(t, testDriver(), o)
	defer s.Close()
	if strings.Contains(resume.raw, "doc comment") {
		t.Fatalf("thread/resume carries the catch-up: %s", resume.raw)
	}
	block := harness.RenderCatchUp(since, harness.Claude, 0)
	first := harness.PrependCatchUp(block, "What changed?")

	// A turn/start Codex refuses keeps the block for the next message.
	type sent struct {
		ref harness.TurnRef
		err error
	}
	ch := make(chan sent, 1)
	go func() {
		ref, err := s.Send(context.Background(), harness.Input{Text: "What changed?"})
		ch <- sent{ref, err}
	}()
	m := s.w.expect(methodTurnStart)
	if text, _ := sub(m.Params, "input").([]any)[0].(map[string]any)["text"].(string); text != first {
		t.Fatalf("the first turn/start's text is\n%s", text)
	}
	s.w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"busy"}}`, m.ID))
	if r := <-ch; r.err == nil {
		t.Fatalf("a refused turn/start returned %q", r.ref)
	}
	m = s.start("What changed?", turnOne)
	input := sub(m.Params, "input").([]any)
	if len(input) != 1 || input[0].(map[string]any)["text"] != first {
		t.Fatalf("the turn/start after the refusal carries %v, not the block before the text", input)
	}

	// Codex echoes the text it got; the user item shows the user's own.
	s.w.frame(turnStarted(turnOne))
	echo, _ := json.Marshal(map[string]any{"type": "userMessage", "id": "u1", "content": []any{map[string]any{"type": "text", "text": first}}})
	s.w.frame(itemNotification("item/completed", turnOne, string(echo)))
	evs := s.until("the user item", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.Type == harness.ItemUser })
	if it := evs[len(evs)-1].Item; it.Text != "What changed?" {
		t.Fatalf("the user item shows %q", it.Text)
	}
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	s.until("the end of the turn", endedTurn)

	m = s.start("And then?", turnTwo)
	if input := sub(m.Params, "input").([]any); input[0].(map[string]any)["text"] != "And then?" {
		t.Fatalf("the second turn/start carries the catch-up again: %v", input)
	}
}

func TestOnlyTheUserItemThatCarriedTheCatchUpLosesIt(t *testing.T) {
	since := []harness.Item{
		{Turn: "t9", Type: harness.ItemUser, State: harness.ItemDone, Text: "Add a doc comment to Bar."},
		{Turn: "t9", Type: harness.ItemAgent, State: harness.ItemDone, Text: "Done."},
	}
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w", Resume: threadID, CatchUp: since, From: harness.Claude})
	defer s.Close()
	first := harness.PrependCatchUp(harness.RenderCatchUp(since, harness.Claude, 0), "What changed?")
	userItem := func(method, turn, id, text string) harness.Item {
		t.Helper()
		echo, _ := json.Marshal(map[string]any{"type": "userMessage", "id": id, "content": []any{map[string]any{"type": "text", "text": text}}})
		s.w.frame(itemNotification(method, turn, string(echo)))
		evs := s.until("the user item "+id, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == id })
		return *evs[len(evs)-1].Item
	}

	s.start("What changed?", turnOne)
	s.w.frame(turnStarted(turnOne))
	for _, method := range []string{"item/started", "item/completed"} {
		if it := userItem(method, turnOne, "u1", first); it.Text != "What changed?" {
			t.Fatalf("%s of the item that carried the block shows %q", method, it.Text)
		}
	}
	// A message steered into the same turn, in which the user pasted the
	// block, is shown as the user sent it.
	if it := userItem("item/completed", turnOne, "u2", first); it.Text != first {
		t.Fatalf("a steered message that starts with the block shows\n%s", it.Text)
	}
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	s.until("the end of the turn", endedTurn)

	// So is a later turn's.
	m := s.start(first, turnTwo)
	if input := sub(m.Params, "input").([]any); input[0].(map[string]any)["text"] != first {
		t.Fatalf("the pasted message is sent as %v", input)
	}
	s.w.frame(turnStarted(turnTwo))
	if it := userItem("item/completed", turnTwo, "u3", first); it.Text != first {
		t.Fatalf("a later message that starts with the block shows\n%s", it.Text)
	}
}

func TestAnInjectedMCPServerThatFailedToStartBecomesANotice(t *testing.T) {
	devtools := harness.MCPServer{Name: "devtools", Command: "/bin/devtools", Args: []string{"ai", "mcp"}}
	s, _ := startWire(t, testDriver(), harness.Options{MCP: []harness.MCPServer{devtools}})
	status := func(name, state, err string) string {
		e := "null"
		if err != "" {
			e = `"` + err + `"`
		}
		return `{"method":"mcpServer/startupStatus/updated","params":{"threadId":"` + threadID + `","name":"` + name +
			`","environmentId":null,"status":"` + state + `","durationMs":null,"error":` + e + `,"failureReason":null}}`
	}
	// Starting and ready say nothing, nor does a failure of the user's own
	// server; a failure of devtools does, with Codex's error, or its
	// status when it gave none.
	s.w.frame(
		status("devtools", "starting", ""), status("codex_apps", "failed", "no network"),
		status("devtools", "ready", ""), status("devtools", "failed", "spawn failed"), status("devtools", "failed", ""),
	)
	var told []string
	for _, ev := range s.until("two notices", func(ev harness.Event) bool {
		if n := ev.Notice; n != nil && n.Code == harness.NoticeMCPFailed {
			told = append(told, n.Text)
		}
		return len(told) == 2
	}) {
		if n := ev.Notice; n != nil && n.Level != harness.NoticeWarn {
			t.Fatalf("the notice is %+v, not a warning", n)
		}
	}
	if !slices.Equal(told, []string{"spawn failed", "failed"}) {
		t.Fatalf("the notices say %q", told)
	}
	if c := s.Frames(); c.Unknown != 0 {
		t.Fatalf("the statuses of MCP servers are counted unknown: %+v", c)
	}
}

func TestWithdrawTakesTheHeldMessagesBackAndTurnCompletedStartsNone(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne))
	ctx := context.Background()
	two, _ := s.Send(ctx, harness.Input{Text: "two"})
	three, _ := s.Send(ctx, harness.Input{Text: "three", Images: []harness.Image{{Path: "/w/shot.png"}}})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")

	held, err := s.Withdraw()
	if err != nil || len(held) != 2 || held[0].Ref != two || held[1].Ref != three || held[1].Input.Images[0].Path != "/w/shot.png" {
		t.Fatalf("Withdraw = %+v, %v", held, err)
	}
	// turn/completed ends the running turn, which goes on until then, and
	// nothing held is left to start.
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	s.until("the end of the running turn", endedTurn)
	s.w.quiet(50*time.Millisecond, "the messages taken back are not started")
}

// TestAFailedSuggestionRequestIsAnErrorNotAHang is the codex half; the
// claude package has the other. A JSON-RPC error answering fuzzyFileSearch
// is Complete's error, and the search went to the thread's cwd, the one
// root Complete ever passes.
func TestAFailedSuggestionRequestIsAnErrorNotAHang(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.Complete(ctx, "src/ma")
		done <- err
	}()
	m := s.w.expect(methodFuzzySearch)
	if roots, _ := m.Params["roots"].([]any); m.Params["query"] != "src/ma" || len(roots) != 1 || roots[0] != "/w" || m.Params["cancellationToken"] != nil {
		t.Fatalf("fuzzyFileSearch = %s", m.raw)
	}
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"fuzzyFileSearch requires the experimental API"}}`)
	var rerr *RPCError
	if err := <-done; !errors.As(err, &rerr) || rerr.Method != methodFuzzySearch || rerr.Message != "fuzzyFileSearch requires the experimental API" {
		t.Fatalf("Complete = %v, want the RPC error", err)
	}

	// An answer that is not the response's shape is an error too.
	go func() {
		_, err := s.Complete(ctx, "x")
		done <- err
	}()
	m = s.w.expect(methodFuzzySearch)
	s.w.answer(m, `{"files":"none"}`)
	if err := <-done; err == nil {
		t.Fatal("Complete took an answer whose files are a string")
	}
}

func TestCompleteNeedsTheSessionsCwd(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.Session.mu.Lock()
	s.Session.info.Cwd = ""
	s.Session.mu.Unlock()
	if _, err := s.Complete(context.Background(), "src"); err == nil {
		t.Fatal("Complete without a cwd searched somewhere")
	}
	s.w.quiet(50*time.Millisecond, "Complete without a cwd")
}

func TestTheNumbersOfARetryComeFromCodexsReconnectingMessage(t *testing.T) {
	for _, c := range []struct {
		msg         string
		attempt, of int
	}{
		{"Reconnecting... 1/5", 1, 5},
		{"Reconnecting... 12/20 (stream disconnected)", 12, 20},
		{"Reconnecting...2/5", 2, 5},
		{"Reconnecting... waiting for network", 0, 0},
		{"Reconnecting... 0/5", 0, 0},
		{"Reconnecting... 3/", 0, 0},
		{"Reconnecting... a/5", 0, 0},
		{"stream disconnected 1/5", 0, 0},
		{"", 0, 0},
	} {
		if a, of := retryNumbers(c.msg); a != c.attempt || of != c.of {
			t.Errorf("retryNumbers(%q) = %d, %d, want %d, %d", c.msg, a, of, c.attempt, c.of)
		}
	}
}

func TestWithdrawOfARefTakesThatMessageAloneAndLeavesTheOthersHeld(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne))
	ctx := context.Background()
	two, _ := s.Send(ctx, harness.Input{Text: "two"})
	three, _ := s.Send(ctx, harness.Input{Text: "three"})
	s.w.quiet(50*time.Millisecond, "two messages are queued during a turn")

	held, err := s.Withdraw(two)
	if err != nil || len(held) != 1 || held[0].Ref != two || held[0].Input.Text != "two" {
		t.Fatalf("Withdraw(two) = %+v, %v", held, err)
	}
	held, err = s.Withdraw()
	if err != nil || len(held) != 1 || held[0].Ref != three {
		t.Fatalf("the messages left held = %+v, %v", held, err)
	}
}
