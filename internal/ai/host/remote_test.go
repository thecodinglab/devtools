package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
)

// dialRemote opens the remote conversation of h, closed when the test
// ends.
func dialRemote(t *testing.T, h *Host) *wire.Remote {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := wire.DialConversation(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// kindSeq names an event by its kind and seq, what a local and a remote
// view must see alike.
func kindSeq(ev conv.Event) string { return fmt.Sprintf("%s:%d", ev.Kind, ev.Seq) }

// eventsUntil takes the events of sub after the seq from, up to and with
// the first that stop takes, and names them (kindSeq). A sub that ends
// first ends the list.
func eventsUntil(t *testing.T, sub *conv.Sub, from uint64, stop func(conv.Event) bool) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out []string
	for {
		ev, err := sub.Next(ctx)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("after %v: %v", out, err)
		}
		if ev.Kind == conv.KindResync {
			t.Fatalf("after %v the sub was told to resync", out)
		}
		if ev.Seq <= from {
			continue
		}
		out = append(out, kindSeq(ev))
		if stop(ev) {
			return out
		}
	}
}

// sameJSON fails the test unless a and b encode alike.
func sameJSON(t *testing.T, what string, a, b any) {
	t.Helper()
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	if string(x) != string(y) {
		t.Fatalf("%s: locally\n%s\nremotely\n%s", what, x, y)
	}
}

// remoteSideBySide runs one turn of the transcript of the fake harness of
// name, sent through a remote conversation while a local view and the
// remote one are subscribed side by side, and checks that both see the
// same events and the same snapshot, at the end of the turn and once the
// host has ended.
func remoteSideBySide(t *testing.T, name harness.Name, path string, o func(*Options)) {
	opts, tr, _ := fakeHarness(t, name, path, "")
	if o != nil {
		o(&opts)
	}
	h := start(t, opts)
	c := h.Conversation()
	local := c.Subscribe()
	defer local.Close()
	r := dialRemote(t, h)
	remote := r.Subscribe()
	defer remote.Close()
	if w := r.Welcome(); w.Conversation != h.ID() || w.Harness != name {
		t.Fatalf("the welcome is %+v", w)
	}
	// Both subscribed before this snapshot: from its seq on, both see
	// every event.
	from := r.Snapshot().Seq

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.Send(ctx, harness.Input{Text: firstMessage(t, tr)}); err != nil {
		t.Fatal(err)
	}
	turned := false
	idleAfterTurn := func(ev conv.Event) bool {
		turned = turned || turnEnded(ev)
		return turned && ev.Kind == conv.KindStatus && ev.Status == conv.Idle
	}
	want := eventsUntil(t, local, from, idleAfterTurn)
	turned = false
	got := eventsUntil(t, remote, from, idleAfterTurn)
	if !slices.Equal(got, want) {
		t.Fatalf("the local view saw\n%v\nthe remote one\n%v", want, got)
	}
	if len(want) < 5 {
		t.Fatalf("the turn was only %v", want)
	}
	sameJSON(t, "the snapshot after the turn", c.Snapshot(), r.Snapshot())

	// The host ends: both see the same last events, the status ended
	// among them, and hold the same final snapshot.
	last := r.Snapshot().Seq
	h.Stop()
	ended := func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Ended }
	want = eventsUntil(t, local, last, ended)
	got = eventsUntil(t, remote, last, ended)
	if !slices.Equal(got, want) || len(want) == 0 {
		t.Fatalf("at the end the local view saw %v, the remote one %v", want, got)
	}
	<-h.Done()
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the remote conversation did not end with its host")
	}
	sameJSON(t, "the final snapshot", c.Snapshot(), r.Snapshot())
}

func TestARemoteConversationSeesTheSameSnapshotAndEventsAsTheLocalOne(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		remoteSideBySide(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), nil)
	})
	t.Run("codex", func(t *testing.T) {
		remoteSideBySide(t, harness.Codex, filepath.Join("..", "harness", "codex", "testdata", "text-turn.ndjson"),
			func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" })
	})
}

