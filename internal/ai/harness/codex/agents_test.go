package codex

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// The child threads of the agent tests: UUIDs, as Codex names threads,
// made up for the tests. No recording holds a collab call (agents.go), so
// every frame here is written by hand in the shape of 0.174.0's schema.
const (
	childOne   = "0193a6f0-0000-7000-8000-00000000c001"
	childTwo   = "0193a6f0-0000-7000-8000-00000000c002"
	childThree = "0193a6f0-0000-7000-8000-00000000c003"
	childTurn  = "0193a6f0-0000-7000-8000-0000000071a1"
)

// childStarted is the thread/started of the child thread of parent, with the
// nickname and role given, "" for null.
func childStarted(thread, parent, nickname, role string) string {
	null := func(s string) string {
		if s == "" {
			return "null"
		}
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf(`{"method":"thread/started","params":{"thread":{"id":%q,"parentThreadId":%s,"agentNickname":%s,"agentRole":%s,`+
		`"preview":"","ephemeral":false,"status":{"type":"idle"},"cwd":"/w","createdAt":1,"updatedAt":1,"turns":[]}}}`,
		thread, null(parent), null(nickname), null(role))
}

// onThread rewrites a notification of threadID as one of thread.
func onThread(note, thread string) string {
	return strings.Replace(note, `"threadId":"`+threadID+`"`, `"threadId":"`+thread+`"`, 1)
}

// collabItem is a collab item of the session's thread.
func collabItem(method, turn, id, tool, status, receivers, states string) string {
	return itemNotification(method, turn, fmt.Sprintf(`{"type":"collabAgentToolCall","id":%q,"tool":%q,"status":%q,"senderThreadId":%q,`+
		`"receiverThreadIds":[%s],"prompt":"find the callers of lex","model":"gpt-6-luna","reasoningEffort":"low","agentsStates":{%s}}`,
		id, tool, status, threadID, receivers, states))
}

func TestAChildThreadsNotificationsNeverReachTheSessionsTurn(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("spawn a scout", turnOne)
	s.w.frame(turnStarted(turnOne))
	s.until("the turn", func(ev harness.Event) bool { return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted })

	// Everything a child thread could stream on the connection: none of it
	// may begin, end or interrupt the session's turn, change its status or
	// usage, or add an item.
	s.w.frame(
		childStarted(childOne, threadID, "Scout", "explorer"),
		onThread(`{"method":"thread/status/changed","params":{"threadId":"`+threadID+`","status":{"type":"active","activeFlags":["waitingOnApproval"]}}}`, childOne),
		onThread(turnStarted(childTurn), childOne),
		onThread(itemNotification(noteItemStarted, childTurn, `{"type":"agentMessage","id":"msg_child","text":"","phase":"final_answer"}`), childOne),
		`{"method":"item/agentMessage/delta","params":{"threadId":"`+childOne+`","turnId":"`+childTurn+`","itemId":"msg_child","delta":"three callers"}}`,
		onThread(usageNote(childTurn, 9000, 900, 9000, 900), childOne),
		`{"method":"error","params":{"threadId":"`+childOne+`","turnId":"`+childTurn+`","willRetry":true,"error":{"message":"Reconnecting... 1/5","codexErrorInfo":null,"additionalDetails":null}}}`,
		`{"method":"turn/diff/updated","params":{"threadId":"`+childOne+`","turnId":"`+childTurn+`","diff":"child diff"}}`,
		`{"method":"turn/plan/updated","params":{"threadId":"`+childOne+`","turnId":"`+childTurn+`","explanation":null,"plan":[{"step":"read","status":"inProgress"}]}}`,
		`{"method":"thread/compacted","params":{"threadId":"`+childOne+`","turnId":"`+childTurn+`"}}`,
		`{"method":"mcpServer/startupStatus/updated","params":{"threadId":"`+childOne+`","name":"devtools","status":"failed","error":"no such server"}}`,
		onThread(itemNotification(noteItemCompleted, childTurn, `{"type":"agentMessage","id":"msg_child","text":"three callers","phase":"final_answer"}`), childOne),
		onThread(turnCompletedNote(childTurn, "completed"), childOne),
		onThread(turnStarted(childTurn), childOne),
		onThread(turnCompletedNote(childTurn, "failed"), childOne),
	)
	s.w.frame(
		itemNotification(noteItemCompleted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"The scout found three callers.","phase":"final_answer"}`),
		turnCompletedNote(turnOne, "completed"),
	)
	evs := s.until("the end of the turn", endedTurn)
	for _, ev := range evs {
		switch {
		case ev.Usage != nil, ev.Status != nil, ev.Notice != nil, ev.Delta != nil:
			t.Errorf("a child's notification reached the session: %s", eventsText([]harness.Event{ev}))
		case ev.Item != nil && ev.Item.ID != "msg_1":
			t.Errorf("a child's item reached the session: %+v", *ev.Item)
		case ev.Turn != nil && (ev.Turn.ID != turnOne || ev.Turn.Phase != harness.TurnEnded):
			t.Errorf("a child's turn reached the session: %+v", *ev.Turn)
		}
	}
	if end := evs[len(evs)-1].Turn; end.ID != turnOne || end.Status != harness.TurnOK {
		t.Fatalf("the session's turn ended %+v, want ok", end)
	}
	if d := s.Diff(); d.Diff != "" {
		t.Errorf("the child's diff became the turn's: %+v", d)
	}
	s.mu.Lock()
	c := s.children[childOne]
	s.mu.Unlock()
	if c == nil || c.nickname != "Scout" || c.role != "explorer" || c.parent != threadID || c.status != "active" || c.turn != "" {
		t.Fatalf("the facts kept of the child: %+v", c)
	}
	if n := s.Frames().Unknown; n != 0 {
		t.Errorf("%d of the child's notifications counted unknown: %+v", n, s.Frames())
	}
}

func TestAChildsTurnStartedWhileTheSessionsTurnStartsBeginsNothing(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	done := make(chan error, 1)
	go func() {
		_, err := s.Send(context.Background(), harness.Input{Text: "go"})
		done <- err
	}()
	m := s.w.expect(methodTurnStart)
	// A child's turn/started before the answer of the session's own
	// turn/start: once taken for the session's, it began a turn that the
	// answer then ended as interrupted.
	s.w.frame(onThread(turnStarted(childTurn), childOne))
	s.w.answer(m, `{"turn":{"id":"`+turnOne+`","status":"inProgress","error":null,"durationMs":null}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	evs := s.until("the end of the turn", endedTurn)
	var turns []harness.Turn
	for _, ev := range evs {
		if ev.Turn != nil {
			turns = append(turns, *ev.Turn)
		}
	}
	if len(turns) != 2 || turns[0].ID != turnOne || turns[1].ID != turnOne || turns[1].Status != harness.TurnOK {
		t.Fatalf("the turns: %s", eventsText(evs))
	}
}

func TestAChildsApprovalIsShownAndOutlivesTheSessionsTurn(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("spawn a scout", turnOne)
	// The child's turn has the id of the session's on purpose: only the
	// thread tells the two apart.
	s.w.frame(
		turnStarted(turnOne),
		onThread(turnStarted(turnOne), childOne),
		fmt.Sprintf(`{"method":"item/commandExecution/requestApproval","id":5,"params":{"threadId":%q,"turnId":%q,"itemId":"exec-child","startedAtMs":1,`+
			`"command":"rm -rf build","reason":"clean the build","availableDecisions":["accept","decline"]}}`, childOne, turnOne),
		fmt.Sprintf(`{"method":"execCommandApproval","id":6,"params":{"conversationId":%q,"callId":"call-child","approvalId":null,"command":["make"],"cwd":"/w","reason":null,"parsedCmd":[]}}`, childOne),
	)
	evs := s.until("the second request", func(ev harness.Event) bool { return ev.Request != nil && ev.Request.ID == "6" })
	req := slices.IndexFunc(evs, func(ev harness.Event) bool { return ev.Request != nil && ev.Request.ID == "5" })
	if req < 0 || evs[req].Request.Item != "exec-child" || evs[req].Request.Title != "rm -rf build" {
		t.Fatalf("the child's approval: %s", eventsText(evs))
	}

	// The end of the session's turn leaves the child's requests open.
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	evs = s.until("the end of the turn", endedTurn)
	if slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Resolved != nil }) {
		t.Fatalf("the end of the session's turn closed a child's request: %s", eventsText(evs))
	}
	if err := s.Answer(context.Background(), "5", harness.Answer{Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	if m := s.w.next(); m.raw != `{"id":5,"result":{"decision":"accept"}}` {
		t.Fatalf("the answer = %s", m.raw)
	}

	// The end of the child's turn closes its request of that turn; the v1
	// approval, which names no turn, waits for serverRequest/resolved.
	s.w.frame(onThread(turnCompletedNote(turnOne, "completed"), childOne))
	if ev := s.event(); ev.Resolved == nil || ev.Resolved.ID != "5" {
		t.Fatalf("after the child's turn ended: %+v", ev)
	}
	s.w.frame(`{"method":"serverRequest/resolved","params":{"threadId":"` + childOne + `","requestId":6}}`)
	if ev := s.event(); ev.Resolved == nil || ev.Resolved.ID != "6" {
		t.Fatalf("after serverRequest/resolved: %+v", ev)
	}
}

func TestRequestThreadReadsWhereEachRequestNamesItsThread(t *testing.T) {
	for method, params := range map[string]string{
		requestUserInput:       `{"threadId":"T","turnId":"u","itemId":"i","questions":[]}`,
		requestCommandApproval: `{"threadId":"T","turnId":"u","itemId":"i"}`,
		requestFileApproval:    `{"threadId":"T","turnId":"u","itemId":"i"}`,
		requestPermissions:     `{"threadId":"T","turnId":"u","itemId":"i"}`,
		requestElicitation:     `{"threadId":"T","turnId":null,"serverName":"s","mode":"form","message":"m"}`,
		requestApplyPatch:      `{"conversationId":"T","callId":"c"}`,
		requestExecCommand:     `{"conversationId":"T","callId":"c","command":[]}`,
	} {
		if got := requestThread(method, []byte(params)); got != "T" {
			t.Errorf("requestThread(%s) = %q", method, got)
		}
	}
}

func TestTheSpawnCardNamesItsAgentAndTakesItsActivity(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("spawn two", turnOne)
	s.w.frame(turnStarted(turnOne))
	s.until("the turn", func(ev harness.Event) bool { return ev.Turn != nil })

	card := func(what, id string) harness.Item {
		t.Helper()
		evs := s.until(what, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == id })
		return *evs[len(evs)-1].Item
	}
	// A spawn starts before its child exists: no receiver, no name.
	s.w.frame(collabItem(noteItemStarted, turnOne, "spawn-1", "spawnAgent", "inProgress", ``, ``))
	if it := card("the spawn", "spawn-1"); it.Run != (harness.AgentRun{Kind: harness.AgentThread, Model: "gpt-6-luna"}) || it.Agent != "" || it.Tool != "spawnAgent" || it.Text != "find the callers of lex" {
		t.Fatalf("the spawn before its child: %+v", it)
	}
	// The child's thread/started, then the spawn's end that names it.
	s.w.frame(
		childStarted(childOne, threadID, "Scout", "explorer"),
		collabItem(noteItemCompleted, turnOne, "spawn-1", "spawnAgent", "completed", `"`+childOne+`"`, `"`+childOne+`":{"status":"pendingInit","message":null}`),
	)
	if it := card("the spawn's end", "spawn-1"); it.Run.ID != childOne || it.Agent != "Scout" || it.State != harness.ItemDone {
		t.Fatalf("the spawn with its child: %+v", it)
	}
	// A spawn that names its child before the child's thread/started: the
	// card is named once that comes, by the role when there is no
	// nickname.
	s.w.frame(collabItem(noteItemCompleted, turnOne, "spawn-2", "spawnAgent", "completed", `"`+childTwo+`"`, ``))
	if it := card("the second spawn", "spawn-2"); it.Agent != "" || it.Run.ID != childTwo {
		t.Fatalf("the second spawn before its child started: %+v", it)
	}
	s.w.frame(childStarted(childTwo, threadID, "", "reviewer"))
	if it := card("the second spawn named", "spawn-2"); it.Agent != "reviewer" || it.Run.ID != childTwo {
		t.Fatalf("the second spawn after its child started: %+v", it)
	}
	// What became of an agent updates its card in place of an item of its
	// own.
	s.w.frame(itemNotification(noteItemCompleted, turnOne, `{"type":"subAgentActivity","id":"act-1","kind":"completed","agentThreadId":"`+childOne+`","agentPath":"/root/scout","model":null,"reasoningEffort":null}`))
	if it := card("the activity", "spawn-1"); it.Run.Last != "completed" || it.Agent != "Scout" {
		t.Fatalf("the spawn after the activity: %+v", it)
	}
	// A wait names its agent by the child's name too, and carries its
	// answer.
	s.w.frame(collabItem(noteItemCompleted, turnOne, "wait-1", "wait", "completed", `"`+childOne+`"`, `"`+childOne+`":{"status":"completed","message":"Three callers."}`))
	if it := card("the wait", "wait-1"); it.Tool != "wait" || it.Agent != "Scout" || it.Result != "Three callers." || it.Run.ID != childOne {
		t.Fatalf("the wait: %+v", it)
	}
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	evs := s.until("the end of the turn", endedTurn)
	if slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == "act-1" }) {
		t.Fatalf("the activity became an item: %s", eventsText(evs))
	}
}

