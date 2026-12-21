package host

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/wire"
)

// noticeOf takes a notice of the harness of code.
func noticeOf(code string) func(conv.Event) bool {
	return func(ev conv.Event) bool {
		return ev.Kind == conv.KindHarness && ev.Harness.Notice != nil && ev.Harness.Notice.Code == code
	}
}

// beginTurn sends text to h and starts its turn id on f, the harness of the
// conversation, which pushes the user item of the message; it returns the
// message's public ref and the driver's.
func beginTurn(t *testing.T, h *Host, f *harness.Fake, id, text string) (pub, ref harness.TurnRef) {
	t.Helper()
	pub, err := h.Conversation().Send(context.Background(), harness.Input{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	sends := calledWith(f, harness.CallSend)
	ref = sends[len(sends)-1].Ref
	f.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
	f.Push(harness.Event{Item: &harness.Item{ID: "u-" + id, Turn: id, Type: harness.ItemUser, State: harness.ItemDone, Text: text}})
	return pub, ref
}

// crash plays a harness that exits unexpectedly during the turn id: its
// driver's exited notice, the turn ended as one the exit cut short, and
// the end of its events.
func crash(f *harness.Fake, id string) {
	f.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: claude.NoticeExited, Text: "harness: exit code 2"}})
	if id != "" {
		f.Push(harness.Event{Turn: &harness.Turn{ID: id, Phase: harness.TurnEnded, Status: harness.TurnFailed, Err: "harness: exit code 2", Exited: true}})
	}
	f.End()
}

func TestAHarnessThatCrashesIsStartedAgainResumingItsSessionAndTheCutMessageIsNotSentAgain(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	sub := h.Conversation().Subscribe()
	defer sub.Close()
	first := f.claude.Started()[0]
	first.Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "sess-1"}})
	one, oneRef := beginTurn(t, h, first, "t1", "one")
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: oneRef, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, one, wire.TurnIdle)

	two, _ := beginTurn(t, h, first, "t2", "two")
	crash(first, "t2")
	seg := next(t, sub, "the segment of the restart", func(ev conv.Event) bool { return ev.Kind == conv.KindSegment })
	if !seg.Segment.Restarted || seg.Segment.Harness != harness.Claude {
		t.Fatalf("the restart's segment is %+v", seg.Segment)
	}
	n := next(t, sub, "the notice of the restart", noticeOf(harness.NoticeResumed)).Harness.Notice
	if n.Level != harness.NoticeWarn || n.Text != "harness: exit code 2" {
		t.Fatalf("the notice of the restart is %+v", n)
	}
	started := f.claude.Started()
	if len(started) != 2 {
		t.Fatalf("%d sessions of claude started, want 2", len(started))
	}
	if o := f.claude.Options()[1]; o.Resume != "sess-1" || o.Fork {
		t.Fatalf("the harness started again with %+v, want the session sess-1 resumed", o)
	}
	// The message the exit cut short is not sent again, and its turn
	// stands as ended by the harness.
	if calls := calledWith(started[1], harness.CallSend); len(calls) != 0 {
		t.Fatalf("the restarted harness got %+v", calls)
	}
	if r := turnOf(t, h, two); r.Status != wire.TurnEnded {
		t.Fatalf("the cut turn stands %+v", r)
	}
	// The conversation goes on, in the restarted harness.
	if s := h.Conversation().Snapshot(); s.Status != conv.Idle || s.Stall != nil {
		t.Fatalf("after the restart the conversation is %s, stall %+v", s.Status, s.Stall)
	}
	three, threeRef := beginTurn(t, h, started[1], "t3", "three")
	if calls := calledWith(started[1], harness.CallSend); len(calls) != 1 || calls[0].Input.Text != "three" {
		t.Fatalf("the restarted harness got %+v", calls)
	}
	started[1].Push(harness.Event{Turn: &harness.Turn{ID: "t3", Ref: threeRef, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, three, wire.TurnIdle)
	rec, err := h.dir.ReadRecord(h.ID())
	if err != nil || len(rec.Segments) != 2 || !rec.Segments[1].Restarted || rec.Segments[0].ToTurn == nil || *rec.Segments[0].ToTurn != 2 {
		t.Fatalf("the record holds %+v (%v)", rec, err)
	}
}

func TestAHarnessIsStartedAgainAtMostThreeTimesWithinTenMinutes(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	for i := range restartMax {
		crash(f.claude.Started()[i], "")
		waitFor(t, "the restart", func() bool { return len(f.claude.Started()) == i+2 })
	}
	crash(f.claude.Started()[restartMax], "")
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop after the fourth crash")
	}
	if n := len(f.claude.Started()); n != restartMax+1 {
		t.Fatalf("%d sessions of claude started", n)
	}
	if s := h.Conversation().Snapshot(); s.Status != conv.Ended {
		t.Fatalf("the conversation is %s", s.Status)
	}
}

