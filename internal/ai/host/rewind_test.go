package host

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// rewindTo rewinds the conversation of h and fails the test when that
// fails or takes more than ten seconds.
func rewindTo(t *testing.T, h *Host, to conv.RewindTo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Conversation().Rewind(ctx, to); err != nil {
		t.Fatalf("the rewind to before %s: %v", to.Item, err)
	}
}

// logged returns the texts of the item log of the conversation id, each
// item once.
func logged(t *testing.T, d store.Dir, id string) []string {
	t.Helper()
	entries, err := d.ReadItems(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Item.Text)
	}
	return out
}

// threeTurns starts a claude conversation that reports the session
// claude-1 and runs the turns one, two and three.
func threeTurns(t *testing.T, f fakes, o Options) (*Host, conv.Conversation, *conv.Sub) {
	t.Helper()
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	t.Cleanup(sub.Close)
	cl := lastFake(t, f.claude)
	cl.Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "claude-1"}})
	fakeTurn(t, c, sub, cl, 1, "one", "1")
	fakeTurn(t, c, sub, cl, 2, "two", "2")
	fakeTurn(t, c, sub, cl, 3, "three", "3")
	return h, c, sub
}

func TestARewindForksTheSessionCutBeforeTheMessage(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	h, c, sub := threeTurns(t, f, o)

	rewindTo(t, h, conv.RewindTo{Item: "u2"})
	// The views learn of the cut, then of the new segment.
	rw := next(t, sub, "the rewind", func(ev conv.Event) bool { return ev.Kind == conv.KindRewind })
	if rw.Rewind.Item != "u2" {
		t.Fatalf("the rewind event names %+v", rw.Rewind)
	}
	next(t, sub, "the segment", func(ev conv.Event) bool { return ev.Kind == conv.KindSegment })

	co := lastOptions(t, f.claude)
	if co.Resume != "claude-1" || !co.Fork || co.Cut == nil || *co.Cut != (harness.Cut{Item: "u2", Turn: "t2"}) {
		t.Fatalf("claude started again with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
	if got := texts(c.Snapshot().Items); !slices.Equal(got, []string{"one", "1"}) {
		t.Fatalf("the snapshot holds %q after the rewind", got)
	}
	if got := logged(t, o.Dir, h.ID()); !slices.Equal(got, []string{"one", "1"}) {
		t.Fatalf("the item log holds %q after the rewind", got)
	}
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if rec.Turns != 1 || len(rec.Segments) != 2 || !rec.Segments[0].Stale || rec.SegmentTurns(0) != 1 ||
		rec.Segments[1].Fork == nil || rec.Segments[1].Fork.Session != "claude-1" {
		t.Fatalf("the record after the rewind: %d turns, %+v", rec.Turns, rec.Segments)
	}

	// A host that starts again before the new segment's first turn forks
	// again, from the same session and cut.
	stop(t, h)
	o.Resume = true
	h = start(t, o)
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut == nil || co.Cut.Item != "u2" {
		t.Fatalf("the restarted host started claude with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}

	// Once the fork has run a turn, its own session is resumed.
	c = h.Conversation()
	sub2 := c.Subscribe()
	defer sub2.Close()
	cl := lastFake(t, f.claude)
	cl.Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "claude-1"}}) // never the source
	cl.Push(harness.Event{Session: &harness.SessionInfo{Harness: harness.Claude, ID: "claude-2"}})
	fakeTurn(t, c, sub2, cl, 4, "two again", "2b")
	stop(t, h)
	h = start(t, o)
	if co := lastOptions(t, f.claude); co.Resume != "claude-2" || co.Fork || co.Cut != nil {
		t.Fatalf("after a turn of the fork, claude started with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
	if got := texts(h.Conversation().Snapshot().Items); !slices.Equal(got, []string{"one", "1", "two again", "2b"}) {
		t.Fatalf("the resumed conversation holds %q", got)
	}
}

func TestARewindThatCannotForkCarriesTheTurnsBefore(t *testing.T) {
	f := newFakes()
	f.claude.CutErr = harness.ErrNoCut
	o := options(t, f)
	h, c, _ := threeTurns(t, f, o)

	rewindTo(t, h, conv.RewindTo{Item: "u3"})
	starts := f.claude.Options()
	if len(starts) != 3 || starts[1].Cut == nil {
		t.Fatalf("claude was started %d times, the second with %+v", len(starts), starts[1])
	}
	co := starts[2]
	if co.Resume != "" || co.Fork || !slices.Equal(texts(co.Preamble), []string{"one", "1", "two", "2"}) {
		t.Fatalf("the fallback started claude with resume %q fork %v and the preamble %q", co.Resume, co.Fork, texts(co.Preamble))
	}
	if got := texts(c.Snapshot().Items); !slices.Equal(got, []string{"one", "1", "two", "2"}) {
		t.Fatalf("the snapshot holds %q", got)
	}
	rec, _ := o.Dir.ReadRecord(h.ID())
	if last := rec.Segments[len(rec.Segments)-1]; last.Fork != nil {
		t.Fatalf("the segment of the fallback keeps the fork %+v", last.Fork)
	}
}

func TestARewindToTheFirstMessageStartsANewSession(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h, c, _ := threeTurns(t, f, o)

	rewindTo(t, h, conv.RewindTo{Item: "u1"})
	co := lastOptions(t, f.claude)
	if co.Resume != "" || co.Fork || len(co.Preamble) != 0 {
		t.Fatalf("claude started with resume %q fork %v and the preamble %q", co.Resume, co.Fork, texts(co.Preamble))
	}
	if s := c.Snapshot(); len(s.Items) != 0 || len(s.Segments) != 1 {
		t.Fatalf("the snapshot holds %q in the segments %+v", texts(s.Items), s.Segments)
	}
	rec, _ := o.Dir.ReadRecord(h.ID())
	if rec.Turns != 0 || len(rec.Segments) != 1 {
		t.Fatalf("the record holds %d turns in %+v", rec.Turns, rec.Segments)
	}
}

func TestARewindIsRefusedWhileATurnRunsUnlessItInterrupts(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	_, c, sub := threeTurns(t, f, o)
	cl := lastFake(t, f.claude)
	ref, err := c.Send(context.Background(), harness.Input{Text: "four"})
	if err != nil {
		t.Fatal(err)
	}
	cl.Push(harness.Event{Turn: &harness.Turn{ID: "t4", Ref: ref, Phase: harness.TurnStarted}})
	next(t, sub, "working", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Working })

	if err := c.Rewind(context.Background(), conv.RewindTo{Item: "u2"}); !errors.Is(err, conv.ErrBusy) {
		t.Fatalf("a rewind during a turn: %v", err)
	}
	if _, err := c.Fork(context.Background(), conv.ForkAt{Item: "u2"}); !errors.Is(err, conv.ErrBusy) {
		t.Fatalf("a fork during a turn: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- c.Rewind(ctx, conv.RewindTo{Item: "u2", Interrupt: true})
	}()
	waitFor(t, "the interrupt", func() bool {
		return slices.ContainsFunc(cl.Calls(), func(c harness.Call) bool { return c.Method == harness.CallInterrupt && c.CancelQueued })
	})
	cl.Push(harness.Event{Turn: &harness.Turn{ID: "t4", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnInterrupted}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := texts(c.Snapshot().Items); !slices.Equal(got, []string{"one", "1"}) {
		t.Fatalf("the snapshot holds %q", got)
	}
}

func TestARewindRefusesAnItemThatIsNoMessageOfTheUser(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h, c, _ := threeTurns(t, f, o)
	for _, item := range []string{"a2", "nothing", ""} {
		if err := c.Rewind(context.Background(), conv.RewindTo{Item: item}); !errors.Is(err, conv.ErrNotPrompt) {
			t.Fatalf("a rewind to before %q: %v", item, err)
		}
	}
	if n := len(f.claude.Options()); n != 1 {
		t.Fatalf("a refused rewind started claude again (%d starts)", n)
	}
	if got := logged(t, o.Dir, h.ID()); len(got) != 6 {
		t.Fatalf("a refused rewind changed the log: %q", got)
	}
}

func TestAForkMakesANewConversationCutBeforeTheMessage(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	h, c, _ := threeTurns(t, f, o)

	id, err := c.Fork(context.Background(), conv.ForkAt{Item: "u3"})
	if err != nil {
		t.Fatal(err)
	}
	if id == h.ID() || !store.Valid(id) {
		t.Fatalf("the fork is %q", id)
	}
	// The source is left as it was.
	if got := texts(c.Snapshot().Items); len(got) != 6 || len(f.claude.Options()) != 1 {
		t.Fatalf("the fork changed its source: %q, %d starts", got, len(f.claude.Options()))
	}
	rec, err := o.Dir.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Forked || rec.ContinuedFrom == nil || rec.ContinuedFrom.ID != h.ID() || rec.Parent != "" || rec.Turns != 2 ||
		len(rec.Segments) != 2 || rec.Segments[0].HarnessSession != "" ||
		rec.Segments[1].Fork == nil || rec.Segments[1].Fork.Session != "claude-1" || rec.Segments[1].Fork.Cut.Item != "u3" {
		t.Fatalf("the fork's record: %+v", rec)
	}
	if got := logged(t, o.Dir, id); !slices.Equal(got, []string{"one", "1", "two", "2", "devtools:" + h.ID()}) {
		t.Fatalf("the fork's log holds %q", got)
	}

	// Resumed, the fork forks claude's session cut before the message,
	// and shows the turns before it with the notice of the fork last.
	stop(t, h)
	fo := options(t, f)
	fo.Dir, fo.ID, fo.Resume, fo.Cwd = o.Dir, id, true, ""
	fh := start(t, fo)
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut == nil || co.Cut.Item != "u3" || co.Cwd != o.Cwd {
		t.Fatalf("the fork started claude with %+v", co)
	}
	s := fh.Conversation().Snapshot()
	if len(s.Items) != 5 || !conv.IsForkedNotice(s.Items[4]) {
		t.Fatalf("the fork shows %q", texts(s.Items))
	}
}

func TestAForkOfTheWholeConversationForksTheLastSession(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	_, c, _ := threeTurns(t, f, o)
	id, err := c.Fork(context.Background(), conv.ForkAt{})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := o.Dir.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Turns != 3 || rec.Segments[1].Fork == nil || rec.Segments[1].Fork.Session != "claude-1" || rec.Segments[1].Fork.Cut != nil {
		t.Fatalf("the whole fork's record: %+v", rec)
	}
	if got := logged(t, o.Dir, id); len(got) != 7 {
		t.Fatalf("the whole fork's log holds %q", got)
	}
}

func TestPlanningACut(t *testing.T) {
	user := func(id, turn string, seg int) cutEntry { return cutEntry{id: id, turn: turn, user: true, seg: seg} }
	agent := func(id, turn string, seg int) cutEntry { return cutEntry{id: id, turn: turn, seg: seg} }
	two, four := 2, 4
	// claude (c-1) for two turns, codex (x-1) for two, claude again,
	// resumed, for one.
	rec := &store.Record{Turns: 5, Segments: []store.Segment{
		{Harness: harness.Claude, HarnessSession: "c-1", ToTurn: &two},
		{Harness: harness.Codex, HarnessSession: "x-1", FromTurn: 2, ToTurn: &four},
		{Harness: harness.Claude, HarnessSession: "c-1", FromTurn: 4},
	}}
	log := []cutEntry{
		user("u1", "t1", 0), agent("a1", "t1", 0),
		user("u2", "t2", 0), user("s2", "t2", 0), agent("a2", "t2", 0),
		user("u3", "x3", 1), agent("a3", "x3", 1),
		user("u4", "x4", 1), agent("a4", "x4", 1),
		user("u5", "t5", 2), agent("a5", "t5", 2),
	}

	t.Run("inside a segment", func(t *testing.T) {
		p, err := planCut(rec, log, "u4", false)
		if err != nil {
			t.Fatal(err)
		}
		if p.at != "u4" || p.turns != 3 || len(p.segments) != 2 || *p.segments[1].ToTurn != 3 {
			t.Fatalf("the plan: %+v", p)
		}
		if p.next.Harness != harness.Codex || p.next.Fork == nil || p.next.Fork.Session != "x-1" || *p.next.Fork.Cut != (harness.Cut{Item: "u4", Turn: "x4"}) {
			t.Fatalf("the segment that goes on: %+v", p.next)
		}
		// claude's session went on past the cut in the dropped segment.
		if !p.segments[0].Stale || !p.segments[1].Stale {
			t.Fatalf("the stale segments: %+v", p.segments)
		}
	})
	t.Run("a steered message is cut at its turn", func(t *testing.T) {
		p, err := planCut(rec, log, "s2", false)
		if err != nil {
			t.Fatal(err)
		}
		if p.at != "u2" || p.turns != 1 || p.next.Fork == nil || p.next.Fork.Cut.Item != "u2" {
			t.Fatalf("the plan: %+v", p)
		}
	})
	t.Run("the first message of a segment carries", func(t *testing.T) {
		p, err := planCut(rec, log, "u3", false)
		if err != nil {
			t.Fatal(err)
		}
		if p.next.Fork != nil || len(p.segments) != 1 || p.turns != 2 || p.next.Harness != harness.Codex {
			t.Fatalf("the plan: %+v", p)
		}
	})
	t.Run("a resumed segment's first message carries", func(t *testing.T) {
		p, err := planCut(rec, log, "u5", false)
		if err != nil {
			t.Fatal(err)
		}
		if p.next.Fork != nil || len(p.segments) != 2 || p.turns != 4 || !p.segments[0].Stale || p.segments[1].Stale {
			t.Fatalf("the plan: %+v", p)
		}
	})
	t.Run("a fork copies no session", func(t *testing.T) {
		p, err := planCut(rec, log, "u4", true)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range p.segments {
			if s.HarnessSession != "" || s.Stale {
				t.Fatalf("the fork's segments: %+v", p.segments)
			}
		}
		if p.next.Fork == nil || p.next.Fork.Session != "x-1" {
			t.Fatalf("the fork goes on in %+v", p.next)
		}
	})
	t.Run("refused", func(t *testing.T) {
		for _, item := range []string{"a1", "none", ""} {
			if _, err := planCut(rec, log, item, false); !errors.Is(err, conv.ErrNotPrompt) {
				t.Fatalf("a cut at %q: %v", item, err)
			}
		}
	})
	if *rec.Segments[0].ToTurn != 2 || rec.Segments[0].Stale {
		t.Fatalf("planning changed the record: %+v", rec.Segments)
	}
}

func TestRewindAndForkThroughARemoteConversation(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	h, _, _ := threeTurns(t, f, o)
	r := dialRemote(t, h)
	sub := r.Subscribe()
	defer sub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.Rewind(ctx, conv.RewindTo{Item: "a2"}); !errors.Is(err, conv.ErrNotPrompt) {
		t.Fatalf("a remote rewind to before an agent item: %v", err)
	}
	id, err := r.Fork(ctx, conv.ForkAt{Item: "u2"})
	if err != nil || !store.Valid(id) {
		t.Fatalf("the remote fork: %q, %v", id, err)
	}
	if err := r.Rewind(ctx, conv.RewindTo{Item: "u3"}); err != nil {
		t.Fatal(err)
	}
	// The remote view takes the host's state again after the rewind, and
	// tells its subscribers to.
	next(t, sub, "the resync of the rewind", func(ev conv.Event) bool { return ev.Kind == conv.KindResync })
	// The segment that goes on comes as an event, or is in the state the
	// resync took already.
	segs := len(h.Conversation().Snapshot().Segments)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st := r.Snapshot()
		if got := texts(st.Items); slices.Equal(got, []string{"one", "1", "two", "2"}) && len(st.Segments) == segs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the remote snapshot holds %q in %d segments, want %d", texts(st.Items), len(st.Segments), segs)
		}
	}
	if got := texts(h.Conversation().Snapshot().Items); !slices.Equal(got, []string{"one", "1", "two", "2"}) {
		t.Fatalf("the host's snapshot holds %q", got)
	}
}

func TestPlanningACutByTurn(t *testing.T) {
	user := func(id, turn string) cutEntry { return cutEntry{id: id, turn: turn, user: true} }
	agent := func(id, turn string) cutEntry { return cutEntry{id: id, turn: turn} }
	rec := func(turns int) *store.Record {
		return &store.Record{Turns: turns, Segments: []store.Segment{{Harness: harness.Claude, HarnessSession: "c-1"}}}
	}
	dropped := func(p cutPlan) []string {
		var out []string
		for id := range p.drop {
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}

	t.Run("a steered message that ran as a turn of its own keeps the turn it was steered into", func(t *testing.T) {
		// u2 was steered into t1, which went on after it, and then ran as
		// t2 once t1 had ended.
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", "t1"), agent("b1", "t1"),
			user("u2", "t2"), agent("a2", "t2")}
		p, err := planCut(rec(2), log, "u2", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "u2"}) || p.turns != 1 || p.at != "u2" {
			t.Fatalf("the plan drops %q and keeps %d turns, cut at %q", got, p.turns, p.at)
		}
		if p.next.Fork == nil || *p.next.Fork.Cut != (harness.Cut{Item: "u2", Turn: "t2"}) {
			t.Fatalf("the fork: %+v", p.next.Fork)
		}
	})
	t.Run("an item of a kept turn logged after the cut stays", func(t *testing.T) {
		// A background agent of t1 that ended, and was first logged,
		// when the harness closed.
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", "t2"), agent("a2", "t2"), agent("bg", "t1")}
		p, err := planCut(rec(2), log, "u2", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "u2"}) || p.turns != 1 {
			t.Fatalf("the plan drops %q and keeps %d turns", got, p.turns)
		}
	})
	t.Run("a turn of no message, logged after the cut, goes and is counted", func(t *testing.T) {
		// A compaction ran as a turn of its own after t2.
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", "t2"), agent("a2", "t2"), agent("c3", "k3")}
		p, err := planCut(rec(3), log, "u2", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "c3", "u2"}) || p.turns != 1 {
			t.Fatalf("the plan drops %q and keeps %d turns", got, p.turns)
		}
	})
	t.Run("messages steered in early that ran as one turn are cut at the first", func(t *testing.T) {
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", "t1"), user("u3", "t1"),
			user("u2", "t2"), user("u3", "t2"), agent("a2", "t2")}
		p, err := planCut(rec(2), log, "u3", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "u2", "u3"}) || p.at != "u2" || p.turns != 1 {
			t.Fatalf("the plan drops %q, cut at %q, keeps %d turns", got, p.at, p.turns)
		}
		if p.next.Fork == nil || *p.next.Fork.Cut != (harness.Cut{Item: "u2", Turn: "t2"}) {
			t.Fatalf("the fork: %+v", p.next.Fork)
		}
	})
	t.Run("messages steered in early that ran as turns of their own all go", func(t *testing.T) {
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", "t1"), user("u3", "t1"),
			user("u2", "t2"), agent("a2", "t2"), user("u3", "t3"), agent("a3", "t3")}
		p, err := planCut(rec(3), log, "u2", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "a3", "u2", "u3"}) || p.turns != 1 {
			t.Fatalf("the plan drops %q and keeps %d turns", got, p.turns)
		}
		if len(p.keep) != 2 || !p.keep["u1"] || !p.keep["a1"] {
			t.Fatalf("the plan keeps %v", p.keep)
		}
	})
	t.Run("a message logged before its turn was known is the turn's first", func(t *testing.T) {
		log := []cutEntry{user("u1", "t1"), agent("a1", "t1"), user("u2", ""), user("u2", "t2"), user("s2", "t2"), agent("a2", "t2")}
		p, err := planCut(rec(2), log, "s2", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := dropped(p); !slices.Equal(got, []string{"a2", "s2", "u2"}) || p.at != "u2" || p.turns != 1 {
			t.Fatalf("the plan drops %q, cut at %q, keeps %d turns", got, p.at, p.turns)
		}
	})
}