// activity is a subAgentActivity of the session's thread, in the shape of
// 0.178.0's, whose spawn_agent makes no collab item.
func activity(method, turn, id, kind, thread, path, model string) string {
	m := "null"
	if model != "" {
		m = fmt.Sprintf("%q", model)
	}
	return itemNotification(method, turn, fmt.Sprintf(`{"type":"subAgentActivity","id":%q,"kind":%q,"agentThreadId":%q,"agentPath":%q,"model":%s,"reasoningEffort":null}`,
		id, kind, thread, path, m))
}

// TestTheStartOfAnAgentWithoutASpawnCardIsItsCard follows an agent of
// codex's multi-agent tools of 0.178.0: its started activity is its
// spawn card, which a view can open (Run.ID), running in the background
// past its turn's end, until an activity or its own turn's end ends it,
// and interrupted when the session ends.
func TestTheStartOfAnAgentWithoutASpawnCardIsItsCard(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("spawn a scout", turnOne)
	s.w.frame(turnStarted(turnOne))
	s.until("the turn", func(ev harness.Event) bool { return ev.Turn != nil })

	card := func(what, id string) harness.Item {
		t.Helper()
		evs := s.until(what, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == id })
		return *evs[len(evs)-1].Item
	}
	s.w.frame(childStarted(childOne, threadID, "Bernoulli", ""))
	s.w.frame(activity(noteItemCompleted, turnOne, "call_1", "started", childOne, "/root/scout", "gpt-6-luna"))
	want := harness.Item{ID: "call_1", Turn: turnOne, Type: harness.ItemSubagent, State: harness.ItemRunning, Tool: "spawnAgent", Text: "scout", Agent: "Bernoulli",
		Run: harness.AgentRun{Kind: harness.AgentThread, ID: childOne, Model: "gpt-6-luna", Background: true, Last: "started"}}
	if it := card("the start", "call_1"); !reflect.DeepEqual(it, want) {
		t.Fatalf("the spawn card:\n got %+v\nwant %+v", it, want)
	}
	// The turn's end leaves it running.
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	evs := s.until("the end of the turn", endedTurn)
	if slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == "call_1" }) {
		t.Fatalf("the turn's end touched the card: %s", eventsText(evs))
	}
	// The end of the child's turn ends it; a later message to the agent
	// runs it again, and its completed activity ends it done, in another
	// turn of the session's.
	s.w.frame(onThread(turnCompletedNote(childTurn, "completed"), childOne))
	if it := card("the child's turn's end", "call_1"); it.State != harness.ItemDone || it.Turn != turnOne {
		t.Fatalf("the card after the child's turn: %+v", it)
	}
	// An activity while no turn of the session's runs updates the card
	// and begins no turn.
	s.w.frame(activity(noteItemCompleted, turnOne, "call_1b", "interacted", childOne, "/root/scout", ""))
	evs = s.until("the activity while idle", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == "call_1" })
	if it := evs[len(evs)-1].Item; it.State != harness.ItemRunning || slices.ContainsFunc(evs, func(ev harness.Event) bool { return ev.Turn != nil }) {
		t.Fatalf("the activity while idle: %s", eventsText(evs))
	}
	// An agent whose turn ended before its start was told starts ended.
	s.w.frame(onThread(turnCompletedNote(childTurn, "failed"), childThree))
	s.w.frame(activity(noteItemCompleted, turnOne, "call_0", "started", childThree, "/root/quick", ""))
	if it := card("the late start", "call_0"); it.State != harness.ItemFailed || it.Run.ID != childThree {
		t.Fatalf("the card of an agent that ended before its start: %+v", it)
	}
	s.start("ask the scout again", turnTwo)
	s.w.frame(turnStarted(turnTwo))
	s.w.frame(activity(noteItemCompleted, turnTwo, "call_2", "interacted", childOne, "/root/scout", ""))
	if it := card("the message", "call_1"); it.State != harness.ItemRunning || it.Run.Last != "interacted" {
		t.Fatalf("the card after the message: %+v", it)
	}
	s.w.frame(activity(noteItemCompleted, turnTwo, "done-1", "completed", childOne, "/root/scout", ""))
	if it := card("the completion", "call_1"); it.State != harness.ItemDone || it.Run.Last != "completed" || it.Run.Model != "gpt-6-luna" {
		t.Fatalf("the card after the completion: %+v", it)
	}
	// A second agent, still running as the session ends, is interrupted.
	s.w.frame(activity(noteItemCompleted, turnTwo, "call_3", "started", childTwo, "/root/judge", ""))
	if it := card("the second start", "call_3"); it.State != harness.ItemRunning || it.Agent != "" || it.Text != "judge" {
		t.Fatalf("the second card: %+v", it)
	}
	s.Close()
	evs = s.rest()
	i := slices.IndexFunc(evs, func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == "call_3" })
	if i < 0 || evs[i].Item.State != harness.ItemInterrupted {
		t.Fatalf("the second card as the session ended: %s", eventsText(evs))
	}
	if slices.ContainsFunc(evs, func(ev harness.Event) bool {
		return ev.Item != nil && (ev.Item.ID == "call_2" || ev.Item.ID == "done-1" || ev.Item.ID == "call_1")
	}) {
		t.Fatalf("an activity became an item, or the ended card changed: %s", eventsText(evs))
	}
}

