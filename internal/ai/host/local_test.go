package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/testkit"
)

// recordedCwd is the working directory of the codex recordings, which
// their thread/start carries; it is moved into the test's own directory.
const recordedCwd = "/tmp/p0cx.w1"

// fakeHarness links the fake binaries onto a PATH of their own, writes
// the transcript at path with the test's cwd in it and the devtools MCP
// server in its thread config (withMCP), and returns the
// options of a host that runs the real driver of name against the fake,
// the transcript, and the path of the fakes' failure log. mode is the
// fake's misbehaviour, "" for none.
func fakeHarness(t *testing.T, name harness.Name, path, mode string) (Options, *aitest.Transcript, string) {
	t.Helper()
	bin, files := t.TempDir(), t.TempDir()
	aitest.Link(t, bin)
	o := options(t, newFakes())
	o.Drivers = nil
	o.Harness = name
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(files, filepath.Base(path))
	if err := os.WriteFile(transcript, []byte(withMCP(strings.ReplaceAll(string(raw), recordedCwd, o.Cwd))), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, err := aitest.Load(transcript)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(files, "fake.log")
	o.Env = testkit.CleanEnv(t.TempDir(), "PATH="+bin, "GORACE=atexit_sleep_ms=0",
		aitest.TranscriptVar(name)+"="+transcript, aitest.LogVar+"="+log, aitest.ModeVar+"="+mode)
	t.Cleanup(func() {
		if l := aitest.FakeLog(t, log); l != "" {
			t.Errorf("the fake failed:\n%s", l)
		}
	})
	return o, tr, log
}

// firstMessage returns the text of the transcript's first user message:
// a claude user frame or a codex turn/start.
func firstMessage(t *testing.T, tr *aitest.Transcript) string {
	t.Helper()
	for _, l := range tr.Lines {
		if l.Kind != aitest.Client {
			continue
		}
		var f struct {
			Type    string `json:"type"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Method string `json:"method"`
			Params struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(l.Text), &f) != nil {
			continue
		}
		if f.Type == "user" {
			return f.Message.Content
		}
		if f.Method == "turn/start" && len(f.Params.Input) > 0 {
			return f.Params.Input[0].Text
		}
	}
	t.Fatalf("%s: no user message", tr.Name)
	return ""
}

// runFakeTurn runs one turn of the transcript through the local
// conversation of a host whose harness is the fake of name, and checks
// what the view and the files see.
func runFakeTurn(t *testing.T, name harness.Name, path string, o func(*Options), answer string) {
	opts, tr, _ := fakeHarness(t, name, path, "")
	if o != nil {
		o(&opts)
	}
	h := start(t, opts)
	if h.HarnessPid() == 0 || h.HarnessPid() == os.Getpid() {
		t.Fatalf("the harness runs as pid %d", h.HarnessPid())
	}
	rf, err := store.ReadRunFile(opts.Dir.RunPath(os.Getpid()))
	if err != nil || rf.HarnessPid != h.HarnessPid() || len(rf.HarnessArgv) == 0 || rf.HarnessArgv[0] != string(name) {
		t.Fatalf("the run file says %+v (%v)", rf, err)
	}

	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	text := firstMessage(t, tr)
	ctx := context.Background()
	if _, err := c.Send(ctx, harness.Input{Text: text}); err != nil {
		t.Fatal(err)
	}
	next(t, sub, "working", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Working })
	end := next(t, sub, "the turn's end", turnEnded)
	if end.Harness.Turn.Status != harness.TurnOK {
		t.Fatalf("the turn ended %s (%s)", end.Harness.Turn.Status, end.Harness.Turn.Err)
	}
	next(t, sub, "idle", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Idle })

	s := c.Snapshot()
	var said string
	for _, it := range s.Items {
		if it.Type == harness.ItemAgent {
			said += it.Text
		}
	}
	if !strings.Contains(said, answer) || s.Status != conv.Idle || s.Turn != "" || s.Session.ID == "" {
		t.Fatalf("the snapshot says %q, status %s, turn %q, session %q", said, s.Status, s.Turn, s.Session.ID)
	}
	if want := titleOf(text); s.Title != want {
		t.Fatalf("the title is %q, want %q", s.Title, want)
	}

	stop(t, h)
	if err := h.Exit(); err != nil {
		t.Fatalf("the fake ended with %v", err)
	}
	rec, err := opts.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if seg, _ := rec.Last(); seg.Harness != name || seg.HarnessSession != s.Session.ID || rec.Title != s.Title {
		t.Fatalf("the record says %+v", rec)
	}
	entries, err := opts.Dir.ReadItems(h.ID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	logged := ""
	for _, e := range entries {
		logged += fmt.Sprintf("%s:%s ", e.Item.Type, e.Item.State)
	}
	if !strings.Contains(logged, "agent:done") {
		t.Fatalf("the item log holds %s", logged)
	}
}

func TestALocalConversationRunsATurnAgainstTheFakeClaude(t *testing.T) {
	runFakeTurn(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), nil, "pong")
}

func TestALocalConversationRunsATurnAgainstTheFakeCodex(t *testing.T) {
	runFakeTurn(t, harness.Codex, filepath.Join("..", "harness", "codex", "testdata", "text-turn.ndjson"),
		func(o *Options) { o.Model, o.Effort = "gpt-6-luna", "low" }, "BLUEHERON-42")
}

func TestAViewThatFallsBehindIsToldToResync(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	slow := c.Subscribe() // a view that reads nothing for a while
	defer slow.Close()
	fast := c.Subscribe()
	defer fast.Close()

	fake := f.claude.Started()[0]
	n := conv.QueueSize + 100
	// A view that keeps up sees every event and is never told to resync.
	// It reads each event before the next is pushed: a producer of its
	// own could run a whole queue ahead of it, as it did on Linux in about
	// one run of eight, and that view would rightly be told to resync too.
	for i := range n {
		fake.Push(harness.Event{Item: &harness.Item{ID: fmt.Sprintf("i%d", i), Type: harness.ItemAgent, State: harness.ItemRunning}})
		ev := next(t, fast, "an item", func(conv.Event) bool { return true })
		if ev.Kind == conv.KindResync || ev.Harness == nil || ev.Harness.Item.ID != fmt.Sprintf("i%d", i) {
			t.Fatalf("the view that keeps up got %+v as event %d", ev, i)
		}
	}

	ev := next(t, slow, "the resync", func(conv.Event) bool { return true })
	if ev.Kind != conv.KindResync {
		t.Fatalf("the view that fell behind got %+v first, want a resync", ev)
	}
	s := c.Snapshot()
	if len(s.Items) != n {
		t.Fatalf("the snapshot after the resync holds %d items, want %d", len(s.Items), n)
	}
	// What the queue took after the overflow is in the snapshot already;
	// the view skips it by its Seq and goes on with what follows.
	for slow.Len() > 0 {
		if ev := next(t, slow, "a queued event", func(conv.Event) bool { return true }); ev.Seq > s.Seq {
			t.Fatalf("a queued event %d is newer than the snapshot %d", ev.Seq, s.Seq)
		}
	}
	fake.Push(harness.Event{Item: &harness.Item{ID: "after", Type: harness.ItemAgent, State: harness.ItemDone}})
	if ev := next(t, slow, "the next event", func(conv.Event) bool { return true }); ev.Seq <= s.Seq || ev.Harness.Item.ID != "after" {
		t.Fatalf("after the resync the view got %+v", ev)
	}
}

func TestTheStatusFollowsTurnsQuestionsAndTheQueue(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	ctx := context.Background()
	status := func(want conv.Status) {
		t.Helper()
		next(t, sub, string(want), func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == want })
	}

	ref, err := c.Send(ctx, harness.Input{Text: "first\nmore"})
	if err != nil {
		t.Fatal(err)
	}
	status(conv.Working)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	queued, err := c.Send(ctx, harness.Input{Text: "second", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	q := next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue })
	if len(q.Queue) != 1 || q.Queue[0].Ref != queued || q.Queue[0].Text != "second" {
		t.Fatalf("the queue is %+v", q.Queue)
	}
	fake.Push(harness.Event{Request: &harness.Request{ID: "r1", Kind: harness.RequestQuestion}})
	status(conv.Blocked)
	fake.Push(harness.Event{Resolved: &harness.Resolved{ID: "r1"}})
	status(conv.Working)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: queued, Phase: harness.TurnStarted}})
	if q := next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue }); len(q.Queue) != 0 {
		t.Fatalf("the started message is still queued: %+v", q.Queue)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: queued, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	status(conv.Idle)
	if s := c.Snapshot(); s.Title != "first" {
		t.Fatalf("the title is %q", s.Title)
	}
	if err := c.Switch(ctx, conv.SwitchTo{Harness: harness.Claude}); !errors.Is(err, conv.ErrSameHarness) {
		t.Fatalf("a switch to the harness that runs = %v", err)
	}
	if err := c.Interrupt(ctx, true); err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if len(calls) != 3 || calls[2].Method != harness.CallInterrupt || !calls[2].CancelQueued {
		t.Fatalf("the session was called %+v", calls)
	}
}

func TestAQueuedMessageTheDriverDropsLeavesTheQueueAndTheStatus(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	fake := f.claude.Started()[0]
	ctx := context.Background()

	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	queued, err := c.Send(ctx, harness.Input{Text: "next", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 1 })

	// The turn ends; the harness refuses the turn of the queued message,
	// and the driver drops it with a notice that names it.
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	fake.Push(harness.Event{Notice: &harness.Notice{Level: harness.NoticeError, Code: "held_failed", Text: "busy", Ref: queued}})
	if q := next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue }); len(q.Queue) != 0 {
		t.Fatalf("the dropped message is still queued: %+v", q.Queue)
	}
	next(t, sub, "idle", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Idle })
	if s := c.Snapshot(); s.Status != conv.Idle || len(s.Queue) != 0 {
		t.Fatalf("the conversation is %s with %d queued", s.Status, len(s.Queue))
	}
}

func TestQueuedMessagesBeyondTheirBoundAreRefusedUntilOneLeavesTheQueue(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	fake := f.claude.Started()[0]
	ctx := context.Background()

	// A turn waits on a question to the user, and a program goes on
	// queueing messages behind it: the host holds maxWaiting of them and
	// refuses the next, the turn going on.
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion,
		Questions: []harness.Question{{ID: "x", Text: "Which?", Options: []harness.Option{{Label: "a"}}}}}})
	waitFor(t, "the question", func() bool { return c.Snapshot().Status == conv.Blocked })
	var queued []harness.TurnRef
	for i := range maxWaiting {
		ref, err := c.Send(ctx, harness.Input{Text: fmt.Sprint("message ", i), Delivery: harness.Queue})
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		queued = append(queued, ref)
	}
	if _, err := c.Send(ctx, harness.Input{Text: "one too many", Delivery: harness.Queue}); err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("%d messages wait already", maxWaiting)) {
		t.Fatalf("a message beyond the bound = %v", err)
	}
	if n := len(fake.Held()); n != maxWaiting {
		t.Fatalf("the driver holds %d messages, want %d", n, maxWaiting)
	}
	// A steered message is no queued one and goes to the harness.
	if _, err := c.Send(ctx, harness.Input{Text: "steer", Delivery: harness.Steer}); err != nil {
		t.Fatalf("a steer with the queue full = %v", err)
	}
	// Once one has left the queue, its turn started, there is room again.
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnEnded, Status: harness.TurnOK}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: queued[0], Phase: harness.TurnStarted}})
	waitFor(t, "the first message to leave the queue", func() bool { return len(c.Snapshot().Queue) == maxWaiting-1 })
	if _, err := c.Send(ctx, harness.Input{Text: "room again", Delivery: harness.Queue}); err != nil {
		t.Fatalf("a message once one had left the queue = %v", err)
	}
}

func TestTheTextOfQueuedMessagesIsBoundedTogether(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	fake := f.claude.Started()[0]
	ctx := context.Background()

	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Phase: harness.TurnStarted}})
	waitFor(t, "the turn", func() bool { return c.Snapshot().Status == conv.Working })
	big := strings.Repeat("x", 1<<20)
	for i := range queuedTextMax >> 20 {
		if _, err := c.Send(ctx, harness.Input{Text: big, Delivery: harness.Queue}); err != nil {
			t.Fatalf("message %d of 1 MiB: %v", i, err)
		}
	}
	if _, err := c.Send(ctx, harness.Input{Text: "x", Delivery: harness.Queue}); err == nil ||
		!strings.Contains(err.Error(), "MiB of text already") {
		t.Fatalf("a message past the bound of the text = %v", err)
	}
	// Dropped with the queue, the messages leave the count.
	if err := c.Interrupt(ctx, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the queue to be dropped", func() bool { return len(c.Snapshot().Queue) == 0 })
	if _, err := c.Send(ctx, harness.Input{Text: big, Delivery: harness.Queue}); err != nil {
		t.Fatalf("a message once the queue was dropped = %v", err)
	}
}
