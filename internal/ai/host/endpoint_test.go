package host

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
	"devtools/internal/proto"
)

// dial connects a wire client to h, says hello and closes it when the
// test ends.
func dial(t *testing.T, h *Host) *wire.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	if _, err := cl.Hello(ctx); err != nil {
		t.Fatal(err)
	}
	return cl
}

// remoteNext returns the next event of a wire client.
func remoteNext(t *testing.T, cl *wire.Client) conv.Event {
	t.Helper()
	select {
	case ev, ok := <-cl.Events():
		if !ok {
			t.Fatalf("the connection ended: %v", cl.Err())
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("no event over the endpoint within 10s")
	}
	return conv.Event{}
}

func TestAWatcherOverTheEndpointSeesTheSameEventsAsTheLocalView(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	local := c.Subscribe()
	defer local.Close()
	cl := dial(t, h)
	ctx := context.Background()
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}

	fake := f.claude.Started()[0]
	ref, err := cl.Send(ctx, harness.Input{Text: "over the wire"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []harness.Event{
		{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "s1", Model: "haiku"}},
		{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}},
		{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemRunning}},
		{Delta: &harness.Delta{Item: "a1", Field: harness.FieldText, Text: "hel"}},
		{Delta: &harness.Delta{Item: "a1", Field: harness.FieldText, Text: "lo"}},
		{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "x", Text: "Which?", Options: []harness.Option{{Label: "a"}}}}}},
		{Resolved: &harness.Resolved{ID: "q1"}},
		{Item: &harness.Item{ID: "a1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "hello", Phase: harness.PhaseFinal}},
		{Usage: &harness.Usage{In: 10, Out: 2}},
		{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK, Duration: time.Second}},
	} {
		fake.Push(ev)
	}

	var seen []string
	for {
		want := next(t, local, "an event", func(conv.Event) bool { return true })
		got := remoteNext(t, cl)
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if string(a) != string(b) {
			t.Fatalf("after %v the local view got\n%s\nand the watcher\n%s", seen, a, b)
		}
		seen = append(seen, string(want.Kind))
		if want.Kind == conv.KindStatus && want.Status == conv.Idle {
			break
		}
	}
	if len(seen) < 12 {
		t.Fatalf("only %v", seen)
	}

	// The snapshot over the wire is the local one.
	r, err := cl.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(r.State)
	b, _ := json.Marshal(c.Snapshot())
	if string(a) != string(b) || len(r.Cut) != 0 {
		t.Fatalf("the snapshot over the wire\n%s\nlocally\n%s", a, b)
	}
	if err := cl.Answer(ctx, "q1", harness.Answer{Answers: map[string][]string{"x": {"a"}}}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Interrupt(ctx, false); err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if len(calls) != 3 || calls[0].Input.Text != "over the wire" || calls[1].RequestID != "q1" || calls[1].Answer.Answers["x"][0] != "a" || calls[2].Method != harness.CallInterrupt {
		t.Fatalf("the session was called %+v", calls)
	}
}

func TestEventsLargerThanTheWireLimitAreTruncatedAndTheFullItemIsReadById(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	local := h.Conversation().Subscribe()
	defer local.Close()
	cl := dial(t, h)
	ctx := context.Background()
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("output line\n", (proto.MaxMessage+(1<<20))/12)
	full := harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "yes", Output: big}
	f.claude.Started()[0].Push(harness.Event{Item: &full})

	lev := next(t, local, "the item", func(ev conv.Event) bool { return ev.Kind == conv.KindHarness })
	if lev.Truncated || lev.Harness.Item.Output != big {
		t.Fatal("the local view got a cut item")
	}
	rev := remoteNext(t, cl)
	if !rev.Truncated || rev.Harness.Item.ID != "c1" || len(rev.Harness.Item.Output) >= proto.MaxMessage || !strings.HasPrefix(big, rev.Harness.Item.Output) {
		t.Fatalf("the watcher got %d bytes of output, truncated %v", len(rev.Harness.Item.Output), rev.Truncated)
	}
	if rev.Seq != lev.Seq {
		t.Fatalf("the cut event is numbered %d, the local one %d", rev.Seq, lev.Seq)
	}

	got, err := cl.Item(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != big || got.Command != "yes" {
		t.Fatalf("the item read by id has %d bytes of output", len(got.Output))
	}
	st, err := cl.State(ctx)
	if err != nil || len(st.Cut) != 1 || st.Cut[0] != "c1" {
		t.Fatalf("the snapshot cuts %v (%v)", st.Cut, err)
	}
	var we *wire.Error
	if _, err := cl.Item(ctx, "nobody"); !errors.As(err, &we) || we.Code != wire.CodeNoItem {
		t.Fatalf("an unknown item = %v", err)
	}
}

