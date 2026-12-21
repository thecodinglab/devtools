package conv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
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
	// A model set later, with /model, is the session's, not the one that
	// took over at the switch.
	s.Apply(harness.Event{Session: &harness.SessionInfo{Harness: harness.Codex, ID: "th", Model: "gpt-6-luna"}})
	if s.Segments[1].Model != "gpt-6-sol" || !s.Segments[1].Reported || s.Session.Model != "gpt-6-luna" {
		t.Fatalf("after a later model the segments are %+v, the session %+v", s.Segments, s.Session)
	}
}

func TestCutCompletionsKeepsTheFirstPathsWithinTheirBoundsAndWithoutControlCharacters(t *testing.T) {
	long := strings.Repeat("ä", MaxCompletionPath) // two bytes each
	paths := []string{"a\x1b[2J.go", long, "\x00\u202e", "b\xff.go", "\u0085c.go"}
	for i := range 2 * MaxCompletions {
		paths = append(paths, fmt.Sprint(i))
	}
	before := strings.Join(paths, "\n")
	got := CutCompletions(paths)
	if strings.Join(paths, "\n") != before {
		t.Fatal("CutCompletions changed its argument")
	}
	if len(got) != MaxCompletions {
		t.Fatalf("%d paths kept", len(got))
	}
	if got[0] != "a[2J.go" || got[2] != "b\uFFFD.go" || got[3] != "c.go" || got[4] != "0" {
		t.Fatalf("the paths are %q", got[:5])
	}
	if len(got[1]) != MaxCompletionPath || !utf8.ValidString(got[1]) {
		t.Fatalf("the long path has %d bytes", len(got[1]))
	}
	if got := CutCompletions(nil); got == nil || len(got) != 0 {
		t.Fatalf("no paths are %#v", got)
	}
}

func TestFitCutsTheImagePathsOfAUserItemAsItCutsTexts(t *testing.T) {
	it := harness.Item{ID: "u", Type: harness.ItemUser, State: harness.ItemDone, Text: "look", Images: 2,
		ImagePaths: []string{"/w/" + strings.Repeat("ü", 3000) + ".png", "/w/b.png"}}
	got, cut := Fit(it, 2000)
	b, _ := json.Marshal(got)
	if !cut || len(b) > 2000 || !utf8.ValidString(got.ImagePaths[0]) || got.ImagePaths[1] != "/w/b.png" || got.Text != "look" {
		t.Fatalf("Fit left %d bytes: %+v", len(b), got)
	}
	if len(it.ImagePaths[0]) != len("/w/")+6000+len(".png") {
		t.Fatal("Fit changed the item it was given")
	}
}

func TestFitCutsAPlanOfAnySizeToItsFirstStepsThatFit(t *testing.T) {
	long := strings.Repeat("ü", 4000)
	var steps []harness.Step
	for i := range 4000 {
		steps = append(steps, harness.Step{Text: fmt.Sprint(i, " ", long), Status: harness.StepInProgress, Active: long})
	}
	it := harness.Item{ID: "t/plan", Type: harness.ItemPlan, State: harness.ItemRunning, Text: "why", Steps: steps}
	for _, limit := range []int{64 << 10, 4 << 20} {
		got, cut := Fit(it, limit)
		b, _ := json.Marshal(got)
		if !cut || len(b) > limit {
			t.Fatalf("Fit to %d left %d bytes, cut %v", limit, len(b), cut)
		}
		if len(got.Steps) == 0 || got.Text != "why" {
			t.Fatalf("Fit to %d kept %d steps and the text %q", limit, len(got.Steps), got.Text)
		}
		for i, s := range got.Steps {
			if !strings.HasPrefix(s.Text, fmt.Sprint(i, " ")) || !utf8.ValidString(s.Text) || !utf8.ValidString(s.Active) || s.Status != harness.StepInProgress {
				t.Fatalf("Fit to %d made step %d %q, not a prefix of the step", limit, i, s.Text[:min(len(s.Text), 20)])
			}
			// One length for all, less what a character boundary takes.
			if len(s.Text) <= stepFloor-utf8.UTFMax || len(s.Text) > len(got.Steps[0].Text)+utf8.UTFMax {
				t.Fatalf("Fit to %d cut step %d to %d bytes, the first to %d", limit, i, len(s.Text), len(got.Steps[0].Text))
			}
		}
		if again, _ := Fit(it, limit); !reflect.DeepEqual(again, got) {
			t.Fatalf("Fit to %d cut the same plan two ways", limit)
		}
	}
	if len(it.Steps) != 4000 || it.Steps[0].Active != long {
		t.Fatal("Fit changed the steps it was given")
	}

	// Short steps that fit as they are once the text is cut keep every
	// step whole.
	short := harness.Item{ID: "p", Type: harness.ItemPlan, Text: strings.Repeat("x", 10_000),
		Steps: []harness.Step{{Text: "Read", Status: harness.StepCompleted}, {Text: "Write", Status: harness.StepPending}}}
	got, _ := Fit(short, 2000)
	if b, _ := json.Marshal(got); len(b) > 2000 || !reflect.DeepEqual(got.Steps, short.Steps) {
		t.Fatalf("a plan with a long text kept %+v in %d bytes", got.Steps, len(b))
	}
}