func TestARemoteConversationEndsWithItsHost(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	sub := r.Subscribe()
	defer sub.Close()

	stop(t, h)
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the remote conversation did not end with its host")
	}
	// The sub gives what it holds, the status ended last, and ends.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var lastStatus conv.Status
	for {
		ev, err := sub.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the sub did not end: %v", err)
		}
		if ev.Kind == conv.KindStatus {
			lastStatus = ev.Status
		}
	}
	if lastStatus != conv.Ended {
		t.Fatalf("the last status the sub saw is %q", lastStatus)
	}
	if s := r.Snapshot(); s.Status != conv.Ended || s.ID != h.ID() {
		t.Fatalf("the final snapshot is %s of %s", s.Status, s.ID)
	}
	if _, err := r.Subscribe().Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("a Sub after the end = %v", err)
	}
	if _, err := r.Send(ctx, harness.Input{Text: "x"}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Send after the end = %v", err)
	}
	if err := r.Answer(ctx, "q1", harness.Answer{}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Answer after the end = %v", err)
	}
	if err := r.Interrupt(ctx, true); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Interrupt after the end = %v", err)
	}
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Switch after the end = %v", err)
	}
	if _, err := r.Item(ctx, "a1"); !errors.Is(err, conv.ErrEnded) {
		t.Fatalf("Item after the end = %v", err)
	}
	// A host that is gone cannot be dialled; one that is stopping refuses
	// the hello as ended.
	if _, err := wire.DialConversation(ctx, h.Socket()); err == nil {
		t.Fatal("the endpoint of an ended host still opens")
	}
}

func TestClosingARemoteConversationLeavesTheHostRunning(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	sub := r.Subscribe()
	r.Close()
	if _, err := sub.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("the sub of a closed remote = %v", err)
	}
	select {
	case <-h.Done():
		t.Fatal("closing the remote conversation ended the host")
	case <-time.After(100 * time.Millisecond):
	}
	if s := dialRemote(t, h).Snapshot(); s.Status != conv.Idle {
		t.Fatalf("after the view left the conversation is %s", s.Status)
	}
}

func TestSendAnswerInterruptAndSwitchThroughARemoteConversationReachTheHarness(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	sub := r.Subscribe()
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	claude := f.claude.Started()[0]

	ref, err := r.Send(ctx, harness.Input{Text: "through the endpoint"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	claude.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion,
		Questions: []harness.Question{{ID: "x", Text: "Which?", Options: []harness.Option{{Label: "a"}}}}}})
	next(t, sub, "the question", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Blocked })
	if s := r.Snapshot(); len(s.Requests) != 1 || s.Turn != "t1" {
		t.Fatalf("the remote snapshot holds the requests %+v and the turn %q", s.Requests, s.Turn)
	}
	if err := r.Answer(ctx, "q1", harness.Answer{Answers: map[string][]string{"x": {"a"}}}); err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	if err := r.Interrupt(ctx, false); err != nil {
		t.Fatal(err)
	}

	// A switch while the turn runs waits for it; the deadline of its
	// context is the host's bound, so the host gives it up by itself.
	sctx, scancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer scancel()
	if err := r.Switch(sctx, conv.SwitchTo{Harness: harness.Codex}); err == nil {
		t.Fatal("a switch past its deadline succeeded")
	}
	waitFor(t, "the host to give the switch up", func() bool { return !aSwitchRuns(t, h) })

	// After the turn the switch goes through, and the remote snapshot
	// follows: the conversation runs on codex from the new segment on.
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	next(t, sub, "idle", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Idle })
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Claude}); !errors.Is(err, conv.ErrSameHarness) {
		t.Fatalf("a switch to the harness that runs = %v", err)
	}
	if err := r.Switch(ctx, conv.SwitchTo{Harness: "gemini"}); !errors.Is(err, conv.ErrNoHarness) {
		t.Fatalf("a switch to no harness = %v", err)
	}
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-luna"}); err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the segment", func(ev conv.Event) bool { return ev.Kind == conv.KindSegment })
	waitFor(t, "the remote snapshot of the switch", func() bool {
		s := r.Snapshot()
		return s.Harness == harness.Codex && len(s.Segments) == 2
	})
	sameJSON(t, "the snapshot after the switch", h.Conversation().Snapshot().Session, r.Snapshot().Session)

	calls := claude.Calls()
	if len(calls) < 3 || calls[0].Method != harness.CallSend || calls[0].Input.Text != "through the endpoint" ||
		calls[1].Method != harness.CallAnswer || calls[1].RequestID != "q1" || calls[1].Answer.Answers["x"][0] != "a" ||
		calls[2].Method != harness.CallInterrupt {
		t.Fatalf("claude was called %+v", calls)
	}
	if o := f.codex.Options(); len(o) != 1 || o[0].Model != "gpt-6-luna" {
		t.Fatalf("codex started with %+v", o)
	}

	// A message after the switch reaches codex.
	if _, err := r.Send(ctx, harness.Input{Text: "to codex"}); err != nil {
		t.Fatal(err)
	}
	codex := f.codex.Started()[0]
	if c := codex.Calls(); !slices.ContainsFunc(c, func(c harness.Call) bool { return c.Method == harness.CallSend && c.Input.Text == "to codex" }) {
		t.Fatalf("codex was called %+v", c)
	}
}

