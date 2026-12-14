package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
)

// agentDriver is a fake driver whose sessions keep the transcripts of
// their agents (harness.AgentTranscripts): each is a harness.Fake whose
// AgentTranscript records the call and answers with read, or with
// harness.ErrNoTranscript while read is nil.
type agentDriver struct {
	*harness.FakeDriver

	mu    sync.Mutex
	read  func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error)
	calls []agentCall
}

// agentCall is one call of AgentTranscript.
type agentCall struct {
	run harness.AgentRun
	sub string
}

func (d *agentDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	s, err := d.FakeDriver.Start(ctx, sp, o)
	if err != nil {
		return nil, err
	}
	return agentSession{s.(*harness.Fake), d}, nil
}

// answer makes the sessions answer with read from now on.
func (d *agentDriver) answer(read func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.read = read
}

// reads returns the calls of AgentTranscript so far.
func (d *agentDriver) reads() []agentCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]agentCall(nil), d.calls...)
}

type agentSession struct {
	*harness.Fake
	d *agentDriver
}

var _ harness.AgentTranscripts = agentSession{}

func (s agentSession) AgentTranscript(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
	s.d.mu.Lock()
	s.d.calls = append(s.d.calls, agentCall{run, sub})
	read := s.d.read
	s.d.mu.Unlock()
	if read == nil {
		return harness.AgentDoc{}, fmt.Errorf("fake: no transcript of %s: %w", run.ID, harness.ErrNoTranscript)
	}
	return read(ctx, run, sub)
}

// agentFakes are the drivers of a host whose claude and codex keep
// transcripts.
type agentFakes struct {
	claude, codex *agentDriver
}

// agentOptions returns the options of a host under test whose harnesses
// are agent drivers.
func agentOptions(t *testing.T) (Options, agentFakes) {
	t.Helper()
	f := newFakes()
	a := agentFakes{claude: &agentDriver{FakeDriver: f.claude}, codex: &agentDriver{FakeDriver: f.codex}}
	o := options(t, f)
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return a.claude },
		harness.Codex:  func([]string) harness.Driver { return a.codex },
	}
	return o, a
}

// The items of these tests, made up in the shapes the drivers emit.
var (
	taskItem = harness.Item{ID: "toolu_task1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemDone,
		Text: "Find where the parser is", Agent: "Explore",
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: "a3f9c2e1", Model: "claude-haiku-5", Tokens: 1200, Tools: 3}}
	noRunItem  = harness.Item{ID: "toolu_task2", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemRunning, Text: "Look around", Agent: "Explore"}
	threadItem = harness.Item{ID: "call_spawn1", Turn: "t1", Type: harness.ItemSubagent, State: harness.ItemDone,
		Run: harness.AgentRun{Kind: harness.AgentThread, ID: "019a0000-0000-7000-8000-000000000001"}}
	agentItem = harness.Item{ID: "msg1", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "Done."}
)

// transcript is a small transcript of an agent, invented.
var transcript = harness.AgentDoc{
	Title: "Find where the parser is",
	State: harness.ItemDone,
	Items: []harness.Item{
		{ID: "u0", Type: harness.ItemUser, State: harness.ItemDone, Text: "Find where the parser is"},
		{ID: "c1", Type: harness.ItemCommand, State: harness.ItemDone, Command: "rg -l parse", Output: "parse/parse.go\n"},
		{ID: "m2", Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: "It is in parse/parse.go."},
	},
}

// push pushes items into the session of fake, and waits until the host
// holds the last of them.
func push(t *testing.T, h *Host, fake *harness.Fake, items ...harness.Item) {
	t.Helper()
	for _, it := range items {
		fake.Push(harness.Event{Item: &it})
	}
	last := items[len(items)-1]
	waitFor(t, "the item "+last.ID, func() bool {
		it, ok := findItem(h.Conversation(), last.ID)
		return ok && it.State == last.State && it.Run == last.Run
	})
}

