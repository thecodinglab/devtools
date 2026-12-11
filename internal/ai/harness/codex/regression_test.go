package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// shortDriver is a testDriver whose initTimeout and exitGrace are short.
func shortDriver(init, grace time.Duration) *Driver {
	d := testDriver()
	d.initTimeout, d.exitGrace = init, grace
	return d
}

// drain returns the events that arrive until none has for quiet.
func (s *session) drain(quiet time.Duration) []harness.Event {
	var evs []harness.Event
	for {
		select {
		case ev, open := <-s.Events():
			if !open {
				return evs
			}
			evs = append(evs, ev)
		case <-time.After(quiet):
			return evs
		}
	}
}

func (s *session) queued() int {
	s.emu.Lock()
	defer s.emu.Unlock()
	return len(s.evq)
}

// returns waits for done, and fails when it takes longer than 5s.
func returns(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("still blocked: %s", what)
	}
}

// probeWire runs Probe over w and answers it: initialize, model/list and
// account/read. The returned channel is closed when Probe has returned.
func probeWire(t *testing.T, d *Driver, w *wire) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		defer close(done)
		if _, err := d.Probe(context.Background(), sp); err != nil {
			t.Errorf("Probe = %v", err)
		}
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	w.next() // initialized
	w.answer(w.expect(methodModelList), `{"data":[],"nextCursor":null}`)
	w.answer(w.expect(methodAccountRead), `{"account":null,"requiresOpenaiAuth":false}`)
	return done
}

func TestTwoNetworkAmendmentsForOneHostAnswerWithTheirOwnDecision(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("fetch it", turnOne)
	allow := `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"allow","host":"example.com"}}}`
	deny := `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"deny","host":"example.com"}}}`
	s.w.frame(turnStarted(turnOne), fmt.Sprintf(`{"method":"item/commandExecution/requestApproval","id":5,"params":{"threadId":%q,"turnId":%q,"itemId":"exec-1","startedAtMs":1,`+
		`"command":"curl example.com","reason":null,"availableDecisions":["accept",%s,%s,"accept","decline"]}}`, threadID, turnOne, allow, deny))
	evs := s.until("the approval", func(ev harness.Event) bool { return ev.Request != nil })
	want := []string{
		"accept",
		"applyNetworkPolicyAmendment (allow example.com)",
		"applyNetworkPolicyAmendment (deny example.com)",
		"accept #2",
		"decline",
	}
	if got := evs[len(evs)-1].Request.Decisions; !slices.Equal(got, want) {
		t.Fatalf("the decisions are %q, want %q", got, want)
	}
	if err := s.Answer(context.Background(), "5", harness.Answer{Decision: want[2]}); err != nil {
		t.Fatal(err)
	}
	if m := s.w.next(); m.raw != `{"id":5,"result":{"decision":`+deny+`}}` {
		t.Fatalf("choosing deny answered %s", m.raw)
	}
}

