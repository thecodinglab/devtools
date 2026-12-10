package conv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

func TestASubThatOverflowsDropsWhatItHeldAndSaysResyncOnce(t *testing.T) {
	cancelled := 0
	s := NewSub(3, func() { cancelled++ })
	for i := range 3 {
		if !s.Push(Event{Seq: uint64(i + 1), Kind: KindTitle}) {
			t.Fatalf("push %d refused", i)
		}
	}
	if s.Push(Event{Seq: 4, Kind: KindTitle}) {
		t.Fatal("a push to a full queue was taken")
	}
	s.Push(Event{Seq: 5, Kind: KindTitle})
	ctx := context.Background()
	ev, err := s.Next(ctx)
	if err != nil || ev.Kind != KindResync {
		t.Fatalf("after the overflow Next = %+v, %v, want a resync", ev, err)
	}
	if ev, err := s.Next(ctx); err != nil || ev.Seq != 5 {
		t.Fatalf("after the resync Next = %+v, %v, want the event pushed after it", ev, err)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := s.Next(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Next on an empty queue = %v", err)
	}
	s.Push(Event{Seq: 6})
	s.End()
	if s.Push(Event{Seq: 7}) {
		t.Fatal("a push after End was taken")
	}
	if ev, err := s.Next(ctx); err != nil || ev.Seq != 6 {
		t.Fatalf("an ended queue does not drain first: %+v, %v", ev, err)
	}
	if _, err := s.Next(ctx); err != io.EOF {
		t.Fatalf("a drained ended queue: %v", err)
	}
	s.Close()
	s.Close()
	if cancelled != 1 {
		t.Fatalf("Close told the host %d times", cancelled)
	}
}

func TestNextWakesForAPushFromAnotherGoroutine(t *testing.T) {
	s := NewSub(0, nil)
	go func() {
		time.Sleep(10 * time.Millisecond)
		s.Push(Event{Seq: 1})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ev, err := s.Next(ctx); err != nil || ev.Seq != 1 {
		t.Fatalf("Next = %+v, %v", ev, err)
	}
}

func TestApplyFoldsItemsDeltasRequestsAndTurnsIntoTheState(t *testing.T) {
	var s State
	apply := func(ev harness.Event) { s.Apply(ev) }
	apply(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	apply(harness.Event{Item: &harness.Item{ID: "a", Type: harness.ItemAgent, State: harness.ItemRunning}})
	apply(harness.Event{Delta: &harness.Delta{Item: "a", Field: harness.FieldText, Text: "po"}})
	apply(harness.Event{Delta: &harness.Delta{Item: "a", Field: harness.FieldText, Text: "ng"}})
	apply(harness.Event{Delta: &harness.Delta{Item: "nobody", Field: harness.FieldText, Text: "x"}})
	apply(harness.Event{Item: &harness.Item{ID: "c", Type: harness.ItemCommand, State: harness.ItemRunning}})
	apply(harness.Event{Delta: &harness.Delta{Item: "c", Field: harness.FieldOutput, Text: "out"}})
	apply(harness.Event{Request: &harness.Request{ID: "r1", Kind: harness.RequestQuestion}})
	if s.Turn != "t1" || len(s.Items) != 2 || s.Items[0].Text != "pong" || s.Items[1].Output != "out" || len(s.Requests) != 1 {
		t.Fatalf("state %+v", s)
	}
	c := s.Clone()
	apply(harness.Event{Resolved: &harness.Resolved{ID: "r1"}})
	apply(harness.Event{Item: &harness.Item{ID: "a", Type: harness.ItemAgent, State: harness.ItemDone, Text: "pong!"}})
	apply(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	apply(harness.Event{Usage: &harness.Usage{In: 3, Out: 4}})
	if s.Turn != "" || len(s.Requests) != 0 || s.Items[0].Text != "pong!" || s.Usage.Out != 4 {
		t.Fatalf("state %+v", s)
	}
	if len(c.Requests) != 1 || c.Items[0].Text != "pong" {
		t.Fatalf("the clone changed with the state: %+v", c)
	}
	if it, ok := c.Find("c"); !ok || it.Output != "out" {
		t.Fatalf("Find in the clone = %+v, %v", it, ok)
	}
}

func TestTheStateHoldsAtMostMaxItemsAndCountsWhatItDropped(t *testing.T) {
	var s State
	s.History = 100
	for i := range MaxItems + 1 {
		s.Put(harness.Item{ID: fmt.Sprintf("i%d", i)})
	}
	if len(s.Items) != MaxItems+1-MaxItems/10 || s.Omitted != MaxItems/10 || s.History != 0 {
		t.Fatalf("%d items, %d omitted, history %d", len(s.Items), s.Omitted, s.History)
	}
	last := s.Items[len(s.Items)-1]
	if it, ok := s.Find(last.ID); !ok || it.ID != last.ID {
		t.Fatal("the index is stale after the drop")
	}
}

func TestFitCutsTheLongestFieldsAtACharacterBoundaryUntilTheItemFits(t *testing.T) {
	it := harness.Item{
		ID: "x", Type: harness.ItemCommand, State: harness.ItemDone,
		Command: "ls", Output: strings.Repeat("é", 300_000), Input: strings.Repeat("\x01", 50_000),
		Files: []harness.File{{Path: "a", Diff: strings.Repeat("+", 200_000)}},
	}
	got, cut := Fit(it, 100_000)
	b, _ := json.Marshal(got)
	if !cut || len(b) > 100_000 {
		t.Fatalf("Fit left %d bytes, cut %v", len(b), cut)
	}
	if !utf8.ValidString(got.Output) || got.Command != "ls" {
		t.Fatalf("Fit broke a character or cut a short field: %q", got.Command)
	}
	if len(it.Files[0].Diff) != 200_000 {
		t.Fatal("Fit changed the item it was given")
	}
	small := harness.Item{ID: "y", Text: "hi"}
	if got, cut := Fit(small, 1000); cut || got.Text != "hi" {
		t.Fatal("Fit cut an item that fits")
	}
}

func TestASegmentMovesTheStateToItsHarnessAndDropsWhatTheSessionBeforeLeft(t *testing.T) {
	var s State
	s.AddSegment(Segment{Harness: harness.Claude, Model: "haiku"})
	s.Apply(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	s.Apply(harness.Event{Request: &harness.Request{ID: "r1", Kind: harness.RequestQuestion}})
	s.Apply(harness.Event{Usage: &harness.Usage{In: 10, ContextMax: 200000}})
	s.Put(harness.Item{ID: "u1", Type: harness.ItemUser, State: harness.ItemDone})
	c := s.Clone()

	s.AddSegment(Segment{Harness: harness.Codex, Model: "gpt-6-luna", AtItem: 1})
	if s.Harness != harness.Codex || s.Turn != "" || len(s.Requests) != 0 || s.Usage != nil || len(s.Items) != 1 {
		t.Fatalf("after the segment the state is on %s, turn %q, %d requests, usage %v, %d items",
			s.Harness, s.Turn, len(s.Requests), s.Usage, len(s.Items))
	}
	if len(s.Segments) != 2 || s.Segments[1].AtItem != 1 || len(c.Segments) != 1 {
		t.Fatalf("the segments are %+v, the clone's %+v", s.Segments, c.Segments)
	}
	for i := range MaxSegments + 5 {
		s.AddSegment(Segment{Harness: harness.Claude, AtItem: i})
	}
	if len(s.Segments) != MaxSegments || s.Segments[MaxSegments-1].AtItem != MaxSegments+4 {
		t.Fatalf("the state holds %d segments, the last at %d", len(s.Segments), s.Segments[len(s.Segments)-1].AtItem)
	}
}

func TestTheStateKeepsTheMCPFailureOfItsSessionUntilTheNextSegment(t *testing.T) {
	var s State
	s.AddSegment(Segment{Harness: harness.Codex})
	s.Apply(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeStderr, Text: "noise"}})
	if s.MCPFailed != "" {
		t.Fatalf("another notice set the failure %q", s.MCPFailed)
	}
	long := strings.Repeat("é", MCPFailedMax)
	s.Apply(harness.Event{Notice: &harness.Notice{Level: harness.NoticeWarn, Code: harness.NoticeMCPFailed, Text: long}})
	if len(s.MCPFailed) > MCPFailedMax || !strings.HasPrefix(long, s.MCPFailed) || !utf8.ValidString(s.MCPFailed) || s.MCPFailed == "" {
		t.Fatalf("the failure kept is %d bytes, not a prefix of the notice cut to %d", len(s.MCPFailed), MCPFailedMax)
	}
	if c := s.Clone(); c.MCPFailed != s.MCPFailed {
		t.Fatal("the clone lost the failure")
	}
	s.AddSegment(Segment{Harness: harness.Claude})
	if s.MCPFailed != "" {
		t.Fatalf("the next segment kept the failure of the session before")
	}
}

func TestASessionThatReportsItsModelGivesItToItsSegment(t *testing.T) {
	var s State
	s.AddSegment(Segment{Harness: harness.Claude, Model: "opus"})
	s.AddSegment(Segment{Harness: harness.Codex, AtItem: 3})
	s.Apply(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th"}})
	if s.Segments[1].Model != "" {
		t.Fatalf("a session without a model gave its segment %q", s.Segments[1].Model)
	}
	s.Apply(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th", Model: "gpt-6-sol"}})
	// A session of another harness than the last segment's is not its.
	s.Apply(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, Model: "haiku"}})
	if s.Segments[0].Model != "opus" || s.Segments[1].Model != "gpt-6-sol" || s.Session.Model != "haiku" {
		t.Fatalf("the segments are %+v, the session %+v", s.Segments, s.Session)
	}
}