func TestARewindDropsTheItemAndWhatCameAfterIt(t *testing.T) {
	var s State
	for _, id := range []string{"u1", "a1", "u2", "a2", "u3"} {
		s.Put(harness.Item{ID: id, Type: harness.ItemAgent, State: harness.ItemDone})
	}
	s.History = 4
	s.AddSegment(Segment{Harness: harness.Claude})
	s.AddSegment(Segment{Harness: harness.Codex, AtItem: 2})
	s.AddSegment(Segment{Harness: harness.Claude, AtItem: 4})
	s.Turn, s.Queue = "t", []Queued{{Ref: "r"}}
	s.Rewind("u2")
	if len(s.Items) != 2 || s.Items[1].ID != "a1" || s.History != 2 || len(s.Segments) != 1 || s.Turn != "" || s.Queue != nil {
		t.Fatalf("after the rewind: %+v", s)
	}
	if _, ok := s.Find("u2"); ok {
		t.Fatal("the rewound item is still found")
	}
	s.Put(harness.Item{ID: "u2", Text: "again"})
	if it, _ := s.Find("u2"); len(s.Items) != 3 || it.Text != "again" {
		t.Fatalf("an item put after the rewind: %+v", s.Items)
	}
}

func TestADropLeavesTheOtherItemsInTheirOrder(t *testing.T) {
	var s State
	for _, id := range []string{"n", "u1", "a1", "u2", "bg", "a2"} {
		s.Put(harness.Item{ID: id, Type: harness.ItemAgent})
	}
	s.History = 6
	s.AddSegment(Segment{Harness: harness.Claude, AtItem: 0})
	s.AddSegment(Segment{Harness: harness.Codex, AtItem: 3})
	s.Turn = "t2"
	s.Drop(map[string]bool{"u2": true, "a2": true}, 1)
	var got []string
	for _, it := range s.Items {
		got = append(got, it.ID)
	}
	if !slices.Equal(got, []string{"n", "u1", "a1", "bg"}) || s.History != 4 || len(s.Segments) != 1 || s.Turn != "" {
		t.Fatalf("after the drop: %q, history %d, segments %+v, turn %q", got, s.History, s.Segments, s.Turn)
	}
	if _, ok := s.Find("bg"); !ok {
		t.Fatal("an item kept cannot be found")
	}
}