func TestAHarnessThatEndsWithoutACrashStopsTheHost(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	// An exited notice below the level of error is no crash's.
	f.claude.Started()[0].Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: claude.NoticeExited}})
	f.claude.Started()[0].End()
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop")
	}
	if n := len(f.claude.Started()); n != 1 {
		t.Fatalf("%d sessions of claude started", n)
	}
}

func TestAnInterruptThatDoesNotStopTheTurnLetsTheNextEndTheHarness(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.InterruptWait = 50 * time.Millisecond
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	first := f.claude.Started()[0]
	first.Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "sess-1"}})
	one, oneRef := beginTurn(t, h, first, "t1", "one")
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: oneRef, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, one, wire.TurnIdle)
	two, _ := beginTurn(t, h, first, "t2", "two")
	queued, err := c.Send(context.Background(), harness.Input{Text: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// The first interrupt reaches the harness, which does not stop.
	if err := c.Interrupt(ctx, false); err != nil {
		t.Fatal(err)
	}
	n := next(t, sub, "the notice that it did not stop", noticeOf(harness.NoticeStuck)).Harness.Notice
	if n.Level != harness.NoticeWarn || n.Text != "50ms" {
		t.Fatalf("the notice is %+v", n)
	}
	// The next one ends it, without asking it again, and the host starts it
	// again, resuming its session.
	if err := c.Interrupt(ctx, false); err != nil {
		t.Fatal(err)
	}
	if calls := calledWith(first, harness.CallInterrupt); len(calls) != 1 {
		t.Fatalf("the harness was asked to interrupt %d times", len(calls))
	}
	if calls := calledWith(first, harness.CallClose); len(calls) != 1 {
		t.Fatalf("the harness was not ended: %+v", first.Calls())
	}
	end := next(t, sub, "the end of the turn", turnEnded).Harness.Turn
	if end.ID != "t2" || end.Status != harness.TurnInterrupted || end.Exited {
		t.Fatalf("the turn ended %+v, want interrupted", end)
	}
	next(t, sub, "the notice of the restart", noticeOf(harness.NoticeRestarted))
	if r := turnOf(t, h, two); r.Status != wire.TurnIdle || r.TurnStatus != harness.TurnInterrupted {
		t.Fatalf("the ended turn stands %+v", r)
	}
	if o := f.claude.Options()[1]; o.Resume != "sess-1" {
		t.Fatalf("the harness started again with %+v", o)
	}
	// The queued message stays queued, for the harness started again.
	second := f.claude.Started()[1]
	waitFor(t, "the queued message handed over", func() bool { return len(calledWith(second, harness.CallSend)) == 1 })
	if calls := calledWith(second, harness.CallSend); calls[0].Input.Text != "queued" {
		t.Fatalf("the restarted harness got %+v", calls)
	}
	if r := turnOf(t, h, queued); r.Status != wire.TurnWorking {
		t.Fatalf("the queued message stands %+v", r)
	}
}

func TestAnInterruptTheHarnessNeverAnswersIsBoundedAndOffersTheEnd(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.InterruptWait = 50 * time.Millisecond
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	first := f.claude.Started()[0]
	beginTurn(t, h, first, "t1", "one")
	first.SetInterruptUnanswered(true)
	done := make(chan error, 1)
	go func() { done <- c.Interrupt(context.Background(), false) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the interrupt the harness did not answer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the interrupt waits for a harness that never answers")
	}
	next(t, sub, "the notice that it did not stop", noticeOf(harness.NoticeStuck))
	// A turn that ends after all takes the offer back.
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	next(t, sub, "the end of the turn", turnEnded)
	beginTurn(t, h, first, "t2", "two")
	first.SetInterruptUnanswered(false)
	if err := c.Interrupt(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if calls := calledWith(first, harness.CallClose); len(calls) != 0 {
		t.Fatalf("an interrupt of the next turn ended the harness: %+v", first.Calls())
	}
}

func TestAHarnessThatSendsNothingForLongIsWarnedOfUntilItSendsAgain(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.StallAfter = 100 * time.Millisecond
	h := start(t, o)
	sub := h.Conversation().Subscribe()
	defer sub.Close()
	first := f.claude.Started()[0]
	// Idle, nothing is watched.
	time.Sleep(3 * o.StallAfter)
	if s := h.Conversation().Snapshot(); s.Stall != nil {
		t.Fatalf("an idle conversation is warned of %+v", s.Stall)
	}
	beginTurn(t, h, first, "t1", "one")
	n := next(t, sub, "the warning", noticeOf(harness.NoticeStalled)).Harness.Notice
	if n.Level != harness.NoticeWarn || n.Text != "100ms" {
		t.Fatalf("the warning is %+v", n)
	}
	if s := h.Conversation().Snapshot(); s.Stall == nil || s.Stall.Code != harness.NoticeStalled {
		t.Fatalf("the state holds the stall %+v", s.Stall)
	}
	first.Push(harness.Event{Item: &harness.Item{ID: "a", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning}})
	next(t, sub, "the warning cleared", noticeOf(harness.NoticeStallCleared))
	if s := h.Conversation().Snapshot(); s.Stall != nil {
		t.Fatalf("the state still holds the stall %+v", s.Stall)
	}
	// It comes again, and goes with the end of the turn.
	next(t, sub, "the warning again", noticeOf(harness.NoticeStalled))
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	next(t, sub, "the warning cleared by the end", noticeOf(harness.NoticeStallCleared))
}

func TestAHarnessThatRetriesForLongIsWarnedOf(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.StallAfter = time.Hour
	o.RetryStallAfter = 100 * time.Millisecond
	h := start(t, o)
	sub := h.Conversation().Subscribe()
	defer sub.Close()
	first := f.claude.Started()[0]
	beginTurn(t, h, first, "t1", "one")
	first.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: "overloaded", Attempt: 1}})
	n := next(t, sub, "the warning", noticeOf(harness.NoticeRetryStalled)).Harness.Notice
	if n.Text != "100ms" {
		t.Fatalf("the warning is %+v", n)
	}
	// A retry that goes on does not clear it; the harness working again
	// does.
	first.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeRetry, Text: "overloaded", Attempt: 2}})
	first.Push(harness.Event{Status: &harness.Status{State: harness.StatusWorking}})
	ev := next(t, sub, "the warning cleared", func(ev conv.Event) bool {
		return noticeOf(harness.NoticeStallCleared)(ev) || ev.Kind == conv.KindHarness && ev.Harness.Status != nil
	})
	if ev.Harness.Status != nil {
		t.Fatal("the warning stood past the status that ended the retry")
	}
}