func TestNotificationsBeforeTheForkIsAnsweredAreTheSessionsOwn(t *testing.T) {
	w := newWire(t)
	type started struct {
		s   harness.Session
		err error
	}
	ch := make(chan started, 1)
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		s, err := testDriver().Start(context.Background(), sp, harness.Options{Resume: "thread-0", Fork: true})
		ch <- started{s, err}
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	w.next() // initialized
	fork := w.expect(methodThreadFork)
	// The fork's thread has no id the driver knows yet: what comes before
	// the answer is its own, and is kept for after the Session event.
	w.frame(`{"method":"thread/status/changed","params":{"threadId":"` + threadID + `","status":{"type":"active","activeFlags":[]}}}`)
	w.answer(fork, `{"thread":{"id":"`+threadID+`"},"model":"gpt-6-luna","reasoningEffort":null,"cwd":"/w"}`)
	st := <-ch
	if st.err != nil {
		t.Fatal(st.err)
	}
	s := &session{Session: st.s.(*Session), w: w, t: t}
	if ev := s.event(); ev.Session == nil || ev.Session.ID != threadID {
		t.Fatalf("the first event: %+v", ev)
	}
	if ev := s.event(); ev.Status == nil || ev.Status.State != harness.StatusWorking {
		t.Fatalf("the status before the answer was lost: %+v", ev)
	}
	// After it, the thread forked from is another thread.
	w.frame(
		`{"method":"thread/status/changed","params":{"threadId":"thread-0","status":{"type":"active","activeFlags":["waitingOnApproval"]}}}`,
		`{"method":"thread/status/changed","params":{"threadId":"`+threadID+`","status":{"type":"idle"}}}`,
	)
	if ev := s.event(); ev.Status == nil || ev.Status.State != harness.StatusIdle || ev.Status.Text != "idle" {
		t.Fatalf("after the answer: %+v", ev)
	}
}