func TestAgentReadsTheTranscriptOfASubagentFromTheHarnessLocallyAndRemotely(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], agentItem, taskItem)
	long := strings.Repeat("r", 3*harness.MaxAgentLast)
	a.claude.answer(func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
		doc := transcript
		doc.Agents = []harness.WorkflowAgent{{ID: "w1", Label: "explore", State: harness.ItemDone, Result: long}}
		return doc, nil
	})
	ctx := context.Background()
	want := transcript
	want.Agents = []harness.WorkflowAgent{{ID: "w1", Label: "explore", State: harness.ItemDone, Result: long[:harness.MaxAgentLast]}}

	local, ok := h.Conversation().(conv.AgentReader)
	if !ok {
		t.Fatal("the local conversation reads no agents")
	}
	got, err := local.Agent(ctx, taskItem.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the local view got\n%+v\nwant\n%+v", got, want)
	}

	var remote conv.AgentReader = dialRemote(t, h)
	got, err = remote.Agent(ctx, taskItem.ID, "w1")
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, "the remote doc", got, want)

	calls := a.claude.reads()
	if len(calls) != 2 || calls[0].run != taskItem.Run || calls[0].sub != "" || calls[1].run != taskItem.Run || calls[1].sub != "w1" {
		t.Fatalf("the harness was asked %+v", calls)
	}
	// The transcript went to the views and nowhere else.
	s := h.Conversation().Snapshot()
	for _, it := range transcript.Items {
		if _, ok := s.Find(it.ID); ok {
			t.Fatalf("the item %s of the transcript entered the state", it.ID)
		}
	}
	entries, err := o.Dir.ReadItems(h.ID(), store.ReadBack)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Item.ID != agentItem.ID && e.Item.ID != taskItem.ID {
			t.Fatalf("the item log holds %s", e.Item.ID)
		}
	}
}

// TestAgentPassesANestedAgentToTheHarnessAsItIs reads an agent nested
// below a subagent item's agent: the host hands the view's sub to the
// harness unchanged with the item's own run, locally and over the wire,
// and the harness alone tells whether that agent is below the item's.
func TestAgentPassesANestedAgentToTheHarnessAsItIs(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], agentItem, taskItem)
	const nested, notBelow = "a9d1nested_2", "a9d1sibling"
	nestedDoc := harness.AgentDoc{Title: "List the TODOs", State: harness.ItemRunning, Items: []harness.Item{
		{ID: "u0", Type: harness.ItemUser, State: harness.ItemDone, Text: "List the TODOs"},
	}}
	a.claude.answer(func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
		if sub == nested {
			return nestedDoc, nil
		}
		return harness.AgentDoc{}, fmt.Errorf("not below: %w", harness.ErrNoTranscript)
	})
	readers := []conv.AgentReader{h.Conversation().(conv.AgentReader), dialRemote(t, h)}
	for i, r := range readers {
		got, err := r.Agent(context.Background(), taskItem.ID, nested)
		if err != nil {
			t.Fatal(err)
		}
		sameJSON(t, fmt.Sprintf("the nested agent of view %d", i), got, nestedDoc)
		if _, err := r.Agent(context.Background(), taskItem.ID, notBelow); !errors.Is(err, harness.ErrNoTranscript) {
			t.Fatalf("view %d: an agent the harness refuses: %v", i, err)
		}
	}
	want := []agentCall{{taskItem.Run, nested}, {taskItem.Run, notBelow}, {taskItem.Run, nested}, {taskItem.Run, notBelow}}
	if calls := a.claude.reads(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("the harness was asked %+v, want %+v", calls, want)
	}
}

func TestAgentOfAnItemWithoutATranscriptIsErrNoTranscriptOverTheWireToo(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], agentItem, noRunItem, threadItem, taskItem)
	readers := map[string]conv.AgentReader{"local": h.Conversation().(conv.AgentReader), "remote": dialRemote(t, h)}
	cases := []struct{ name, item string }{
		{"an unknown item", "no-such-item"},
		{"an item that is no subagent", agentItem.ID},
		{"a subagent whose agent has no id yet", noRunItem.ID},
		{"an agent of another harness", threadItem.ID},
		{"an agent whose transcript the harness does not find", taskItem.ID},
	}
	for view, r := range readers {
		for _, c := range cases {
			doc, err := r.Agent(context.Background(), c.item, "")
			if !errors.Is(err, harness.ErrNoTranscript) || !reflect.DeepEqual(doc, harness.AgentDoc{}) {
				t.Errorf("%s: %s = %+v, %v; want ErrNoTranscript", view, c.name, doc, err)
			}
		}
	}
	// Only the last of them reached the harness, once per view.
	if calls := a.claude.reads(); len(calls) != 2 || calls[0].run != taskItem.Run {
		t.Fatalf("the harness was asked %+v", calls)
	}
}