func TestASwitchKeepsWhatARemoteViewHoldsWholeAndBringsItTheNewSession(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	sub := r.Subscribe()
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// An item larger than a snapshot carries one, small enough for its
	// event: the view holds it whole.
	big := strings.Repeat("x", wire.StateItemMax+wire.StateItemMax/2)
	claude := f.claude.Started()[0]
	claude.Push(harness.Event{Item: &harness.Item{ID: "a1", Type: harness.ItemAgent, State: harness.ItemDone, Text: big}})
	next(t, sub, "the item", func(ev conv.Event) bool { return ev.Harness != nil && ev.Harness.Item != nil })

	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-luna"}); err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the segment", func(ev conv.Event) bool { return ev.Kind == conv.KindSegment })
	session := next(t, sub, "the new session", func(ev conv.Event) bool {
		if ev.Kind == conv.KindResync {
			t.Fatal("the switch made the view resync")
		}
		return ev.Harness != nil && ev.Harness.Session != nil
	})
	if s := session.Harness.Session; s.Harness != harness.Codex || s.Model != "gpt-6-luna" {
		t.Fatalf("the session after the switch is %+v", s)
	}
	snap := r.Snapshot()
	if it, ok := snap.Find("a1"); !ok || it.Text != big {
		t.Fatalf("after the switch the view holds %d bytes of the item (%v)", len(it.Text), ok)
	}
	sameJSON(t, "the session after the switch", h.Conversation().Snapshot().Session, snap.Session)
	if snap.Harness != harness.Codex || len(snap.Segments) != 2 {
		t.Fatalf("after the switch the view is on %s with the segments %+v", snap.Harness, snap.Segments)
	}
}

// TestTitleRenamesTheConversationForEveryViewAndItsRecord: a /title from a
// remote view takes the first line of its text, reaches the record and
// every view (an event of kind title), and a first message sent after it
// gives no title of its own; a title of nothing is refused across the
// wire as conv.ErrNoTitle.
func TestTitleRenamesTheConversationForEveryViewAndItsRecord(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h := start(t, o)
	c := h.Conversation()
	local := c.Subscribe()
	defer local.Close()
	r := dialRemote(t, h)
	remote := r.Subscribe()
	defer remote.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := r.SetTitle(ctx, "  \n Fix the parser \x1b[31m\nand more"); err != nil {
		t.Fatal(err)
	}
	const want = "Fix the parser  [31m"
	isTitle := func(ev conv.Event) bool { return ev.Kind == conv.KindTitle && ev.Title == want }
	next(t, local, "the title in process", isTitle)
	next(t, remote, "the title over the wire", isTitle)
	if got := r.Snapshot().Title; got != want {
		t.Fatalf("the remote snapshot's title is %q, want %q", got, want)
	}
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil || rec.Title != want {
		t.Fatalf("the record's title is %q (%v), want %q", rec.Title, err, want)
	}

	if _, err := c.Send(ctx, harness.Input{Text: "a first message"}); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Title; got != want {
		t.Fatalf("a first message after /title made the title %q", got)
	}
	if err := r.SetTitle(ctx, " \x01\t\n "); !errors.Is(err, conv.ErrNoTitle) {
		t.Fatalf("an empty title over the wire = %v, want conv.ErrNoTitle", err)
	}
	if err := c.SetTitle(ctx, ""); !errors.Is(err, conv.ErrNoTitle) {
		t.Fatalf("an empty title in process = %v, want conv.ErrNoTitle", err)
	}
}