func TestTheEndpointWantsHelloFirstAndAsAViewAndRefusesWhatIsNotThereYet(t *testing.T) {
	h := start(t, options(t, newFakes()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	code := func(err error) string {
		var we *wire.Error
		if errors.As(err, &we) {
			return we.Code
		}
		return err.Error()
	}

	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.State(ctx); code(err) != wire.CodeHello {
		t.Fatalf("a request before hello = %v", err)
	}
	cl.Close()

	cl, _ = wire.Dial(ctx, h.Socket())
	if err := cl.Call(ctx, wire.Hello{Version: wire.Version, Role: wire.RoleTool, Credential: "x"}, nil); code(err) != proto.CodeUnsupported {
		t.Fatalf("a hello with a credential = %v", err)
	}
	cl.Close()

	cl, _ = wire.Dial(ctx, h.Socket())
	if err := cl.Call(ctx, wire.Hello{Version: 2, Role: wire.RoleView}, nil); code(err) != proto.CodeInvalid {
		t.Fatalf("a hello of version 2 = %v", err)
	}
	cl.Close()

	cl = dial(t, h)
	if _, err := cl.Hello(ctx); code(err) != wire.CodeHello {
		t.Fatalf("a second hello = %v", err)
	}
	cl = dial(t, h)
	if err := cl.Call(ctx, wire.Switch{Harness: harness.Codex}, nil); code(err) != proto.CodeUnsupported {
		t.Fatalf("ai.switch = %v", err)
	}
	if err := cl.Call(ctx, wire.Tool{Name: "x"}, nil); code(err) != proto.CodeUnsupported {
		t.Fatalf("ai.tool = %v", err)
	}
	if _, err := cl.Send(ctx, harness.Input{Text: "x", Delivery: "later"}); code(err) != proto.CodeInvalid {
		t.Fatalf("a send with no such delivery = %v", err)
	}
}

// remoteUntil returns the first event of a wire client that pred takes.
func remoteUntil(t *testing.T, cl *wire.Client, what string, pred func(conv.Event) bool) conv.Event {
	t.Helper()
	for {
		if ev := remoteNext(t, cl); pred(ev) {
			return ev
		} else if ev.Kind == conv.KindResync {
			t.Fatalf("a resync while waiting for %s", what)
		}
	}
}

func TestAQueueTooLargeForTheWireReachesAWatcherCutAndTheStreamGoesOn(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	cl := dial(t, h)
	ctx := context.Background()
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	fake := f.claude.Started()[0]
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})

	// Two messages of just over 2 MiB each, queued behind the turn: each
	// is a valid ai.send, the queue of both is larger than a message.
	text := strings.Repeat("q", 2<<20+100)
	for range 2 {
		if _, err := c.Send(ctx, harness.Input{Text: text, Delivery: harness.Queue}); err != nil {
			t.Fatal(err)
		}
	}
	ev := remoteUntil(t, cl, "the queue of two", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 2 })
	if !ev.Truncated || !strings.HasPrefix(text, ev.Queue[1].Text) || len(ev.Queue[1].Text) > wire.QueueTextMax {
		t.Fatalf("the queue reached the watcher with %d bytes of text, truncated %v", len(ev.Queue[1].Text), ev.Truncated)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded}})
	remoteUntil(t, cl, "the end of the turn", func(ev conv.Event) bool { return turnEnded(ev) })

	st, err := cl.State(ctx)
	if err != nil || !st.QueueCut || len(st.State.Queue) != 2 {
		t.Fatalf("the snapshot holds %d queued messages, cut %v (%v)", len(st.State.Queue), st.QueueCut, err)
	}
	if got := c.Snapshot().Queue; len(got) != 2 || got[1].Text != text {
		t.Fatal("the host's own queue was cut")
	}
}

func TestTheChunksOfAnItemReadByIdAreOfOneSnapshot(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	local := h.Conversation().Subscribe()
	defer local.Close()
	cl := dial(t, h)
	ctx := context.Background()
	fake := f.claude.Started()[0]
	harnessEvent := func(ev conv.Event) bool { return ev.Kind == conv.KindHarness }

	// A command with more output than a chunk, still running.
	running := harness.Item{ID: "c1", Type: harness.ItemCommand, State: harness.ItemRunning, Command: "yes", Output: strings.Repeat("o", 3<<20)}
	fake.Push(harness.Event{Item: &running})
	next(t, local, "the running command", harnessEvent)

	var first, second wire.ItemReply
	if err := cl.Call(ctx, wire.Item{ID: "c1"}, &first); err != nil {
		t.Fatal(err)
	}
	if first.Sum == "" || int64(len(first.Data)) == first.Total {
		t.Fatalf("the first chunk has %d of %d bytes and sum %q", len(first.Data), first.Total, first.Sum)
	}

	// It ends between the first chunk and the second; the field state
	// gets shorter, which moves every byte of the output after it.
	done := running
	done.State = harness.ItemDone
	fake.Push(harness.Event{Item: &done})
	next(t, local, "the end of the command", harnessEvent)

	if err := cl.Call(ctx, wire.Item{ID: "c1", Offset: int64(len(first.Data)), Sum: first.Sum}, &second); err != nil {
		t.Fatal(err)
	}
	var got harness.Item
	if err := json.Unmarshal(append(first.Data, second.Data...), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != harness.ItemRunning || got.Output != running.Output {
		t.Fatalf("the chunks make an item %s with %d bytes of output, want the running snapshot whole", got.State, len(got.Output))
	}

	// Without the snapshot (the read was not begun on this connection),
	// a later chunk of a snapshot that has changed is refused, and
	// Client.Item, which starts again on that answer, reads the item as
	// it is now.
	other := dial(t, h)
	var we *wire.Error
	if err := other.Call(ctx, wire.Item{ID: "c1", Offset: int64(len(first.Data)), Sum: first.Sum}, &second); !errors.As(err, &we) || we.Code != wire.CodeChanged {
		t.Fatalf("a later chunk of a changed snapshot = %v", err)
	}
	if it, err := other.Item(ctx, "c1"); err != nil || it.State != harness.ItemDone || it.Output != done.Output {
		t.Fatalf("the item read by id is %s with %d bytes of output (%v)", it.State, len(it.Output), err)
	}
}