func TestShutdownEndsWhenAProcessTheHarnessStartedHoldsItsPipes(t *testing.T) {
	const grace = 100 * time.Millisecond

	// The app-server exits by itself, and a process it started keeps its
	// stderr open: the events still end, and the pipes are closed.
	s, _ := startWire(t, shortDriver(0, grace), harness.Options{})
	s.w.heldErr = true
	s.w.end(0)
	s.rest()
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	returns(t, closed, "Close after the harness exited with its stderr held")
	if !s.w.isClosed() {
		t.Fatal("the pipes were not closed")
	}

	// Close, and the process keeps stdout and stderr open.
	s, _ = startWire(t, shortDriver(0, grace), harness.Options{})
	s.w.heldOut, s.w.heldErr = true, true
	closed = make(chan struct{})
	go func() { s.Close(); close(closed) }()
	returns(t, closed, "Close with stdout and stderr held")
	s.rest()

	// A probe whose app-server leaves its output to a process it started.
	for _, held := range []struct{ out, err bool }{{true, false}, {false, true}, {true, true}} {
		w := newWire(t)
		w.heldOut, w.heldErr = held.out, held.err
		returns(t, probeWire(t, shortDriver(0, grace), w), fmt.Sprintf("Probe with stdout held %v, stderr held %v", held.out, held.err))
		if !w.isClosed() {
			t.Fatalf("the probe left the pipes open (stdout held %v, stderr held %v)", held.out, held.err)
		}
	}

	// A failed start: the thread is refused and the process holds stderr.
	w := newWire(t)
	w.heldErr = true
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	started := make(chan struct{})
	go func() {
		defer close(started)
		if _, err := shortDriver(0, grace).Start(context.Background(), sp, harness.Options{}); err == nil {
			t.Error("Start with a refused thread succeeded")
		}
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	w.next() // initialized
	w.frame(`{"id":` + string(w.expect(methodThreadStart).ID) + `,"error":{"code":-32600,"message":"no"}}`)
	returns(t, started, "Start that failed with the stderr held")
}

func TestThePipesAreClosedAfterAProbeAndASession(t *testing.T) {
	w := newWire(t)
	<-probeWire(t, testDriver(), w)
	if !w.isClosed() {
		t.Fatal("the probe reaped the app-server without closing its pipes")
	}

	s, _ := startWire(t, testDriver(), harness.Options{})
	s.Close()
	s.rest()
	if !s.w.isClosed() {
		t.Fatal("the session ended without closing the pipes")
	}
}

func TestStderrNoticesStayWithinTheEventQueueWhileTheConsumerLags(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	const lines = 3072
	for i := range lines {
		s.w.stderr(fmt.Sprintf("line %d\n", i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.HasSuffix(string(s.Stderr()), fmt.Sprintf("line %d\n", lines-1)) {
		if time.Now().After(deadline) {
			t.Fatal("stderr was not drained into the ring")
		}
		time.Sleep(time.Millisecond)
	}
	if n := s.queued(); n > eventQueue {
		t.Fatalf("%d events queued for a lagging consumer, more than the bound of %d", n, eventQueue)
	}

	// Once the consumer reads again, the next line says how many were not
	// shown; every line is either shown or counted.
	shown := 0
	for _, ev := range s.drain(100 * time.Millisecond) {
		if ev.Notice != nil && ev.Notice.Code == harness.NoticeStderr {
			shown++
		}
	}
	s.w.stderr("after\n")
	evs := s.until("the notice of the next line", func(ev harness.Event) bool {
		return ev.Notice != nil && ev.Notice.Text == "after"
	})
	if len(evs) != 2 || evs[0].Notice == nil {
		t.Fatalf("the next line came with %s", eventsText(evs))
	}
	var skipped int
	if _, err := fmt.Sscanf(evs[0].Notice.Text, "[%d lines of stderr not shown]", &skipped); err != nil || shown+skipped != lines {
		t.Fatalf("%d lines shown and %q, want %d in all", shown, evs[0].Notice.Text, lines)
	}
}

func TestTwoServersThatGiveOneVariableDifferentValuesAreRefused(t *testing.T) {
	d := testDriver()
	d.Env = []string{"PATH=/bin"}
	started := false
	sp := spawnFunc(func(ctx context.Context, argv, e []string, dir string) (harness.Pipe, error) {
		started = true
		return nil, context.Canceled
	})
	_, err := d.Start(context.Background(), sp, harness.Options{MCP: []harness.MCPServer{
		{Name: "one", Command: "x", Env: map[string]string{"TOKEN": "secret-one"}},
		{Name: "two", Command: "y", Env: map[string]string{"TOKEN": "secret-two"}},
	}})
	if err == nil || started {
		t.Fatalf("Start = %v, started %v; want it refused", err, started)
	}
	if msg := err.Error(); !strings.Contains(msg, "TOKEN") || strings.Contains(msg, "secret") {
		t.Fatalf("the error %q must name the variable and no value", msg)
	}

	// The same value for both is no conflict.
	env, err := serverEnv([]string{"PATH=/bin"}, []harness.MCPServer{
		{Name: "one", Env: map[string]string{"TOKEN": "same"}},
		{Name: "two", Env: map[string]string{"TOKEN": "same"}},
	})
	if err != nil || !slices.Equal(env, []string{"PATH=/bin", "TOKEN=same"}) {
		t.Fatalf("serverEnv = %q, %v", env, err)
	}
}

func TestAnInterruptAndSendCodexRefusesIsNeverSent(t *testing.T) {
	type sent struct {
		ref harness.TurnRef
		err error
	}
	now := func(s *session) chan sent {
		ch := make(chan sent, 1)
		go func() {
			ref, err := s.Send(context.Background(), harness.Input{Text: "instead", Delivery: harness.Now})
			ch <- sent{ref, err}
		}()
		return ch
	}

	// Codex refuses the interrupt as the turn finishes, and then ends the
	// turn: Send fails, and the message is not started after the turn.
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	s.w.frame(turnStarted(turnOne))
	ch := now(s)
	m := s.w.expect(methodTurnInterrupt)
	s.w.frame(`{"id":`+string(m.ID)+`,"error":{"code":-32600,"message":"the turn is finishing"}}`, turnCompletedNote(turnOne, "completed"))
	if r := <-ch; r.err == nil {
		t.Fatalf("Send = %q, nil; want the refusal", r.ref)
	}
	s.until("the end of the turn", endedTurn)
	s.w.quiet(100*time.Millisecond, "the interrupt-and-send was refused")

	// After a refusal the next one interrupts again.
	s.start("two", turnTwo)
	ch = now(s)
	s.w.frame(`{"id":` + string(s.w.expect(methodTurnInterrupt).ID) + `,"error":{"code":-32600,"message":"not now"}}`)
	if r := <-ch; r.err == nil {
		t.Fatal("the second refusal was not reported")
	}
	ch = now(s)
	s.w.answer(s.w.expect(methodTurnInterrupt), `{}`)
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}

	// The turn ends before the refusal arrives: the message has started,
	// so Send reports it sent.
	s, _ = startWire(t, testDriver(), harness.Options{})
	s.start("one", turnOne)
	ch = now(s)
	m = s.w.expect(methodTurnInterrupt)
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	if start := s.w.expect(methodTurnStart); !strings.Contains(start.raw, `"text":"instead"`) {
		t.Fatalf("after the turn the driver started %s", start.raw)
	}
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"no turn to interrupt"}}`)
	if r := <-ch; r.err != nil || r.ref == "" {
		t.Fatalf("Send = %q, %v; want the message sent", r.ref, r.err)
	}
}

func TestTheOutputAStreamShowedSurvivesAnInterrupt(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{})
	s.start("run it", turnOne)
	delta := func(method, item, text string) string {
		return fmt.Sprintf(`{"method":%q,"params":{"threadId":%q,"turnId":%q,"itemId":%q,"delta":%q}}`, method, threadID, turnOne, item, text)
	}
	s.w.frame(
		turnStarted(turnOne),
		itemNotification(noteItemStarted, turnOne, `{"type":"agentMessage","id":"msg_1","text":"","phase":"commentary"}`),
		delta(noteAgentDelta, "msg_1", "Runn"),
		delta(noteAgentDelta, "msg_1", "ing."),
		itemNotification(noteItemStarted, turnOne, `{"type":"commandExecution","id":"exec-1","command":"make","cwd":"/w","status":"inProgress","commandActions":[],"aggregatedOutput":null,"exitCode":null,"durationMs":null}`),
		delta(noteCommandDelta, "exec-1", "cc a.c\n"),
		delta(noteCommandDelta, "exec-1", "cc b.c\n"),
		itemNotification(noteItemStarted, turnOne, `{"type":"commandExecution","id":"exec-2","command":"ls","cwd":"/w","status":"inProgress","commandActions":[],"aggregatedOutput":null,"exitCode":null,"durationMs":null}`),
		delta(noteCommandDelta, "exec-2", "partial"),
		itemNotification(noteItemCompleted, turnOne, `{"type":"commandExecution","id":"exec-2","command":"ls","cwd":"/w","status":"completed","commandActions":[],"aggregatedOutput":"a.c\nb.c\n","exitCode":0,"durationMs":3}`),
		turnCompletedNote(turnOne, "interrupted"),
	)
	evs := s.until("the end of the turn", endedTurn)
	last := map[string]harness.Item{}
	for _, ev := range evs {
		if ev.Item != nil {
			last[ev.Item.ID] = *ev.Item
		}
	}
	if it := last["msg_1"]; it.State != harness.ItemInterrupted || it.Text != "Running." {
		t.Fatalf("the agent message ended %+v, want the streamed text", it)
	}
	if it := last["exec-1"]; it.State != harness.ItemInterrupted || it.Output != "cc a.c\ncc b.c\n" {
		t.Fatalf("the command ended %+v, want the streamed output", it)
	}
	// A completed snapshot replaces what was streamed.
	if it := last["exec-2"]; it.State != harness.ItemDone || it.Output != "a.c\nb.c\n" {
		t.Fatalf("the completed command ended %+v", it)
	}
}

func TestASteerIsInTheCoversOfATurnThatEndsRightAfterIt(t *testing.T) {
	for range 20 {
		s, _ := startWire(t, testDriver(), harness.Options{})
		s.start("one", turnOne)
		s.w.frame(turnStarted(turnOne))
		held, err := s.Send(context.Background(), harness.Input{Text: "two"})
		if err != nil {
			t.Fatal(err)
		}
		s.w.frame(turnCompletedNote(turnOne, "completed"))
		s.w.answer(s.w.expect(methodTurnStart), `{"turn":{"id":"`+turnTwo+`","status":"inProgress","error":null,"durationMs":null}}`)
		s.until("the held message's turn", func(ev harness.Event) bool {
			return ev.Turn != nil && ev.Turn.Phase == harness.TurnStarted && ev.Turn.Ref == held
		})

		type sent struct {
			ref harness.TurnRef
			err error
		}
		ch := make(chan sent, 1)
		go func() {
			ref, err := s.Send(context.Background(), harness.Input{Text: "also", Delivery: harness.Steer})
			ch <- sent{ref, err}
		}()
		m := s.w.expect(methodTurnSteer)
		// One write, so that the reader has the end of the turn at hand as
		// soon as it has handed the answer to Send.
		both := `{"id":` + string(m.ID) + `,"result":{"turnId":"` + turnTwo + `"}}` + "\n" + turnCompletedNote(turnTwo, "completed") + "\n"
		if _, err := io.WriteString(s.w.outW, both); err != nil {
			t.Fatal(err)
		}
		r := <-ch
		if r.err != nil || r.ref != turnTwo {
			t.Fatalf("Send with steer = %q, %v", r.ref, r.err)
		}
		evs := s.until("the end of the turn", endedTurn)
		end := evs[len(evs)-1].Turn
		if end.Ref != held || !slices.Contains(end.Covers, r.ref) {
			t.Fatalf("the end of the steered turn is %+v; want the ref %s and the steer %s covered", end, held, r.ref)
		}
		s.Close()
	}
}

func TestTheEndOfAProbesContextEndsAReadThatAHeldPipeKeepsWaiting(t *testing.T) {
	// A process the app-server started outside its process group holds
	// stdout open: the kill of the group ends no read, so only closing the
	// pipes does, and that must come with ctx, not with initTimeout.
	d := shortDriver(time.Minute, 200*time.Millisecond)
	w := newWire(t)
	w.mu.Lock()
	w.heldOut, w.heldErr = true, true
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		_, err := d.Probe(ctx, sp)
		done <- err
	}()
	w.expect(methodInitialize)
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.HasPrefix(err.Error(), "codex:") || !errors.Is(err, context.Canceled) {
			t.Fatalf("Probe after its ctx ended = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Probe still waits for an answer after its ctx ended")
	}
	if !w.isClosed() {
		t.Fatal("the probe returned without closing the pipes")
	}
}

func TestTwoViewsCompletingAtOnceEachGetTheirMatches(t *testing.T) {
	// Two views of one session search at once. The wire answers as Codex
	// 0.174.0 does: a search still running when another with its
	// cancellation token arrives is cancelled and answers no files, a
	// success. A token shared by the session's searches would empty the
	// first view's completion.
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		paths []string
		err   error
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go func() { p, err := s.Complete(ctx, "main"); first <- result{p, err} }()
	a := s.w.expect(methodFuzzySearch)
	go func() { p, err := s.Complete(ctx, "read"); second <- result{p, err} }()
	b := s.w.expect(methodFuzzySearch)
	if a.Params["query"] != "main" || b.Params["query"] != "read" {
		t.Fatalf("the searches were written %s, %s", a.raw, b.raw)
	}
	if tok := a.Params["cancellationToken"]; tok != nil && tok == b.Params["cancellationToken"] {
		s.w.answer(a, `{"files":[]}`)
	} else {
		s.w.answer(a, `{"files":[{"root":"/w","path":"cmd/main.go","match_type":"file","score":9}]}`)
	}
	s.w.answer(b, `{"files":[{"root":"/w","path":"README.md","match_type":"file","score":9}]}`)
	if r := <-first; r.err != nil || !slices.Equal(r.paths, []string{"cmd/main.go"}) {
		t.Fatalf("the first view's completion = %q, %v; the second view's search cancelled it", r.paths, r.err)
	}
	if r := <-second; r.err != nil || !slices.Equal(r.paths, []string{"README.md"}) {
		t.Fatalf("the second view's completion = %q, %v", r.paths, r.err)
	}
}

// usageNote is a thread/tokenUsage/updated of turn with the thread's
// total and the last request's input and output.
func usageNote(turn string, totalIn, totalOut, lastIn, lastOut int64) string {
	return fmt.Sprintf(`{"method":"thread/tokenUsage/updated","params":{"threadId":%q,"turnId":%q,"tokenUsage":{"total":{"totalTokens":%d,"inputTokens":%d,"cachedInputTokens":0,"outputTokens":%d,"reasoningOutputTokens":0},"last":{"totalTokens":%d,"inputTokens":%d,"cachedInputTokens":0,"outputTokens":%d,"reasoningOutputTokens":0},"modelContextWindow":258400}}}`,
		threadID, turn, totalIn+totalOut, totalIn, totalOut, lastIn+lastOut, lastIn, lastOut)
}

// Codex 0.174.0 sends no thread/tokenUsage/updated after a thread/fork
// answer, so the fork's first turn has no reported total to start from
// (testdata/fork.ndjson). Its usage must still be its own, across every
// request it makes, and the next turn's must start from the total the
// first one left.
func TestTheFirstTurnOfAForkDoesNotCountItsParentsTokens(t *testing.T) {
	o := everyOption
	o.Resume, o.Fork = "thread-0", true
	s, _ := startWire(t, testDriver(), o)
	lastUsage := func(evs []harness.Event) *harness.Usage {
		var u *harness.Usage
		for _, ev := range evs {
			if ev.Usage != nil {
				u = ev.Usage
			}
		}
		return u
	}

	// The parent had used 1000 in and 10 out; the turn makes two requests.
	s.start("go on", turnOne)
	s.w.frame(turnStarted(turnOne),
		usageNote(turnOne, 1000+300, 10+5, 300, 5),
		usageNote(turnOne, 1000+300+320, 10+5+7, 320, 7),
		turnCompletedNote(turnOne, "completed"))
	if u := lastUsage(s.until("the first turn's end", endedTurn)); u == nil || u.In != 620 || u.Out != 12 || u.ContextUsed != 327 {
		t.Fatalf("the fork's first turn used %+v, want in 620, out 12, context 327", u)
	}

	s.start("and again", turnTwo)
	s.w.frame(turnStarted(turnTwo),
		usageNote(turnTwo, 1620+400, 22+4, 400, 4),
		turnCompletedNote(turnTwo, "completed"))
	if u := lastUsage(s.until("the second turn's end", endedTurn)); u == nil || u.In != 400 || u.Out != 4 {
		t.Fatalf("the fork's second turn used %+v, want in 400, out 4", u)
	}
}