// agentTranscript calls AgentTranscript on a goroutine, for a test to
// play the app-server's side meanwhile.
func (s *session) agentTranscript(run harness.AgentRun, sub string) <-chan transcriptResult {
	ch := make(chan transcriptResult, 1)
	go func() {
		doc, err := s.AgentTranscript(context.Background(), run, sub)
		ch <- transcriptResult{doc, err}
	}()
	return ch
}

type transcriptResult struct {
	doc harness.AgentDoc
	err error
}

func wait(t *testing.T, ch <-chan transcriptResult) transcriptResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("AgentTranscript did not return")
	}
	return transcriptResult{}
}

// threadRead is the answer of thread/read for a child of parent.
func threadRead(id, parent, status, preview string) string {
	p := "null"
	if parent != "" {
		p = fmt.Sprintf("%q", parent)
	}
	return fmt.Sprintf(`{"thread":{"id":%q,"parentThreadId":%s,"agentNickname":null,"agentRole":null,"preview":%q,"ephemeral":false,`+
		`"status":{"type":%q},"cwd":"/w","createdAt":1,"updatedAt":2,"path":null,"name":null,"turns":[]}}`, id, p, preview, status)
}

// turnsPageOf is a page of thread/turns/list: turns of n agent messages
// each, named by turn, and the cursor after it, "" for none.
func turnsPageOf(next string, turns ...turnSpec) string {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	for i, tr := range turns {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%q,"status":%q,"items":[`, tr.id, tr.status)
		for j := range tr.items {
			if j > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"type":"agentMessage","id":"%s-m%d","text":"step %d","phase":"commentary"}`, tr.id, j, j)
		}
		b.WriteString(`]}`)
	}
	b.WriteString(`],"nextCursor":`)
	if next == "" {
		b.WriteString("null}")
	} else {
		fmt.Fprintf(&b, "%q}", next)
	}
	return b.String()
}