func TestAgentOfAHarnessThatKeepsNoTranscriptsIsUnsupported(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return plainDriver{f.claude} },
	}
	h := start(t, o)
	push(t, h, f.claude.Started()[0], taskItem)
	readers := map[string]conv.AgentReader{"local": h.Conversation().(conv.AgentReader), "remote": dialRemote(t, h)}
	for view, r := range readers {
		for _, item := range []string{taskItem.ID, "no-such-item"} {
			if _, err := r.Agent(context.Background(), item, ""); !errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("%s: the agent of %s = %v, want ErrUnsupported", view, item, err)
			}
		}
	}
}

func TestAgentReadsAreBoundedAndCancelled(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], taskItem)
	gave := make(chan error, 16)
	a.claude.answer(func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
		<-ctx.Done() // a harness that does not answer
		gave <- ctx.Err()
		return harness.AgentDoc{}, ctx.Err()
	})
	was := agentWait
	agentWait = 300 * time.Millisecond
	t.Cleanup(func() { agentWait = was })
	local := h.Conversation().(conv.AgentReader)

	// The caller gives up.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := local.Agent(ctx, taskItem.ID, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read given up = %v", err)
	}
	// The host does, after agentWait.
	began := time.Now()
	if _, err := local.Agent(context.Background(), taskItem.ID, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a read the harness never answers = %v", err)
	}
	if took := time.Since(began); took < 250*time.Millisecond || took > 3*time.Second {
		t.Fatalf("the read gave up after %v, want about %v", took, agentWait)
	}

	// Over the wire, the end of the view's context reaches the harness
	// (ai.cancel) well before agentWait, and the connection goes on.
	agentWait = time.Minute
	r := dialRemote(t, h)
	for len(gave) > 0 {
		<-gave
	}
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.Agent(ctx, taskItem.ID, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a remote read given up = %v", err)
	}
	select {
	case err := <-gave:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the harness's read ended with %v, want the view's cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the harness's read went on after the view gave up")
	}
	if _, err := r.Item(context.Background(), taskItem.ID); err != nil {
		t.Fatalf("the connection after a read given up: %v", err)
	}
}

func TestAgentAfterTheEndIsErrEnded(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], taskItem)
	a.claude.answer(func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
		return transcript, nil
	})
	r := dialRemote(t, h)
	local := h.Conversation().(conv.AgentReader)
	stop(t, h)
	for view, rd := range map[string]conv.AgentReader{"local": local, "remote": r} {
		if _, err := rd.Agent(context.Background(), taskItem.ID, ""); !errors.Is(err, conv.ErrEnded) {
			t.Errorf("%s: a read after the end = %v, want ErrEnded", view, err)
		}
	}
}

func TestAgentAfterASwitchAsksTheNewHarnessWhichHasNoAgentOfTheOldOne(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], taskItem)
	read := func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) {
		return transcript, nil
	}
	a.claude.answer(read)
	a.codex.answer(read)
	c := h.Conversation()
	if err := c.Switch(context.Background(), conv.SwitchTo{Harness: harness.Codex}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.(conv.AgentReader).Agent(context.Background(), taskItem.ID, ""); !errors.Is(err, harness.ErrNoTranscript) {
		t.Fatalf("the claude agent after a switch to codex = %v", err)
	}
	// An agent of codex's own reaches it.
	push(t, h, a.codex.Started()[0], threadItem)
	if _, err := c.(conv.AgentReader).Agent(context.Background(), threadItem.ID, ""); err != nil {
		t.Fatal(err)
	}
	if n, m := len(a.claude.reads()), len(a.codex.reads()); n != 0 || m != 1 {
		t.Fatalf("claude was asked %d times and codex %d, want 0 and 1", n, m)
	}
}

