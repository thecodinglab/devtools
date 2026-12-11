package harness

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestTheFakeRecordsEveryCallAndDeliversPushedEvents(t *testing.T) {
	ctx := context.Background()
	f := NewFake(SessionInfo{Harness: Claude, ID: "s1", Model: "haiku"})
	f.SetComplete(func(prefix string) []string { return []string{prefix + "a.go", prefix + "b.go"} })

	ref, err := f.Send(ctx, Input{Text: "hello"})
	if err != nil || ref != "turn-1" {
		t.Fatalf("Send = %q, %v", ref, err)
	}
	ref2, _ := f.Send(ctx, Input{Text: "more", Delivery: Steer})
	f.Interrupt(ctx, true)
	f.Answer(ctx, "req-1", Answer{Answers: map[string][]string{"q": {"Blue"}}})
	f.SetModel(ctx, "opus", "high")
	f.Compact(ctx)
	f.Command(ctx, "review", "main")
	files, err := f.Complete(ctx, "internal/")
	if err != nil || !reflect.DeepEqual(files, []string{"internal/a.go", "internal/b.go"}) {
		t.Fatalf("Complete = %v, %v", files, err)
	}
	boom := errors.New("boom")
	f.FailNext(CallSend, boom)
	if _, err := f.Send(ctx, Input{Text: "lost"}); err != boom {
		t.Fatalf("a scripted failure: %v", err)
	}

	want := []Call{
		{Method: CallSend, Input: Input{Text: "hello"}, Ref: "turn-1"},
		{Method: CallSend, Input: Input{Text: "more", Delivery: Steer}, Ref: ref2},
		{Method: CallInterrupt, CancelQueued: true},
		{Method: CallAnswer, RequestID: "req-1", Answer: Answer{Answers: map[string][]string{"q": {"Blue"}}}},
		{Method: CallSetModel, Model: "opus", Effort: "high"},
		{Method: CallCompact},
		{Method: CallCommand, Name: "review", Args: "main"},
		{Method: CallComplete, Prefix: "internal/"},
	}
	if got := f.Calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls\n %+v\nwant\n %+v", got, want)
	}
	if ref2 != "turn-2" {
		t.Fatalf("the second ref is %q", ref2)
	}
	if f.Info().ID != "s1" {
		t.Fatalf("Info = %+v", f.Info())
	}

	f.Push(Event{Turn: &Turn{ID: "t1", Ref: ref, Phase: TurnStarted}})
	f.Push(Event{Delta: &Delta{Item: "m1", Field: FieldText, Text: "Hi"}})
	f.Push(Event{Kind: KindNotice, Notice: &Notice{Level: NoticeInfo, Code: "x"}})
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	var got []Event
	for ev := range f.Events() {
		got = append(got, ev)
	}
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(got), got)
	}
	for i, k := range []Kind{KindTurn, KindDelta, KindNotice} {
		if got[i].Seq != uint64(i+1) || got[i].Kind != k || !got[i].At.Equal(FakeTime) {
			t.Errorf("event %d: seq %d kind %s at %v", i, got[i].Seq, got[i].Kind, got[i].At)
		}
	}
	if got[1].Delta.Text != "Hi" {
		t.Fatalf("the delta came back as %+v", got[1].Delta)
	}

	// After the end, every call fails and nothing more is delivered.
	if _, err := f.Send(ctx, Input{Text: "late"}); err != ErrClosed {
		t.Fatalf("Send after Close: %v", err)
	}
	if f.Push(Event{Status: &Status{State: StatusIdle}}) {
		t.Fatal("Push after Close delivered")
	}
	if n := len(f.Calls()); n != len(want)+1 || f.Calls()[n-1].Method != CallClose {
		t.Fatalf("Close was not recorded last: %+v", f.Calls())
	}
}