func TestARefusedRewindInterruptsNothing(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	_, c, sub := threeTurns(t, f, o)
	cl := lastFake(t, f.claude)
	ref, err := c.Send(context.Background(), harness.Input{Text: "four"})
	if err != nil {
		t.Fatal(err)
	}
	cl.Push(harness.Event{Turn: &harness.Turn{ID: "t4", Ref: ref, Phase: harness.TurnStarted}})
	next(t, sub, "working", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Working })
	if err := c.Rewind(context.Background(), conv.RewindTo{Item: "a2", Interrupt: true}); !errors.Is(err, conv.ErrNotPrompt) {
		t.Fatalf("a rewind to before an agent item: %v", err)
	}
	if slices.ContainsFunc(cl.Calls(), func(c harness.Call) bool { return c.Method == harness.CallInterrupt }) {
		t.Fatal("a refused rewind interrupted the turn")
	}
}

func TestAConversationWhoseRewindCouldNotStartIsResumedIntoTheCut(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	h, _, _ := threeTurns(t, f, o)
	if rec, _ := o.Dir.ReadRecord(h.ID()); rec.LastTurn == nil {
		t.Fatal("the turns left no last turn in the record")
	}

	f.claude.StartErr = errors.New("claude is gone")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Conversation().Rewind(ctx, conv.RewindTo{Item: "u2"}); err == nil {
		t.Fatal("a rewind whose session could not start succeeded")
	}
	stop(t, h)
	rec, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	last := rec.Segments[len(rec.Segments)-1]
	if rec.Turns != 1 || len(rec.Segments) != 2 || !rec.Segments[0].Stale || last.Fork == nil || last.Fork.Cut == nil || last.HarnessSession != "" {
		t.Fatalf("the record after the failed start: %d turns, %+v", rec.Turns, rec.Segments)
	}
	if rec.LastTurn != nil || rec.TurnBase != nil {
		t.Fatalf("the record keeps the last turn %+v and the base %+v of turns that went", rec.LastTurn, rec.TurnBase)
	}

	// A resume forks again, cut where the rewind cut, and never resumes
	// the session that went on past it.
	f.claude.StartErr = nil
	o.Resume = true
	h = start(t, o)
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut == nil || co.Cut.Item != "u2" {
		t.Fatalf("the resume started claude with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
	if got := texts(h.Conversation().Snapshot().Items); !slices.Equal(got, []string{"one", "1"}) {
		t.Fatalf("the resumed conversation holds %q", got)
	}
}

func TestAWholeForkHoldsNoTurnItsSourceRanSince(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	h, c, sub := threeTurns(t, f, o)
	src := lastFake(t, f.claude)
	carry := &store.SpawnCarry{Source: store.SourceRef{Source: "codex", ID: "x"}, From: harness.Codex,
		Items: []harness.Item{{ID: "c1", Type: harness.ItemUser, State: harness.ItemDone, Text: "earlier"}}}
	h.do(context.Background(), func() { h.carried = carry })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Fork(ctx, conv.ForkAt{})
	if err != nil {
		t.Fatal(err)
	}
	fo := o
	fo.ID, fo.Resume = id, true

	// Started before the source goes on: the whole session.
	fh := start(t, fo)
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut != nil {
		t.Fatalf("the fork started claude with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
	// The carried context the source began with is the fork's too.
	var got *store.SpawnCarry
	fh.do(context.Background(), func() { got = fh.carried })
	if got == nil || len(got.Items) != 1 {
		t.Fatalf("the fork's carried context: %+v", got)
	}
	stop(t, fh)

	// The source runs a turn; the fork, which ran none, is made again
	// without it.
	fakeTurn(t, c, sub, src, 4, "four", "4")
	fh = start(t, fo)
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut == nil || *co.Cut != (harness.Cut{Item: "u4", Turn: "t4"}) {
		t.Fatalf("the fork made again started claude with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
	stop(t, fh)

	// A source rewound since cannot pin the fork: it starts from its own
	// items instead.
	rewindTo(t, h, conv.RewindTo{Item: "u3"})
	fh = start(t, fo)
	if co := lastOptions(t, f.claude); co.Resume != "" || co.Fork || len(co.Preamble) == 0 {
		t.Fatalf("the fork of a rewound source started claude with resume %q fork %v and %d items", co.Resume, co.Fork, len(co.Preamble))
	}
}

func TestAWholeForkMadeAgainAfterASwitchHoldsNoTurnItsSourceRanSince(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.ID = store.NewID()
	_, c, sub := threeTurns(t, f, o)
	src := lastFake(t, f.claude)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := c.Fork(ctx, conv.ForkAt{})
	if err != nil {
		t.Fatal(err)
	}
	fo := o
	fo.ID, fo.Resume = id, true
	fh := start(t, fo)
	// The fork goes to codex before it runs a turn; the source runs one.
	switchTo(t, fh, conv.SwitchTo{Harness: harness.Codex})
	fakeTurn(t, c, sub, src, 4, "four", "4")
	switchTo(t, fh, conv.SwitchTo{Harness: harness.Claude})
	if co := lastOptions(t, f.claude); co.Resume != "claude-1" || !co.Fork || co.Cut == nil || co.Cut.Item != "u4" {
		t.Fatalf("back on claude, the fork started it with resume %q fork %v cut %+v", co.Resume, co.Fork, co.Cut)
	}
}