func TestAnOversizedTranscriptReachesARemoteViewCutToFit(t *testing.T) {
	o, a := agentOptions(t)
	h := start(t, o)
	push(t, h, a.claude.Started()[0], taskItem)
	// 400 items of 100 KiB each: 40 MiB, ten times what a message takes.
	big := harness.AgentDoc{Title: "a long one", State: harness.ItemRunning, Omitted: 7}
	for i := range 400 {
		big.Items = append(big.Items, harness.Item{ID: fmt.Sprintf("c%d", i), Type: harness.ItemCommand, State: harness.ItemDone,
			Command: "cat big.txt", Output: strings.Repeat(fmt.Sprintf("line %d\n", i), 100<<10/8)})
	}
	a.claude.answer(func(ctx context.Context, run harness.AgentRun, sub string) (harness.AgentDoc, error) { return big, nil })

	local, err := h.Conversation().(conv.AgentReader).Agent(context.Background(), taskItem.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(local, big) {
		t.Fatal("the local view did not get the doc whole")
	}
	got, err := dialRemote(t, h).Agent(context.Background(), taskItem.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	n := len(got.Items)
	if n == 0 || n == len(big.Items) {
		t.Fatalf("the remote view got %d of %d items", n, len(big.Items))
	}
	if got.Omitted != big.Omitted+len(big.Items)-n {
		t.Fatalf("the remote view got omitted %d with %d items, want %d", got.Omitted, n, big.Omitted+len(big.Items)-n)
	}
	if got.Items[n-1].ID != "c399" || got.Title != big.Title || got.State != big.State {
		t.Fatalf("the remote view got the newest item %s, title %q and state %s", got.Items[n-1].ID, got.Title, got.State)
	}
	for i, it := range got.Items {
		whole := big.Items[len(big.Items)-n+i]
		if it.ID != whole.ID || len(it.Output) > wire.AgentItemMax || it.Output == "" || !strings.HasPrefix(whole.Output, it.Output) {
			t.Fatalf("the item %s came as %s with %d bytes of output", whole.ID, it.ID, len(it.Output))
		}
	}
}

// itemLogged returns every entry of the item log of h for the item id,
// each one it holds: ScanItems, unlike ReadItems, keeps an item logged
// twice twice.
func itemLogged(t *testing.T, o Options, h *Host, id string) []store.Entry {
	t.Helper()
	var out []store.Entry
	err := o.Dir.ScanItems(h.ID(), func(e store.Entry) {
		if e.Item.ID == id {
			out = append(out, e)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestABackgroundAgentThatEndsAfterItsTurnLeavesTheTurnAndTheStatusAlone(t *testing.T) {
	o, a := agentOptions(t)
	in := &fakeInhibit{}
	o.Inhibit = in.take
	t.Setenv(EnvInhibit, "1")
	h := start(t, o)
	fake := a.claude.Started()[0]
	c := h.Conversation()
	ctx := context.Background()
	ref, err := c.Send(ctx, harness.Input{Text: "look into it in the background"})
	if err != nil {
		t.Fatal(err)
	}
	bg := taskItem
	bg.State = harness.ItemRunning
	bg.Run.Background, bg.Run.Tokens, bg.Run.Tools = true, 0, 0
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	push(t, h, fake, bg, agentItem)
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	waitFor(t, "idle", func() bool { return c.Snapshot().Status == conv.Idle })
	want, err := h.Turn(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if want.Status != wire.TurnIdle || want.FinalMessage != agentItem.Text {
		t.Fatalf("the turn's outcome is %+v", want)
	}

	sub := c.Subscribe()
	defer sub.Close()
	// The agent goes on: it holds the machine awake, though the status
	// is idle.
	waitFor(t, "the hold of the background agent", func() bool { held, _ := in.state(); return held == 1 })
	more := bg
	more.Run.Tokens, more.Run.Tools, more.Run.Last = 5000, 4, "Grep"
	push(t, h, fake, more)
	done := more
	done.State, done.Run.Tokens, done.Result = harness.ItemDone, 7000, "It is in parse/parse.go."
	push(t, h, fake, done)
	push(t, h, fake, done) // the harness says it twice
	waitFor(t, "the release once the agent is done", func() bool { held, _ := in.state(); return held == 0 })

	// The views saw every snapshot of the agent, and never a status.
	var snapshots int
	for {
		quiet, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		ev, err := sub.Next(quiet)
		cancel()
		if err != nil {
			break
		}
		if ev.Kind == conv.KindStatus {
			t.Fatalf("a background agent past its turn made the status %s", ev.Status)
		}
		if ev.Harness != nil && ev.Harness.Item != nil && ev.Harness.Item.ID == bg.ID {
			snapshots++
		}
	}
	if snapshots != 3 {
		t.Fatalf("the views got %d snapshots of the agent after its turn, want 3", snapshots)
	}
	if got, _ := findItem(c, bg.ID); !reflect.DeepEqual(got, done) {
		t.Fatalf("the state holds %+v, want %+v", got, done)
	}
	if got := itemLogged(t, o, h, bg.ID); len(got) != 1 || !reflect.DeepEqual(got[0].Item, done) || got[0].Segment != 0 {
		t.Fatalf("the item log holds the agent %d times: %+v", len(got), got)
	}
	again, err := h.Turn(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, want) {
		t.Fatalf("after the agent's end the turn's outcome is %+v, was %+v", again, want)
	}
	r, err := o.Dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	if r.Turns != 1 || r.LastTurn == nil || r.LastTurn.Final != agentItem.Text {
		t.Fatalf("the record counts %d turns and keeps the last %+v", r.Turns, r.LastTurn)
	}
}

func TestABackgroundAgentStillRunningEndsInterruptedWithItsHarnessSession(t *testing.T) {
	bg := taskItem
	bg.State = harness.ItemRunning
	bg.Run.Background = true
	interrupted := bg
	interrupted.State = harness.ItemInterrupted

	t.Run("a switch", func(t *testing.T) {
		o, a := agentOptions(t)
		h := start(t, o)
		push(t, h, a.claude.Started()[0], bg)
		c := h.Conversation()
		if err := c.Switch(context.Background(), conv.SwitchTo{Harness: harness.Codex}); err != nil {
			t.Fatal(err)
		}
		s := c.Snapshot()
		got, _ := s.Find(bg.ID)
		got.Started = time.Time{}
		if !reflect.DeepEqual(got, interrupted) {
			t.Fatalf("after the switch the state holds %+v", got)
		}
		if i := slices.IndexFunc(s.Items, func(it harness.Item) bool { return it.ID == bg.ID }); i < 0 || i >= s.Segments[len(s.Segments)-1].AtItem {
			t.Fatalf("the agent is at %d, after the divider at %d", i, s.Segments[len(s.Segments)-1].AtItem)
		}
		if got := itemLogged(t, o, h, bg.ID); len(got) != 1 || got[0].Segment != 0 || got[0].Item.State != harness.ItemInterrupted {
			t.Fatalf("the item log holds %+v", got)
		}
		var n int
		h.do(context.Background(), func() { n = len(h.bgAgents) })
		if n != 0 {
			t.Fatalf("%d background agents still count after the switch", n)
		}
	})
	t.Run("the end of the host", func(t *testing.T) {
		o, a := agentOptions(t)
		h := start(t, o)
		push(t, h, a.claude.Started()[0], bg)
		stop(t, h)
		got, _ := findItem(h.Conversation(), bg.ID)
		if got.State != harness.ItemInterrupted {
			t.Fatalf("after the end the state holds %+v", got)
		}
		if got := itemLogged(t, o, h, bg.ID); len(got) != 1 || got[0].Item.State != harness.ItemInterrupted {
			t.Fatalf("the item log holds %+v", got)
		}
	})
}

// findItem returns the item with this id in the snapshot of c.
func findItem(c conv.Conversation, id string) (harness.Item, bool) {
	s := c.Snapshot()
	return s.Find(id)
}