type turnSpec struct {
	id, status string
	items      int
}

func TestAgentTranscriptRefusesWhatNamesNoAgentThreadWithoutAsking(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	for _, c := range []struct {
		name string
		run  harness.AgentRun
		sub  string
	}{
		{"a path", harness.AgentRun{Kind: harness.AgentThread, ID: "../../etc/passwd"}, ""},
		{"no id", harness.AgentRun{Kind: harness.AgentThread}, ""},
		{"an id with a separator", harness.AgentRun{Kind: harness.AgentThread, ID: "0193a6f0-0000-7000-8000/00000000c001"}, ""},
		{"a claude agent", harness.AgentRun{Kind: harness.AgentTask, ID: childOne}, ""},
		{"a workflow's agent", harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "agent-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.AgentTranscript(context.Background(), c.run, c.sub); !errors.Is(err, harness.ErrNoTranscript) {
				t.Fatalf("AgentTranscript = %v, want ErrNoTranscript", err)
			}
		})
	}
	s.w.quiet(50*time.Millisecond, "nothing names an agent thread")
}

func TestAgentTranscriptOfAThreadCodexDoesNotKnowIsNone(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	m := s.w.expect(methodThreadRead)
	if m.Params["threadId"] != childOne || m.Params["includeTurns"] != false {
		t.Fatalf("thread/read = %s", m.raw)
	}
	s.w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"thread not found: %s"}}`, m.ID, childOne))
	r := wait(t, ch)
	var rpc *RPCError
	if !errors.Is(r.err, harness.ErrNoTranscript) || !errors.As(r.err, &rpc) {
		t.Fatalf("AgentTranscript = %v, want ErrNoTranscript and the RPC error", r.err)
	}
}

func TestAgentTranscriptReadsOnlyTheSessionsOwnAgents(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})

	// A thread of no parent is no agent of this session's.
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, "", "idle", "hello"))
	if r := wait(t, ch); !errors.Is(r.err, harness.ErrNoTranscript) {
		t.Fatalf("a thread of no parent: %v", r.err)
	}
	// Nor is one whose parents lead elsewhere.
	ch = s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, childTwo, "idle", "hello"))
	m := s.w.expect(methodThreadRead)
	if m.Params["threadId"] != childTwo {
		t.Fatalf("the parent's read: %s", m.raw)
	}
	s.w.answer(m, threadRead(childTwo, "", "idle", "a session of its own"))
	if r := wait(t, ch); !errors.Is(r.err, harness.ErrNoTranscript) {
		t.Fatalf("a thread of another session: %v", r.err)
	}
	// One whose parent's parent is the session's thread is its agent's
	// agent, whatever this connection saw of it (a resumed session saw
	// nothing).
	ch = s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childThree}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childThree, childTwo, "idle", "dig deeper\nand report"))
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childTwo, threadID, "idle", "look around"))
	turns := s.w.expect(methodThreadTurns)
	if turns.Params["threadId"] != childThree || turns.Params["sortDirection"] != sortDescending || turns.Params["itemsView"] != itemsFull {
		t.Fatalf("thread/turns/list = %s", turns.raw)
	}
	s.w.answer(turns, turnsPageOf("", turnSpec{"turn-a", "completed", 1}))
	r := wait(t, ch)
	if r.err != nil || r.doc.Title != "dig deeper" || r.doc.State != harness.ItemDone || len(r.doc.Items) != 1 {
		t.Fatalf("the agent's agent: %+v, %v", r.doc, r.err)
	}
}

func TestAgentTranscriptPagesTheChildsTurnsNewestFirst(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("spawn a scout", turnOne)
	s.w.frame(
		turnStarted(turnOne),
		childStarted(childOne, threadID, "Scout", "explorer"),
		collabItem(noteItemCompleted, turnOne, "spawn-1", "spawnAgent", "completed", `"`+childOne+`"`, ``),
	)
	s.until("the spawn", func(ev harness.Event) bool { return ev.Item != nil && ev.Item.ID == "spawn-1" })

	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	// A child the session's own collab item named needs no lineage.
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "active", "find the callers of lex"))
	m := s.w.expect(methodThreadTurns)
	if _, ok := m.Params["cursor"]; ok || m.Params["limit"] != float64(readTurnPage) {
		t.Fatalf("the first page: %s", m.raw)
	}
	s.w.answer(m, turnsPageOf("older", turnSpec{"turn-c", "inProgress", 1}, turnSpec{"turn-b", "completed", 2}))
	m = s.w.expect(methodThreadTurns)
	if m.Params["cursor"] != "older" {
		t.Fatalf("the second page: %s", m.raw)
	}
	s.w.frame(fmt.Sprintf(`{"id":%s,"result":{"data":[{"id":"turn-a","status":"completed","items":[`+
		`{"type":"userMessage","id":"u1","content":[{"type":"text","text":"find the callers of lex","text_elements":[]}]},`+
		`{"type":"commandExecution","id":"x1","command":"rg lex(","cwd":"/w","status":"inProgress","commandActions":[],"aggregatedOutput":"","exitCode":null,"durationMs":null}]}],"nextCursor":null}}`, m.ID))
	r := wait(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	var ids []string
	for _, it := range r.doc.Items {
		ids = append(ids, it.ID)
	}
	if want := []string{"u1", "x1", "turn-b-m0", "turn-b-m1", "turn-c-m0"}; !slices.Equal(ids, want) {
		t.Fatalf("the items %q, want %q", ids, want)
	}
	if r.doc.Title != "Scout" || r.doc.State != harness.ItemRunning || r.doc.Omitted != 0 {
		t.Fatalf("the doc: %+v", r.doc)
	}
	if it := r.doc.Items[0]; it.Type != harness.ItemUser || it.Text != "find the callers of lex" {
		t.Fatalf("the prompt: %+v", it)
	}
	if it := r.doc.Items[1]; it.State != harness.ItemInterrupted {
		t.Fatalf("a command of an ended turn left in progress: %+v", it)
	}
	if it := r.doc.Items[4]; it.State != harness.ItemRunning {
		t.Fatalf("an item of the running turn: %+v", it)
	}
}

func TestAgentTranscriptKeepsTheNewestItemsAndCountsTheRest(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.w.frame(childStarted(childOne, threadID, "", ""))
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "notLoaded", "count to many"))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("older", turnSpec{"turn-new", "interrupted", harness.MaxAgentItems - 3}))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("", turnSpec{"turn-mid", "completed", 5}, turnSpec{"turn-old", "completed", 4}))
	r := wait(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if len(r.doc.Items) != harness.MaxAgentItems || r.doc.Omitted != 4+2 {
		t.Fatalf("%d items, %d omitted; want %d and 6", len(r.doc.Items), r.doc.Omitted, harness.MaxAgentItems)
	}
	if first, last := r.doc.Items[0].ID, r.doc.Items[len(r.doc.Items)-1].ID; first != "turn-mid-m2" || last != fmt.Sprintf("turn-new-m%d", harness.MaxAgentItems-4) {
		t.Fatalf("the items run from %s to %s", first, last)
	}
	if r.doc.Title != "count to many" || r.doc.State != harness.ItemInterrupted {
		t.Fatalf("the doc: %q %s", r.doc.Title, r.doc.State)
	}
}

func TestAgentTranscriptOfAnEndedSessionSaysSo(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.Close()
	s.rest()
	_, err := s.AgentTranscript(context.Background(), harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	if !errors.Is(err, harness.ErrClosed) || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("AgentTranscript after Close = %v", err)
	}

	// One that ends while a read waits.
	s, _ = startWire(t, testDriver(), harness.Options{})
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.expect(methodThreadRead)
	s.w.end(1)
	if r := wait(t, ch); !errors.Is(r.err, harness.ErrClosed) || !strings.Contains(r.err.Error(), "ended") {
		t.Fatalf("AgentTranscript as the app-server ends = %v", r.err)
	}
}

func TestAThreadIDIsACanonicalUUID(t *testing.T) {
	for id, want := range map[string]bool{
		childOne:                                 true,
		strings.ToUpper(childOne):                true,
		"0193a6f0000070008000000000000c001":      false,
		"0193a6f0-0000-7000-8000-00000000c00g":   false,
		"0193a6f0-0000-7000-8000-00000000c0011":  false,
		"..":                                     false,
		"0193a6f0-0000-7000-8000_00000000c001":   false,
		"0193a6f0-0000-7000-8000-00000000c001\n": false,
	} {
		if got := isThreadID(id); got != want {
			t.Errorf("isThreadID(%q) = %v", id, got)
		}
	}
}

// Once the newest pages fill the window of a transcript, no older page
// can add an item to it: the read stops there, and Omitted says that
// items came before.
func TestAgentTranscriptStopsPagingOnceItsWindowIsFull(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.w.frame(childStarted(childOne, threadID, "", ""))
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "idle", "count to many"))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("older", turnSpec{"turn-new", "completed", harness.MaxAgentItems}))
	r := wait(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if len(r.doc.Items) != harness.MaxAgentItems || r.doc.Omitted < 1 {
		t.Fatalf("%d items, %d omitted; want %d and some", len(r.doc.Items), r.doc.Omitted, harness.MaxAgentItems)
	}
	s.w.quiet(100*time.Millisecond, "the window is full")
}

// An older page that fails, or does not come within the read's time,
// costs only what it would have added: the newer items read already are
// the transcript, and Omitted says that some before them are not.
func TestAgentTranscriptKeepsTheNewestPagesWhenAnOlderOneFails(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.w.frame(childStarted(childOne, threadID, "", ""))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	bg := make(chan transcriptResult, 1)
	go func() {
		doc, err := s.AgentTranscript(ctx, harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
		bg <- transcriptResult{doc, err}
	}()
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "active", "look around"))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("older", turnSpec{"turn-new", "inProgress", 3}))
	s.w.expect(methodThreadTurns) // never answered
	r := wait(t, bg)
	if r.err != nil {
		t.Fatalf("the read failed for its older page: %v", r.err)
	}
	if len(r.doc.Items) != 3 || r.doc.Omitted < 1 || r.doc.State != harness.ItemRunning {
		t.Fatalf("%d items, %d omitted, %s; want 3, some and running", len(r.doc.Items), r.doc.Omitted, r.doc.State)
	}

	// An older page Codex refuses is the same.
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "idle", "look around"))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("older", turnSpec{"turn-new", "completed", 2}))
	m := s.w.expect(methodThreadTurns)
	s.w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"no such cursor"}}`, m.ID))
	if r := wait(t, ch); r.err != nil || len(r.doc.Items) != 2 || r.doc.Omitted < 1 {
		t.Fatalf("an older page refused: %d items, %d omitted, %v", len(r.doc.Items), r.doc.Omitted, r.err)
	}
	// The first page failing is the read failing.
	ch = s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "idle", "look around"))
	m = s.w.expect(methodThreadTurns)
	s.w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"thread not loaded"}}`, m.ID))
	if r := wait(t, ch); r.err == nil {
		t.Fatalf("the first page refused gave %+v", r.doc)
	}
}

// pending is the number of the session's calls that wait for an answer,
// and of the lines that wait for the writer.
func (s *session) pending() (calls, queued int) {
	s.mu.Lock()
	calls = len(s.calls)
	s.mu.Unlock()
	s.wmu.Lock()
	queued = len(s.wq)
	s.wmu.Unlock()
	return calls, queued
}

// An app-server that takes the reads of an agent's transcript and never
// answers them leaves nothing behind once each read has given up: no
// call waits for its answer, no line waits for the writer, and an answer
// that comes after all is dropped as the late answer it is.
func TestAgentReadsThatTimeOutLeaveNoCallNorLineBehind(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.w.frame(childStarted(childOne, threadID, "", ""))
	read := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := s.AgentTranscript(ctx, harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
		return err
	}
	var first message
	for i := range 20 {
		if err := read(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("read %d: %v", i, err)
		}
		m := s.w.expect(methodThreadRead)
		if i == 0 {
			first = m
		}
	}
	if calls, queued := s.pending(); calls != 0 || queued != 0 {
		t.Fatalf("after the reads gave up %d calls wait for an answer and %d lines for the writer", calls, queued)
	}
	unknown := s.frames.Counts().Unknown
	s.w.answer(first, threadRead(childOne, threadID, "idle", "late"))
	// The session goes on: a read answered in time works.
	ch := s.agentTranscript(harness.AgentRun{Kind: harness.AgentThread, ID: childOne}, "")
	s.w.answer(s.w.expect(methodThreadRead), threadRead(childOne, threadID, "idle", "on time"))
	s.w.answer(s.w.expect(methodThreadTurns), turnsPageOf("", turnSpec{"turn-a", "completed", 1}))
	if r := wait(t, ch); r.err != nil || len(r.doc.Items) != 1 {
		t.Fatalf("a read after the late answer: %+v, %v", r.doc, r.err)
	}
	if got := s.frames.Counts().Unknown; got != unknown {
		t.Fatalf("the late answer counts as an unknown frame (%d, was %d)", got, unknown)
	}

	// A writer that cannot write: the reads queued behind the one it
	// writes are taken back as they give up, and never written.
	s.w.mu.Lock()
	for i := range 20 {
		if err := read(); !errors.Is(err, context.DeadlineExceeded) {
			s.w.mu.Unlock()
			t.Fatalf("read %d behind a stalled writer: %v", i, err)
		}
	}
	calls, queued := s.pending()
	s.w.mu.Unlock()
	if calls != 0 || queued != 0 {
		t.Fatalf("behind a stalled writer %d calls wait for an answer and %d lines for the writer", calls, queued)
	}
	s.w.expect(methodThreadRead) // the one the writer was writing
	s.w.quiet(100*time.Millisecond, "the reads that gave up are not written")
}
