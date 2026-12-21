package host

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
)

func TestUnqueueTakesOneQueuedMessageBackFromTheDriverAndTheQueue(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	ctx := context.Background()
	uq, ok := c.(conv.Unqueuer)
	if !ok {
		t.Fatal("the host's conversation takes no queued message back")
	}

	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	first, err := c.Send(ctx, harness.Input{Text: "first", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Send(ctx, harness.Input{Text: "second", Delivery: harness.Queue, Images: []harness.Image{{Path: writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)}}})
	if err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the queue of two", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 2 })

	in, err := uq.Unqueue(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if in.Text != "second" || len(in.Images) != 1 || in.Images[0].Path == "" || in.Images[0].Data != nil {
		t.Fatalf("Unqueue gave back %+v", in)
	}
	q := next(t, sub, "the queue of one", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue })
	if len(q.Queue) != 1 || q.Queue[0].Ref != first {
		t.Fatalf("after Unqueue the queue is %+v", q.Queue)
	}
	if held := fake.Held(); len(held) != 1 || held[0].Ref != first {
		t.Fatalf("after Unqueue the driver holds %+v", held)
	}
	// Its turn ends as one that never ran.
	if r, err := h.Turn(ctx, second); err != nil || r.Status != wire.TurnIdle || r.TurnStatus != harness.TurnInterrupted {
		t.Fatalf("the turn of the message taken back is %+v, %v", r, err)
	}
	// Taken once: a second time it is no longer queued, nor is a ref the
	// host never queued.
	if _, err := uq.Unqueue(ctx, second); !errors.Is(err, conv.ErrNotQueued) {
		t.Fatalf("a second Unqueue = %v", err)
	}
	if _, err := uq.Unqueue(ctx, "nothing"); !errors.Is(err, conv.ErrNotQueued) {
		t.Fatalf("Unqueue of an unknown ref = %v", err)
	}
	var withdraws int
	for _, call := range fake.Calls() {
		if call.Method == harness.CallWithdraw {
			withdraws++
			if len(call.Refs) != 1 {
				t.Fatalf("Unqueue withdrew %v, not one ref", call.Refs)
			}
		}
	}
	if withdraws != 3 {
		t.Fatalf("the driver was asked to withdraw %d times", withdraws)
	}
}

func TestStopAgentOfAHarnessThatCannotIsUnsupported(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	as, ok := c.(conv.AgentStopper)
	if !ok {
		t.Fatal("the host's conversation stops no agent")
	}
	fake.Push(harness.Event{Item: &harness.Item{ID: "toolu_a", Type: harness.ItemSubagent, State: harness.ItemRunning,
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a1", Background: true}}})
	next(t, sub, "the agent", func(ev conv.Event) bool {
		return ev.Harness != nil && ev.Harness.Item != nil && ev.Harness.Item.ID == "toolu_a"
	})
	if err := as.StopAgent(context.Background(), "toolu_a"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("StopAgent on a session without AgentStopper = %v", err)
	}
}

// TestUnqueueAndStopAgentGoOverTheWire: a remote view takes a queued
// message back with its text and the paths of its images, a ref no longer
// queued comes back as conv.ErrNotQueued, and a stop of an agent on a
// harness that cannot is errors.ErrUnsupported, of no item
// harness.ErrNoAgent where the harness could.
func TestUnqueueAndStopAgentGoOverTheWire(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	r := dialRemote(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)
	ref, err := r.Send(ctx, harness.Input{Text: "queued", Images: []harness.Image{{Path: shot}}})
	if err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 1 })
	in, err := r.Unqueue(ctx, ref)
	if err != nil || in.Text != "queued" || len(in.Images) != 1 || in.Images[0].Path != shot {
		t.Fatalf("Unqueue over the wire = %+v, %v", in, err)
	}
	if _, err := r.Unqueue(ctx, ref); !errors.Is(err, conv.ErrNotQueued) {
		t.Fatalf("a second Unqueue over the wire = %v", err)
	}
	if err := r.StopAgent(ctx, "toolu_none"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("StopAgent over the wire on a harness that cannot = %v", err)
	}
}

func TestAMessageUnqueuedForACallerThatGaveUpGoesBackToTheDriver(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	uq := c.(conv.Unqueuer)

	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	ref, err := c.Send(context.Background(), harness.Input{Text: "edit me", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the queue of one", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 1 })

	// The view goes away while the driver takes the message back.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.OnWithdraw(cancel)
	if _, err := uq.Unqueue(ctx, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("Unqueue for a caller that gave up = %v", err)
	}
	fake.OnWithdraw(nil)
	held := fake.Held()
	if len(held) != 1 || held[0].Input.Text != "edit me" || held[0].Input.Delivery != harness.Queue || held[0].Ref == ref {
		t.Fatalf("the driver holds %+v, not the message sent again", held)
	}
	q := next(t, sub, "the message queued again", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 1 })
	if q.Queue[0].Ref != held[0].Ref {
		t.Fatalf("the queue is %+v", q.Queue)
	}
	// Its turn still waits under the ref its Send returned, and starts.
	if r, err := h.Turn(context.Background(), ref); err != nil || r.Status != wire.TurnWorking {
		t.Fatalf("the turn of the message put back is %+v, %v", r, err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: held[0].Ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: held[0].Ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	turnBecomes(t, h, ref, wire.TurnIdle)
}