// NoteCut marks the item of an event cut to fit, and whole again when a
// later snapshot of it comes whole; a cut delta leaves its item cut, and
// a clone shares no mark.
func TestNoteCutFollowsTheItemsTheWireCut(t *testing.T) {
	var s State
	it := harness.Item{ID: "i1", Type: harness.ItemCommand}
	s.NoteCut(Event{Kind: KindHarness, Truncated: true, Harness: &harness.Event{Item: &it}})
	if !s.Cut["i1"] {
		t.Fatal("a cut item is not marked")
	}
	c := s.Clone()
	s.NoteCut(Event{Kind: KindHarness, Harness: &harness.Event{Item: &it}})
	if s.Cut["i1"] || !c.Cut["i1"] {
		t.Fatalf("a whole item is still marked (%v), or the clone lost its mark (%v)", s.Cut["i1"], c.Cut["i1"])
	}
	s.NoteCut(Event{Kind: KindHarness, Harness: &harness.Event{Delta: &harness.Delta{Item: "i1", Text: "a"}}})
	if s.Cut["i1"] {
		t.Fatal("a whole delta marks its item")
	}
	s.NoteCut(Event{Kind: KindHarness, Truncated: true, Harness: &harness.Event{Delta: &harness.Delta{Item: "i1", Text: "a"}}})
	s.NoteCut(Event{Kind: KindTitle, Truncated: true, Title: "x"})
	if !s.Cut["i1"] || len(s.Cut) != 1 {
		t.Fatalf("the marks are %v", s.Cut)
	}
}

func TestTheStateKeepsTheUsageLimitAndATurnThatFailedForItMarksItReached(t *testing.T) {
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	var s State
	s.Apply(harness.Event{Limit: &harness.Limit{UsedPercent: 85, ResetsAt: at.Add(time.Hour)}})
	if s.Limit == nil || s.Limit.UsedPercent != 85 || s.Limit.Reached {
		t.Fatalf("the limit is %+v", s.Limit)
	}
	c := s.Clone()
	c.Limit.UsedPercent = 1
	if s.Limit.UsedPercent != 85 {
		t.Fatal("a clone shares the limit")
	}
	// A failure of another kind leaves it; one for the limit marks it
	// reached, keeping the reset.
	s.Apply(harness.Event{At: at, Turn: &harness.Turn{ID: "t", Phase: harness.TurnEnded, Status: harness.TurnFailed, Class: harness.ErrNetwork}})
	if s.Limit.Reached {
		t.Fatal("a network failure marked the limit reached")
	}
	s.Apply(harness.Event{At: at, Turn: &harness.Turn{ID: "t", Phase: harness.TurnEnded, Status: harness.TurnFailed, Class: harness.ErrLimit}})
	if !s.Limit.Reached || !s.Limit.ResetsAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("after a failure for the limit it is %+v", s.Limit)
	}
	// A reset that passed before the failure was the window before.
	s.Limit = &harness.Limit{UsedPercent: 90, ResetsAt: at.Add(-time.Minute)}
	s.Apply(harness.Event{At: at, Turn: &harness.Turn{ID: "t", Phase: harness.TurnEnded, Status: harness.TurnFailed, Class: harness.ErrLimit}})
	if *s.Limit != (harness.Limit{Reached: true}) {
		t.Fatalf("a failure after the last reset kept it: %+v", s.Limit)
	}
	// A turn that ends ok ends a reached limit that tells no reset, which
	// nothing else would, and keeps what else a report told.
	s.Apply(harness.Event{At: at, Turn: &harness.Turn{ID: "u", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if s.Limit != nil {
		t.Fatalf("a turn that ran kept the limit %+v", s.Limit)
	}
	s.Limit = &harness.Limit{UsedPercent: 95, Reached: true, ResetsAt: at.Add(time.Hour)}
	s.Apply(harness.Event{At: at, Turn: &harness.Turn{ID: "u", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if *s.Limit != (harness.Limit{UsedPercent: 95, ResetsAt: at.Add(time.Hour)}) {
		t.Fatalf("after a turn that ran the limit is %+v", s.Limit)
	}
	// A new segment drops it: it was the outgoing harness's.
	s.AddSegment(Segment{Harness: harness.Codex})
	if s.Limit != nil {
		t.Fatalf("a switch kept the limit %+v", s.Limit)
	}
}