// TestARealHarnessThatCrashesIsResumedUntilTheBound runs the real claude
// driver against a fake that exits in the middle of every turn: the host
// starts it again after each of the first three exits, resuming its
// session, and stops after the fourth.
func TestARealHarnessThatCrashesIsResumedUntilTheBound(t *testing.T) {
	path := exitingTranscript(t, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), `"text_delta"`)
	opts, tr, _ := fakeHarness(t, harness.Claude, path, "")
	h := start(t, opts)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	for i := range restartMax + 1 {
		if _, err := c.Send(context.Background(), harness.Input{Text: firstMessage(t, tr)}); err != nil {
			t.Fatalf("the message %d: %v", i+1, err)
		}
		if i == restartMax {
			break
		}
		n := next(t, sub, "the notice of the restart", noticeOf(harness.NoticeResumed)).Harness.Notice
		if n.Exit == nil || n.Exit.Code != 1 {
			t.Fatalf("the notice of the restart is %+v", n)
		}
	}
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not stop after the fourth exit")
	}
	rec, err := opts.Dir.ReadRecord(h.ID())
	if err != nil || len(rec.Segments) != restartMax+1 || rec.LastTurn == nil || !rec.LastTurn.Ended {
		t.Fatalf("the record is %+v (%v)", rec, err)
	}
	for i, s := range rec.Segments[1:] {
		if !s.Restarted || s.HarnessSession != rec.Segments[0].HarnessSession {
			t.Fatalf("the segment %d is %+v, not the session %s again", i+1, s, rec.Segments[0].HarnessSession)
		}
	}
}