func TestTheFakeDriverHandsOutFakes(t *testing.T) {
	d := &FakeDriver{Harness: Codex, ProbeInfo: Info{Version: "0.174.0", LoggedIn: true}}
	info, err := d.Probe(context.Background(), nil)
	if err != nil || info.Version != "0.174.0" {
		t.Fatalf("Probe = %+v, %v", info, err)
	}
	s, err := d.Start(context.Background(), nil, Options{Cwd: "/w", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Started(); len(got) != 1 || Session(got[0]) != s || s.Info().Cwd != "/w" || s.Info().Harness != Codex {
		t.Fatalf("Started = %v, info %+v", got, s.Info())
	}
	d.StartErr = errors.New("no")
	if _, err := d.Start(context.Background(), nil, Options{Cwd: "/x"}); err == nil {
		t.Fatal("StartErr was not returned")
	}
	if o := d.Options(); len(o) != 2 || o[1].Cwd != "/x" {
		t.Fatalf("Options = %+v", o)
	}
}

func TestACompleteCallbackMayLookAtTheFake(t *testing.T) {
	f := NewFake(SessionInfo{})
	f.SetComplete(func(prefix string) []string {
		return []string{fmt.Sprintf("%s%d", prefix, len(f.Calls()))}
	})
	done := make(chan []string, 1)
	go func() {
		got, _ := f.Complete(context.Background(), "/c")
		done <- got
	}()
	select {
	case got := <-done:
		if len(got) != 1 || got[0] != "/c1" {
			t.Fatalf("Complete = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Complete deadlocked on a callback that reads Calls")
	}
}

func TestOnlyOneOfTwoConcurrentClosesSucceeds(t *testing.T) {
	for range 2000 {
		f := NewFake(SessionInfo{})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- f.Close()
			}()
		}
		wg.Wait()
		close(errs)
		ok := 0
		for err := range errs {
			if err == nil {
				ok++
			} else if !errors.Is(err, ErrClosed) {
				t.Fatalf("Close = %v", err)
			}
		}
		closes := 0
		for _, c := range f.Calls() {
			if c.Method == CallClose {
				closes++
			}
		}
		if ok != 1 || closes != 1 {
			t.Fatalf("%d closes succeeded and %d were recorded, want one of each", ok, closes)
		}
	}
}

func TestTheFakeHoldsQueuedMessagesAsADriverDoes(t *testing.T) {
	ctx := context.Background()
	f := NewFake(SessionInfo{})
	next := func() Event {
		t.Helper()
		select {
		case ev := <-f.Events():
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		return Event{}
	}
	// Nothing runs: a message is not held.
	one, _ := f.Send(ctx, Input{Text: "one"})
	if len(f.Held()) != 0 {
		t.Fatalf("a message with nothing running is held: %+v", f.Held())
	}
	f.Push(Event{Turn: &Turn{ID: "t1", Ref: one, Phase: TurnStarted}})
	next()
	two, _ := f.Send(ctx, Input{Text: "two"})
	f.Send(ctx, Input{Text: "steered", Delivery: Steer})
	three, _ := f.Send(ctx, Input{Text: "three", Images: []Image{{Path: "/p.png"}}})
	if h := f.Held(); len(h) != 2 || h[0].Ref != two || h[1].Ref != three {
		t.Fatalf("the Fake holds %+v", h)
	}
	// Withdraw takes them back whole.
	got, err := f.Withdraw()
	if err != nil || len(got) != 2 || got[1].Input.Images[0].Path != "/p.png" || len(f.Held()) != 0 {
		t.Fatalf("Withdraw = %+v, %v; held %+v", got, err, f.Held())
	}
	// With SetAdvance, the end of the turn starts the first held message
	// in the same step; an interrupt that cancels the queue drops them.
	f.SetAdvance(true)
	four, _ := f.Send(ctx, Input{Text: "four"})
	f.Send(ctx, Input{Text: "five"})
	f.Push(Event{Turn: &Turn{ID: "t1", Ref: one, Phase: TurnEnded, Status: TurnOK}})
	next()
	if ev := next(); ev.Turn == nil || ev.Turn.Phase != TurnStarted || ev.Turn.Ref != four {
		t.Fatalf("after the end of the turn: %+v", ev)
	}
	if err := f.Interrupt(ctx, true); err != nil || len(f.Held()) != 0 {
		t.Fatalf("Interrupt(true) = %v, held %+v", err, f.Held())
	}
	f.End()
	if _, err := f.Withdraw(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Withdraw after the end = %v", err)
	}
}

func TestTheFakeHoldsCommandsAsClaudesDriverAndMayIgnoreTheContext(t *testing.T) {
	ctx := context.Background()
	f := NewFake(SessionInfo{Harness: Claude})
	f.SetCommandsAsMessages(true)
	// Nothing runs: a command is not held.
	if err := f.Compact(ctx); err != nil || len(f.Held()) != 0 {
		t.Fatalf("an idle Compact = %v, held %+v", err, f.Held())
	}
	f.Push(Event{Turn: &Turn{ID: "t1", Phase: TurnStarted}})
	if err := f.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.Command(ctx, "review", "main"); err != nil {
		t.Fatal(err)
	}
	want := []Held{
		{Ref: "turn-1", Input: Input{Text: "/compact"}, Command: "compact"},
		{Ref: "turn-2", Input: Input{Text: "/review main"}, Command: "review", Args: "main"},
	}
	if held, err := f.Withdraw(); err != nil || !reflect.DeepEqual(held, want) {
		t.Fatalf("Withdraw = %+v, %v, want %+v", held, err, want)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.SetModel(ended, "m", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetModel with an ended context = %v", err)
	}
	f.SetIgnoreContext(true)
	if err := f.SetModel(ended, "m", ""); err != nil {
		t.Fatalf("SetModel with an ended context, ignored = %v", err)
	}
}
