package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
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

func TestStderrNoticesStayWithinTheEventQueueWhileTheConsumerLags(t *testing.T) {
	s := startWire(t, testDriver())
	const lines = 1024
	for i := range lines {
		s.w.stderr(fmt.Sprintf("hook line %d\n", i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.HasSuffix(string(s.Stderr()), fmt.Sprintf("hook line %d\n", lines-1)) {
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

func TestProbeKillsAHarnessThatNeverAnswersOrNeverExits(t *testing.T) {
	d := shortDriver(200*time.Millisecond, 200*time.Millisecond)
	probe := func(w *wire) chan error {
		done := make(chan error, 1)
		sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
		go func() {
			_, err := d.Probe(context.Background(), sp)
			done <- err
		}()
		return done
	}
	returned := func(done chan error, what string) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("Probe still blocked: %s", what)
		}
		return nil
	}

	// A SessionStart hook that never lets claude answer initialize.
	w := newWire(t)
	done := probe(w)
	w.next()
	if err := returned(done, "no answer to initialize"); err == nil || !strings.Contains(err.Error(), "initialize") {
		t.Fatalf("Probe without an answer = %v", err)
	}

	// A harness that answers, then closes stdout and stderr but does not
	// exit.
	w = newWire(t)
	done = probe(w)
	req := w.next()
	w.frame(initFrame(req["request_id"].(string), TestedVersion))
	w.outW.Close()
	w.errW.Close()
	if err := returned(done, "the harness closed its output and stays"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	exited := w.exited
	w.mu.Unlock()
	if !exited {
		t.Fatal("the probe returned without killing the harness")
	}
}

func TestAnInterruptIsWrittenBeforeTheHeldMessageItsTurnsEndLetsGo(t *testing.T) {
	// The result of the interrupted turn races the interrupt. Whichever
	// wins, an interrupt meant for one turn must not reach the held
	// message written after it.
	for i := range 200 {
		s := startWire(t, testDriver())
		one, _ := s.send("one", harness.Queue)
		two, err := s.Send(context.Background(), harness.Input{Text: "two"})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- s.Interrupt(context.Background(), false) }()
		s.w.frame(resultOK(string(one)))

		var order []string
		for len(order) < 2 {
			line := s.w.next()
			switch {
			case sub(line, "request", "subtype") == "interrupt":
				order = append(order, "interrupt")
				s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + line["request_id"].(string) + `","response":{}}}`)
			case line["uuid"] == string(two):
				order = append(order, "two")
			default:
				t.Fatalf("the driver wrote %v", line)
			}
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if order[0] == "two" {
			// The interrupt came after the held message was written: it
			// must have been meant for that message's turn.
			s.mu.Lock()
			ok := s.cur != nil && s.cur.ref == string(two) && s.cur.interrupting
			s.mu.Unlock()
			if !ok {
				t.Fatalf("iteration %d: an interrupt for %s was written after the held message %s", i, one, two)
			}
		}
		s.w.end(-1)
	}
}

func TestAResultDoesNotCompleteARefItDoesNotList(t *testing.T) {
	s := startWire(t, testDriver())
	a, _ := s.send("a", harness.Queue)
	b, _ := s.send("b", harness.Steer)
	c, _ := s.send("c", harness.Now)
	completes := func(ev harness.Event, ref harness.TurnRef) bool {
		return endedTurn(ev) && (ev.Turn.Ref == ref || slices.Contains(ev.Turn.Covers, ref))
	}

	// Claude ends a's turn for the message with priority now and runs c
	// before b; its command_lifecycle says which one it started.
	s.w.frame(resultFrameText("success", "aborted_streaming", []string{string(a)}))
	s.until("the end of a", endedTurn)
	s.w.frame(lifecycle(c, "started"))
	evs := s.until("the start of c", func(ev harness.Event) bool { return ev.Turn != nil })
	if st := evs[len(evs)-1].Turn; st.Phase != harness.TurnStarted || st.Ref != c {
		t.Fatalf("after a: %+v, want c to start", st)
	}
	s.w.frame(resultOK(string(c)))
	evs = s.until("the end of c", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != c || len(end.Covers) != 0 {
		t.Fatalf("c's result ended %+v", end)
	}
	// b has not run: it is not complete, and nothing held goes before it.
	s.w.quiet(50*time.Millisecond, "b still waits for claude")
	for _, ev := range s.drain(50 * time.Millisecond) {
		if completes(ev, b) {
			t.Fatalf("b completed before claude ran it: %+v", ev.Turn)
		}
	}
	s.w.frame(lifecycle(b, "started"), resultOK(string(b)))
	evs = s.until("the end of b", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != b || end.ID != string(b) {
		t.Fatalf("b's result ended %+v", end)
	}

	// Without command_lifecycle the driver takes the first written message
	// for the next turn; a result that does not list it ends that turn
	// without its ref, and the message gets a turn of its own later.
	s = startWire(t, testDriver())
	a, _ = s.send("a", harness.Queue)
	b, _ = s.send("b", harness.Steer)
	c, _ = s.send("c", harness.Now)
	s.w.frame(resultFrameText("success", "aborted_streaming", []string{string(a)}))
	s.until("the end of a", endedTurn)
	s.w.frame(
		`{"type":"assistant","message":{"id":"msg_c","content":[{"type":"text","text":"for c"}]},"parent_tool_use_id":null}`,
		resultOK(string(c)),
	)
	evs = s.until("the end of the turn after a", endedTurn)
	end := evs[len(evs)-1].Turn
	if end.Ref == b || !slices.Equal(end.Covers, []harness.TurnRef{c}) {
		t.Fatalf("a result listing c alone ended %+v", end)
	}
	first := end.ID
	s.w.frame(
		`{"type":"assistant","message":{"id":"msg_b","content":[{"type":"text","text":"for b"}]},"parent_tool_use_id":null}`,
		resultOK(string(b)),
	)
	evs = s.until("the end of b", endedTurn)
	if end := evs[len(evs)-1].Turn; end.Ref != b || end.ID == first {
		t.Fatalf("b's result ended %+v; the turn before was %s", end, first)
	}
}

func TestSendWithAnEndedContextSendsNothing(t *testing.T) {
	s := startWire(t, testDriver())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ref, err := s.Send(ctx, harness.Input{Text: "never"}); err == nil {
		t.Fatalf("Send with an ended context while idle = %q, nil", ref)
	}
	s.w.quiet(50*time.Millisecond, "a message with an ended context is not written")

	one, _ := s.send("one", harness.Queue)
	for _, d := range []harness.Delivery{harness.Queue, harness.Steer, harness.Now} {
		if ref, err := s.Send(ctx, harness.Input{Text: "never", Delivery: d}); err == nil {
			t.Fatalf("Send %s with an ended context during a turn = %q, nil", d, ref)
		}
	}
	s.w.frame(resultOK(string(one)))
	s.until("the end of the turn", endedTurn)
	s.w.quiet(50*time.Millisecond, "no message with an ended context is held or written")
	for _, ev := range s.drain(50 * time.Millisecond) {
		if ev.Turn != nil || ev.Item != nil && ev.Item.Text == "never" {
			t.Fatalf("a message with an ended context made %+v", ev)
		}
	}
}

func TestTheTextAStreamShowedSurvivesTheEndOfItsTurn(t *testing.T) {
	s := startWire(t, testDriver())
	s.send("think and talk", harness.Queue)
	s.w.frame(
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1"}},"parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
	)
	s.until("the last delta", func(ev harness.Event) bool { return ev.Delta != nil && ev.Delta.Text == "lo" })
	// Claude dies before the assistant frames: the items are closed, and
	// their snapshots keep what the deltas showed.
	s.w.end(1)
	evs := s.rest()
	if it, _ := lastItem(evs, "msg_1"); it.State != harness.ItemInterrupted || it.Text != "Hello" {
		t.Fatalf("the agent item ended %+v, want the streamed text", it)
	}
	if it, _ := lastItem(evs, reasoningID("msg_1")); it.State != harness.ItemInterrupted || it.Text != "hmm" {
		t.Fatalf("the reasoning item ended %+v, want the streamed thinking", it)
	}

	// An assistant frame still replaces what was streamed.
	s = startWire(t, testDriver())
	ref, _ := s.send("talk", harness.Queue)
	s.w.frame(
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}},"api_message_id":"msg_1","parent_tool_use_id":null}`,
		`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"Hello there"}]},"parent_tool_use_id":null}`,
		resultOK(string(ref)),
	)
	evs = s.until("the end of the turn", endedTurn)
	if it, _ := lastItem(evs, "msg_1"); it.State != harness.ItemDone || it.Text != "Hello there" {
		t.Fatalf("the agent item ended %+v", it)
	}
}

func TestCloseLetsGoOfAConsumerThatStoppedReading(t *testing.T) {
	s := startWire(t, shortDriver(0, 100*time.Millisecond))
	// More notices than the channel and the queue hold, and nobody reads
	// them.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 4 * eventQueue {
			if _, err := io.WriteString(s.w.outW, "not json\n"); err != nil {
				return
			}
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for s.queued() < eventQueue {
		if time.Now().After(deadline) {
			t.Fatal("the event queue did not fill")
		}
		time.Sleep(time.Millisecond)
	}
	s.Close()
	select {
	case <-s.pumpDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump is still blocked on a consumer that has gone away")
	}
	wg.Wait()
}

func TestCloseStillDeliversEveryEventToAConsumerThatKeepsReading(t *testing.T) {
	s := startWire(t, shortDriver(0, 100*time.Millisecond))
	go func() {
		for range 4 * eventQueue {
			if _, err := io.WriteString(s.w.outW, "not json\n"); err != nil {
				return
			}
		}
		s.w.end(0)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.queued() < eventQueue {
		if time.Now().After(deadline) {
			t.Fatal("the event queue did not fill")
		}
		time.Sleep(time.Millisecond)
	}
	s.Close()
	// A slow reader, slower in all than the grace, takes the notice of
	// every line the reader handled (all but the answer to initialize).
	n := 0
	for ev := range s.Events() {
		if ev.Notice != nil && ev.Notice.Code == harness.NoticeBadFrame {
			n++
		}
		time.Sleep(time.Millisecond)
	}
	if handled := int(s.handled.Load()) - 1; n != handled || n < 2*eventQueue {
		t.Fatalf("a consumer that kept reading got %d notices of %d bad lines", n, handled)
	}
}

func TestModelSwitchesApplyInTheOrderClaudeAnsweredThem(t *testing.T) {
	// The model claude switched to is taken in when its answer arrives,
	// even when the caller has stopped waiting for it.
	s := startWire(t, testDriver())
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 2)
	go func() { errs <- s.SetModel(ctx, "opus", "") }()
	req := s.w.next()
	cancel()
	if err := <-errs; err == nil {
		t.Fatal("SetModel returned no error after its context ended")
	}
	s.w.frame(`{"type":"control_response","response":{"subtype":"success","request_id":"` + req["request_id"].(string) + `","response":{}}}`)
	s.until("the switch to opus", func(ev harness.Event) bool { return ev.Session != nil && ev.Session.Model == "opus" })
	if m := s.Info().Model; m != "opus" {
		t.Fatalf("Info().Model = %q after claude switched to opus", m)
	}

	// Two switches at once end on the one claude made last, whichever
	// caller resumes last.
	for i := range 50 {
		s := startWire(t, testDriver())
		go func() { errs <- s.SetModel(context.Background(), "opus", "") }()
		first := s.w.next()
		go func() { errs <- s.SetModel(context.Background(), "sonnet", "") }()
		second := s.w.next()
		if sub(first, "request", "model") != "opus" || sub(second, "request", "model") != "sonnet" {
			t.Fatalf("the switches were written %v, %v", first, second)
		}
		s.w.frame(
			`{"type":"control_response","response":{"subtype":"success","request_id":"`+first["request_id"].(string)+`","response":{}}}`,
			`{"type":"control_response","response":{"subtype":"success","request_id":"`+second["request_id"].(string)+`","response":{}}}`,
		)
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if m := s.Info().Model; m != "sonnet" {
			t.Fatalf("iteration %d: Info().Model = %q after claude switched to sonnet last", i, m)
		}
		var last string
		for _, ev := range s.drain(20 * time.Millisecond) {
			if ev.Session != nil {
				last = ev.Session.Model
			}
		}
		if last != "sonnet" {
			t.Fatalf("iteration %d: the last Session event has the model %q", i, last)
		}
		s.w.end(-1)
	}
}

// returns fails the test when done is not closed within five seconds.
func returns(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5s", what)
	}
}

// probeWire runs a probe over w, answers its initialize, and returns a
// channel closed when Probe has returned.
func probeWire(t *testing.T, d *Driver, w *wire) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		defer close(done)
		if _, err := d.Probe(context.Background(), sp); err != nil {
			t.Errorf("Probe: %v", err)
		}
	}()
	req := w.next()
	w.frame(initFrame(req["request_id"].(string), TestedVersion))
	return done
}

func TestThePipesAreClosedAfterAProbeAndASession(t *testing.T) {
	w := newWire(t)
	w.exitOnEOF(0)
	returns(t, probeWire(t, testDriver(), w), "Probe")
	if !w.isClosed() {
		t.Fatal("the probe reaped claude without closing its pipes")
	}

	s := startWire(t, testDriver())
	s.w.exitOnEOF(0)
	s.Close()
	s.rest()
	if !s.w.isClosed() {
		t.Fatal("the session ended without closing the pipes")
	}
}

func TestShutdownEndsWhenAProcessClaudeStartedHoldsItsPipes(t *testing.T) {
	const grace = 100 * time.Millisecond

	// Claude exits by itself, and a process it started keeps its stderr
	// open: the events still end, and the pipes are closed.
	s := startWire(t, shortDriver(0, grace))
	s.w.hold(false, true)
	s.w.end(0)
	s.rest()
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	returns(t, closed, "Close after claude exited with its stderr held")
	if !s.w.isClosed() {
		t.Fatal("the pipes were not closed")
	}

	// Close, and the process keeps stdout and stderr open.
	s = startWire(t, shortDriver(0, grace))
	s.w.hold(true, true)
	closed = make(chan struct{})
	go func() { s.Close(); close(closed) }()
	returns(t, closed, "Close with stdout and stderr held")
	s.rest()
	if !s.w.isClosed() {
		t.Fatal("the pipes were not closed")
	}

	// A probe whose claude leaves its output to a process it started.
	for _, held := range []struct{ out, err bool }{{true, false}, {false, true}, {true, true}} {
		w := newWire(t)
		w.hold(held.out, held.err)
		returns(t, probeWire(t, shortDriver(0, grace), w), fmt.Sprintf("Probe with stdout held %v, stderr held %v", held.out, held.err))
		if !w.isClosed() {
			t.Fatalf("the probe left the pipes open (stdout held %v, stderr held %v)", held.out, held.err)
		}
	}
}

func TestTheEndOfAProbesContextEndsAReadThatAHeldPipeKeepsWaiting(t *testing.T) {
	// A SessionStart hook started a helper outside claude's process group
	// that holds stdout open: the kill of the group ends no read, so only
	// closing the pipes does, and that must come with ctx, not with
	// initTimeout.
	d := shortDriver(time.Minute, 200*time.Millisecond)
	w := newWire(t)
	w.hold(true, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	go func() {
		_, err := d.Probe(ctx, sp)
		done <- err
	}()
	w.next()
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.HasPrefix(err.Error(), "claude:") || !errors.Is(err, context.Canceled) {
			t.Fatalf("Probe after its ctx ended = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Probe still waits for an answer after its ctx ended")
	}
	if !w.isClosed() {
		t.Fatal("the probe returned without closing the pipes")
	}
}