func TestAHarnessThatCannotStartIsToldByItsKindLocallyAndThroughARemoteConversation(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Too old: the local conversation's error carries the versions and
	// names the harness; the remote one's tells the kind.
	f.codex.StartErr = &harness.VersionError{Harness: harness.Codex, Got: harness.Version{Minor: 100}, Min: harness.Version{Minor: 174}}
	err := h.Conversation().Switch(ctx, conv.SwitchTo{Harness: harness.Codex})
	var se *StartError
	var ve *harness.VersionError
	if !errors.As(err, &se) || se.Harness != harness.Codex || !errors.As(err, &ve) || !errors.Is(err, harness.ErrTooOld) {
		t.Fatalf("a switch to a codex too old = %v", err)
	}
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}); !errors.Is(err, harness.ErrTooOld) {
		t.Fatalf("a remote switch to a codex too old = %v", err)
	}
	// Not installed.
	f.codex.StartErr = fmt.Errorf("proc: codex: %w", harness.ErrNotInstalled)
	if err := r.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}); !errors.Is(err, harness.ErrNotInstalled) {
		t.Fatalf("a remote switch to a codex not installed = %v", err)
	}
	if s := r.Snapshot(); s.Harness != harness.Claude {
		t.Fatalf("after the failed switches the conversation runs on %s", s.Harness)
	}
}

func TestAStartOfAHarnessThatIsNotInstalledNamesIt(t *testing.T) {
	f := newFakes()
	f.codex.StartErr = fmt.Errorf("proc: codex: %w", harness.ErrNotInstalled)
	o := options(t, f)
	o.Harness = harness.Codex
	h, err := Start(context.Background(), o)
	if err == nil {
		stop(t, h)
		t.Fatal("the conversation started without its harness")
	}
	var se *StartError
	if !errors.As(err, &se) || se.Harness != harness.Codex || !errors.Is(err, harness.ErrNotInstalled) {
		t.Fatalf("the start of a codex not installed = %v", err)
	}
	if got, want := err.Error(), "host: starting codex: proc: codex: "+harness.ErrNotInstalled.Error(); got != want {
		t.Fatalf("the error says %q, want %q", got, want)
	}
}

func TestTheUsageLimitReachesARemoteViewAsEventAndSnapshot(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	r := dialRemote(t, h)
	sub := r.Subscribe()
	defer sub.Close()
	resets := time.Date(2027, 1, 1, 15, 0, 0, 0, time.UTC)
	f.claude.Started()[0].Push(harness.Event{Limit: &harness.Limit{UsedPercent: 100, Reached: true, ResetsAt: resets, Name: "five_hour"}})
	next(t, sub, "the limit", func(ev conv.Event) bool { return ev.Kind == conv.KindHarness && ev.Harness.Limit != nil })
	want := harness.Limit{UsedPercent: 100, Reached: true, ResetsAt: resets, Name: "five_hour"}
	if s := r.Snapshot(); s.Limit == nil || *s.Limit != want {
		t.Fatalf("the remote snapshot holds the limit %+v", s.Limit)
	}
	if s := dialRemote(t, h).Snapshot(); s.Limit == nil || *s.Limit != want {
		t.Fatalf("a view that attaches later gets the limit %+v", s.Limit)
	}
}
